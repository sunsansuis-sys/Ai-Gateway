package service

import (
	"context"
	"encoding/json"
	"fmt"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"time"
)

type refundSubscriptionState struct {
	Expires time.Time
	Status  string
	Deleted *time.Time
}
type refundSubscriptionSnapshot struct{ Before, After refundSubscriptionState }

func priorSuccessfulRefund(o *dbent.PaymentOrder) float64 {
	if o.RefundAt != nil {
		return o.RefundAmount
	}
	return 0
}
func readRefundSubscription(ctx context.Context, tx *dbent.Tx, id int64, lock bool) (*refundSubscriptionState, error) {
	if lock {
		if _, err := tx.ExecContext(ctx, "UPDATE user_subscriptions SET id=id WHERE id=$1", id); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT expires_at,status,deleted_at FROM user_subscriptions WHERE id=$1", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, fmt.Errorf("subscription %d missing", id)
	}
	state := &refundSubscriptionState{}
	err = rows.Scan(&state.Expires, &state.Status, &state.Deleted)
	return state, err
}
func restoreRefundSubscription(ctx context.Context, tx *dbent.Tx, attemptID, subID int64) error {
	rows, err := tx.QueryContext(ctx, "SELECT detail FROM payment_audit_logs WHERE refund_attempt_id=$1 AND action='SUBSCRIPTION_REFUND_SNAPSHOT'", attemptID)
	if err != nil {
		return err
	}
	if !rows.Next() {
		rows.Close()
		return fmt.Errorf("refund subscription snapshot missing; manual reconciliation required")
	}
	var raw string
	err = rows.Scan(&raw)
	rows.Close()
	if err != nil {
		return err
	}
	var snapshot refundSubscriptionSnapshot
	if err = json.Unmarshal([]byte(raw), &snapshot); err != nil {
		return err
	}
	current, err := readRefundSubscription(ctx, tx, subID, true)
	if err != nil {
		return err
	}
	if !sameRefundSubscription(*current, snapshot.After) {
		return fmt.Errorf("subscription changed after refund deduction; manual reconciliation required")
	}
	if snapshot.Before.Expires.IsZero() || snapshot.Before.Status == "" {
		return fmt.Errorf("invalid refund subscription snapshot")
	}
	_, err = tx.ExecContext(ctx, "UPDATE user_subscriptions SET expires_at=$1,status=$2,deleted_at=$3,updated_at=$4 WHERE id=$5", snapshot.Before.Expires, snapshot.Before.Status, snapshot.Before.Deleted, time.Now(), subID)
	return err
}
func sameRefundSubscription(a, b refundSubscriptionState) bool {
	if !a.Expires.Equal(b.Expires) || a.Status != b.Status {
		return false
	}
	if a.Deleted == nil || b.Deleted == nil {
		return a.Deleted == nil && b.Deleted == nil
	}
	return a.Deleted.Equal(*b.Deleted)
}
func (s *PaymentService) invalidateRefundSubscription(p *RefundPlan) {
	if s.subscriptionSvc != nil && p.SubscriptionID > 0 && p.Order.SubscriptionGroupID != nil {
		_ = s.subscriptionSvc.invalidateSubscriptionCaches(p.Order.UserID, *p.Order.SubscriptionGroupID)
	}
}
