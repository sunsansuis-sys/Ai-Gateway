//go:build unit

package service

import (
	"context"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/stretchr/testify/require"
	"testing"
)

type externalRefundAffiliate struct {
	AffiliateRepository
	targets []float64
	fail    bool
}

func (a *externalRefundAffiliate) ClawbackRebateForRefund(_ context.Context, _ int64, amount, _ float64) (float64, []int64, error) {
	if a.fail {
		return 0, nil, fmt.Errorf("injected clawback failure")
	}
	a.targets = append(a.targets, amount)
	return 0, nil, nil
}
func TestExternalRefundConvertedCumulativeAndReplay(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createCompletedRefundableOrderForTest(t, ctx, client, "external-fraction")
	order, err := client.PaymentOrder.UpdateOneID(order.ID).SetAmount(100).SetPayAmount(300).Save(ctx)
	require.NoError(t, err)
	for _, q := range []string{`CREATE TABLE external_refund_events(id INTEGER PRIMARY KEY,provider_key TEXT,instance_id TEXT,refund_no TEXT,order_id INTEGER,trade_no TEXT,amount REAL,status TEXT,reason TEXT,UNIQUE(provider_key,instance_id,refund_no))`, `CREATE TABLE payment_refund_attempts(order_id INTEGER,refund_request_no TEXT,status TEXT,refund_amount REAL)`} {
		_, err = client.ExecContext(ctx, q)
		require.NoError(t, err)
	}
	restore := replacePaymentProviderFactoryForTest(t, &recoverySafetyProvider{status: payment.ProviderStatusSuccess})
	defer restore()
	aff := &externalRefundAffiliate{}
	svc := &PaymentService{entClient: client, loadBalancer: &captureLoadBalancer{}, affiliateService: NewAffiliateService(aff, nil, nil, nil)}
	for i, want := range []float64{33.33, 66.67, 100} {
		n := &payment.PaymentNotification{TradeNo: order.PaymentTradeNo, OrderID: order.OutTradeNo, Amount: 100, ExternalRefund: &payment.ExternalRefundNotification{InstanceID: *order.ProviderInstanceID, RefundNo: fmt.Sprintf("third-%d", i), Currency: PaymentOrderCurrency(order)}}
		require.NoError(t, svc.handleExternalRefund(ctx, n, payment.TypeStripe))
		require.NoError(t, svc.handleExternalRefund(ctx, n, payment.TypeStripe))
		fresh, err := client.PaymentOrder.Get(ctx, order.ID)
		require.NoError(t, err)
		require.Equal(t, want, fresh.RefundAmount)
		require.Len(t, aff.targets, i+1)
		require.Equal(t, want, aff.targets[i])
	}
	for _, v := range []float64{0.01, 299.99, 300.01} {
		_, reason := externalRefundTarget(order, 0, 0, v)
		require.NotEmpty(t, reason)
	}
}

func TestExternalRefundDuplicateAndCumulative(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createCompletedRefundableOrderForTest(t, ctx, client, "external-refund")
	order, err := client.PaymentOrder.UpdateOneID(order.ID).SetAmount(100).SetPayAmount(100).Save(ctx)
	require.NoError(t, err)
	for _, q := range []string{`CREATE TABLE external_refund_events(id INTEGER PRIMARY KEY,provider_key TEXT,instance_id TEXT,refund_no TEXT,order_id INTEGER,trade_no TEXT,amount REAL,status TEXT,reason TEXT,UNIQUE(provider_key,instance_id,refund_no))`, `CREATE TABLE payment_refund_attempts(order_id INTEGER,refund_request_no TEXT,status TEXT,refund_amount REAL)`} {
		_, err := client.ExecContext(ctx, q)
		require.NoError(t, err)
	}
	prov := &recoverySafetyProvider{status: payment.ProviderStatusSuccess}
	restore := replacePaymentProviderFactoryForTest(t, prov)
	defer restore()
	aff := &externalRefundAffiliate{}
	svc := &PaymentService{entClient: client, loadBalancer: &captureLoadBalancer{}, affiliateService: NewAffiliateService(aff, nil, nil, nil)}
	require.NotNil(t, order.ProviderInstanceID)
	n := &payment.PaymentNotification{TradeNo: order.PaymentTradeNo, OrderID: order.OutTradeNo, Amount: 20, ExternalRefund: &payment.ExternalRefundNotification{InstanceID: *order.ProviderInstanceID, RefundNo: "external-1", Currency: PaymentOrderCurrency(order)}}
	require.NoError(t, svc.handleExternalRefund(ctx, n, payment.TypeStripe))
	require.NoError(t, svc.handleExternalRefund(ctx, n, payment.TypeStripe))
	n.ExternalRefund.RefundNo = "external-2"
	n.Amount = 30
	require.NoError(t, svc.handleExternalRefund(ctx, n, payment.TypeStripe))
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 50.0, fresh.RefundAmount)
	require.Equal(t, []float64{20, 50}, aff.targets)
	aff.fail = true
	n.ExternalRefund.RefundNo = "external-failure"
	n.Amount = 10
	require.ErrorContains(t, svc.handleExternalRefund(ctx, n, payment.TypeStripe), "injected clawback failure")
	fresh, err = client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 50.0, fresh.RefundAmount)
	aff.fail = false
	require.NoError(t, svc.handleExternalRefund(ctx, n, payment.TypeStripe))
	fresh, err = client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 60.0, fresh.RefundAmount)
	n.TradeNo = "wrong"
	require.Error(t, svc.handleExternalRefund(ctx, n, payment.TypeStripe))
}
