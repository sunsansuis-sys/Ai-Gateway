package gatewaytiming

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"
)

func TestSlotNestedAndAttemptIsolation(t *testing.T) {
	ctx, c := NewContext(context.Background())
	start := time.Now()
	outer := BeginAccountSlot(ctx)
	inner := BeginAccountSlot(ctx)
	time.Sleep(20 * time.Millisecond)
	inner()
	inner()
	outer()
	outer()
	elapsed := time.Since(start)
	s := c.Snapshot()
	if s.AccountSlotWait < 20*time.Millisecond || s.AccountSlotWait > elapsed {
		t.Fatalf("nested duration: %v vs %v", s.AccountSlotWait, elapsed)
	}
	next, nc := NewContext(ctx)
	done := BeginAccountSlot(next)
	done()
	if c.Snapshot() != s || nc.Snapshot().HTTPConnections != 0 {
		t.Fatal("attempt leaked")
	}
}

func TestHTTPWaitReuseAndExistingTrace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Server execution must not be counted as connection wait.
		time.Sleep(40 * time.Millisecond)
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	transport := &http.Transport{MaxConnsPerHost: 1}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	ctx, c := NewContext(context.Background())
	var oldTrace atomic.Int32
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { oldTrace.Add(1) }})
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
		req, finish := TraceHTTP(req)
		resp, err := client.Do(req)
		finish()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	s := c.Snapshot()
	if s.HTTPConnections != 2 || s.HTTPConnectionsReused != 1 || s.HTTPConnectionRequests != 2 || oldTrace.Load() != 2 {
		t.Fatalf("bad connections: %+v", s)
	}
	// Use trace-controlled assertions below for precise duration, avoiding an
	// upper wall-clock bound on a real dial in a loaded CI environment.
}

func TestHTTPAbortedWaitAndMissingTrace(t *testing.T) {
	ctx, c := NewContext(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://example.invalid", nil)
	traced, finish := TraceHTTP(req)
	trace := httptrace.ContextClientTrace(traced.Context())
	trace.GetConn("example.invalid")
	time.Sleep(20 * time.Millisecond)
	finish()
	finish()
	s := c.Snapshot()
	if s.HTTPConnectionWait < 20*time.Millisecond || s.HTTPConnections != 0 || s.HTTPConnectionRequests != 1 {
		t.Fatalf("aborted wait missing: %+v", s)
	}
	trace.GotConn(httptrace.GotConnInfo{}) // Late callback must not change snapshot.
	if c.Snapshot() != s {
		t.Fatal("late trace changed finished attempt")
	}
	_, finish = TraceHTTP(req)
	finish()
	if c.Snapshot() != s {
		t.Fatal("missing trace reported as connection")
	}
}

func TestHTTPWaitStopsAtGotConn(t *testing.T) {
	ctx, c := NewContext(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://example.invalid", nil)
	req, finish := TraceHTTP(req)
	trace := httptrace.ContextClientTrace(req.Context())
	trace.GetConn("example.invalid")
	trace.GotConn(httptrace.GotConnInfo{})
	before := c.Snapshot()
	time.Sleep(20 * time.Millisecond)
	finish()
	if c.Snapshot() != before {
		t.Fatal("response wait included in connection time")
	}
}
