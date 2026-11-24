//go:build unit

package handler

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type drainSlotCache struct {
	profitCountingConcurrencyCache
	missFirst bool
}

func (c *drainSlotCache) AcquireAccountSlot(context.Context, int64, int, string) (bool, error) {
	if c.missFirst {
		c.missFirst = false
		return false, nil
	}
	return true, nil
}

func TestStreamingAccountSlotHeldThroughDrain(t *testing.T) {
	for _, path := range []string{"scheduler", "fast", "wait"} {
		t.Run(path, func(t *testing.T) {
			cache := &drainSlotCache{missFirst: path == "wait"}
			h := &OpenAIGatewayHandler{
				gatewayService:    &service.OpenAIGatewayService{},
				concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatClaude, 0),
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
			var schedulerReleases atomic.Int64
			selection := &service.AccountSelectionResult{
				Account:     profitSlotTestAccount(1, 1),
				Acquired:    path == "scheduler",
				ReleaseFunc: func() { schedulerReleases.Add(1) },
				WaitPlan:    &service.AccountWaitPlan{AccountID: 1, MaxConcurrency: 1, Timeout: time.Second, MaxWaiting: 1},
			}
			started := false
			release, result := h.acquireResponsesAccountSlot(c, nil, "", selection, true, &started, zap.NewNop())
			require.Equal(t, openAISlotAcquireOK, result)
			count := func() int64 { return schedulerReleases.Load() + cache.accountReleases.Load() }
			cancel()
			require.Never(t, func() bool { return count() != 0 }, 50*time.Millisecond, time.Millisecond)
			release()
			release()
			require.EqualValues(t, 1, count())
		})
	}
}
