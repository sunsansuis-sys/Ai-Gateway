//go:build unit

package handler

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Use production admission and Lua, with a local Redis emulator. The occupied
// slot and observed queue counter form barriers; no timing-based ordering.
func TestAccountQueueLifecycleDeterministic(t *testing.T) {
	for _, action := range []string{"cancel", "timeout", "grant"} {
		t.Run(action, func(t *testing.T) {
			server := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: server.Addr()})
			defer client.Close()
			cache := repository.NewConcurrencyCache(client, 15, 900)
			admission := service.NewConcurrencyService(cache)
			h := &OpenAIGatewayHandler{gatewayService: &service.OpenAIGatewayService{}, concurrencyHelper: NewConcurrencyHelper(admission, SSEPingFormatClaude, 0)}
			occupied, err := admission.AcquireAccountSlot(t.Context(), 1, 1)
			require.NoError(t, err)
			require.True(t, occupied.Acquired)
			defer occupied.ReleaseFunc()
			type outcome struct {
				release func()
				result  openAISlotAcquireResult
				status  int
				code    string
			}
			invoke := func(ctx context.Context, timeout time.Duration) outcome {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
				selection := &service.AccountSelectionResult{Account: profitSlotTestAccount(1, 1), WaitPlan: &service.AccountWaitPlan{AccountID: 1, MaxConcurrency: 1, MaxWaiting: 1, Timeout: timeout}}
				started := false
				var o outcome
				o.release, o.result = h.acquireOpenAIAccountSlot(c, nil, "", selection, true, &started, zap.NewNop(), func(status int, typ, code, message string) { o.status = status; o.code = code })
				return o
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timeout := 3 * time.Second
			if action == "timeout" {
				timeout = 500 * time.Millisecond
			}
			done := make(chan outcome, 1)
			go func() { done <- invoke(ctx, timeout) }()
			require.Eventually(t, func() bool { v, _ := client.Get(t.Context(), "wait:account:1").Int(); return v == 1 }, time.Second, time.Millisecond)
			rejected := invoke(t.Context(), time.Second)
			require.Equal(t, openAISlotAcquireFailed, rejected.result)
			require.Equal(t, 429, rejected.status)
			require.Equal(t, "gateway_queue_full", rejected.code)
			require.Nil(t, rejected.release)
			if action == "cancel" {
				cancel()
			}
			if action == "grant" {
				occupied.ReleaseFunc()
			}
			var got outcome
			select {
			case got = <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("waiter did not finish")
			}
			waiting, _ := client.Get(t.Context(), "wait:account:1").Int()
			require.Zero(t, waiting)
			if action == "grant" {
				require.Equal(t, openAISlotAcquireOK, got.result)
				require.NotNil(t, got.release)
				cancel() // Streaming slot remains held until drain releases it.
				count, err := cache.GetAccountConcurrency(t.Context(), 1)
				require.NoError(t, err)
				require.Equal(t, 1, count)
				got.release()
				got.release()
			} else {
				require.Equal(t, openAISlotAcquireFailed, got.result)
				require.Nil(t, got.release)
				if action == "cancel" {
					require.Equal(t, 499, got.status)
				} else {
					require.Equal(t, 429, got.status)
					require.Equal(t, "gateway_concurrency_limit", got.code)
				}
				count, err := cache.GetAccountConcurrency(t.Context(), 1)
				require.NoError(t, err)
				require.Equal(t, 1, count)
				// Canceled/timed-out waiter must not release the unrelated owner's slot.
				occupied.ReleaseFunc()
			}
			next := invoke(t.Context(), time.Second)
			require.Equal(t, openAISlotAcquireOK, next.result)
			require.NotNil(t, next.release)
			next.release()
			next.release()
			count, err := cache.GetAccountConcurrency(t.Context(), 1)
			require.NoError(t, err)
			require.Zero(t, count)
			waiting, _ = client.Get(t.Context(), "wait:account:1").Int()
			require.Zero(t, waiting)
		})
	}
}
