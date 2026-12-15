package tlsfingerprint

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type timeoutDialer interface {
	DialTLSContext(context.Context, string, string) (net.Conn, error)
}

func localTimeoutDialer(kind, proxyAddr string, budget time.Duration) timeoutDialer {
	p := &Profile{Name: "local-timeout-test"}
	limits := phaseTimeouts{dial: budget, proxy: budget, handshake: budget}
	switch kind {
	case "http":
		d := NewHTTPProxyDialer(p, &url.URL{Scheme: "http", Host: proxyAddr})
		d.timeouts = limits
		return d
	case "socks5":
		d := NewSOCKS5ProxyDialer(p, &url.URL{Scheme: "socks5", Host: proxyAddr})
		d.timeouts = limits
		return d
	default:
		d := NewDialer(p, nil)
		d.timeouts = limits
		return d
	}
}

// One-connection listener. Server deadlines only bound broken tests; production
// timeout assertions require the peer to close much earlier.
func localPeer(t *testing.T, handler func(net.Conn)) (string, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	accepted, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		close(accepted)
		handler(conn)
	}()
	return ln.Addr().String(), accepted, done
}

func awaitPeer(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("client did not close the stalled connection")
	}
}

func TestTLSPhaseTimeoutAndCancellation(t *testing.T) {
	for _, kind := range []string{"direct", "http", "socks5"} {
		for _, cancelEarly := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel=%v", kind, cancelEarly), func(t *testing.T) {
				addr, accepted, closed := localPeer(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
				budget := 50 * time.Millisecond
				if cancelEarly {
					budget = 3 * time.Second
				}
				dialer := localTimeoutDialer(kind, addr, budget)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() {
					conn, err := dialer.DialTLSContext(ctx, "tcp", addr)
					if conn != nil {
						_ = conn.Close()
					}
					result <- err
				}()
				if cancelEarly {
					awaitPeer(t, accepted)
					cancel()
				}
				select {
				case err := <-result:
					require.Error(t, err)
					if cancelEarly {
						require.ErrorIs(t, err, context.Canceled)
					} else {
						var timeout net.Error
						require.True(t, errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()), "expected timeout, got %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("establishment did not honor its budget")
				}
				awaitPeer(t, closed)
			})
		}
	}
}

func TestTLSDirectDialBudgetIncludesDNS(t *testing.T) {
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }}
	base := &net.Dialer{Resolver: resolver}
	d := NewDialer(&Profile{}, base.DialContext)
	d.timeouts.dial = 50 * time.Millisecond
	started := time.Now()
	conn, err := d.DialTLSContext(t.Context(), "tcp", "stalled.invalid:443")
	require.Nil(t, conn)
	require.Error(t, err)
	require.Less(t, time.Since(started), 2*time.Second)
	var timeout net.Error
	require.True(t, errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()))
}

func TestTLSConnectionGuardBoundsBlockedWrite(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	finish, err := guardConnection(ctx, client)
	require.NoError(t, err)
	defer finish()
	_, err = client.Write([]byte("CONNECT blocked"))
	require.Error(t, err)
}

// A local protocol-valid proxy, with all traffic confined to loopback.
func tunnelPeer(t *testing.T, kind, target string) string {
	addr, _, _ := localPeer(t, func(client net.Conn) {
		if kind == "http" {
			if _, err := http.ReadRequest(bufio.NewReader(client)); err != nil {
				return
			}
		} else {
			header := make([]byte, 2)
			if _, err := io.ReadFull(client, header); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, client, int64(header[1])); err != nil {
				return
			}
			if _, err := client.Write([]byte{5, 0}); err != nil {
				return
			}
			request := make([]byte, 4)
			if _, err := io.ReadFull(client, request); err != nil {
				return
			}
			size := 0
			switch request[3] {
			case 1:
				size = 4
			case 4:
				size = 16
			case 3:
				if _, err := io.ReadFull(client, header[:1]); err != nil {
					return
				}
				size = int(header[0])
			default:
				return
			}
			if _, err := io.CopyN(io.Discard, client, int64(size+2)); err != nil {
				return
			}
		}
		upstream, err := net.DialTimeout("tcp", target, time.Second)
		if err != nil {
			return
		}
		defer upstream.Close()
		if kind == "http" {
			_, err = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		} else {
			_, err = client.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
		}
		if err != nil {
			return
		}
		done := make(chan struct{})
		go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close(); close(done) }()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
		<-done
	})
	return addr
}

func TestTLSTunnelHandshakeTimeoutClosesTarget(t *testing.T) {
	for _, kind := range []string{"http", "socks5"} {
		t.Run(kind, func(t *testing.T) {
			target, _, closed := localPeer(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
			proxyAddr := tunnelPeer(t, kind, target)
			d := localTimeoutDialer(kind, proxyAddr, 50*time.Millisecond)
			conn, err := d.DialTLSContext(t.Context(), "tcp", target)
			require.Nil(t, conn)
			require.ErrorContains(t, err, "TLS handshake")
			awaitPeer(t, closed)
		})
	}
}

var localFallbackRootsOnce sync.Once

func TestTLSHandshakeDeadlineDoesNotLimitStream(t *testing.T) {
	// Force this test process to trust only its local fixture. No production trust
	// changes or InsecureSkipVerify option are introduced into the dialer.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(750 * time.Millisecond)
		_, _ = io.WriteString(w, "data: second\n\n")
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	t.Setenv("GODEBUG", "x509usefallbackroots=1")
	localFallbackRootsOnce.Do(func() { x509.SetFallbackRoots(roots) })
	target := strings.TrimPrefix(server.URL, "https://")
	for _, kind := range []string{"direct", "http", "socks5"} {
		t.Run(kind, func(t *testing.T) {
			proxyAddr := ""
			if kind != "direct" {
				proxyAddr = tunnelPeer(t, kind, target)
			}
		d := localTimeoutDialer(kind, proxyAddr, 500*time.Millisecond)
			conn, err := d.DialTLSContext(t.Context(), "tcp", target)
			require.NoError(t, err)
			defer conn.Close()
			_, err = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target)
			require.NoError(t, err)
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Contains(t, string(body), "data: second")
		})
	}
}

func TestTLSHTTPProxyRejectsHTTPSWithoutDialing(t *testing.T) {
	d := NewHTTPProxyDialer(&Profile{}, &url.URL{Scheme: "https", Host: "127.0.0.1:1"})
	conn, err := d.DialTLSContext(t.Context(), "tcp", "127.0.0.1:443")
	require.Nil(t, conn)
	require.ErrorContains(t, err, "requires an http proxy")
}
