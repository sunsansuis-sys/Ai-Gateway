package repository

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestAccountAIMDSharedWindow(t *testing.T) {
	server := miniredis.RunT(t)
	newCache := func() *concurrencyCache {
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		return NewConcurrencyCache(client, 15, 900).(*concurrencyCache)
	}
	a, b := newCache(), newCache()
	ctx := context.Background()
	const id = 42
	key := accountWindowKey(id)
	require.NoError(t, a.ObserveAccountWindow(ctx, id, 8, true))
	require.False(t, server.Exists(key))
	require.NoError(t, a.rdb.Set(ctx, key, 8, time.Minute).Err())
	errs := make(chan error, 2)
	for _, cache := range []*concurrencyCache{a, b} {
		go func() { errs <- cache.ObserveAccountWindow(ctx, id, 8, true) }()
	}
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	window := func(want string) {
		t.Helper()
		got, err := server.Get(key)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	window("4")
	server.FastForward(11 * time.Second)
	for range 5 {
		require.NoError(t, b.ObserveAccountWindow(ctx, id, 8, false))
	}
	window("4")
	for i := range 4 {
		ok, err := a.AcquireAccountSlot(ctx, id, 8, fmt.Sprint(i))
		require.NoError(t, err)
		require.True(t, ok)
	}
	for range 2 {
		require.NoError(t, a.ObserveAccountWindow(ctx, id, 8, false))
	}
	window("4")
	require.NoError(t, b.ObserveAccountWindow(ctx, id, 8, false))
	window("5")
	for range 4 {
		require.NoError(t, a.ObserveAccountWindow(ctx, id, 8, false))
	}
	window("5")
	require.Equal(t, 49*time.Second, server.TTL(key))
}

func TestConcurrencyCooldownEnrollment(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	c := NewConcurrencyCache(client, 15, 900).(*concurrencyCache)
	ctx := context.Background()
	ok, err := c.HandleAccountConcurrency(ctx, 42, 16)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, client.Set(ctx, accountWindowKey(42), 16, time.Minute).Err())
	for range 2 {
		ok, err = c.HandleAccountConcurrency(ctx, 42, 16)
		require.NoError(t, err)
		require.True(t, ok)
	}
	v, _ := server.Get(accountWindowKey(42))
	require.Equal(t, "8", v)
	require.Equal(t, time.Minute, server.TTL(accountWindowKey(42)))
	server.FastForward(time.Minute)
	ok, err = c.HandleAccountConcurrency(ctx, 42, 16)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestAccountAIMDDecoupledContractionAndExpansion(t *testing.T) {
	t.Run("fast_contraction_dedups_burst_and_keeps_long_expansion_holdoff", func(t *testing.T) {
		server := miniredis.RunT(t)
		newCache := func() *concurrencyCache {
			client := redis.NewClient(&redis.Options{Addr: server.Addr()})
			t.Cleanup(func() { _ = client.Close() })
			return NewConcurrencyCacheWithAIMD(client, 15, 900, 1000, 10000).(*concurrencyCache)
		}
		a, b := newCache(), newCache()
		ctx := context.Background()
		const id = 77
		key := accountWindowKey(id)

		require.NoError(t, a.rdb.Set(ctx, key, 16, 60*time.Second).Err())

		// 1) Dual-instance concurrent burst at t=0: halves once 16 -> 8.
		okA, err := a.HandleAccountConcurrency(ctx, id, 16)
		require.NoError(t, err)
		require.True(t, okA)
		okB, err := b.HandleAccountConcurrency(ctx, id, 16)
		require.NoError(t, err)
		require.True(t, okB)

		got, err := server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "8", got)

		// 2) Within 1s dedup window (t=500ms), in-flight 429 tail does not shrink again.
		server.FastForward(500 * time.Millisecond)
		okTail, err := a.HandleAccountConcurrency(ctx, id, 16)
		require.NoError(t, err)
		require.True(t, okTail)
		got, err = server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "8", got)

		// 3) Sustained overload after 1s dedup window (t=1100ms) shrinks 8 -> 4 without waiting 10s.
		server.FastForward(600 * time.Millisecond)
		okSustained, err := b.HandleAccountConcurrency(ctx, id, 16)
		require.NoError(t, err)
		require.True(t, okSustained)
		got, err = server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "4", got)

		// 4) Saturate 4 slots (100% of current window 4), but within the 10s post-decrease
		// recovery hold-off (only 2s elapsed since second decrease), expansion stays blocked.
		for i := range 4 {
			acquired, acqErr := a.AcquireAccountSlot(ctx, id, 16, fmt.Sprintf("slot-%d", i))
			require.NoError(t, acqErr)
			require.True(t, acquired)
		}
		server.FastForward(2 * time.Second)
		for range 5 {
			require.NoError(t, a.ObserveAccountWindow(ctx, id, 16, false))
		}
		got, err = server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "4", got)

		// 5) Once the full 10s hold-off after the last decrease expires, 3 busy successes expand 4 -> 5.
		server.FastForward(9 * time.Second)
		for range 2 {
			require.NoError(t, a.ObserveAccountWindow(ctx, id, 16, false))
		}
		got, err = server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "4", got)
		require.NoError(t, b.ObserveAccountWindow(ctx, id, 16, false))
		got, err = server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "5", got)

		// Window TTL is never renewed (60s - 12.1s = 47.9s).
		require.InDelta(t, (47900 * time.Millisecond).Seconds(), server.TTL(key).Seconds(), 0.2)
	})

	t.Run("expansion_cooldown_never_blocks_urgent_overload_contraction", func(t *testing.T) {
		server := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		c := NewConcurrencyCacheWithAIMD(client, 15, 900, 1500, 3000).(*concurrencyCache)
		ctx := context.Background()
		const id = 88
		key := accountWindowKey(id)

		require.NoError(t, client.Set(ctx, key, 4, time.Minute).Err())
		for i := range 4 {
			acquired, err := c.AcquireAccountSlot(ctx, id, 16, fmt.Sprintf("s-%d", i))
			require.NoError(t, err)
			require.True(t, acquired)
		}

		// 3 busy successes step window 4 -> 5 and enter 3000ms "inc" pacing cooldown.
		for range 3 {
			require.NoError(t, c.ObserveAccountWindow(ctx, id, 16, false))
		}
		got, err := server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "5", got)

		// Immediate extra successes during the 3000ms pacing window do not expand 5 -> 6.
		for i := 4; i < 5; i++ {
			acquired, acqErr := c.AcquireAccountSlot(ctx, id, 16, fmt.Sprintf("s-%d", i))
			require.NoError(t, acqErr)
			require.True(t, acquired)
		}
		for range 5 {
			require.NoError(t, c.ObserveAccountWindow(ctx, id, 16, false))
		}
		got, err = server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "5", got)

		// 100ms after expansion, an urgent overload arrives and must halve immediately (5 -> 2).
		server.FastForward(100 * time.Millisecond)
		handled, err := c.HandleAccountConcurrency(ctx, id, 16)
		require.NoError(t, err)
		require.True(t, handled)
		got, err = server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "2", got)
	})

	t.Run("interval_bounds_clamping", func(t *testing.T) {
		require.Equal(t, defaultAIMDCooldownMs, normalizeAIMDIntervalMs(0))
		require.Equal(t, defaultAIMDCooldownMs, normalizeAIMDIntervalMs(-50))
		require.Equal(t, minAIMDCooldownMs, normalizeAIMDIntervalMs(10))
		require.Equal(t, 1500, normalizeAIMDIntervalMs(1500))
		require.Equal(t, maxAIMDCooldownMs, normalizeAIMDIntervalMs(999999))
	})
}

func TestAccountAIMDRedisContextTimeoutProtection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	// Accept connections and hold them silent to simulate a stalled/paused Redis server.
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	cfg := &config.Config{
		Redis: config.RedisConfig{
			Host:                "127.0.0.1",
			Port:                tcpAddr.Port,
			DialTimeoutSeconds:  3,
			ReadTimeoutSeconds:  3,
			WriteTimeoutSeconds: 3,
			PoolSize:            4,
		},
	}
	opts := buildRedisOptions(cfg)
	require.True(t, opts.ContextTimeoutEnabled)

	client := redis.NewClient(opts)
	t.Cleanup(func() { _ = client.Close() })
	c := NewConcurrencyCacheWithAIMD(client, 15, 900, 1500, 3000).(*concurrencyCache)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	handled, callErr := c.HandleAccountConcurrency(ctx, 42, 16)
	elapsed := time.Since(start)

	require.Error(t, callErr)
	require.False(t, handled)
	require.Less(t, elapsed, 600*time.Millisecond, "200ms context deadline must preempt 3s ReadTimeout")
}
