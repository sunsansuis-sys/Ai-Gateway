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

func TestPrefixAffinityCacheExpiryBoundAndIsolation(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := context.Background()
	now := time.Unix(10000, 0)
	server.SetTime(now)
	require.NoError(t, cache.SetPrefixAffinity(ctx, 1, "key", "account", time.Minute, 3))
	got, err := cache.GetPrefixAffinity(ctx, 1, "key")
	require.NoError(t, err)
	require.Equal(t, "account", got)
	got, err = cache.GetPrefixAffinity(ctx, 2, "key")
	require.NoError(t, err)
	require.Empty(t, got)
	// Other writes keep the collection alive; each record still expires separately.
	server.SetTime(now.Add(30 * time.Second))
	require.NoError(t, cache.SetPrefixAffinity(ctx, 1, "later", "account", time.Minute, 3))
	server.SetTime(now.Add(61 * time.Second))
	got, err = cache.GetPrefixAffinity(ctx, 1, "key")
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = cache.GetPrefixAffinity(ctx, 1, "later")
	require.NoError(t, err)
	require.Equal(t, "account", got)
	for i := 0; i < 10; i++ {
		require.NoError(t, cache.SetPrefixAffinity(ctx, 1, fmt.Sprint(i), "account", time.Minute, 3))
	}
	keys := prefixAffinityKeys(1)
	require.EqualValues(t, 3, client.HLen(ctx, keys[0]).Val())
	require.EqualValues(t, 3, client.ZCard(ctx, keys[1]).Val())
	server.FastForward(61 * time.Second)
	require.False(t, server.Exists(keys[0]))
	require.False(t, server.Exists(keys[1]))
	require.NoError(t, client.Close())
	_, err = cache.GetPrefixAffinity(ctx, 1, "key")
	require.Error(t, err)
}
