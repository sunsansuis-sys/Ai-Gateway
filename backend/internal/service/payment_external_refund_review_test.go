//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/stretchr/testify/require"
)

func TestExternalRefundManualReview(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createCompletedRefundableOrderForTest(t, ctx, client, "manual-external")
	order, err := client.PaymentOrder.UpdateOneID(order.ID).SetAmount(100).SetPayAmount(100).Save(ctx)
	require.NoError(t, err)
	for _, q := range []string{
		`CREATE TABLE external_refund_events(id INTEGER PRIMARY KEY,provider_key TEXT,instance_id TEXT,refund_no TEXT,order_id INTEGER,trade_no TEXT,amount REAL,status TEXT,reason TEXT,created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,UNIQUE(provider_key,instance_id,refund_no))`,
		`CREATE TABLE payment_refund_attempts(order_id INTEGER,refund_request_no TEXT,status TEXT,refund_amount REAL)`,
	} {
		_, err = client.ExecContext(ctx, q)
		require.NoError(t, err)
	}
	prov := &recoverySafetyProvider{status: payment.ProviderStatusSuccess}
	restore := replacePaymentProviderFactoryForTest(t, prov)
	defer restore()
	aff := &externalRefundAffiliate{}
	svc := &PaymentService{entClient: client, loadBalancer: &captureLoadBalancer{}, affiliateService: NewAffiliateService(aff, nil, nil, nil)}
	insert := func(id int, refund string, amount float64) {
		_, err := client.ExecContext(ctx, `INSERT INTO external_refund_events(id,provider_key,instance_id,refund_no,order_id,trade_no,amount,status,reason) VALUES($1,$2,$3,$4,$5,$6,$7,'review','manual review')`, id, payment.TypeStripe, *order.ProviderInstanceID, refund, order.ID, order.PaymentTradeNo, amount)
		require.NoError(t, err)
	}
	insert(1, "manual-1", 20)
	_, err = svc.ReviewExternalRefund(ctx, 1, 1, "recheck", "")
	require.Error(t, err)
	_, err = svc.ReviewExternalRefund(ctx, 1, 0, "recheck", "test")
	require.Error(t, err)
	event, err := svc.ReviewExternalRefund(ctx, 1, 1, "note", "verified merchant reference")
	require.NoError(t, err)
	require.Equal(t, "review", event.Status)
	require.Empty(t, aff.targets)
	event, err = svc.ReviewExternalRefund(ctx, 1, 1, "recheck", "checked order and refund")
	require.NoError(t, err)
	require.Equal(t, "applied", event.Status)
	_, err = svc.ReviewExternalRefund(ctx, 1, 1, "recheck", "repeat click")
	require.NoError(t, err)
	require.Equal(t, []float64{20}, aff.targets)
	insert(2, "manual-2", 10)
	aff.fail = true
	_, err = svc.ReviewExternalRefund(ctx, 2, 1, "recheck", "retryable failure")
	require.Error(t, err)
	event, err = svc.GetExternalRefundEvent(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, "review", event.Status)
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 20.0, fresh.RefundAmount)
	aff.fail = false
	event, err = svc.ReviewExternalRefund(ctx, 2, 1, "recheck", "retry after recovery")
	require.NoError(t, err)
	require.Equal(t, "applied", event.Status)
	insert(3, "notice:unidentified", 20)
	_, err = svc.ReviewExternalRefund(ctx, 3, 1, "recheck", "missing identity")
	require.Error(t, err)
	insert(4, "too-much", 100)
	event, err = svc.ReviewExternalRefund(ctx, 4, 1, "recheck", "cumulative conflict")
	require.NoError(t, err)
	require.Equal(t, "review", event.Status)
	require.Contains(t, event.Reason, "exceeds")
	list, total, err := svc.ListExternalRefundEvents(ctx, "review", order.ID, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, list, 1)
	_, _, err = svc.ListExternalRefundEvents(ctx, "bad", 0, 1, 20)
	require.Error(t, err)
	_, err = svc.GetExternalRefundEvent(ctx, 99999)
	require.Error(t, err)
	logs, err := svc.GetOrderAuditLogs(ctx, order.ID)
	require.NoError(t, err)
	require.NotEmpty(t, logs)
	found := false
	for _, log := range logs {
		if log.Operator == "admin:1" {
			found = true
		}
	}
	require.True(t, found)
	// Linking a successful local attempt never adds a second refund or clawback.
	_, err = client.ExecContext(ctx, `INSERT INTO payment_refund_attempts(order_id,refund_request_no,status,refund_amount) VALUES($1,'local-existing','succeeded',20)`, order.ID)
	require.NoError(t, err)
	_, err = client.PaymentOrder.UpdateOneID(order.ID).SetRefundAmount(50).Save(ctx)
	require.NoError(t, err)
	insert(5, "local-existing", 20)
	event, err = svc.ReviewExternalRefund(ctx, 5, 1, "recheck", "same local successful attempt")
	require.NoError(t, err)
	require.Equal(t, "linked", event.Status)
	require.Equal(t, []float64{20, 30}, aff.targets)
	_, err = client.ExecContext(ctx, `INSERT INTO payment_refund_attempts(order_id,refund_request_no,status,refund_amount) VALUES($1,'local-mismatch','succeeded',10)`, order.ID)
	require.NoError(t, err)
	insert(6, "local-mismatch", 11)
	_, err = svc.ReviewExternalRefund(ctx, 6, 1, "recheck", "reject mismatched amount")
	require.ErrorContains(t, err, "amount mismatch")
}
