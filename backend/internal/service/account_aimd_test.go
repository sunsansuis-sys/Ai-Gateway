//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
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
		{429, `{"error":{"code":"too_many_concurrent_requests"}}`, true},
		{429, `{"error":{"code":"account_concurrency_limit_exceeded"}}`, true},
		{429, `{"error":{"code":"1302","message":"并发数过高"}}`, true},
		{429, `{"type":"error","error":{"type":"rate_limit_error","message":"Number of concurrent connections has exceeded your rate limit. Please try again later."}}`, true},
		{429, `{"type":"error","error":{"type":"rate_limit_error","message":"You've reached your concurrent request limit. Please wait for ongoing requests to finish."}}`, true},
		{403, `{"error":{"message":"` + kimiConcurrentRequestLimitMessage + `"}}`, true},
		// Conservative negative cases: RPM / TPM / quota / balance / bare rate_limit_error / 529 overloaded must NEVER match concurrency!
		{429, `{"error":{"code":"insufficient_quota"}}`, false},
		{429, `{"error":{"code":"1303","message":"频率限制"}}`, false},
		{429, `{"error":{"code":"1113","message":"余额不足"}}`, false},
		{429, `{"error":{"type":"rate_limit_error"}}`, false},
		{429, `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit of 50 requests per minute."}}`, false},
		{429, `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your organization's rate limit of 40,000 input tokens per minute."}}`, false},
		{429, `{"type":"error","error":{"type":"rate_limit_error","message":"Too many concurrent requests or tokens per minute quota exceeded"}}`, false},
		{529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, false},
		{402, `{"error":{"code":"insufficient_balance"}}`, false},
		{503, `{"error":{"message":"overloaded"}}`, false},
	} {
		failure := &UpstreamFailoverError{StatusCode: tc.status, ResponseBody: []byte(tc.body)}
		require.Equal(t, tc.want, accountConcurrencyOverload(account, failure), "body=%s", tc.body)
		failure.RequestScopedTransient = true
		require.False(t, accountConcurrencyOverload(account, failure))
	}
}

type aimdFeedbackRecorder struct {
	ConcurrencyCache
	calls          []bool
	cooldownCalled int
	cooldownHandle bool
}

func (r *aimdFeedbackRecorder) ObserveAccountWindow(_ context.Context, _ int64, _ int, overloaded bool) error {
	r.calls = append(r.calls, overloaded)
	return nil
}

func (r *aimdFeedbackRecorder) HandleAccountConcurrency(_ context.Context, _ int64, _ int) (bool, error) {
	r.cooldownCalled++
	return r.cooldownHandle, nil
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

func TestAccountAIMDMultiProtocolFeedbackAndOAuthGuard(t *testing.T) {
	t.Run("openai_responses_apikey_feedback_and_cooldown_policy", func(t *testing.T) {
		recorder := &aimdFeedbackRecorder{cooldownHandle: true}
		cfg := rawChatCompletionsTestConfig()
		cfg.Gateway.AccountAIMDEnabled = true
		cfg.Gateway.AccountAIMDConcurrencyCooldown = true
		repo := &rateLimitIfLaterRepoStub{}
		account := &Account{
			ID:          101,
			Name:        "resp-apikey",
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 8,
			Credentials: map[string]any{
				"api_key":  "sk-local-fixture",
				"base_url": "http://127.0.0.1:18081/v1",
			},
		}
		rl := &RateLimitService{accountRepo: repo, cfg: cfg}
		s := &OpenAIGatewayService{
			cfg:                cfg,
			rateLimitService:   rl,
			concurrencyService: NewConcurrencyService(recorder),
			httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: 429,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"rate_limit_error","code":"concurrency_limit_exceeded","message":"too many concurrent requests"}}`)),
			}},
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		_, err := s.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-5","input":"hi"}`))
		require.Error(t, err)
		require.Equal(t, 1, recorder.cooldownCalled, "concurrency cooldown policy must execute on /v1/responses")
		require.Equal(t, []bool{true}, recorder.calls, "observeAccountWindow must record overload on /v1/responses")
		require.Nil(t, repo.persistedResetAt, "enrolled APIKey concurrency 429 must skip fallback whole-account cooldown")
	})

	t.Run("oauth_account_never_exempted_or_auto_adjusted", func(t *testing.T) {
		recorder := &aimdFeedbackRecorder{cooldownHandle: true}
		cfg := rawChatCompletionsTestConfig()
		cfg.Gateway.AccountAIMDEnabled = true
		cfg.Gateway.AccountAIMDConcurrencyCooldown = true
		oauthAcct := &Account{
			ID:          102,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Concurrency: 8,
		}
		s := &OpenAIGatewayService{
			cfg:                cfg,
			concurrencyService: NewConcurrencyService(recorder),
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		ctx := s.withConcurrencyCooldownPolicy(c.Request.Context(), c)
		require.False(t, handleConcurrencyCooldown(ctx, oauthAcct, make(http.Header), []byte(`{"error":{"code":"concurrency_limit_exceeded"}}`)))
		s.observeAccountWindow(ctx, oauthAcct, &OpenAIForwardResult{Model: "gpt-5"}, nil)
		require.Equal(t, 0, recorder.cooldownCalled)
		require.Empty(t, recorder.calls)
	})

	t.Run("openai_messages_native_anthropic_endpoint_feedback", func(t *testing.T) {
		recorder := &aimdFeedbackRecorder{cooldownHandle: true}
		cfg := rawChatCompletionsTestConfig()
		cfg.Gateway.AccountAIMDEnabled = true
		cfg.Gateway.AccountAIMDConcurrencyCooldown = true
		repo := &rateLimitIfLaterRepoStub{}
		account := &Account{
			ID:          103,
			Name:        "cn-anthropic-apikey",
			Platform:    PlatformKimi,
			Type:        AccountTypeAPIKey,
			Status:      StatusActive,
			Schedulable: true,
			Concurrency: 4,
			Credentials: map[string]any{
				"api_key":            "sk-local-fixture",
				"api_protocol":       APIProtocolAnthropic,
				"anthropic_base_url": "http://127.0.0.1:18081/anthropic",
				"base_url":           "http://127.0.0.1:18081/anthropic",
			},
		}
		rl := &RateLimitService{accountRepo: repo, cfg: cfg}
		s := &OpenAIGatewayService{
			cfg:                cfg,
			rateLimitService:   rl,
			concurrencyService: NewConcurrencyService(recorder),
			httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: 429,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Number of concurrent connections has exceeded your rate limit. Please try again later."}}`)),
			}},
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
		_, err := s.ForwardAsAnthropic(c.Request.Context(), c, account,
			[]byte(`{"model":"kimi-k2","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`), "", "")
		require.Error(t, err)
		require.Equal(t, 1, recorder.cooldownCalled)
		require.Equal(t, []bool{true}, recorder.calls)
		require.Nil(t, repo.persistedResetAt)
	})

	t.Run("anthropic_gateway_service_apikey_passthrough_feedback", func(t *testing.T) {
		recorder := &aimdFeedbackRecorder{cooldownHandle: true}
		cfg := &config.Config{
			Gateway: config.GatewayConfig{
				AccountAIMDEnabled:             true,
				AccountAIMDConcurrencyCooldown: true,
			},
			Security: config.SecurityConfig{
				URLAllowlist: config.URLAllowlistConfig{
					Enabled:           false,
					AllowPrivateHosts: true,
					AllowInsecureHTTP: true,
				},
			},
		}
		repo := &rateLimitIfLaterRepoStub{}
		account := newAnthropicAPIKeyAccountForTest()
		account.Concurrency = 4
		account.Credentials["base_url"] = "http://127.0.0.1:18081"
		rl := &RateLimitService{accountRepo: repo, cfg: cfg}
		gs := &GatewayService{
			cfg:                  cfg,
			accountRepo:          repo,
			rateLimitService:     rl,
			concurrencyService:   NewConcurrencyService(recorder),
			responseHeaderFilter: compileResponseHeaderFilter(cfg),
			httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: 429,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"Number of concurrent connections has exceeded your rate limit."}}`)),
			}},
		}
		body := []byte(`{"model":"claude-sonnet-4-5-20250929","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
		parsed := &ParsedRequest{
			Body:   NewRequestBodyRef(body),
			Model:  "claude-sonnet-4-5-20250929",
			Stream: false,
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", bytes.NewReader(body))
		_, err := gs.Forward(c.Request.Context(), c, account, parsed)
		require.Error(t, err)
		require.Equal(t, 1, recorder.cooldownCalled)
		require.Equal(t, []bool{true}, recorder.calls)
		require.Nil(t, repo.persistedResetAt)
	})
}
