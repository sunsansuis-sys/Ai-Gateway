package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/internal/payment"
)

// RefundAttempt is one persisted, crash-recoverable refund attempt of an order.
type RefundAttempt struct {
	ID               int64
	OrderID          int64
	AttemptNo        int
	Status           string // deducted | gateway_pending | succeeded | failed
	RefundAmount     float64
	GatewayAmount    string
	Reason           string
	DeductionType    string
	SubscriptionID   int64
	SubDaysToDeduct  int
	BalanceDeducted  float64
	RefundRequestNo  string // stable channel-side idempotency identifier
	ProviderRefundID string
	ErrorNote        string
}

// PaymentRefundAttemptRepository persists the refund state machine
// (migrations/254). When a PaymentService has no store attached, refund keeps
// the legacy in-audit behavior unchanged.
type PaymentRefundAttemptRepository interface {
	CreateClaimedAttempt(ctx context.Context, orderID int64, refundAmount float64, gatewayAmount, reason, deductionType string, subscriptionID int64, subDays int, balanceDeducted float64) (*RefundAttempt, error)
	GetOpenAttempt(ctx context.Context, orderID int64) (*RefundAttempt, error)
	GetAttempt(ctx context.Context, attemptID int64) (*RefundAttempt, error)
	MarkGatewayPending(ctx context.Context, id int64, providerID, note string) (bool, error)
	MarkUnknownPending(ctx context.Context, id int64) (bool, error)
	MarkSucceeded(ctx context.Context, id int64, providerID string) (bool, error)
	MarkFailed(ctx context.Context, id int64, note string) (bool, error)
	// WriteAttemptAudit records one audit row bound to the attempt; repeated
	// writes with the same (attempt, action) are no-ops (partial unique index).
	WriteAttemptAudit(ctx context.Context, attemptID, orderID int64, action, detail, operator string) error
}

// SetRefundAttemptStore enables the attempt-based refund flow (wired in production).
func (s *PaymentService) SetRefundAttemptStore(store PaymentRefundAttemptRepository) {
	s.refundAttempts = store
}

// classifyGatewayRefundError decides decisive vs unknown outcome. Safety rule:
// anything that is not an explicit provider refusal is UNKNOWN — we never
// auto-return balance on a guess.
func classifyGatewayRefundError(err error) bool { // true = decisive failure
	// Error text is not a provider outcome: SYSTEM_ERROR/code= and "already
	// refunded" may follow a successful or still pending channel-side refund.
	return errors.Is(err, errRefundProviderFailed)
}

func refundAttemptNo(id int64) string { return fmt.Sprintf("sub2-rfa-%d", id) }

// executeRefundAttempt is the crash-recoverable refund flow:
// Tx A: order CAS claim -> reject if an open attempt exists -> re-verify &
// deduct in the same transaction -> insert attempt; commit BEFORE any network
// call. Gateway call happens outside the DB transaction using the attempt's
// stable RefundNo so retries/recovery dedupe at the channel. Success commits
// order status + rebate clawback + audit together; failure returns the
// deducted balance exactly once (attempt CAS).
func (s *PaymentService) executeRefundAttempt(ctx context.Context, p *RefundPlan) (*RefundResult, error) {
	var attempt *RefundAttempt
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin refund claim: %w", err)
	}
	commitOK := false
	defer func() {
		if !commitOK {
			_ = tx.Rollback()
		}
	}()
	txCtx := dbent.NewTxContext(ctx, tx)

	claimed, err := tx.PaymentOrder.Update().
		Where(
			paymentorder.IDEQ(p.OrderID),
			paymentorder.StatusIn(OrderStatusCompleted, OrderStatusRefundRequested, OrderStatusRefundFailed, OrderStatusPartiallyRefunded),
			paymentorder.RefundAmountEQ(p.Order.RefundAmount),
		).
		SetStatus(OrderStatusRefunding).
		SetForceRefund(p.Force).
		Save(txCtx)
	if err != nil {
		return nil, fmt.Errorf("claim order for refund: %w", err)
	}
	if p.RefundAmount <= 0 || p.RefundAmount > p.Order.Amount-priorSuccessfulRefund(p.Order)+1e-8 {
		return nil, fmt.Errorf("refund exceeds remaining amount")
	}
	if claimed == 0 {
		return nil, fmt.Errorf("order status changed")
	}
	open, err := s.refundAttempts.GetOpenAttempt(txCtx, p.OrderID)
	if err != nil {
		return nil, err
	}
	if open != nil {
		return nil, fmt.Errorf("prior refund attempt %d still open (%s); use refund recovery, not a new attempt", open.ID, open.Status)
	}
	var before *refundSubscriptionState
	actual := 0.0
	if p.DeductionType == payment.DeductionTypeBalance && p.BalanceToDeduct > 0 {
		deducted, derr := s.deductAvailableBalance(txCtx, p.Order.UserID, p.BalanceToDeduct)
		if derr != nil {
			return nil, fmt.Errorf("deduct balance in claim: %w", derr)
		}
		if !p.Force && deducted+1e-8 < p.BalanceToDeduct {
			return nil, fmt.Errorf("balance changed before refund claim; prepare refund again or explicitly use force")
		}
		actual = deducted
		p.BalanceToDeduct = deducted
	}
	if p.DeductionType == payment.DeductionTypeSubscription && p.SubDaysToDeduct > 0 && p.SubscriptionID > 0 {
		before, err = readRefundSubscription(txCtx, tx, p.SubscriptionID, true)
		if err != nil {
			return nil, err
		}
		if derr := s.deductSubscriptionDays(txCtx, p); derr != nil {
			return nil, derr
		}
	}
	attempt, err = s.refundAttempts.CreateClaimedAttempt(txCtx, p.OrderID, p.RefundAmount,
		formatGatewayRefundAmount(p.GatewayAmount, p.Order), p.Reason, p.DeductionType, p.SubscriptionID,
		p.SubDaysToDeduct, actual)
	if err != nil {
		return nil, err
	}
	if before != nil {
		after, err := readRefundSubscription(txCtx, tx, p.SubscriptionID, false)
		if err != nil {
			return nil, err
		}
		snapshot, err := json.Marshal(refundSubscriptionSnapshot{Before: *before, After: *after})
		if err != nil {
			return nil, err
		}
		if err := s.refundAttempts.WriteAttemptAudit(txCtx, attempt.ID, p.OrderID, "SUBSCRIPTION_REFUND_SNAPSHOT", string(snapshot), "system"); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit refund claim: %w", err)
	}
	commitOK = true
	p.Attempt = attempt
	s.invalidateRefundBalanceCache(ctx, p.Order.UserID)
	s.invalidateRefundSubscription(p)

	resp, gErr := s.gwRefund(ctx, p)
	if gErr != nil {
		if classifyGatewayRefundError(gErr) {
			return s.settleAttemptFailed(ctx, p, attempt, gErr)
		}
		if _, mErr := s.refundAttempts.MarkUnknownPending(ctx, attempt.ID); mErr != nil {
			slog.Error("refund result unknown but failed to mark attempt pending", "attempt_id", attempt.ID, "error", mErr)
		}
		return &RefundResult{Success: false, Warning: "refund result unknown; balance held, query/recover before retrying", BalanceDeducted: attempt.BalanceDeducted}, nil
	}
	switch strings.TrimSpace(resp.Status) {
	case payment.ProviderStatusSuccess, payment.ProviderStatusRefunded:
		return s.settleAttemptSucceeded(ctx, p, attempt, resp)
	case payment.ProviderStatusPending:
		if _, mErr := s.refundAttempts.MarkGatewayPending(ctx, attempt.ID, resp.RefundID, "awaiting gateway confirmation"); mErr != nil {
			slog.Error("failed to mark attempt gateway_pending", "attempt_id", attempt.ID, "error", mErr)
			return nil, mErr
		}
		if pErr := s.markOrderRefundPendingForAttempt(ctx, p.OrderID, attempt); pErr != nil {
			return nil, pErr
		}
		return &RefundResult{Success: false, Pending: true, Warning: "gateway refund pending confirmation", BalanceDeducted: attempt.BalanceDeducted}, nil
	default:
		if _, mErr := s.refundAttempts.MarkUnknownPending(ctx, attempt.ID); mErr != nil {
			slog.Error("failed to mark attempt pending", "attempt_id", attempt.ID, "error", mErr)
		}
		return &RefundResult{Success: false, Warning: "refund result unknown; balance held, query/recover before retrying"}, nil
	}
}

func (s *PaymentService) settleAttemptSucceeded(ctx context.Context, p *RefundPlan, attempt *RefundAttempt, resp *payment.RefundResponse) (*RefundResult, error) {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin refund success settle: %w", err)
	}
	commitOK := false
	defer func() {
		if !commitOK {
			_ = tx.Rollback()
		}
	}()
	txCtx := dbent.NewTxContext(ctx, tx)
	applied, err := s.refundAttempts.MarkSucceeded(txCtx, attempt.ID, resp.RefundID)
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, fmt.Errorf("refund attempt already settled")
	}
	fs := OrderStatusRefunded
	total := priorSuccessfulRefund(p.Order) + p.RefundAmount
	if total < p.Order.Amount {
		fs = OrderStatusPartiallyRefunded
	}
	now := time.Now()
	if _, err := tx.PaymentOrder.UpdateOneID(p.OrderID).SetStatus(fs).SetRefundAmount(total).
		SetRefundReason(p.Reason).SetRefundAt(now).SetForceRefund(p.Force).Save(txCtx); err != nil {
		return nil, fmt.Errorf("mark refunded: %w", err)
	}
	detail := fmt.Sprintf(`{"refundAmount":%v,"reason":%q,"balanceDeducted":%v,"force":%v,"attempt":%d}`,
		p.RefundAmount, p.Reason, attempt.BalanceDeducted, p.Force, attempt.AttemptNo)
	if err := s.refundAttempts.WriteAttemptAudit(txCtx, attempt.ID, p.OrderID, "REFUND_SUCCESS", detail, "admin"); err != nil {
		return nil, err
	}
	// 成功终态同一事务提交返利回收（风控闭环）；无返利归属订单为 no-op。
	if s.affiliateService != nil && p.Order.OrderType == payment.OrderTypeBalance && p.RefundAmount > 0 {
		if _, cerr := s.affiliateService.ClawbackRebateForRefund(txCtx, p.OrderID, total, p.Order.Amount); cerr != nil {
			return nil, fmt.Errorf("clawback affiliate rebate: %w", cerr)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit refund success: %w", err)
	}
	commitOK = true
	return &RefundResult{Success: true, BalanceDeducted: attempt.BalanceDeducted, SubDaysDeducted: p.SubDaysToDeduct}, nil
}

// settleAttemptFailed: attempt CAS guarantees the balance return executes
// exactly once across racing convergence paths; order returns to
// REFUND_FAILED (retryable by admin).
func (s *PaymentService) settleAttemptFailed(ctx context.Context, p *RefundPlan, attempt *RefundAttempt, gErr error) (*RefundResult, error) {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin refund fail settle: %w", err)
	}
	commitOK := false
	defer func() {
		if !commitOK {
			_ = tx.Rollback()
		}
	}()
	txCtx := dbent.NewTxContext(ctx, tx)
	applied, err := s.refundAttempts.MarkFailed(txCtx, attempt.ID, truncateErrNote(gErr))
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, fmt.Errorf("refund attempt already settled")
	}
	if attempt.BalanceDeducted > 0 {
		if _, err := tx.ExecContext(txCtx,
			"UPDATE users SET balance = balance + $1, updated_at = $2 WHERE id = $3",
			attempt.BalanceDeducted, time.Now(), p.Order.UserID); err != nil {
			return nil, fmt.Errorf("return deducted balance: %w", err)
		}
	}
	if p.DeductionType == payment.DeductionTypeSubscription && p.SubDaysToDeduct > 0 && p.SubscriptionID > 0 {
		if err := restoreRefundSubscription(txCtx, tx, attempt.ID, p.SubscriptionID); err != nil {
			return nil, fmt.Errorf("restore subscription days on refund failure: %w", err)
		}
	}
	if _, err := tx.PaymentOrder.Update().Where(paymentorder.IDEQ(p.OrderID), paymentorder.StatusIn(OrderStatusRefunding, OrderStatusRefundPending)).
		SetStatus(OrderStatusRefundFailed).Save(txCtx); err != nil {
		return nil, fmt.Errorf("mark refund failed: %w", err)
	}
	if err := s.refundAttempts.WriteAttemptAudit(txCtx, attempt.ID, p.OrderID, "REFUND_FAILED",
		fmt.Sprintf(`{"error":%q,"returned":%v,"attempt":%d}`, truncateErrNote(gErr), attempt.BalanceDeducted > 0, attempt.AttemptNo), "system"); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit refund fail settle: %w", err)
	}
	commitOK = true
	s.invalidateRefundBalanceCache(ctx, p.Order.UserID)
	s.invalidateRefundSubscription(p)
	return &RefundResult{Success: false, Warning: "gateway refund failed: " + truncateErrNote(gErr)}, nil
}

func (s *PaymentService) markOrderRefundPendingForAttempt(ctx context.Context, orderID int64, attempt *RefundAttempt) error {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin pending mark: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txCtx := dbent.NewTxContext(ctx, tx)
	if _, err := tx.PaymentOrder.Update().Where(paymentorder.IDEQ(orderID), paymentorder.StatusEQ(OrderStatusRefunding)).
		SetStatus(OrderStatusRefundPending).Save(txCtx); err != nil {
		return err
	}
	if err := s.refundAttempts.WriteAttemptAudit(txCtx, attempt.ID, orderID, "REFUND_PENDING",
		fmt.Sprintf(`{"balanceHeld":%v,"attempt":%d}`, attempt.BalanceDeducted, attempt.AttemptNo), "system"); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PaymentService) deductSubscriptionDays(ctx context.Context, p *RefundPlan) error {
	if p.SubscriptionID > 0 && p.SubDaysToDeduct > 0 {
		_, err := s.subscriptionSvc.ExtendSubscription(ctx, p.SubscriptionID, -p.SubDaysToDeduct)
		if err != nil {
			if errors.Is(err, ErrAdjustWouldExpire) {
				return s.subscriptionSvc.RevokeSubscription(ctx, p.SubscriptionID)
			}
			return fmt.Errorf("deduct subscription days: %w", err)
		}
	}
	return nil
}

func truncateErrNote(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > 500 {
		msg = msg[:500]
	}
	return msg
}

// recoverRefundAttempt converges an order with an open attempt, from either
// REFUND_PENDING or a stuck REFUNDING. Rule set (audit §6 follow-up):
//   - query-capable channels: ALWAYS query first, even in 'deducted';
//   - query answers "not found" while still 'deducted': the channel never got
//     the call -> re-issue with the SAME stable RefundNo (channel dedupes);
//   - explicit channel success/failure: settle via attempt CAS (one-time);
//   - any remaining ambiguity: keep state, ask for a later retry — never
//     auto-return balance on a guess.
func (s *PaymentService) recoverRefundAttempt(ctx context.Context, o *dbent.PaymentOrder, open *RefundAttempt) (*RefundResult, error) {
	p, err := s.refundAttemptFinalizePlan(o, open)
	if err != nil {
		return nil, err
	}

	prov, err := s.getRefundProvider(ctx, o)
	if err != nil {
		return nil, fmt.Errorf("get refund provider: %w", err)
	}
	queryProv, queryable := prov.(payment.RefundQueryProvider)

	if !queryable {
		return &RefundResult{Success: false, Warning: "refund query unavailable; verify original attempt manually before any re-issue"}, nil
	}
	if queryable {
		resp, qErr := queryProv.QueryRefund(ctx, payment.RefundQueryRequest{
			TradeNo:  o.PaymentTradeNo,
			OrderID:  o.OutTradeNo,
			RefundID: open.ProviderRefundID,
			RefundNo: open.RefundRequestNo,
			Amount:   open.GatewayAmount,
		})
		if qErr == nil && resp != nil {
			if open.RefundRequestNo == "" || resp.RefundNo != open.RefundRequestNo || (open.ProviderRefundID != "" && resp.RefundID != open.ProviderRefundID) {
				return &RefundResult{Success: false, Warning: "refund identity mismatch; balance held, verify attempt manually"}, nil
			}
			switch strings.TrimSpace(resp.Status) {
			case payment.ProviderStatusSuccess, payment.ProviderStatusRefunded:
				return s.settleAttemptSucceeded(ctx, p, open, resp)
			case payment.ProviderStatusPending:
				return &RefundResult{Success: false, Pending: true, Warning: "gateway refund still pending confirmation"}, nil
			case payment.ProviderStatusFailed:
				return s.settleAttemptFailed(ctx, p, open, errRefundProviderFailed)
			default:
				return &RefundResult{Success: false, Warning: "refund status unknown; balance held, retry recovery later"}, nil
			}
		}
		if !channelRefundNotFound(qErr) || open.Status != "deducted" {
			// query failed for transport reasons or the attempt already recorded a
			// channel-side call: outcome stays unknown, caller retries recovery.
			return &RefundResult{Success: false, Warning: "refund status unknown; query inconclusive, retry recovery later"}, nil
		}
		// else fall through to safe re-issue below.
	}

	if open.Status != "deducted" {
		return &RefundResult{Success: false, Warning: "refund awaiting confirmation; no re-issue without query support"}, nil
	}
	resp, gErr := s.gwRefund(ctx, p)
	if gErr != nil {
		if classifyGatewayRefundError(gErr) {
			return s.settleAttemptFailed(ctx, p, open, gErr)
		}
		if _, mErr := s.refundAttempts.MarkUnknownPending(ctx, open.ID); mErr != nil {
			slog.Error("recover re-issue unknown but mark pending failed", "attempt_id", open.ID, "error", mErr)
		}
		return &RefundResult{Success: false, Warning: "refund result unknown; retry recovery later"}, nil
	}
	switch strings.TrimSpace(resp.Status) {
	case payment.ProviderStatusSuccess, payment.ProviderStatusRefunded:
		return s.settleAttemptSucceeded(ctx, p, open, resp)
	case payment.ProviderStatusPending:
		if _, mErr := s.refundAttempts.MarkGatewayPending(ctx, open.ID, resp.RefundID, "awaiting gateway confirmation"); mErr != nil {
			return nil, mErr
		}
		if pErr := s.markOrderRefundPendingForAttempt(ctx, o.ID, open); pErr != nil {
			return nil, pErr
		}
		return &RefundResult{Success: false, Pending: true, Warning: "gateway refund pending confirmation"}, nil
	default:
		if _, mErr := s.refundAttempts.MarkUnknownPending(ctx, open.ID); mErr != nil {
			slog.Error("recover unknown status mark pending failed", "attempt_id", open.ID, "error", mErr)
		}
		return &RefundResult{Success: false, Warning: "refund result unknown; retry recovery later"}, nil
	}
}

func channelRefundNotFound(err error) bool {
	return errors.Is(err, payment.ErrRefundNotFound)
}

// Recovery uses the immutable attempt snapshot, not order fields that may not
// have been populated before a crash (or amounts from a different currency).
func (s *PaymentService) refundAttemptFinalizePlan(o *dbent.PaymentOrder, attempt *RefundAttempt) (*RefundPlan, error) {
	amount, err := strconv.ParseFloat(attempt.GatewayAmount, 64)
	if err != nil || math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
		return nil, fmt.Errorf("invalid persisted gateway amount for refund attempt %d", attempt.ID)
	}
	p := s.refundFinalizePlan(o)
	p.RefundAmount = attempt.RefundAmount
	p.GatewayAmount = amount
	p.Reason = attempt.Reason
	p.Attempt = attempt
	p.DeductionType = attempt.DeductionType
	p.SubscriptionID = attempt.SubscriptionID
	p.SubDaysToDeduct = attempt.SubDaysToDeduct
	p.BalanceToDeduct = attempt.BalanceDeducted
	p.deductionHeld = true
	return p, nil
}
