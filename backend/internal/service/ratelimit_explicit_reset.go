package service

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxExplicitRateLimitResetAge = 366 * 24 * time.Hour

var (
	decimalIntegerPattern       = regexp.MustCompile(`^[+]?[0-9]+$`)
	decimalFloatPattern         = regexp.MustCompile(`^[+]?(?:[0-9]+\.[0-9]*|\.[0-9]+)$`)
	signedDecimalPattern        = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)$`)
	explicitDurationPartPattern = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)\s*(ms|msec|msecs|millisecond|milliseconds|s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days|w|week|weeks)\b`)
)

// hasExplicit429RetryOrResetHeader reports whether upstream attached an explicit
// Retry-After / Retry-After-Ms directive or an active rate-limit reset header.
// Passive window metadata whose paired remaining counter is strictly positive is
// excluded so normal non-exhausted bucket headers do not masquerade as 429 wait
// directives. Even when a directive's value is malformed or expired, returning
// true keeps concurrency policy fail-safe (falling back to legacy cooldown).
func hasExplicit429RetryOrResetHeader(headers http.Header) bool {
	if len(headers) == 0 {
		return false
	}
	if hasNonEmptyHeaderValue(headers, "Retry-After") ||
		hasNonEmptyHeaderValue(headers, "Retry-After-Ms") ||
		hasNonEmptyHeaderValue(headers, "anthropic-ratelimit-unified-reset") {
		return true
	}
	for key := range headers {
		_, remainingKeys, matched := classifyRateLimitResetHeader(key)
		if !matched {
			continue
		}
		if !hasNonEmptyHeaderValue(headers, key) {
			continue
		}
		if isRateLimitDimensionNotExhausted(headers, remainingKeys) {
			continue
		}
		return true
	}
	return false
}

// parseExplicit429ResetTime extracts the latest valid future reset timestamp from
// standard Retry-After / Retry-After-Ms headers and vendor rate-limit reset headers.
// When multiple valid directives are present on the same 429 response, the latest
// deadline wins so no valid wait instruction is shortened.
func parseExplicit429ResetTime(headers http.Header, now time.Time) (resetAt time.Time, source string, ok bool) {
	if len(headers) == 0 {
		return time.Time{}, "", false
	}
	adopt := func(candidate time.Time, candidateSource string) {
		if !candidate.After(now) || candidate.After(now.Add(maxExplicitRateLimitResetAge)) {
			return
		}
		if !ok || candidate.After(resetAt) {
			resetAt = candidate
			source = candidateSource
			ok = true
		}
	}

	for _, raw := range headerValuesCaseInsensitive(headers, "Retry-After") {
		if parsed, valid := parseRetryAfterHeaderValue(raw, now); valid {
			adopt(parsed, "retry-after")
		}
	}
	for _, raw := range headerValuesCaseInsensitive(headers, "Retry-After-Ms") {
		if parsed, valid := parseRetryAfterMsHeaderValue(raw, now); valid {
			adopt(parsed, "retry-after-ms")
		}
	}

	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		canonicalSource, remainingKeys, matched := classifyRateLimitResetHeader(key)
		if !matched {
			continue
		}
		if isRateLimitDimensionNotExhausted(headers, remainingKeys) {
			continue
		}
		for _, raw := range headers[key] {
			if parsed, valid := parseRateLimitResetHeaderValue(raw, now); valid {
				adopt(parsed, canonicalSource)
			}
		}
	}
	return resetAt, source, ok
}

// headerValuesCaseInsensitive collects values across both canonical MIME header
// keys and non-canonical map-literal http.Header entries (e.g. "RateLimit-Reset"
// vs "Ratelimit-Reset" or lowercase "retry-after").
func headerValuesCaseInsensitive(headers http.Header, target string) []string {
	if len(headers) == 0 {
		return nil
	}
	var out []string
	for k, vals := range headers {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			out = append(out, vals...)
		}
	}
	return out
}

func firstNonEmptyHeaderValueCaseInsensitive(headers http.Header, target string) string {
	for _, v := range headerValuesCaseInsensitive(headers, target) {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func hasNonEmptyHeaderValue(headers http.Header, key string) bool {
	return firstNonEmptyHeaderValueCaseInsensitive(headers, key) != ""
}

// classifyRateLimitResetHeader recognizes vendor and IETF rate-limit reset headers
// while excluding x-codex-* and anthropic-ratelimit-unified-* headers (which have
// dedicated window-exhaustion parsers) as well as unrelated headers containing "reset".
func classifyRateLimitResetHeader(key string) (canonicalSource string, remainingKeys []string, matched bool) {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" ||
		strings.HasPrefix(lower, "x-codex-") ||
		strings.HasPrefix(lower, "anthropic-ratelimit-unified") {
		return "", nil, false
	}

	switch lower {
	case "ratelimit-reset":
		return lower, []string{"ratelimit-remaining"}, true
	case "x-ratelimit-reset":
		return lower, []string{"x-ratelimit-remaining", "x-rate-limit-remaining"}, true
	case "x-rate-limit-reset":
		return lower, []string{"x-rate-limit-remaining", "x-ratelimit-remaining"}, true
	}

	for _, prefix := range []struct {
		resetPrefix string
		remPrefixes []string
	}{
		{"x-ratelimit-reset-", []string{"x-ratelimit-remaining-", "x-rate-limit-remaining-"}},
		{"x-rate-limit-reset-", []string{"x-rate-limit-remaining-", "x-ratelimit-remaining-"}},
		{"ratelimit-reset-", []string{"ratelimit-remaining-"}},
	} {
		if strings.HasPrefix(lower, prefix.resetPrefix) {
			dim := strings.TrimSpace(strings.TrimPrefix(lower, prefix.resetPrefix))
			if dim == "" {
				return "", nil, false
			}
			rem := make([]string, 0, len(prefix.remPrefixes))
			for _, rp := range prefix.remPrefixes {
				rem = append(rem, rp+dim)
			}
			return lower, rem, true
		}
	}

	if strings.HasSuffix(lower, "-reset") {
		for _, prefix := range []struct {
			head     string
			remHeads []string
		}{
			{"x-ratelimit-", []string{"x-ratelimit-", "x-rate-limit-"}},
			{"x-rate-limit-", []string{"x-rate-limit-", "x-ratelimit-"}},
			{"anthropic-ratelimit-", []string{"anthropic-ratelimit-"}},
			{"ratelimit-", []string{"ratelimit-"}},
		} {
			if strings.HasPrefix(lower, prefix.head) {
				dim := strings.TrimSuffix(strings.TrimPrefix(lower, prefix.head), "-reset")
				dim = strings.TrimSpace(dim)
				if dim == "" || dim == "unified" || strings.HasPrefix(dim, "unified-") {
					return "", nil, false
				}
				rem := make([]string, 0, len(prefix.remHeads))
				for _, rh := range prefix.remHeads {
					rem = append(rem, rh+dim+"-remaining")
				}
				return lower, rem, true
			}
		}
	}

	return "", nil, false
}

func isRateLimitDimensionNotExhausted(headers http.Header, remainingKeys []string) bool {
	if len(headers) == 0 || len(remainingKeys) == 0 {
		return false
	}
	sawPositive := false
	for _, rk := range remainingKeys {
		for _, raw := range headerValuesCaseInsensitive(headers, rk) {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || !signedDecimalPattern.MatchString(trimmed) {
				continue
			}
			val, err := strconv.ParseFloat(trimmed, 64)
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}
			if val <= 0 {
				return false
			}
			sawPositive = true
		}
	}
	return sawPositive
}

func parseRetryAfterHeaderValue(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return time.Time{}, false
	}
	if decimalIntegerPattern.MatchString(raw) || decimalFloatPattern.MatchString(raw) {
		seconds, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
			return time.Time{}, false
		}
		if seconds > maxExplicitRateLimitResetAge.Seconds() {
			return time.Time{}, false
		}
		dur := positiveDurationFromSeconds(seconds)
		return now.Add(dur), true
	}
	if parsed, err := http.ParseTime(raw); err == nil {
		if !parsed.After(now) || parsed.After(now.Add(maxExplicitRateLimitResetAge)) {
			return time.Time{}, false
		}
		return parsed, true
	}
	if parsed, ok := parseRFC3339Timestamp(raw); ok {
		if !parsed.After(now) || parsed.After(now.Add(maxExplicitRateLimitResetAge)) {
			return time.Time{}, false
		}
		return parsed, true
	}
	return time.Time{}, false
}

func parseRetryAfterMsHeaderValue(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return time.Time{}, false
	}
	if !decimalIntegerPattern.MatchString(raw) && !decimalFloatPattern.MatchString(raw) {
		return time.Time{}, false
	}
	millis, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(millis) || math.IsInf(millis, 0) || millis <= 0 {
		return time.Time{}, false
	}
	maxMillis := float64(maxExplicitRateLimitResetAge / time.Millisecond)
	if millis > maxMillis {
		return time.Time{}, false
	}
	ns := math.Round(millis * float64(time.Millisecond))
	if ns < 1 {
		ns = float64(time.Millisecond)
	}
	return now.Add(time.Duration(ns)), true
}

func parseRateLimitResetHeaderValue(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return time.Time{}, false
	}

	if decimalIntegerPattern.MatchString(raw) {
		iv, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || iv <= 0 {
			return time.Time{}, false
		}
		switch {
		case iv >= 1_000_000_000_000:
			if iv >= 1_000_000_000_000_000 {
				return time.Time{}, false
			}
			t := time.Unix(iv/1000, (iv%1000)*int64(time.Millisecond))
			if !t.After(now) || t.After(now.Add(maxExplicitRateLimitResetAge)) {
				return time.Time{}, false
			}
			return t, true
		case iv >= 1_000_000_000:
			t := time.Unix(iv, 0)
			if !t.After(now) || t.After(now.Add(maxExplicitRateLimitResetAge)) {
				return time.Time{}, false
			}
			return t, true
		default:
			if float64(iv) > maxExplicitRateLimitResetAge.Seconds() {
				return time.Time{}, false
			}
			return now.Add(time.Duration(iv) * time.Second), true
		}
	}

	if decimalFloatPattern.MatchString(raw) {
		fv, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(fv) || math.IsInf(fv, 0) || fv <= 0 {
			return time.Time{}, false
		}
		switch {
		case fv >= 1_000_000_000_000:
			if fv >= 1e15 {
				return time.Time{}, false
			}
			ms := int64(math.Round(fv))
			t := time.Unix(ms/1000, (ms%1000)*int64(time.Millisecond))
			if !t.After(now) || t.After(now.Add(maxExplicitRateLimitResetAge)) {
				return time.Time{}, false
			}
			return t, true
		case fv >= 1_000_000_000:
			sec, frac := math.Modf(fv)
			t := time.Unix(int64(sec), int64(math.Round(frac*1e9)))
			if !t.After(now) || t.After(now.Add(maxExplicitRateLimitResetAge)) {
				return time.Time{}, false
			}
			return t, true
		default:
			if fv > maxExplicitRateLimitResetAge.Seconds() {
				return time.Time{}, false
			}
			return now.Add(positiveDurationFromSeconds(fv)), true
		}
	}

	if signedDecimalPattern.MatchString(raw) {
		// Negative or zero decimal numbers fail immediately.
		return time.Time{}, false
	}

	if dur, valid := parseExplicitDurationHeader(raw); valid {
		return now.Add(dur), true
	}

	if parsed, valid := parseRFC3339Timestamp(raw); valid {
		if !parsed.After(now) || parsed.After(now.Add(maxExplicitRateLimitResetAge)) {
			return time.Time{}, false
		}
		return parsed, true
	}

	if parsed, err := http.ParseTime(raw); err == nil {
		if !parsed.After(now) || parsed.After(now.Add(maxExplicitRateLimitResetAge)) {
			return time.Time{}, false
		}
		return parsed, true
	}

	return time.Time{}, false
}

func parseExplicitDurationHeader(raw string) (time.Duration, bool) {
	if dur, err := time.ParseDuration(raw); err == nil {
		if dur <= 0 || dur > maxExplicitRateLimitResetAge {
			return 0, false
		}
		return dur, true
	}

	// Support compound human/vendor duration tokens such as "2d", "1d12h", "2m 30s"
	// only when the entire value consists of valid positive duration parts.
	remainder := strings.TrimSpace(raw)
	if remainder == "" {
		return 0, false
	}
	var total time.Duration
	matchedAny := false
	for remainder != "" {
		matches := explicitDurationPartPattern.FindStringSubmatchIndex(remainder)
		if matches == nil || matches[0] != 0 {
			return 0, false
		}
		value, err := strconv.ParseFloat(remainder[matches[2]:matches[3]], 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
			return 0, false
		}
		unit := explicitRateLimitDurationUnit(remainder[matches[4]:matches[5]])
		if unit <= 0 || value > float64(maxExplicitRateLimitResetAge)/float64(unit) {
			return 0, false
		}
		part := time.Duration(math.Round(value * float64(unit)))
		if part <= 0 || total > maxExplicitRateLimitResetAge-part {
			return 0, false
		}
		total += part
		matchedAny = true
		remainder = strings.TrimSpace(remainder[matches[1]:])
	}
	if !matchedAny || total <= 0 || total > maxExplicitRateLimitResetAge {
		return 0, false
	}
	return total, true
}

func explicitRateLimitDurationUnit(raw string) time.Duration {
	switch strings.ToLower(raw) {
	case "ms", "msec", "msecs", "millisecond", "milliseconds":
		return time.Millisecond
	default:
		return openCodeGoUsageLimitDurationUnit(raw)
	}
}

func parseRFC3339Timestamp(raw string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func positiveDurationFromSeconds(seconds float64) time.Duration {
	ns := math.Round(seconds * float64(time.Second))
	if ns < 1 {
		ns = float64(time.Millisecond)
	}
	return time.Duration(ns)
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// setAccountRateLimitedNeverShrink persists a rate-limit reset deadline without
// shortening an already-active longer cooldown on the account. Concrete repositories
// use atomic SetRateLimitedIfLater in PostgreSQL; in-memory unit-test stubs fall
// back to comparing and updating account.RateLimitResetAt.
func (s *RateLimitService) setAccountRateLimitedNeverShrink(ctx context.Context, account *Account, resetAt time.Time, blockReason string) (time.Time, bool) {
	if s == nil || s.accountRepo == nil || account == nil {
		return resetAt, false
	}
	now := time.Now()
	notifyUntil := resetAt
	if account.RateLimitResetAt != nil && account.RateLimitResetAt.After(now) && account.RateLimitResetAt.After(notifyUntil) {
		notifyUntil = *account.RateLimitResetAt
	}
	s.notifyAccountSchedulingBlocked(account, notifyUntil, blockReason)

	effective, err := setRepoRateLimitedNeverShrink(ctx, s.accountRepo, account, resetAt)
	if err != nil {
		cooldownLogger(ctx).Warn("rate_limit_deadline_unconfirmed", "account_id", account.ID, "error", err)
		return time.Time{}, false
	}
	if effective.After(notifyUntil) {
		s.notifyAccountSchedulingBlocked(account, effective, blockReason)
	}
	return effective, true
}

// The returned deadline is a database observation after the atomic write, not
// the request's stale account snapshot. A later writer can still extend it.
// Do not report a candidate deadline as persisted if either operation fails.
func setRepoRateLimitedNeverShrink(ctx context.Context, repo AccountRepository, account *Account, resetAt time.Time) (time.Time, error) {
	if repo == nil || account == nil {
		return time.Time{}, fmt.Errorf("rate limit repository or account unavailable")
	}
	if extender, ok := repo.(ollamaCloudUsageRateLimitExtender); ok {
		if err := extender.SetRateLimitedIfLater(ctx, account.ID, resetAt); err != nil {
			return time.Time{}, err
		}
		persisted, err := repo.GetByID(ctx, account.ID)
		if err != nil {
			return time.Time{}, err
		}
		if persisted == nil || persisted.RateLimitResetAt == nil {
			return time.Time{}, fmt.Errorf("rate limit deadline absent after write")
		}
		return *persisted.RateLimitResetAt, nil
	}
	effective := resetAt
	if account.RateLimitResetAt != nil && account.RateLimitResetAt.After(effective) {
		effective = *account.RateLimitResetAt
	}
	if err := repo.SetRateLimited(ctx, account.ID, effective); err != nil {
		return time.Time{}, err
	}
	account.RateLimitResetAt = cloneTimePtr(&effective)
	return effective, nil
}
