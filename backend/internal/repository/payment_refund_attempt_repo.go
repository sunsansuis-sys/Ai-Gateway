package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// paymentRefundAttemptRepository implements service.PaymentRefundAttemptRepository
// (crash-recoverable refund state machine, migrations/254) with raw SQL over the
// shared ent client; transaction-aware via dbent.TxFromContext.
type paymentRefundAttemptRepository struct {
	client *dbent.Client
}

func NewPaymentRefundAttemptRepository(client *dbent.Client) service.PaymentRefundAttemptRepository {
	return &paymentRefundAttemptRepository{client: client}
}

type attemptExecer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (r *paymentRefundAttemptRepository) execer(ctx context.Context) attemptExecer {
	if tx := dbent.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	return r.client
}

const refundAttemptColumns = `id, order_id, attempt_no, status, refund_amount, gateway_amount, reason,
       deduction_type, subscription_id, sub_days_to_deduct, balance_deducted,
       refund_request_no, provider_refund_id, error_note`

func scanRefundAttempt(row interface{ Scan(...any) error }) (*service.RefundAttempt, error) {
	a := &service.RefundAttempt{}
	if err := row.Scan(&a.ID, &a.OrderID, &a.AttemptNo, &a.Status, &a.RefundAmount, &a.GatewayAmount,
		&a.Reason, &a.DeductionType, &a.SubscriptionID, &a.SubDaysToDeduct, &a.BalanceDeducted,
		&a.RefundRequestNo, &a.ProviderRefundID, &a.ErrorNote); err != nil {
		return nil, err
	}
	return a, nil
}

func (r *paymentRefundAttemptRepository) CreateClaimedAttempt(ctx context.Context, orderID int64, refundAmount float64,
	gatewayAmount, reason, deductionType string, subscriptionID int64, subDays int, balanceDeducted float64) (*service.RefundAttempt, error) {
	db := r.execer(ctx)
	now := time.Now()
	rows, err := db.QueryContext(ctx, `
INSERT INTO payment_refund_attempts
    (order_id, attempt_no, status, refund_amount, gateway_amount, reason, deduction_type,
     subscription_id, sub_days_to_deduct, balance_deducted, refund_request_no, created_at, updated_at)
VALUES ($1,
        COALESCE((SELECT MAX(attempt_no) FROM payment_refund_attempts WHERE order_id = $1), 0) + 1,
        'deducted', $2, $3, $4, $5, $6, $7, $8, '', $9, $9)
RETURNING `+refundAttemptColumns,
		orderID, refundAmount, gatewayAmount, reason, deductionType, subscriptionID, subDays, balanceDeducted, now)
	if err != nil {
		return nil, fmt.Errorf("create refund attempt: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("create refund attempt: no row returned")
	}
	attempt, err := scanRefundAttempt(rows)
	if err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	stamp := fmt.Sprintf("sub2-rfa-%d", attempt.ID)
	if _, err := db.ExecContext(ctx,
		"UPDATE payment_refund_attempts SET refund_request_no = $1, updated_at = $2 WHERE id = $3",
		stamp, time.Now(), attempt.ID); err != nil {
		return nil, fmt.Errorf("stamp refund_request_no: %w", err)
	}
	attempt.RefundRequestNo = stamp
	return attempt, nil
}

func (r *paymentRefundAttemptRepository) GetOpenAttempt(ctx context.Context, orderID int64) (*service.RefundAttempt, error) {
	rows, err := r.execer(ctx).QueryContext(ctx, `SELECT `+refundAttemptColumns+`
FROM payment_refund_attempts
WHERE order_id = $1 AND status IN ('deducted', 'gateway_pending')
ORDER BY attempt_no DESC LIMIT 1 FOR UPDATE`, orderID)
	if err != nil {
		return nil, fmt.Errorf("load open refund attempt: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return scanRefundAttempt(rows)
}

func (r *paymentRefundAttemptRepository) GetAttempt(ctx context.Context, attemptID int64) (*service.RefundAttempt, error) {
	rows, err := r.execer(ctx).QueryContext(ctx,
		`SELECT `+refundAttemptColumns+` FROM payment_refund_attempts WHERE id = $1`, attemptID)
	if err != nil {
		return nil, fmt.Errorf("load refund attempt: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, sql.ErrNoRows
	}
	return scanRefundAttempt(rows)
}

func (r *paymentRefundAttemptRepository) transition(ctx context.Context, id int64, from, to, providerID, note string) (bool, error) {
	res, err := r.execer(ctx).ExecContext(ctx, `
UPDATE payment_refund_attempts
SET status = $2,
    provider_refund_id = CASE WHEN $3 <> '' THEN $3 ELSE provider_refund_id END,
    error_note = CASE WHEN $4 <> '' THEN $4 ELSE error_note END,
    updated_at = $5
WHERE id = $1 AND status = $6`, id, to, providerID, note, time.Now(), from)
	if err != nil {
		return false, fmt.Errorf("transition refund attempt: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (r *paymentRefundAttemptRepository) MarkGatewayPending(ctx context.Context, id int64, providerID, note string) (bool, error) {
	return r.transition(ctx, id, "deducted", "gateway_pending", providerID, note)
}

func (r *paymentRefundAttemptRepository) MarkUnknownPending(ctx context.Context, id int64) (bool, error) {
	return r.transition(ctx, id, "deducted", "gateway_pending", "", "result unknown: channel call did not return a decisive response")
}

func (r *paymentRefundAttemptRepository) MarkSucceeded(ctx context.Context, id int64, providerID string) (bool, error) {
	applied, err := r.transition(ctx, id, "deducted", "succeeded", providerID, "")
	if err != nil || applied {
		return applied, err
	}
	return r.transition(ctx, id, "gateway_pending", "succeeded", providerID, "")
}

func (r *paymentRefundAttemptRepository) MarkFailed(ctx context.Context, id int64, note string) (bool, error) {
	applied, err := r.transition(ctx, id, "deducted", "failed", "", note)
	if err != nil || applied {
		return applied, err
	}
	return r.transition(ctx, id, "gateway_pending", "failed", "", note)
}

func (r *paymentRefundAttemptRepository) WriteAttemptAudit(ctx context.Context, attemptID, orderID int64, action, detail, operator string) error {
	_, err := r.execer(ctx).ExecContext(ctx, `
INSERT INTO payment_audit_logs (order_id, action, detail, operator, created_at, refund_attempt_id)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (refund_attempt_id, action) WHERE refund_attempt_id IS NOT NULL DO NOTHING`,
		fmt.Sprintf("%d", orderID), action, detail, operator, time.Now(), attemptID)
	if err != nil {
		return fmt.Errorf("write attempt audit: %w", err)
	}
	return nil
}
