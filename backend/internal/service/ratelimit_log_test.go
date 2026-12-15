//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

func captureCooldownLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}
func decodeCooldownLogs(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var event map[string]any
		require.NoError(t, json.Unmarshal(line, &event))
		events = append(events, event)
	}
	return events
}
func cooldownTestContext(id string, attempt int) context.Context {
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, id)
	return context.WithValue(ctx, ctxkey.GatewayAttempt, attempt)
}

func TestCooldownLogCorrelationConcurrentRequestsAndAttempts(t *testing.T) {
	buf := captureCooldownLogs(t)
	later := time.Now().Add(time.Minute)
	repo := &deadlineObservationRepo{deadline: &later}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	var wg sync.WaitGroup
	for request := 0; request < 8; request++ {
		wg.Add(1)
		go func(request int) {
			defer wg.Done()
			for attempt := 1; attempt <= 2; attempt++ {
				ctx := cooldownTestContext(fmt.Sprintf("request-%d", request), attempt)
				// Streaming/detached upstream contexts must retain correlation values.
				ctx = context.WithoutCancel(ctx)
				svc.handle429(ctx, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, http.Header{"Retry-After": []string{"3"}}, nil)
			}
		}(request)
	}
	wg.Wait()
	seen := map[string]int{}
	for _, event := range decodeCooldownLogs(t, buf) {
		if event["msg"] != "account_rate_limited" {
			continue
		}
		key := fmt.Sprintf("%s/%v", event["request_id"], event["attempt"])
		seen[key]++
		require.EqualValues(t, 1, event["account_id"])
		stamp, err := time.Parse(time.RFC3339Nano, event["reset_at"].(string))
		require.NoError(t, err)
		require.True(t, stamp.Equal(later))
	}
	require.Len(t, seen, 16)
	for request := 0; request < 8; request++ {
		for attempt := 1; attempt <= 2; attempt++ {
			require.Equal(t, 1, seen[fmt.Sprintf("request-%d/%d", request, attempt)])
		}
	}
}

func TestCooldownLogCorrelationFallbackAndFailure(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			buf := captureCooldownLogs(t)
			repo := &deadlineObservationRepo{}
			if failed {
				repo.readErr = errors.New("read failed")
			}
			svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
			svc.handle429(cooldownTestContext("gateway-id", 2), &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, http.Header{}, nil)
			seen := map[string]bool{}
			for _, event := range decodeCooldownLogs(t, buf) {
				if event["msg"] == "rate_limit_429_fallback_used" || event["msg"] == "rate_limit_deadline_unconfirmed" {
					require.Equal(t, "gateway-id", event["request_id"])
					require.EqualValues(t, 2, event["attempt"])
					seen[event["msg"].(string)] = true
				}
			}
			require.True(t, seen["rate_limit_429_fallback_used"])
			require.Equal(t, failed, seen["rate_limit_deadline_unconfirmed"])
		})
	}
}

func TestCooldownLogCorrelationMissingContext(t *testing.T) {
	buf := captureCooldownLogs(t)
	cooldownLogger(nil).Info("nil")
	cooldownLogger(context.Background()).Info("background")
	cooldownLogger(cooldownTestContext("request-only", 0)).Info("no-attempt")
	events := decodeCooldownLogs(t, buf)
	require.Len(t, events, 3)
	for _, event := range events {
		require.NotContains(t, event, "attempt")
	}
	require.NotContains(t, events[0], "request_id")
	require.NotContains(t, events[1], "request_id")
	require.Equal(t, "request-only", events[2]["request_id"])
}
