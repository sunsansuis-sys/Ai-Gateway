package repository

import (
	"context"

	"github.com/redis/go-redis/v9"
)

// A positive runtime window enrolls an account. Preserve its original expiry so
// a temporary experiment ends even while requests are continuously arriving.
var observeAccountWindowScript = redis.NewScript(`
	redis.replicate_commands()
	local raw = redis.call('GET', KEYS[1])
	if not raw or not string.match(raw, '^[1-9]%d*$') then return 0 end
	local hard = tonumber(ARGV[1])
	local current = math.min(hard, tonumber(raw))
	if redis.call('EXISTS', KEYS[2]) == 1 then return 0 end
	local nextWindow
	if ARGV[2] == '1' then
		nextWindow = math.max(1, math.floor(current / 2))
	else
		if current >= hard then return 0 end
		local now = tonumber(redis.call('TIME')[1])
		local used = redis.call('ZCOUNT', KEYS[4], '(' .. (now - tonumber(ARGV[3])), '+inf')
			+ redis.call('ZCOUNT', KEYS[5], '(' .. (now - tonumber(ARGV[4])), '+inf')
		if used * 5 < current * 4 then return 0 end
		local successes = redis.call('INCR', KEYS[3])
		if successes == 1 then redis.call('EXPIRE', KEYS[3], 10) end
		if successes < 3 then return 0 end
		nextWindow = current + 1
	end
	local ttl = redis.call('PTTL', KEYS[1])
	if ttl == 0 then return 0 end
	redis.call('SET', KEYS[1], nextWindow)
	if ttl > 0 then redis.call('PEXPIRE', KEYS[1], ttl) end
	redis.call('DEL', KEYS[3])
	redis.call('SET', KEYS[2], '1', 'EX', 10)
	return nextWindow
`)

func (c *concurrencyCache) ObserveAccountWindow(ctx context.Context, id int64, hard int, overloaded bool) error {
	window := accountWindowKey(id)
	keys := []string{window, window + ":cooldown", window + ":successes", accountSlotKey(id), liveAccountSlotKey(id)}
	return observeAccountWindowScript.Run(ctx, c.rdb, keys, hard, overloaded, c.slotTTLSeconds, liveLeaseTTLSeconds).Err()
}
