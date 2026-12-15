package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/gatewaytiming"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/stretchr/testify/require"
)

func TestUpstreamConnectionTimingThroughDrainContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer srv.Close()
	ctx, timings := gatewaytiming.NewContext(context.Background())
	// Exercise the actual repository boundary and its derived attempt context.
	ctx = pkghttputil.DetachUpstreamContext(ctx)
	req, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
	require.NoError(t, err)
	resp, err := doUpstreamRequest(srv.Client(), req)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, 1, timings.Snapshot().HTTPConnections)
	require.Equal(t, 1, timings.Snapshot().HTTPConnectionRequests)
}

func TestUpstreamConnectionQueueAndCancel(t *testing.T) {
	for _, cancelQueued := range []bool{false, true} {
		t.Run(map[bool]string{false: "acquired", true: "canceled"}[cancelQueued], func(t *testing.T) {
			hold := make(chan struct{})
			entered := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/hold" {
					entered <- struct{}{}
					<-hold
				}
				_, _ = io.WriteString(w, "ok")
			}))
			defer srv.Close()
			transport := &http.Transport{MaxConnsPerHost: 1}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
			firstDone := make(chan error, 1)
			go func() {
				resp, err := client.Get(srv.URL + "/hold")
				if err == nil {
					_, err = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				firstDone <- err
			}()
			<-entered
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, timings := gatewaytiming.NewContext(ctx)
			queued := make(chan struct{}, 1)
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GetConn: func(string) { queued <- struct{}{} }})
			req, err := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
			require.NoError(t, err)
			secondDone := make(chan error, 1)
			go func() {
				resp, err := doUpstreamRequest(client, req)
				if err == nil {
					_, err = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				secondDone <- err
			}()
			<-queued
			time.Sleep(25 * time.Millisecond)
			if cancelQueued {
				cancel()
			}
			if cancelQueued {
				err = <-secondDone
				close(hold)
			} else {
				close(hold)
				err = <-secondDone
			}
			require.NoError(t, <-firstDone)
			if cancelQueued {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			s := timings.Snapshot()
			require.GreaterOrEqual(t, s.HTTPConnectionWait, 25*time.Millisecond)
			require.Equal(t, 1, s.HTTPConnectionRequests)
			if cancelQueued {
				require.Zero(t, s.HTTPConnections)
			} else {
				require.Equal(t, 1, s.HTTPConnections)
				require.Equal(t, 1, s.HTTPConnectionsReused)
			}
		})
	}
}
