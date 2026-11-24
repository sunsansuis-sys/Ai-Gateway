package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/tidwall/gjson"
)

type accountWindowFeedbackCache interface {
	ObserveAccountWindow(context.Context, int64, int, bool) error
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
	switch gjson.GetBytes(failure.ResponseBody, "error.code").String() {
	case "concurrency_limit_exceeded", "too_many_concurrent_requests", "account_concurrency_limit_exceeded":
		return true
	}
	return false
}

func (s *OpenAIGatewayService) observeAccountWindow(ctx context.Context, account *Account, result *OpenAIForwardResult, err error) {
	if s.concurrencyService == nil {
		return
	}
	cache, ok := s.concurrencyService.cache.(accountWindowFeedbackCache)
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
	} else if result == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := cache.ObserveAccountWindow(ctx, account.ID, account.Concurrency, overloaded); err != nil && ctx.Err() != context.Canceled {
		slog.Warn("account AIMD feedback failed", "account_id", account.ID, "error", err)
	}
}
