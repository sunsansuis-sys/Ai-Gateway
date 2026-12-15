package service

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"net/http"
	"testing"
)

type policyFeedback struct {
	calls   int
	handled bool
	err     error
}

func (p *policyFeedback) HandleAccountConcurrency(context.Context, int64, int) (bool, error) {
	p.calls++
	return p.handled, p.err
}
func TestConcurrencyCooldownPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, code             string
		header                 http.Header
		enabled, handled, want bool
		err                    error
	}{
		{name: "concurrency", code: "concurrency_limit_exceeded", enabled: true, handled: true, want: true},
		{name: "off", code: "concurrency_limit_exceeded", handled: true},
		{name: "not_enrolled", code: "concurrency_limit_exceeded", enabled: true},
		{name: "redis_error", code: "concurrency_limit_exceeded", enabled: true, handled: true, err: errors.New("redis")},
		{name: "retry_after", code: "concurrency_limit_exceeded", enabled: true, handled: true, header: http.Header{"Retry-After": []string{"20"}}},
		{name: "retry_after_invalid_fails_safe", code: "concurrency_limit_exceeded", enabled: true, handled: true, header: http.Header{"Retry-After": []string{"invalid"}}},
		{name: "ratelimit_reset_exhausted", code: "concurrency_limit_exceeded", enabled: true, handled: true, header: http.Header{"X-Ratelimit-Remaining-Requests": []string{"0"}, "X-Ratelimit-Reset-Requests": []string{"15s"}}},
		{name: "passive_non_exhausted_reset_ignored", code: "concurrency_limit_exceeded", enabled: true, handled: true, want: true, header: http.Header{"X-Ratelimit-Remaining-Requests": []string{"499"}, "X-Ratelimit-Reset-Requests": []string{"6ms"}}},
		{name: "unrelated_reset_header_ignored", code: "concurrency_limit_exceeded", enabled: true, handled: true, want: true, header: http.Header{"X-Cache-Reset": []string{"1"}}},
		{name: "quota", code: "insufficient_quota", enabled: true, handled: true},
		{name: "rpm", code: "rpm_limit_exceeded", enabled: true, handled: true},
		{name: "tpm", code: "tpm_limit_exceeded", enabled: true, handled: true},
		{name: "unknown", code: "rate_limit_exceeded", enabled: true, handled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := &policyFeedback{handled: tc.handled, err: tc.err}
			if tc.enabled {
				ctx = context.WithValue(ctx, concurrencyCooldownKey{}, p)
			}
			a := &Account{ID: 1, Type: AccountTypeAPIKey, Concurrency: 16}
			require.Equal(t, tc.want, handleConcurrencyCooldown(ctx, a, tc.header, []byte(`{"error":{"code":"`+tc.code+`"}}`)))
		})
	}
}
