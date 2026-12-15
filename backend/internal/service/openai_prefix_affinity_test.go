package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestChatPrefixDigestIsolation(t *testing.T) {
	body := func(suffix, tools string) []byte {
		b, _ := json.Marshal(map[string]any{"model": "m", "tools": tools, "messages": []map[string]string{{"role": "user", "content": strings.Repeat("x", 5000) + suffix}}})
		return b
	}
	a := chatPrefixDigest(body("a", "tool1"), 1, 2, "openai", "m")
	require.Len(t, a, 64)
	require.Equal(t, a, chatPrefixDigest(body("b", "tool1"), 1, 2, "openai", "m"))
	for _, other := range []string{
		chatPrefixDigest(body("a", "tool2"), 1, 2, "openai", "m"),
		chatPrefixDigest(body("a", "tool1"), 3, 2, "openai", "m"),
		chatPrefixDigest(body("a", "tool1"), 1, 3, "openai", "m"),
		chatPrefixDigest(body("a", "tool1"), 1, 2, "other", "m"),
		chatPrefixDigest(body("a", "tool1"), 1, 2, "openai", "n"),
	} {
		require.NotEqual(t, a, other)
	}
	require.Empty(t, chatPrefixDigest([]byte(`{"messages":[]}`), 1, 2, "openai", "m"))
	require.Empty(t, chatPrefixDigest([]byte(`invalid`), 1, 2, "openai", "m"))
}

func TestChatPrefixPreferenceGuards(t *testing.T) {
	a := &Account{ID: 1, Type: AccountTypeAPIKey, Concurrency: 1}
	b := &Account{ID: 2, Type: AccountTypeAPIKey, Concurrency: 1}
	state := &prefixAffinityState{model: "m", record: prefixAccountRecord(b, "m")}
	ctx := context.WithValue(context.Background(), prefixAffinityContextKey{}, state)
	order := []openAIAccountCandidateScore{{account: a}, {account: b}}
	require.Equal(t, b.ID, preferChatPrefix(ctx, OpenAIAccountScheduleRequest{}, order, 2)[0].account.ID)
	require.Equal(t, a.ID, order[0].account.ID, "wait plan must not be mutated")
	for _, req := range []OpenAIAccountScheduleRequest{
		{StickyAccountID: 1}, {StickyPreviousAccountID: 1}, {GuardianParentAccountID: 1}, {PreviousResponseID: "resp"}, {RequireCompact: true}, {ExcludedIDs: map[int64]struct{}{2: {}}},
	} {
		require.Equal(t, a.ID, preferChatPrefix(ctx, req, order, 2)[0].account.ID)
	}
	require.Equal(t, a.ID, preferChatPrefix(ctx, OpenAIAccountScheduleRequest{}, order, 1)[0].account.ID)
	order[1].loadKnown = true
	order[1].loadInfo = &AccountLoadInfo{CurrentConcurrency: 1}
	require.Equal(t, a.ID, preferChatPrefix(ctx, OpenAIAccountScheduleRequest{}, order, 2)[0].account.ID)
	b.Concurrency = 4
	order[1].loadInfo = &AccountLoadInfo{CurrentConcurrency: 2, LoadRate: 100}
	require.Equal(t, a.ID, preferChatPrefix(ctx, OpenAIAccountScheduleRequest{}, order, 2)[0].account.ID, "AIMD window full below hard cap")
	order[1].loadInfo.LoadRate = 50
	require.Equal(t, b.ID, preferChatPrefix(ctx, OpenAIAccountScheduleRequest{}, order, 2)[0].account.ID, "window reopened")
	order[1].loadKnown = false
	order[1].priority = 1
	require.Equal(t, a.ID, preferChatPrefix(ctx, OpenAIAccountScheduleRequest{}, order, 2)[0].account.ID)
	order[1].priority = 0
	b.Credentials = map[string]any{"model_mapping": map[string]any{"m": "changed"}}
	require.Equal(t, a.ID, preferChatPrefix(ctx, OpenAIAccountScheduleRequest{}, order, 2)[0].account.ID)
}

func TestChatPrefixSelectionRechecksDisabledAccount(t *testing.T) {
	a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1}
	b := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1}
	disabled := *b
	disabled.Status = StatusDisabled
	repo := &upstreamCostCountingAccountRepo{accounts: map[int64]*Account{1: a, 2: &disabled}}
	snapshot := &openAISnapshotCacheStub{accountsByID: map[int64]*Account{1: a, 2: b}}
	cache := &upstreamCostTrackingConcurrencyCache{}
	scheduler := &defaultOpenAIAccountScheduler{service: &OpenAIGatewayService{accountRepo: repo, schedulerSnapshot: &SchedulerSnapshotService{cache: snapshot}, concurrencyService: NewConcurrencyService(cache)}}
	ctx := context.WithValue(context.Background(), prefixAffinityContextKey{}, &prefixAffinityState{model: "m", record: prefixAccountRecord(b, "m")})
	req := OpenAIAccountScheduleRequest{Platform: PlatformOpenAI}
	order := []openAIAccountCandidateScore{{account: a}, {account: b}}
	selected, _, err := scheduler.tryAcquireOpenAISelectionOrder(ctx, req, preferChatPrefix(ctx, req, order, 2))
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, a.ID, selected.Account.ID)
	require.Equal(t, 1, cache.releaseCount(b.ID))
	selected.ReleaseFunc()
}

type prefixWriteCache struct {
	GatewayCache
	writes  int
	record  string
	readErr error
}

func (c *prefixWriteCache) GetPrefixAffinity(context.Context, int64, string) (string, error) {
	return c.record, c.readErr
}
func (c *prefixWriteCache) SetPrefixAffinity(_ context.Context, _ int64, _ string, record string, _ time.Duration, _ int) error {
	c.writes++
	c.record = record
	return nil
}

type prefixContextCache struct {
	prefixWriteCache
	check func(context.Context)
}

func (c *prefixContextCache) SetPrefixAffinity(ctx context.Context, group int64, key, record string, ttl time.Duration, limit int) error {
	c.check(ctx)
	return c.prefixWriteCache.SetPrefixAffinity(ctx, group, key, record, ttl, limit)
}

func TestChatPrefixWriteSurvivesRequestCancellation(t *testing.T) {
	for _, when := range []string{"before write", "during write"} {
		t.Run(when, func(t *testing.T) {
			state := &prefixAffinityState{key: "digest", model: "m"}
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), prefixAffinityContextKey{}, state))
			defer cancel()
			if when == "before write" {
				cancel()
			}
			var writeCtx context.Context
			cache := &prefixContextCache{check: func(w context.Context) {
				writeCtx = w
				cancel()
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.NoError(t, w.Err())
				require.Same(t, state, w.Value(prefixAffinityContextKey{}))
				deadline, ok := w.Deadline()
				require.True(t, ok)
				require.LessOrEqual(t, time.Until(deadline), 100*time.Millisecond)
			}}
			svc := &OpenAIGatewayService{cache: cache}
			svc.RecordChatPrefixSuccess(ctx, &Account{ID: 2, Type: AccountTypeAPIKey})
			require.Equal(t, 1, cache.writes)
			require.ErrorIs(t, writeCtx.Err(), context.Canceled, "release the timer after writing")
		})
	}
}

func TestChatPrefixSuccessOnlyAPIKey(t *testing.T) {
	cache := &prefixWriteCache{}
	svc := &OpenAIGatewayService{cache: cache}
	ctx := context.WithValue(context.Background(), prefixAffinityContextKey{}, &prefixAffinityState{key: "digest", model: "m"})
	svc.RecordChatPrefixSuccess(ctx, &Account{ID: 1, Type: AccountTypeOAuth})
	svc.RecordChatPrefixSuccess(context.Background(), &Account{ID: 1, Type: AccountTypeAPIKey})
	require.Zero(t, cache.writes)
	svc.RecordChatPrefixSuccess(ctx, &Account{ID: 2, Type: AccountTypeAPIKey})
	require.Equal(t, 1, cache.writes)
	require.NotEmpty(t, cache.record)
}

func TestChatPrefixPrepareGatesAndCacheFailure(t *testing.T) {
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	body, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": strings.Repeat("x", 5000)}}})
	cache := &prefixWriteCache{record: "record"}
	cfg := &config.Config{}
	svc := &OpenAIGatewayService{cfg: cfg, cache: cache, rateLimitService: newOpenAIAdvancedSchedulerRateLimitService("true")}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	prepare := func() context.Context { return svc.PrepareChatPrefixAffinity(c, body, 1, nil, PlatformOpenAI, "m") }
	require.Nil(t, prepare().Value(prefixAffinityContextKey{}))
	cfg.Gateway.PrefixAffinityEnabled = true
	state, _ := prepare().Value(prefixAffinityContextKey{}).(*prefixAffinityState)
	require.NotNil(t, state)
	require.Equal(t, "record", state.record)
	c.Request.Header.Set("session_id", "explicit")
	require.Nil(t, prepare().Value(prefixAffinityContextKey{}))
	c.Request.Header.Del("session_id")
	cache.readErr = errors.New("redis down")
	require.Nil(t, prepare().Value(prefixAffinityContextKey{}))
	cache.readErr = nil
	svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("false")
	require.Nil(t, prepare().Value(prefixAffinityContextKey{}))
}

type prefixBusyConcurrencyCache struct {
	upstreamCostTrackingConcurrencyCache
}

func (c *prefixBusyConcurrencyCache) AcquireAccountSlot(ctx context.Context, id int64, limit int, request string) (bool, error) {
	if id == 2 {
		return false, nil
	}
	return c.upstreamCostTrackingConcurrencyCache.AcquireAccountSlot(ctx, id, limit, request)
}
func TestChatPrefixAcquisitionBusyFallsBack(t *testing.T) {
	a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1}
	b := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1}
	repo := &upstreamCostCountingAccountRepo{accounts: map[int64]*Account{1: a, 2: b}}
	snapshot := &openAISnapshotCacheStub{accountsByID: map[int64]*Account{1: a, 2: b}}
	cache := &prefixBusyConcurrencyCache{}
	scheduler := &defaultOpenAIAccountScheduler{service: &OpenAIGatewayService{accountRepo: repo, schedulerSnapshot: &SchedulerSnapshotService{cache: snapshot}, concurrencyService: NewConcurrencyService(cache)}}
	ctx := context.WithValue(context.Background(), prefixAffinityContextKey{}, &prefixAffinityState{model: "m", record: prefixAccountRecord(b, "m")})
	req := OpenAIAccountScheduleRequest{Platform: PlatformOpenAI}
	order := []openAIAccountCandidateScore{{account: a}, {account: b}}
	selected, _, err := scheduler.tryAcquireOpenAISelectionOrder(ctx, req, preferChatPrefix(ctx, req, order, 2))
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.True(t, selected.Acquired)
	require.Equal(t, a.ID, selected.Account.ID)
	selected.ReleaseFunc()
}
