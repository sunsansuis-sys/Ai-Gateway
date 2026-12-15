package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// PrefixAffinityCache is optional: existing cache implementations remain valid.
// Implementations must bound entries per group and expire individual records.
type PrefixAffinityCache interface {
	GetPrefixAffinity(context.Context, int64, string) (string, error)
	SetPrefixAffinity(context.Context, int64, string, string, time.Duration, int) error
}

type prefixAffinityContextKey struct{}
type prefixAffinityState struct {
	key, model, record string
	group              int64
}

// Hash complete non-message fields and a fixed message prefix. Raw prompts never
// leave this function. Conservative JSON canonicalization permits false misses.
func chatPrefixDigest(body []byte, keyID, group int64, platform, model string) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return ""
	}
	var messages []json.RawMessage
	if json.Unmarshal(fields["messages"], &messages) != nil || len(messages) == 0 {
		return ""
	}
	canonical, err := json.Marshal(messages)
	if err != nil || len(canonical) < 4096 {
		return ""
	}
	delete(fields, "messages")
	metadata, err := json.Marshal(fields)
	if err != nil {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "chat-prefix-v1:%d:%d:%d:%s:%d:%s:%d:", keyID, group, len(platform), platform, len(model), model, len(metadata))
	h.Write(metadata)
	h.Write(canonical[:4096])
	return hex.EncodeToString(h.Sum(nil))
}

func prefixAccountRecord(account *Account, model string) string {
	if account == nil || account.Type != AccountTypeAPIKey {
		return ""
	}
	// Credentials include base URL and model mapping; changes invalidate affinity.
	data, err := json.Marshal(account.Credentials)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%d:%s:%s:%x", account.ID, account.Platform, account.GetMappedModel(model), sum)
}

// PrepareChatPrefixAffinity leaves explicit sessions and the legacy scheduler alone.
func (s *OpenAIGatewayService) PrepareChatPrefixAffinity(c *gin.Context, body []byte, keyID int64, groupID *int64, platform, model string) context.Context {
	ctx := c.Request.Context()
	if s.cfg == nil || !s.cfg.Gateway.PrefixAffinityEnabled || explicitOpenAIRequestSessionID(c, body) != "" || !s.isOpenAIAdvancedSchedulerEnabled(ctx) {
		return ctx
	}
	cache, ok := s.cache.(PrefixAffinityCache)
	if !ok {
		return ctx
	}
	state := &prefixAffinityState{model: model, group: derefGroupID(groupID)}
	state.key = chatPrefixDigest(body, keyID, state.group, platform, model)
	if state.key == "" {
		return ctx
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	record, err := cache.GetPrefixAffinity(lookupCtx, state.group, state.key)
	if err != nil {
		logger.FromContext(ctx).Info("prefix_affinity.lookup", zap.String("outcome", "cache_error"))
		return ctx
	}
	state.record = record
	logger.FromContext(ctx).Info("prefix_affinity.lookup", zap.Bool("record_hit", record != ""))
	return context.WithValue(ctx, prefixAffinityContextKey{}, state)
}

// Called only after successful forwarding, never during selection or retries.
func (s *OpenAIGatewayService) RecordChatPrefixSuccess(ctx context.Context, account *Account) {
	state, _ := ctx.Value(prefixAffinityContextKey{}).(*prefixAffinityState)
	if state == nil {
		return
	}
	record := prefixAccountRecord(account, state.model)
	if record == "" {
		return
	}
	cache, ok := s.cache.(PrefixAffinityCache)
	if !ok {
		return
	}
	// A client can close immediately after [DONE], before the handler finishes.
	// Keep request values for tracing, but give only this write its own deadline.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	err := cache.SetPrefixAffinity(writeCtx, state.group, state.key, record, 10*time.Minute, 4096)
	logger.FromContext(ctx).Info("prefix_affinity.completed", zap.Bool("record_hit", state.record != ""), zap.Bool("preferred_account_used", state.record != "" && state.record == record), zap.Bool("write_ok", err == nil))
}

// Reorder only the existing Top-K acquisition candidates. Existing sticky,
// priority, exclusions, runtime checks and the original wait plan remain intact.
func preferChatPrefix(ctx context.Context, req OpenAIAccountScheduleRequest, order []openAIAccountCandidateScore, topK int) []openAIAccountCandidateScore {
	state, _ := ctx.Value(prefixAffinityContextKey{}).(*prefixAffinityState)
	if state == nil || state.record == "" || len(order) < 2 || req.StickyAccountID > 0 || req.StickyPreviousAccountID > 0 || req.GuardianParentAccountID > 0 || req.PreviousResponseID != "" || req.RequireCompact {
		if state != nil && state.record != "" {
			logger.FromContext(ctx).Info("prefix_affinity.preference", zap.String("outcome", "existing_binding_or_no_reorder"))
		}
		return order
	}
	if topK > len(order) {
		topK = len(order)
	}
	for i := 0; i < topK; i++ {
		candidate := order[i]
		if candidate.account == nil || candidate.priority != order[0].priority {
			continue
		}
		if _, excluded := req.ExcludedIDs[candidate.account.ID]; excluded {
			continue
		}
		// LoadRate uses the effective Redis window and includes queued work.
		// A contracted AIMD window may be full below the account's hard cap.
		if candidate.loadKnown && candidate.loadInfo != nil && (candidate.loadInfo.LoadRate >= 100 ||
			(candidate.account.Concurrency > 0 && candidate.loadInfo.CurrentConcurrency >= candidate.account.Concurrency)) {
			continue
		}
		if prefixAccountRecord(candidate.account, state.model) != state.record {
			continue
		}
		out := append([]openAIAccountCandidateScore(nil), order...)
		copy(out[1:i+1], order[:i])
		out[0] = candidate
		logger.FromContext(ctx).Info("prefix_affinity.preference", zap.String("outcome", "candidate_promoted"))
		return out
	}
	logger.FromContext(ctx).Info("prefix_affinity.preference", zap.String("outcome", "no_eligible_top_k_match"))
	return order
}
