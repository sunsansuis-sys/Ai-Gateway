package repository

import (
	"context"
	"log/slog"

	"github.com/redis/go-redis/v9"
)

const (
	defaultAIMDCooldownMs = 10000
	minAIMDCooldownMs     = 200
	maxAIMDCooldownMs     = 300000
)

func normalizeAIMDIntervalMs(ms int) int {
	if ms <= 0 {
		return defaultAIMDCooldownMs
	}
	if ms < minAIMDCooldownMs {
		return minAIMDCooldownMs
	}
	if ms > maxAIMDCooldownMs {
		return maxAIMDCooldownMs
	}
	return ms
}

func (c *concurrencyCache) aimdIntervalsMs() (decMs, incMs int) {
	decMs = normalizeAIMDIntervalMs(c.aimdDecreaseCooldownMs)
	incMs = normalizeAIMDIntervalMs(c.aimdIncreaseIntervalMs)
	return decMs, incMs
}

// A positive runtime window enrolls an account. Preserve its original expiry so
// a temporary experiment ends even while requests are continuously arriving.
//
// Contraction deduplication (ARGV[5], decMs) and expansion observation/step
// pacing (ARGV[6], incMs) are decoupled inside KEYS[2] (:cooldown):
//   - After a multiplicative decrease, KEYS[2] stores "dec:<holdMs>" with
//     PX = holdMs = max(decMs, incMs). Subsequent overloads are deduplicated
//     only while elapsed (holdMs - PTTL) < decMs, allowing sustained overloads
//     to step down again after decMs without waiting for incMs, while additive
//     increases still hold off for the full holdMs.
//   - After an additive increase, KEYS[2] stores "inc" with PX = incMs, pacing
//     the next additive increase without blocking an urgent overload decrease.
var observeAccountWindowScript = redis.NewScript(`
	redis.replicate_commands()
	local raw = redis.call('GET', KEYS[1])
	if not raw or not string.match(raw, '^[1-9]%d*$') then return 0 end
	local hard = tonumber(ARGV[1])
	local current = math.min(hard, tonumber(raw))
	local decMs = math.max(1, tonumber(ARGV[5]) or 10000)
	local incMs = math.max(1, tonumber(ARGV[6]) or 10000)
	local cooldownState = redis.call('GET', KEYS[2])
	local nextWindow
	local cooldownValue
	local cooldownTTL
	if ARGV[2] == '1' then
		if cooldownState then
			local holdStr = string.match(cooldownState, '^dec:(%d+)$')
			if holdStr then
				local holdMs = tonumber(holdStr)
				local remMs = redis.call('PTTL', KEYS[2])
				if remMs > 0 and (holdMs - remMs) < decMs then
					return -1
				end
			elseif cooldownState == '1' then
				return -1
			end
		end
		nextWindow = math.max(1, math.floor(current / 2))
		cooldownTTL = math.max(decMs, incMs)
		cooldownValue = 'dec:' .. cooldownTTL
	else
		if cooldownState then return -1 end
		if current >= hard then return 0 end
		local now = tonumber(redis.call('TIME')[1])
		local used = redis.call('ZCOUNT', KEYS[4], '(' .. (now - tonumber(ARGV[3])), '+inf')
			+ redis.call('ZCOUNT', KEYS[5], '(' .. (now - tonumber(ARGV[4])), '+inf')
		if used * 5 < current * 4 then return 0 end
		local successes = redis.call('INCR', KEYS[3])
		if successes == 1 then redis.call('PEXPIRE', KEYS[3], incMs) end
		if successes < 3 then return 0 end
		nextWindow = current + 1
		cooldownTTL = incMs
		cooldownValue = 'inc'
	end
	local ttl = redis.call('PTTL', KEYS[1])
	if ttl == 0 then return 0 end
	redis.call('SET', KEYS[1], nextWindow)
	if ttl > 0 then redis.call('PEXPIRE', KEYS[1], ttl) end
	redis.call('DEL', KEYS[3])
	redis.call('SET', KEYS[2], cooldownValue, 'PX', cooldownTTL)
	return nextWindow
`)

func (c *concurrencyCache) ObserveAccountWindow(ctx context.Context, id int64, hard int, overloaded bool) error {
	window := accountWindowKey(id)
	keys := []string{window, window + ":cooldown", window + ":successes", accountSlotKey(id), liveAccountSlotKey(id)}
	decMs, incMs := c.aimdIntervalsMs()
	return observeAccountWindowScript.Run(ctx, c.rdb, keys, hard, overloaded, c.slotTTLSeconds, liveLeaseTTLSeconds, decMs, incMs).Err()
}

// A positive result or active adjustment cooldown proves enrollment atomically.
// Missing/expired windows and Redis failures retain legacy account cooldown.
func (c *concurrencyCache) HandleAccountConcurrency(ctx context.Context, id int64, hard int) (bool, error) {
	if hard <= 0 {
		return false, nil
	}
	window := accountWindowKey(id)
	keys := []string{window, window + ":cooldown", window + ":successes", accountSlotKey(id), liveAccountSlotKey(id)}
	decMs, incMs := c.aimdIntervalsMs()
	value, err := observeAccountWindowScript.Run(ctx, c.rdb, keys, hard, true, c.slotTTLSeconds, liveLeaseTTLSeconds, decMs, incMs).Int64()
	if err == nil {
		slog.InfoContext(ctx, "account_aimd_decision",
			"account_id", id,
			"result_window", value,
			"hard_limit", hard,
			"signal", "concurrency",
			"decrease_cooldown_ms", decMs,
			"increase_interval_ms", incMs,
		)
	}
	return err == nil && value != 0, err
}
