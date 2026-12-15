package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

func prefixAffinityKeys(group int64) []string {
	return []string{fmt.Sprintf("prefix_affinity:{%d}:records", group), fmt.Sprintf("prefix_affinity:{%d}:expiry", group)}
}

var readPrefixAffinity = redis.NewScript(`
local now = tonumber(redis.call('TIME')[1])
local expiry = redis.call('ZSCORE', KEYS[2], ARGV[1])
if not expiry or tonumber(expiry) <= now then
 redis.call('HDEL', KEYS[1], ARGV[1])
 redis.call('ZREM', KEYS[2], ARGV[1])
 return ''
end
return redis.call('HGET', KEYS[1], ARGV[1]) or ''
`)

var writePrefixAffinity = redis.NewScript(`
local now = tonumber(redis.call('TIME')[1])
local expired = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', now)
for _, key in ipairs(expired) do
 redis.call('HDEL', KEYS[1], key)
 redis.call('ZREM', KEYS[2], key)
end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
redis.call('ZADD', KEYS[2], now + tonumber(ARGV[3]), ARGV[1])
local excess = redis.call('ZCARD', KEYS[2]) - tonumber(ARGV[4])
if excess > 0 then
 local oldest = redis.call('ZRANGE', KEYS[2], 0, excess - 1)
 for _, key in ipairs(oldest) do
  redis.call('HDEL', KEYS[1], key)
  redis.call('ZREM', KEYS[2], key)
 end
end
redis.call('EXPIRE', KEYS[1], ARGV[3])
redis.call('EXPIRE', KEYS[2], ARGV[3])
return 1
`)

func (c *gatewayCache) GetPrefixAffinity(ctx context.Context, group int64, key string) (string, error) {
	return readPrefixAffinity.Run(ctx, c.rdb, prefixAffinityKeys(group), key).Text()
}

func (c *gatewayCache) SetPrefixAffinity(ctx context.Context, group int64, key, record string, ttl time.Duration, limit int) error {
	if limit < 1 || limit > 4096 {
		limit = 4096
	}
	if ttl < time.Second || ttl > 10*time.Minute {
		ttl = 10 * time.Minute
	}
	return writePrefixAffinity.Run(ctx, c.rdb, prefixAffinityKeys(group), key, record, int(ttl/time.Second), limit).Err()
}
