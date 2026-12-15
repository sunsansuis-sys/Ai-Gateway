package repository

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/gatewaytiming"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func independentPoolConfig() *config.Config {
	return &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowPrivateHosts: true}},
		Gateway: config.GatewayConfig{ConnectionPoolIsolation: config.ConnectionPoolIsolationAccountProxy,
			ConnectionPoolIndependentSizing: true, MaxIdleConns: 8, MaxIdleConnsPerHost: 2, MaxConnsPerHost: 2}}
}

func closeTestPools(t *testing.T, s *httpUpstreamService) {
	t.Helper()
	t.Cleanup(func() {
		for _, e := range s.clients {
			e.client.CloseIdleConnections()
		}
	})
}

func TestIndependentPoolStableAcrossAccountLimits(t *testing.T) {
	for _, isolation := range []string{config.ConnectionPoolIsolationProxy, config.ConnectionPoolIsolationAccount, config.ConnectionPoolIsolationAccountProxy} {
		for _, fingerprint := range []bool{false, true} {
			name := isolation + "/regular"
			if fingerprint {
				name = isolation + "/tls"
			}
			t.Run(name, func(t *testing.T) {
				cfg := independentPoolConfig()
				cfg.Gateway.ConnectionPoolIsolation = isolation
				svc := NewHTTPUpstream(cfg).(*httpUpstreamService)
				closeTestPools(t, svc)
				get := func(account int64, proxy string, limit int) *upstreamClientEntry {
					var entry *upstreamClientEntry
					var err error
					if fingerprint {
						entry, err = svc.getClientEntryWithTLS(proxy, account, limit, &tlsfingerprint.Profile{Name: "test"}, service.HTTPUpstreamProfileDefault, false, false)
					} else {
						entry, err = svc.getOrCreateClient(proxy, account, limit)
					}
					require.NoError(t, err)
					return entry
				}
				first := get(1, "", 1)
				for _, limit := range []int{16, 2, 0, -1, 100} {
					require.Same(t, first, get(1, "", limit))
				}
				transport := first.client.Transport.(*http.Transport)
				require.Equal(t, 2, transport.MaxConnsPerHost)
				require.Equal(t, 2, transport.MaxIdleConnsPerHost)
				require.Equal(t, 8, transport.MaxIdleConns)
				if isolation != config.ConnectionPoolIsolationProxy {
					require.NotSame(t, first, get(2, "", 1))
				} else {
					require.Same(t, first, get(2, "", 1))
				}
				require.NotSame(t, first, get(1, "http://proxy.example:8080", 1))
				// Explicit transport tuning, unlike account limits, must still invalidate the pool.
				before := get(1, "", 1)
				cfg.Gateway.MaxConnsPerHost = 3
				after := get(1, "", 1)
				require.NotSame(t, before, after)
				require.Equal(t, 3, after.client.Transport.(*http.Transport).MaxConnsPerHost)
			})
		}
	}
}

func TestIndependentPoolRollbackAndUnlimitedSemantics(t *testing.T) {
	cfg := independentPoolConfig()
	svc := NewHTTPUpstream(cfg).(*httpUpstreamService)
	closeTestPools(t, svc)
	first := mustGetOrCreateClient(t, svc, "", 1, 5)
	cfg.Gateway.ConnectionPoolIndependentSizing = false
	legacy := mustGetOrCreateClient(t, svc, "", 1, 5)
	require.NotSame(t, first, legacy)
	require.Equal(t, 5, legacy.client.Transport.(*http.Transport).MaxConnsPerHost)
	require.NotSame(t, legacy, mustGetOrCreateClient(t, svc, "", 1, 3))
	cfg.Gateway.ConnectionPoolIndependentSizing = true
	cfg.Gateway.MaxConnsPerHost = 0
	unlimited := mustGetOrCreateClient(t, svc, "", 1, 1)
	require.Zero(t, unlimited.client.Transport.(*http.Transport).MaxConnsPerHost)
	require.Same(t, unlimited, mustGetOrCreateClient(t, svc, "", 1, 99))
}

func TestIndependentPoolActualConnectionReuse(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		limits []int
	}{
		{"changing", []int{1, 8, 2, 8}}, {"stable", []int{2, 2, 2, 2}},
	} {
		for _, independent := range []bool{false, true} {
			name := "legacy"
			want := int64(4)
			if independent {
				name = "independent"
				want = 1
			}
			if scenario.name == "stable" {
				want = 1
			}
			t.Run(scenario.name+"/"+name, func(t *testing.T) {
				var connections atomic.Int64
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }))
				server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
					if state == http.StateNew {
						connections.Add(1)
					}
				}
				server.Start()
				defer server.Close()
				cfg := independentPoolConfig()
				cfg.Gateway.ConnectionPoolIndependentSizing = independent
				svc := NewHTTPUpstream(cfg).(*httpUpstreamService)
				closeTestPools(t, svc)
				reused := 0
				for _, limit := range scenario.limits {
					ctx, collector := gatewaytiming.NewContext(context.Background())
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
					require.NoError(t, err)
					resp, err := svc.Do(req, "", 1, limit)
					require.NoError(t, err)
					_, err = io.Copy(io.Discard, resp.Body)
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
					reused += collector.Snapshot().HTTPConnectionsReused
				}
				require.Equal(t, want, connections.Load())
				if want == 1 {
					require.Equal(t, 3, reused)
				} else {
					require.Zero(t, reused)
				}
			})
		}
	}
}

// Exercise production admission/Lua and HTTP transport together. Redis is a
// local emulator; this verifies the boundary, not a distributed deployment.
func TestIndependentPoolStillHonorsAccountAdmission(t *testing.T) {
	redisServer := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewConcurrencyCache(client, 15, 900)
	admission := service.NewConcurrencyService(cache)
	ctx := t.Context()
	var connections atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	cfg := independentPoolConfig()
	cfg.Gateway.MaxConnsPerHost = 8
	svc := NewHTTPUpstream(cfg).(*httpUpstreamService)
	closeTestPools(t, svc)
	do := func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		require.NoError(t, err)
		resp, err := svc.Do(req, "", 42, 2)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}
	first, err := admission.AcquireAccountSlot(ctx, 42, 2)
	require.NoError(t, err)
	require.True(t, first.Acquired)
	defer first.ReleaseFunc()
	do()
	entry := mustGetOrCreateClient(t, svc, "", 42, 2)
	require.Zero(t, atomic.LoadInt64(&entry.inFlight))
	count, err := cache.GetAccountConcurrency(ctx, 42)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	// Shrink runtime request window while all transport connections are idle.
	require.NoError(t, client.Set(ctx, accountWindowKey(42), 1, time.Minute).Err())
	blocked, err := admission.AcquireAccountSlot(ctx, 42, 2)
	require.NoError(t, err)
	require.False(t, blocked.Acquired)
	require.Equal(t, 8, entry.client.Transport.(*http.Transport).MaxConnsPerHost)
	first.ReleaseFunc()
	next, err := admission.AcquireAccountSlot(ctx, 42, 2)
	require.NoError(t, err)
	require.True(t, next.Acquired)
	defer next.ReleaseFunc()
	do()
	next.ReleaseFunc()
	require.Same(t, entry, mustGetOrCreateClient(t, svc, "", 42, 2))
	require.EqualValues(t, 1, connections.Load())
	count, err = cache.GetAccountConcurrency(ctx, 42)
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestIndependentPoolBoundsInflightAndCancellation(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	cfg := independentPoolConfig()
	svc := NewHTTPUpstream(cfg).(*httpUpstreamService)
	closeTestPools(t, svc)
	request := func(ctx context.Context, limit int) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		return svc.Do(req, "", 1, limit)
	}
	// Direct transport calls intentionally bypass request admission to test the
	// independent socket limit, not to grant extra application-level slots.
	first, err := request(t.Context(), 1)
	require.NoError(t, err)
	defer first.Body.Close()
	second, err := request(t.Context(), 8)
	require.NoError(t, err)
	defer second.Body.Close()
	entry := mustGetOrCreateClient(t, svc, "", 1, 99)
	require.EqualValues(t, 2, atomic.LoadInt64(&entry.inFlight))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = request(ctx, 99)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 2, atomic.LoadInt64(&entry.inFlight))
	require.NoError(t, first.Body.Close())
	require.NoError(t, second.Body.Close())
	require.EqualValues(t, 0, atomic.LoadInt64(&entry.inFlight))
	require.Same(t, entry, mustGetOrCreateClient(t, svc, "", 1, 2))
}
