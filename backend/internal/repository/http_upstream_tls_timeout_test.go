package repository

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestTLSFingerprintTransportFallbackTimeouts(t *testing.T) {
	for _, raw := range []string{"", "http://127.0.0.1:1", "https://127.0.0.1:1", "socks5://127.0.0.1:1", "socks5h://127.0.0.1:1"} {
		t.Run(raw, func(t *testing.T) {
			var proxy *url.URL
			var err error
			if raw != "" {
				proxy, err = url.Parse(raw)
				require.NoError(t, err)
			}
			transport, err := buildUpstreamTransportWithTLSFingerprint(defaultPoolSettings(nil), proxy, &tlsfingerprint.Profile{Name: "test"})
			require.NoError(t, err)
			defer transport.CloseIdleConnections()
			require.NotNil(t, transport.DialContext)
			require.Equal(t, defaultUpstreamTLSHandshakeTimeout, transport.TLSHandshakeTimeout)
			if proxy != nil && proxy.Scheme == "https" {
				require.Nil(t, transport.DialTLSContext)
				require.NotNil(t, transport.Proxy)
			} else {
				require.NotNil(t, transport.DialTLSContext)
			}
		})
	}
}

func TestTLSFingerprintHandshakeFailureReleasesInflight(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = io.WriteString(conn, "HTTP/1.1 400 Not TLS\r\n\r\n")
	}()
	svc := NewHTTPUpstream(independentPoolConfig()).(*httpUpstreamService)
	closeTestPools(t, svc)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+listener.Addr().String(), nil)
	require.NoError(t, err)
	profile := &tlsfingerprint.Profile{Name: "test"}
	response, err := svc.DoWithTLS(req, "", 1, 1, profile)
	require.Error(t, err)
	require.Nil(t, response)
	entry, err := svc.getClientEntryWithTLS("", 1, 1, profile, service.HTTPUpstreamProfileDefault, false, false)
	require.NoError(t, err)
	require.Zero(t, atomic.LoadInt64(&entry.inFlight))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("local peer did not close")
	}
}
