package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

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
