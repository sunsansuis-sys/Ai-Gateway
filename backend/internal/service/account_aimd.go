package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

type accountWindowFeedbackCache interface {
	ObserveAccountWindow(context.Context, int64, int, bool) error
}

// nonConcurrencyRateLimitMarkers guards message-based fallback classification
// (e.g. native Anthropic /v1/messages errors without error.code) so RPM, TPM,
// quota, or balance 429s are never misclassified as concurrency overload.
var nonConcurrencyRateLimitMarkers = []string{
	"per minute",
	"per second",
	"per hour",
	"per day",
	"requests per",
	"tokens per",
	"input tokens",
	"output tokens",
	"rpm",
	"tpm",
	"itpm",
	"otpm",
	"quota",
	"usage limit",
	"credit",
	"balance",
	"daily",
	"monthly",
	"weekly",
	"额度",
	"余额",
	"频率",
	"速率限制",
}

var explicitConcurrencyLimitPhrases = []string{
	"concurrent connections has exceeded",
	"concurrent request limit",
	"too many concurrent requests",
	"concurrency limit exceeded",
	"account concurrency limit",
	"并发数过高",
	"并发请求数",
	"并发限制",
}

func accountConcurrencyOverload(account *Account, failure *UpstreamFailoverError) bool {
	if failure == nil || failure.RequestScopedTransient {
		return false
	}
	if failure.StatusCode == http.StatusForbidden {
		return isCNProviderConcurrencyLimit403(account, gjson.GetBytes(failure.ResponseBody, "error.message").String())
	}
	if failure.StatusCode != http.StatusTooManyRequests {
		return false
	}
	return classifyAccount429(failure.ResponseBody) == "concurrency"
}

func observeAccountWindowFeedback(
	ctx context.Context,
	cfg *config.Config,
	concurrencyService *ConcurrencyService,
	account *Account,
	hasResult bool,
	err error,
) {
	if cfg == nil || !cfg.Gateway.AccountAIMDEnabled || concurrencyService == nil {
		return
	}
	if account == nil || account.Type != AccountTypeAPIKey || account.Concurrency <= 0 || ctx == nil || ctx.Err() != nil {
		return
	}
	cache, ok := concurrencyService.cache.(accountWindowFeedbackCache)
	if !ok {
		return
	}
	overloaded := false
	if err != nil {
		var failure *UpstreamFailoverError
		if !errors.As(err, &failure) || !accountConcurrencyOverload(account, failure) {
			return
		}
		overloaded = true
	} else if !hasResult {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if obsErr := cache.ObserveAccountWindow(bounded, account.ID, account.Concurrency, overloaded); obsErr != nil && bounded.Err() != context.Canceled {
		slog.Warn("account AIMD feedback failed", "account_id", account.ID, "error", obsErr)
	}
}

func (s *OpenAIGatewayService) observeAccountWindow(ctx context.Context, account *Account, result *OpenAIForwardResult, err error) {
	if s == nil {
		return
	}
	observeAccountWindowFeedback(ctx, s.cfg, s.concurrencyService, account, result != nil, err)
}

func (s *GatewayService) observeAccountWindow(ctx context.Context, account *Account, result *ForwardResult, err error) {
	if s == nil {
		return
	}
	observeAccountWindowFeedback(ctx, s.cfg, s.concurrencyService, account, result != nil, err)
}

// The policy is scoped to opted-in gateway forwarding paths, never background probes.
type concurrencyCooldownKey struct{}
type concurrencyFeedbackCache interface {
	HandleAccountConcurrency(context.Context, int64, int) (bool, error)
}

func classifyAccount429(body []byte) string {
	code := strings.TrimSpace(gjson.GetBytes(body, "error.code").String())
	switch code {
	case "concurrency_limit_exceeded", "too_many_concurrent_requests", "account_concurrency_limit_exceeded", "1302":
		return "concurrency"
	case "insufficient_quota", "quota_exceeded", "usage_limit_reached":
		return "quota"
	case "insufficient_balance", "balance_insufficient", "1113":
		return "balance"
	case "rpm_limit_exceeded", "requests_per_minute_exceeded", "1303":
		return "rpm"
	case "tpm_limit_exceeded", "tokens_per_minute_exceeded":
		return "tpm"
	}
	if code != "" {
		return "unknown"
	}

	// Native Anthropic /v1/messages 429 payloads omit error.code and carry
	// {"type":"error","error":{"type":"rate_limit_error","message":"..."}}.
	// Conservatively match only unambiguous concurrency phrases while rejecting
	// any payload that mentions RPM/TPM/tokens/quota/balance.
	errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.type").String()))
	if errType != "rate_limit_error" {
		return "unknown"
	}
	msg := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.message").String()))
	if msg == "" {
		return "unknown"
	}
	for _, marker := range nonConcurrencyRateLimitMarkers {
		if strings.Contains(msg, marker) {
			return "unknown"
		}
	}
	for _, phrase := range explicitConcurrencyLimitPhrases {
		if strings.Contains(msg, phrase) {
			return "concurrency"
		}
	}
	return "unknown"
}

func withAccountConcurrencyCooldownPolicy(
	ctx context.Context,
	c *gin.Context,
	cfg *config.Config,
	concurrencyService *ConcurrencyService,
) context.Context {
	if cfg == nil || !cfg.Gateway.AccountAIMDEnabled || !cfg.Gateway.AccountAIMDConcurrencyCooldown || concurrencyService == nil {
		return ctx
	}
	cache, ok := concurrencyService.cache.(concurrencyFeedbackCache)
	if !ok {
		return ctx
	}
	ctx = context.WithValue(ctx, concurrencyCooldownKey{}, cache)
	if c != nil && c.Request != nil {
		c.Request = c.Request.WithContext(ctx)
	}
	return ctx
}

func (s *OpenAIGatewayService) withConcurrencyCooldownPolicy(ctx context.Context, c ...*gin.Context) context.Context {
	if s == nil {
		return ctx
	}
	var ginCtx *gin.Context
	if len(c) > 0 {
		ginCtx = c[0]
	}
	return withAccountConcurrencyCooldownPolicy(ctx, ginCtx, s.cfg, s.concurrencyService)
}

func (s *GatewayService) withConcurrencyCooldownPolicy(ctx context.Context, c *gin.Context) context.Context {
	if s == nil {
		return ctx
	}
	return withAccountConcurrencyCooldownPolicy(ctx, c, s.cfg, s.concurrencyService)
}

func handleConcurrencyCooldown(ctx context.Context, account *Account, headers http.Header, body []byte) bool {
	reason := classifyAccount429(body)
	cache, enabled := ctx.Value(concurrencyCooldownKey{}).(concurrencyFeedbackCache)
	handled := false
	decision := "legacy_cooldown"
	// Any explicit retry/reset directive retains the original provider policy.
	explicit := hasExplicit429RetryOrResetHeader(headers)
	if enabled && reason == "concurrency" && !explicit && account != nil && account.Type == AccountTypeAPIKey && account.Concurrency > 0 && ctx.Err() == nil {
		bounded, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		var err error
		handled, err = cache.HandleAccountConcurrency(bounded, account.ID, account.Concurrency)
		cancel()
		if err != nil {
			handled = false
			decision = "redis_error_legacy_cooldown"
		}
		if handled {
			decision = "aimd_window_no_fallback_cooldown"
		}
	}
	if account != nil {
		logger.FromContext(ctx).Info("account_concurrency_decision", zap.Int64("account_id", account.ID), zap.String("reason", reason), zap.String("decision", decision), zap.Bool("explicit_retry_reset", explicit), zap.Bool("policy_enabled", enabled))
	}
	return handled
}
