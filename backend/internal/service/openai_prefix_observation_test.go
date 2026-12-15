package service

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestChatPrefixObservationAtInfoWithRequestContext(t *testing.T) {
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(context.Background(), zap.New(core).With(
		zap.String("request_id", "request-1"), zap.String("client_request_id", "server-client-1")))
	account := &Account{ID: 2, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "secret-not-for-logs"}}
	cache := &prefixWriteCache{record: prefixAccountRecord(account, "m")}
	cfg := &config.Config{}
	cfg.Gateway.PrefixAffinityEnabled = true
	svc := &OpenAIGatewayService{cfg: cfg, cache: cache, rateLimitService: newOpenAIAdvancedSchedulerRateLimitService("true")}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
	body, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": strings.Repeat("private-prompt", 500)}}})
	ctx = svc.PrepareChatPrefixAffinity(c, body, 1, nil, PlatformOpenAI, "m")
	state, _ := ctx.Value(prefixAffinityContextKey{}).(*prefixAffinityState)
	require.NotNil(t, state)
	order := []openAIAccountCandidateScore{{account: &Account{ID: 1, Type: AccountTypeAPIKey}}, {account: account}}
	require.Equal(t, int64(2), preferChatPrefix(ctx, OpenAIAccountScheduleRequest{}, order, 2)[0].account.ID)
	svc.RecordChatPrefixSuccess(ctx, account)
	require.Equal(t, 3, logs.Len())
	for _, entry := range logs.All() {
		fields := entry.ContextMap()
		require.Equal(t, "request-1", fields["request_id"])
		require.Equal(t, "server-client-1", fields["client_request_id"])
		encoded, err := json.Marshal(fields)
		require.NoError(t, err)
		for _, sensitive := range []string{"secret-not-for-logs", "private-prompt", state.key, state.record} {
			require.NotContains(t, string(encoded), sensitive)
		}
	}
	require.True(t, logs.FilterMessage("prefix_affinity.completed").All()[0].ContextMap()["write_ok"].(bool))
}
