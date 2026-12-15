package handler

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/gatewaytiming"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestChatAttemptTimingCorrelationAndMissingTTFT(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	log := zap.New(core).With(zap.String("request_id", "request-test"))
	_, first := gatewaytiming.NewContext(context.Background())
	a := &chatAttemptTiming{collector: first, log: log, number: 1, accountID: 10}
	a.complete(nil, errors.New("retry"))
	a.finish()
	_, second := gatewaytiming.NewContext(context.Background())
	b := &chatAttemptTiming{collector: second, log: log, number: 2, accountID: 11}
	ttft := 120
	// Preserve TTFT even if a stream failed after producing output.
	b.complete(&service.OpenAIForwardResult{FirstTokenMs: &ttft}, errors.New("stream failed"))
	b.finish()
	entries := logs.All()
	require.Len(t, entries, 2)
	one, two := entries[0].ContextMap(), entries[1].ContextMap()
	require.Equal(t, "request-test", one["request_id"])
	require.Nil(t, one["forward_ttft_ms"])
	require.EqualValues(t, 120, two["forward_ttft_ms"])
	require.EqualValues(t, 2, two["attempt"])
	require.EqualValues(t, 11, two["account_id"])
	require.Equal(t, "forward_failed", two["outcome"])
}

func TestChatTimingAccountQueueTimeout(t *testing.T) {
	cache := &helperConcurrencyCacheStub{accountSeq: []bool{false}}
	helper := NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, 0)
	c, _ := newHelperTestContext(http.MethodPost, "/v1/chat/completions")
	ctx, timings := gatewaytiming.NewContext(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)
	started := false
	start := time.Now()
	release, err := helper.AcquireAccountSlotWithWaitTimeout(c, 1, 1, 30*time.Millisecond, false, &started)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.Nil(t, release)
	s := timings.Snapshot()
	require.GreaterOrEqual(t, s.AccountSlotWait, 30*time.Millisecond)
	require.LessOrEqual(t, s.AccountSlotWait, elapsed)
	require.Zero(t, s.HTTPConnectionRequests)
}

func TestChatTimingImmediateAccountAdmission(t *testing.T) {
	cache := &helperConcurrencyCacheStub{accountSeq: []bool{true, true}}
	svc := service.NewConcurrencyService(cache)
	ctx, timings := gatewaytiming.NewContext(context.Background())
	// Scheduler and fast admission both reach this shared service.
	result, err := svc.AcquireAccountSlot(ctx, 1, 1)
	require.NoError(t, err)
	require.True(t, result.Acquired)
	result.ReleaseFunc()
	before := timings.Snapshot().AccountSlotWait
	require.Greater(t, before, time.Duration(0))
	helper := NewConcurrencyHelper(svc, SSEPingFormatNone, 0)
	release, ok, err := helper.TryAcquireAccountSlot(ctx, 1, 1)
	require.NoError(t, err)
	require.True(t, ok)
	release()
	require.Greater(t, timings.Snapshot().AccountSlotWait, before)
}
