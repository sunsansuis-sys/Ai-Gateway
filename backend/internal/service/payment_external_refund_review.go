package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

// Concurrent operators can share a clock tick. Use a 32-character suffix
// within action VARCHAR(50). Event CAS, not this audit key, guards settlement.
func externalAuditAction(prefix string) string {
	return prefix + strings.ReplaceAll(uuid.NewString(), "-", "")
}

type ExternalRefundEvent struct {
	ID          int64     `json:"id"`
	ProviderKey string    `json:"provider_key"`
	InstanceID  string    `json:"instance_id"`
	RefundNo    string    `json:"refund_no"`
	OrderID     int64     `json:"order_id"`
	TradeNo     string    `json:"trade_no"`
	Amount      float64   `json:"amount"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason"`
	CreatedAt   time.Time `json:"created_at"`
}

const externalEventColumns = `id,provider_key,instance_id,refund_no,COALESCE(order_id,0),trade_no,amount,status,reason,created_at`

type ExternalRefundAttemptEvidence struct {
	ID            int64   `json:"id"`
	RefundNo      string  `json:"refund_no"`
	Status        string  `json:"status"`
	Amount        float64 `json:"amount"`
	GatewayAmount string  `json:"gateway_amount"`
}
type ExternalRefundRebateEvidence struct {
	ID           int64   `json:"id"`
	UserID       int64   `json:"user_id"`
	Amount       float64 `json:"amount"`
	ClawedAmount float64 `json:"clawed_amount"`
}

func (s *PaymentService) ExternalRefundEvidence(ctx context.Context, orderID int64) ([]ExternalRefundAttemptEvidence, []ExternalRefundRebateEvidence, error) {
	attempts := make([]ExternalRefundAttemptEvidence, 0)
	rebates := make([]ExternalRefundRebateEvidence, 0)
	rows, err := s.entClient.QueryContext(ctx, `SELECT id,refund_request_no,status,refund_amount,gateway_amount FROM payment_refund_attempts WHERE order_id=$1 ORDER BY id`, orderID)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var a ExternalRefundAttemptEvidence
		if err = rows.Scan(&a.ID, &a.RefundNo, &a.Status, &a.Amount, &a.GatewayAmount); err != nil {
			rows.Close()
			return nil, nil, err
		}
		attempts = append(attempts, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	rows, err = s.entClient.QueryContext(ctx, `SELECT id,user_id,amount,clawed_amount FROM user_affiliate_ledger WHERE source_order_id=$1 AND action='accrue' ORDER BY id`, orderID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r ExternalRefundRebateEvidence
		if err = rows.Scan(&r.ID, &r.UserID, &r.Amount, &r.ClawedAmount); err != nil {
			return nil, nil, err
		}
		rebates = append(rebates, r)
	}
	return attempts, rebates, rows.Err()
}

func (s *PaymentService) ListExternalRefundEvents(ctx context.Context, status string, orderID int64, page, size int) ([]ExternalRefundEvent, int64, error) {
	if status != "" && status != "review" && status != "applied" && status != "linked" {
		return nil, 0, infraerrors.BadRequest("INVALID_STATUS", "Invalid external refund status")
	}
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 20
	}
	where := ` WHERE ($1='' OR status=$1) AND ($2=0 OR order_id=$2)`
	rows, err := s.entClient.QueryContext(ctx, `SELECT COUNT(*) FROM external_refund_events`+where, status, orderID)
	if err != nil {
		return nil, 0, err
	}
	var total int64
	if rows.Next() {
		err = rows.Scan(&total)
	}
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	rows, err = s.entClient.QueryContext(ctx, `SELECT `+externalEventColumns+` FROM external_refund_events`+where+` ORDER BY id DESC LIMIT $3 OFFSET $4`, status, orderID, size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	events := make([]ExternalRefundEvent, 0)
	for rows.Next() {
		var e ExternalRefundEvent
		if err = rows.Scan(&e.ID, &e.ProviderKey, &e.InstanceID, &e.RefundNo, &e.OrderID, &e.TradeNo, &e.Amount, &e.Status, &e.Reason, &e.CreatedAt); err != nil {
			return nil, 0, err
		}
		events = append(events, e)
	}
	return events, total, rows.Err()
}

func (s *PaymentService) GetExternalRefundEvent(ctx context.Context, id int64) (*ExternalRefundEvent, error) {
	rows, err := s.entClient.QueryContext(ctx, `SELECT `+externalEventColumns+` FROM external_refund_events WHERE id=$1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return nil, rows.Err()
		}
		return nil, infraerrors.NotFound("EXTERNAL_REFUND_NOT_FOUND", "External refund event not found")
	}
	e := &ExternalRefundEvent{}
	err = rows.Scan(&e.ID, &e.ProviderKey, &e.InstanceID, &e.RefundNo, &e.OrderID, &e.TradeNo, &e.Amount, &e.Status, &e.Reason, &e.CreatedAt)
	return e, err
}

// Notes never change financial state. Recheck only queries the original account/refund;
// it cannot issue a new refund or accept operator-supplied amounts/identifiers.
func (s *PaymentService) ReviewExternalRefund(ctx context.Context, id, actor int64, action, note string) (*ExternalRefundEvent, error) {
	note = strings.TrimSpace(note)
	if actor <= 0 || note == "" || utf8.RuneCountInString(note) > 1000 || (action != "note" && action != "recheck") {
		return nil, infraerrors.BadRequest("INVALID_REVIEW", "A review action and a note of 1–1000 characters are required")
	}
	e, err := s.GetExternalRefundEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	if e.OrderID <= 0 {
		return nil, infraerrors.Conflict("EXTERNAL_REFUND_UNBOUND", "Event has no bound order; offline reconciliation required")
	}
	operator := "admin:" + strconv.FormatInt(actor, 10)
	// Persist who requested the check even when the provider is unavailable.
	_, err = s.entClient.PaymentAuditLog.Create().SetOrderID(strconv.FormatInt(e.OrderID, 10)).SetAction(externalAuditAction("EXTERNAL_REVIEW_")).SetOperator(operator).SetDetail(fmt.Sprintf("event=%d action=%s note=%s", id, action, note)).Save(ctx)
	if err != nil {
		return nil, err
	}
	if action == "note" || e.Status != "review" {
		return e, nil
	}
	if strings.HasPrefix(e.RefundNo, "notice:") || e.Amount <= 0 {
		return nil, infraerrors.Conflict("EXTERNAL_REFUND_IDENTITY_REQUIRED", "Exact refund identity or amount is missing; note saved, offline reconciliation required")
	}
	order, err := s.entClient.PaymentOrder.Get(ctx, e.OrderID)
	if err != nil {
		return nil, err
	}
	n := &payment.PaymentNotification{OrderID: order.OutTradeNo, TradeNo: e.TradeNo, Amount: e.Amount, ExternalRefund: &payment.ExternalRefundNotification{InstanceID: e.InstanceID, RefundNo: e.RefundNo, Currency: PaymentOrderCurrency(order)}}
	if err = s.handleExternalRefundReview(ctx, n, e.ProviderKey, e.ID, operator); err != nil {
		return nil, err
	}
	return s.GetExternalRefundEvent(ctx, id)
}

func (s *PaymentService) linkExternalRefundAttempt(ctx context.Context, id, orderID int64, operator string) error {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE external_refund_events SET status='linked',reason='linked to succeeded local refund attempt; no additional accounting' WHERE id=$1 AND order_id=$2 AND status='review'`, id, orderID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count > 0 {
		_, err = tx.PaymentAuditLog.Create().SetOrderID(strconv.FormatInt(orderID, 10)).SetAction(externalAuditAction("EXTERNAL_LINK_")).SetOperator(operator).SetDetail(fmt.Sprintf("event=%d linked to existing successful local attempt", id)).Save(ctx)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
