package repository

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/gatewaytiming"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// Opt-in local load experiment. No timing thresholds: host scheduling noise is
// evidence to report, not a correctness failure. This bypasses gateway admission.
func TestLocalPoolPerformance(t *testing.T) {
	if os.Getenv("GATEWAY_LOCAL_PERF") != "1" {
		t.Skip("set GATEWAY_LOCAL_PERF=1 for local load experiment")
	}
	protocol := os.Getenv("GATEWAY_PERF_PROTOCOL")
	if protocol != "" && protocol != "h2" && protocol != "fingerprint" {
		t.Fatal("unsupported protocol")
	}
	if protocol != "" {
		certServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		roots := x509.NewCertPool()
		roots.AddCert(certServer.Certificate())
		certServer.Close()
		t.Setenv("GODEBUG", "x509usefallbackroots=1")
		performanceRootsOnce.Do(func() { x509.SetFallbackRoots(roots) })
	}
	const requests = 192
	for round := 0; round < 3; round++ {
		for _, scenario := range []string{"stable", "changing", "parallel"} {
			// Alternate execution order to reduce systematic warm-host bias.
			for order := 0; order < 2; order++ {
				independent := (order+round)%2 == 1
				mode := "legacy"
				if independent {
					mode = "independent"
				}
				t.Run(scenario+"/"+mode, func(t *testing.T) {
					var connections atomic.Int64
					server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "text/event-stream")
						time.Sleep(2 * time.Millisecond)
						_, _ = io.WriteString(w, "data: {\"text\":\"hello\"}\n\n")
						w.(http.Flusher).Flush()
						time.Sleep(time.Millisecond)
						_, _ = io.WriteString(w, "data: [DONE]\n\n")
					}))
					server.Config.ConnState = func(_ net.Conn, s http.ConnState) {
						if s == http.StateNew {
							connections.Add(1)
						}
					}
					if protocol != "" {
						server.EnableHTTP2 = protocol == "h2"
						server.StartTLS()
					} else {
						server.Start()
					}
					defer server.Close()
					cfg := independentPoolConfig()
					cfg.Gateway.ConnectionPoolIndependentSizing = independent
					cfg.Gateway.MaxIdleConnsPerHost = 8
					cfg.Gateway.MaxConnsPerHost = 8
					svc := NewHTTPUpstream(cfg).(*httpUpstreamService)
					defer func() {
						for _, e := range svc.clients {
							e.client.CloseIdleConnections()
						}
					}()
					workers := 1
					if scenario == "parallel" {
						workers = 8
					}
					var next, failures, reused atomic.Int64
					first := make([]float64, requests)
					wait := make([]float64, requests)
					var wg sync.WaitGroup
					start := time.Now()
					for w := 0; w < workers; w++ {
						wg.Add(1)
						go func() {
							defer wg.Done()
							for {
								i := int(next.Add(1)) - 1
								if i >= requests {
									return
								}
								limit := 8
								if scenario == "changing" {
									limit = []int{1, 8, 2, 8}[i%4]
								}
								ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
								if protocol == "h2" {
									ctx = service.WithHTTPUpstreamProfile(ctx, service.HTTPUpstreamProfileLongStream)
								}
								ctx, collector := gatewaytiming.NewContext(ctx)
								req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
								began := time.Now()
								if err == nil {
									var resp *http.Response
									if protocol == "fingerprint" {
										resp, err = svc.DoWithTLS(req, "", 1, limit, &tlsfingerprint.Profile{Name: "local-perf"})
									} else {
										resp, err = svc.Do(req, "", 1, limit)
									}
									if err == nil {
										buf := make([]byte, 1)
										_, err = io.ReadFull(resp.Body, buf)
										first[i] = float64(time.Since(began)) / float64(time.Millisecond)
										_, drainErr := io.Copy(io.Discard, resp.Body)
										closeErr := resp.Body.Close()
										if err == nil {
											err = drainErr
										}
										if err == nil {
											err = closeErr
										}
										if resp.StatusCode != 200 || resp.ProtoMajor != map[bool]int{false: 1, true: 2}[protocol == "h2"] {
											failures.Add(1)
										}
									}
								}
								if err != nil {
									failures.Add(1)
								}
								stats := collector.Snapshot()
								wait[i] = float64(stats.HTTPConnectionWait) / float64(time.Millisecond)
								reused.Add(int64(stats.HTTPConnectionsReused))
								cancel()
							}
						}()
					}
					wg.Wait()
					elapsed := time.Since(start).Seconds()
					percentile := func(values []float64, p float64) float64 {
						sort.Float64s(values)
						return values[int(math.Ceil(float64(len(values))*p))-1]
					}
					row := map[string]any{"protocol": protocol, "round": round + 1, "scenario": scenario, "mode": mode, "requests": requests, "workers": workers, "connections": connections.Load(), "reused": reused.Load(), "errors": failures.Load(), "requests_per_second": requests / elapsed, "first_data_p50_ms": percentile(first, .50), "first_data_p99_ms": percentile(first, .99), "connection_wait_p50_ms": percentile(wait, .50), "connection_wait_p99_ms": percentile(wait, .99)}
					encoded, err := json.Marshal(row)
					require.NoError(t, err)
					t.Logf("PERF_RESULT %s", encoded)
					require.Zero(t, failures.Load(), "failed requests invalidate latency results")
					if scenario != "parallel" {
						want := int64(1)
						if scenario == "changing" && !independent {
							want = requests
						}
						require.Equal(t, want, connections.Load())
					}
					for _, entry := range svc.clients {
						require.Zero(t, atomic.LoadInt64(&entry.inFlight))
					}
				})
			}
		}
	}
}

var performanceRootsOnce sync.Once
