//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAccountAIMDOverloadClassification(t *testing.T) {
	account := &Account{Platform: PlatformKimi}
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{429, `{"error":{"code":"concurrency_limit_exceeded"}}`, true},
		{403, `{"error":{"message":"` + kimiConcurrentRequestLimitMessage + `"}}`, true},
		{429, `{"error":{"code":"insufficient_quota"}}`, false},
		{429, `{"error":{"type":"rate_limit_error"}}`, false},
		{402, `{"error":{"code":"insufficient_balance"}}`, false},
		{503, `{"error":{"message":"overloaded"}}`, false},
	} {
		failure := &UpstreamFailoverError{StatusCode: tc.status, ResponseBody: []byte(tc.body)}
		require.Equal(t, tc.want, accountConcurrencyOverload(account, failure))
		failure.RequestScopedTransient = true
		require.False(t, accountConcurrencyOverload(account, failure))
	}
}

type aimdFeedbackRecorder struct {
	ConcurrencyCache
	calls []bool
}

func (r *aimdFeedbackRecorder) ObserveAccountWindow(_ context.Context, _ int64, _ int, overloaded bool) error {
	r.calls = append(r.calls, overloaded)
	return nil
}

func TestAccountAIMDChatFeedback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		code    string
		want    []bool
	}{
		{"overload", true, "concurrency_limit_exceeded", []bool{true}},
		{"unknown", true, "rate_limit_exceeded", nil},
		{"off", false, "concurrency_limit_exceeded", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &aimdFeedbackRecorder{}
			cfg := rawChatCompletionsTestConfig()
			cfg.Gateway.AccountAIMDEnabled = tc.enabled
			s := &OpenAIGatewayService{
				cfg:                cfg,
				concurrencyService: NewConcurrencyService(recorder),
				httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: 429,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"` + tc.code + `"}}`)),
				}},
			}
			account := rawChatCompletionsTestAccount()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			_, err := s.ForwardAsChatCompletions(c.Request.Context(), c, account,
				[]byte(`{"model":"gpt-5","messages":[{"role":"user","content":"hello"}]}`), "", "")
			require.Error(t, err)
			require.Equal(t, tc.want, recorder.calls)
		})
	}
}
