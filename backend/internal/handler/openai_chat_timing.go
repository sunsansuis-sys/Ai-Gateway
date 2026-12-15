package handler

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/pkg/gatewaytiming"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"go.uber.org/zap"
)

// One event per scheduler/forward attempt, including failures and retries.
// The request logger supplies request_id; attempt disambiguates failovers.
type chatAttemptTiming struct {
	ctx          context.Context
	collector    *gatewaytiming.Collector
	log          *zap.Logger
	number       int
	accountID    int64
	outcome      string
	firstTokenMs *int
	finished     bool
}

func (t *chatAttemptTiming) complete(result *service.OpenAIForwardResult, err error) {
	t.outcome = "success"
	if err != nil {
		t.outcome = "forward_failed"
	}
	if result != nil {
		t.firstTokenMs = result.FirstTokenMs
	}
	t.finish()
}

func (t *chatAttemptTiming) finish() {
	if t.finished {
		return
	}
	t.finished = true
	s := t.collector.Snapshot()
	t.log.Info("openai_chat_completions.attempt_timing",
		zap.Int("attempt", t.number),
		zap.Int64("account_id", t.accountID),
		zap.String("outcome", t.outcome),
		zap.Bool("client_canceled", t.ctx != nil && t.ctx.Err() != nil),
		zap.Float64("account_slot_wait_ms", float64(s.AccountSlotWait)/1e6),
		zap.Float64("http_connection_wait_ms", float64(s.HTTPConnectionWait)/1e6),
		zap.Int("http_connection_requests", s.HTTPConnectionRequests),
		zap.Int("http_connections", s.HTTPConnections),
		zap.Int("http_connections_reused", s.HTTPConnectionsReused),
		zap.Any("forward_ttft_ms", t.firstTokenMs),
	)
}
