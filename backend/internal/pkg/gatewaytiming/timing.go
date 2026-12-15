// Package gatewaytiming collects opt-in, per-attempt gateway timings.
package gatewaytiming

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"
)

type contextKey struct{}

// Collector is shared through context, including detached upstream contexts.
// HTTP trace callbacks may execute concurrently; they never touch gin.Context.
type Collector struct {
	mu                 sync.Mutex
	slotDepth          int
	slotStart          time.Time
	slotWait           time.Duration
	connectionWait     time.Duration
	connectionRequests int
	connections        int
	reused             int
}

type Snapshot struct {
	AccountSlotWait        time.Duration
	HTTPConnectionWait     time.Duration
	HTTPConnectionRequests int
	HTTPConnections        int
	HTTPConnectionsReused  int
}

func NewContext(ctx context.Context) (context.Context, *Collector) {
	c := &Collector{}
	return context.WithValue(ctx, contextKey{}, c), c
}

func fromContext(ctx context.Context) *Collector {
	c, _ := ctx.Value(contextKey{}).(*Collector)
	return c
}

// BeginAccountSlot measures admission work and queue backoff, excluding user
// slots, account selection/scoring, billing checks and upstream execution.
// Nested polling acquisitions are counted once, not added to queue duration.
func BeginAccountSlot(ctx context.Context) func() {
	c := fromContext(ctx)
	if c == nil {
		return func() {}
	}
	c.mu.Lock()
	if c.slotDepth == 0 {
		c.slotStart = time.Now()
	}
	c.slotDepth++
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.slotDepth--
		if c.slotDepth == 0 {
			c.slotWait += time.Since(c.slotStart)
		}
	})
}

func (c *Collector) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Snapshot{c.slotWait, c.connectionWait, c.connectionRequests, c.connections, c.reused}
}

// TraceHTTP measures GetConn -> GotConn: pool wait plus DNS/TCP/TLS when a
// new connection is needed, NOT server response-header or body latency.
// Finish also records waits aborted before GotConn. A transport that emits
// no trace events remains distinguishable from a measured zero by its counts.
// Attach only to model upstream calls, not credential/other dependency calls.
func TraceHTTP(req *http.Request) (*http.Request, func()) {
	c := fromContext(req.Context())
	if c == nil {
		return req, func() {}
	}
	var mu sync.Mutex
	var started time.Time
	closed := false
	recordWait := func() {
		if !started.IsZero() {
			c.connectionWait += time.Since(started)
			started = time.Time{}
		}
	}
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			mu.Lock()
			defer mu.Unlock()
			if closed {
				return
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			recordWait()
			started = time.Now()
			c.connectionRequests++
		},
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			defer mu.Unlock()
			if closed {
				return
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			recordWait()
			c.connections++
			if info.Reused {
				c.reused++
			}
		},
	}
	finish := sync.OnceFunc(func() {
		mu.Lock()
		defer mu.Unlock()
		closed = true
		c.mu.Lock()
		defer c.mu.Unlock()
		recordWait()
	})
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace)), finish
}
