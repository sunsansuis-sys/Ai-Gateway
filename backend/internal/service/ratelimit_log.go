package service

import (
	"context"
	"log/slog"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

// Use the gateway request ID, never an upstream ID or a raw header. Keep the
// attempt identical to attempt_timing. Background/other protocol callers may
// have no attempt; omit unknown values rather than fabricate an association.
func cooldownLogger(ctx context.Context) *slog.Logger {
	log := slog.Default()
	if ctx == nil {
		return log
	}
	if id, ok := ctx.Value(ctxkey.RequestID).(string); ok && id != "" {
		log = log.With("request_id", id)
	}
	if attempt, ok := ctx.Value(ctxkey.GatewayAttempt).(int); ok && attempt > 0 {
		log = log.With("attempt", attempt)
	}
	return log
}
