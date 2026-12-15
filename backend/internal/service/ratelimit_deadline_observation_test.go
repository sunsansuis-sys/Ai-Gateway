//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// Independent account snapshots share only the persisted state, like requests
// handled by different gateway instances. Reads never return the request snapshot.
type deadlineObservationRepo struct {
	mockAccountRepoForGemini
	mu                sync.Mutex
	deadline          *time.Time
	writeErr, readErr error
	reads             int
}

func (r *deadlineObservationRepo) SetRateLimitedIfLater(_ context.Context, _ int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.writeErr != nil {
		return r.writeErr
	}
	if r.deadline == nil || at.After(*r.deadline) {
		r.deadline = cloneTimePtr(&at)
	}
	return nil
}
func (r *deadlineObservationRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	if r.readErr != nil {
		return nil, r.readErr
	}
	return &Account{ID: id, RateLimitResetAt: cloneTimePtr(r.deadline)}, nil
}

func TestCooldownDeadlineObservationConcurrentSnapshots(t *testing.T) {
	later := time.Now().Add(25 * time.Second)
	repo := &deadlineObservationRepo{deadline: &later}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	gateway := &OpenAIGatewayService{rateLimitService: svc}
	svc.SetAccountRuntimeBlocker(gateway)
	var wg sync.WaitGroup
	results := make(chan time.Time, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// All requests started with a snapshot that has no cooldown.
			got, ok := svc.setAccountRateLimitedNeverShrink(context.Background(), &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, time.Now().Add(3*time.Second), "429")
			if !ok {
				results <- time.Time{}
				return
			}
			results <- got
		}()
	}
	wg.Wait()
	close(results)
	for got := range results {
		require.Equal(t, later, got)
	}
	blocked, ok := gateway.openaiAccountRuntimeBlockUntil.Load(int64(1))
	require.True(t, ok)
	require.Equal(t, later, blocked)
}

func TestCooldownDeadlineObservationLogsPersistedValue(t *testing.T) {
	later := time.Now().Add(25 * time.Second).UTC()
	repo := &deadlineObservationRepo{deadline: &later}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(previous)
	svc.handle429(context.Background(), &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, http.Header{"Retry-After": []string{"3"}}, nil)
	found := false
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var event map[string]any
		require.NoError(t, json.Unmarshal(line, &event))
		if event["msg"] == "account_rate_limited" {
			got, err := time.Parse(time.RFC3339Nano, event["reset_at"].(string))
			require.NoError(t, err)
			require.True(t, later.Equal(got))
			found = true
		}
	}
	require.True(t, found)
}

func TestCooldownDeadlineObservationFailuresDoNotLogSuccess(t *testing.T) {
	for _, kind := range []string{"write", "read", "missing"} {
		t.Run(kind, func(t *testing.T) {
			repo := &deadlineObservationRepo{}
			if kind == "write" {
				repo.writeErr = errors.New("write failed")
			}
			if kind == "read" {
				repo.readErr = errors.New("read failed")
			}
			// A reader returning no deadline models a concurrent administrative clear.
			var accountRepo AccountRepository = repo
			if kind == "missing" {
				accountRepo = &clearedDeadlineRepo{deadlineObservationRepo: repo}
			}
			svc := NewRateLimitService(accountRepo, nil, &config.Config{}, nil, nil)
			var buf bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			defer slog.SetDefault(previous)
			svc.handle429(context.Background(), &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, http.Header{"Retry-After": []string{"3"}}, nil)
			require.Contains(t, buf.String(), "rate_limit_deadline_unconfirmed")
			require.NotContains(t, buf.String(), `"msg":"account_rate_limited"`)
			if kind == "write" {
				require.Zero(t, repo.reads)
			}
		})
	}
}

type clearedDeadlineRepo struct{ *deadlineObservationRepo }

func (r *clearedDeadlineRepo) GetByID(context.Context, int64) (*Account, error) {
	return &Account{ID: 1}, nil
}
