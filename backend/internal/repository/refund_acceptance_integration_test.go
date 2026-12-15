//go:build integration

package repository

import (
	"context"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Exercise the actual service and real attempt repository. An empty trade ID
// selects the existing local-only path; this does not validate a payment channel.
func TestRefundAcceptanceContinuationAndStalePlan(t *testing.T) {
	ctx := context.Background()
	client := integrationEntClient
	order := mustCreateAttemptOrder(t, ctx, client, "accept-continuation")
	order, err := client.PaymentOrder.UpdateOneID(order.ID).SetPaymentTradeNo("").Save(ctx)
	require.NoError(t, err)
	svc := service.NewPaymentService(client, nil, nil, nil, nil, nil, nil, nil, nil)
	svc.SetRefundAttemptStore(NewPaymentRefundAttemptRepository(client))
	stale := &service.RefundPlan{Order: order, OrderID: order.ID, RefundAmount: 30, GatewayAmount: 30, DeductionType: payment.DeductionTypeNone}
	for _, amount := range []float64{30, 20, 50} {
		current, err := client.PaymentOrder.Get(ctx, order.ID)
		require.NoError(t, err)
		result, err := svc.ExecuteRefund(ctx, &service.RefundPlan{Order: current, OrderID: order.ID, RefundAmount: amount, GatewayAmount: amount, DeductionType: payment.DeductionTypeNone})
		require.NoError(t, err)
		require.True(t, result.Success)
		if amount == 30 {
			_, err = svc.ExecuteRefund(ctx, stale)
			require.Error(t, err)
		}
	}
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 100.0, fresh.RefundAmount)
	require.Equal(t, service.OrderStatusRefunded, fresh.Status)
	var total float64
	var count int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT sum(refund_amount),count(*) FROM payment_refund_attempts WHERE order_id=$1 AND status='succeeded'", order.ID).Scan(&total, &count))
	require.Equal(t, 100.0, total)
	require.Equal(t, 3, count)
}
func TestRefundAcceptanceSuccessAuditFailureRollsBackTerminal(t *testing.T) {
	ctx := context.Background()
	client := integrationEntClient
	order := mustCreateAttemptOrder(t, ctx, client, "accept-rollback")
	order, err := client.PaymentOrder.UpdateOneID(order.ID).SetPaymentTradeNo("").Save(ctx)
	require.NoError(t, err)
	// A transaction-local failure after MarkSucceeded must roll back that CAS.
	_, err = integrationDB.ExecContext(ctx, `CREATE FUNCTION refund_acceptance_reject_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.action='REFUND_SUCCESS' THEN RAISE EXCEPTION 'injected audit failure'; END IF; RETURN NEW; END $$`)
	require.NoError(t, err)
	defer integrationDB.ExecContext(ctx, "DROP FUNCTION refund_acceptance_reject_audit() CASCADE")
	_, err = integrationDB.ExecContext(ctx, `CREATE TRIGGER refund_acceptance_reject BEFORE INSERT ON payment_audit_logs FOR EACH ROW EXECUTE FUNCTION refund_acceptance_reject_audit()`)
	require.NoError(t, err)
	svc := service.NewPaymentService(client, nil, nil, nil, nil, nil, nil, nil, nil)
	store := NewPaymentRefundAttemptRepository(client)
	svc.SetRefundAttemptStore(store)
	_, err = svc.ExecuteRefund(ctx, &service.RefundPlan{Order: order, OrderID: order.ID, RefundAmount: 20, GatewayAmount: 20, DeductionType: payment.DeductionTypeNone})
	require.ErrorContains(t, err, "injected audit failure")
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusRefunding, fresh.Status)
	require.Zero(t, fresh.RefundAmount)
	open, err := store.GetOpenAttempt(ctx, order.ID)
	require.NoError(t, err)
	require.NotNil(t, open)
	require.Equal(t, "deducted", open.Status)
}

type refundAcceptanceBalancer struct {
	payment.LoadBalancer
	base string
}

func (b *refundAcceptanceBalancer) GetInstanceConfig(context.Context, int64) (map[string]string, error) {
	return map[string]string{"clientId": "test", "apiKey": "test", "webhookSecret": "test", "apiBase": b.base, "currency": "USD"}, nil
}
func TestRefundAcceptancePendingFailureReturnsOnceAndRetry(t *testing.T) {
	ctx := context.Background()
	client := integrationEntClient
	order := mustCreateAttemptOrder(t, ctx, client, "pending-failure")
	inst, err := client.PaymentProviderInstance.Create().SetProviderKey("airwallex").SetName("local-refund-fixture").SetConfig("{}").SetRefundEnabled(true).Save(ctx)
	require.NoError(t, err)
	order, err = client.PaymentOrder.UpdateOneID(order.ID).SetProviderInstanceID(strconv.FormatInt(inst.ID, 10)).SetProviderKey("airwallex").SetPaymentType("airwallex").SetPaymentTradeNo("pi_fixture").SetRefundAmount(30).SetRefundAt(time.Now()).SetStatus(service.OrderStatusRefundPending).Save(ctx)
	require.NoError(t, err)
	_, err = client.User.UpdateOneID(order.UserID).SetBalance(0).Save(ctx)
	require.NoError(t, err)
	store := NewPaymentRefundAttemptRepository(client)
	historical, err := store.CreateClaimedAttempt(ctx, order.ID, 30, "30.00", "first", payment.DeductionTypeNone, 0, 0, 0)
	require.NoError(t, err)
	_, err = store.MarkSucceeded(ctx, historical.ID, "rf_first")
	require.NoError(t, err)
	attempt, err := store.CreateClaimedAttempt(ctx, order.ID, 20, "20.00", "second", payment.DeductionTypeBalance, 0, 0, 20)
	require.NoError(t, err)
	_, err = store.MarkGatewayPending(ctx, attempt.ID, "rf_fixture", "pending")
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/authentication/login":
			fmt.Fprint(w, `{"token":"test","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/pa/refunds/rf_fixture":
			fmt.Fprintf(w, `{"id":"rf_fixture","request_id":%q,"payment_intent_id":"pi_fixture","amount":20,"status":"FAILED"}`, attempt.RefundRequestNo)
		case "/pa/refunds":
			fmt.Fprint(w, `{"has_more":false,"items":[{"id":"rf_external","request_id":"external_pg","payment_intent_id":"pi_fixture","amount":10,"status":"SETTLED"}]}`)
		case "/pa/refunds/create":
			fmt.Fprint(w, `{"id":"rf_retry","status":"SETTLED"}`)
		default:
			http.Error(w, "unexpected fixture path", 500)
		}
	}))
	defer server.Close()
	originalTransport := http.DefaultTransport
	http.DefaultTransport = &refundFixtureTransport{base: server.URL, delegate: originalTransport}
	defer func() { http.DefaultTransport = originalTransport }()
	svc := service.NewPaymentService(client, nil, &refundAcceptanceBalancer{base: "https://api-demo.airwallex.com/api/v1"}, nil, nil, nil, NewUserRepository(client, integrationDB), nil, service.NewAffiliateService(NewAffiliateRepository(client, integrationDB), nil, nil, nil))
	svc.SetRefundAttemptStore(store)
	result, err := svc.QueryAndFinalizeRefund(ctx, order.ID)
	require.NoError(t, err)
	require.False(t, result.Success)
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusRefundFailed, fresh.Status)
	require.Equal(t, 30.0, fresh.RefundAmount)
	user, err := client.User.Get(ctx, order.UserID)
	require.NoError(t, err)
	require.Equal(t, 20.0, user.Balance)
	_, _ = svc.QueryAndFinalizeRefund(ctx, order.ID)
	user, err = client.User.Get(ctx, order.UserID)
	require.NoError(t, err)
	require.Equal(t, 20.0, user.Balance)
	result, err = svc.ExecuteRefund(ctx, &service.RefundPlan{Order: fresh, OrderID: order.ID, RefundAmount: 20, GatewayAmount: 20, DeductionType: payment.DeductionTypeBalance, BalanceToDeduct: 20})
	require.NoError(t, err)
	require.True(t, result.Success)
	fresh, err = client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 50.0, fresh.RefundAmount)
	user, err = client.User.Get(ctx, order.UserID)
	require.NoError(t, err)
	require.Zero(t, user.Balance)
	n := &payment.PaymentNotification{OrderID: order.OutTradeNo, TradeNo: "pi_fixture", Amount: 10, ExternalRefund: &payment.ExternalRefundNotification{InstanceID: strconv.FormatInt(inst.ID, 10), RefundNo: "external_pg", Currency: service.PaymentOrderCurrency(order)}}
	// A conflicting order first queues the event. Once reconciled, two admin
	// rechecks racing with the callback must still settle the refund only once.
	_, err = client.PaymentOrder.UpdateOneID(order.ID).SetStatus(service.OrderStatusRefundRequested).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, svc.HandlePaymentNotification(ctx, n, "airwallex"))
	queued, total, err := svc.ListExternalRefundEvents(ctx, "review", order.ID, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	_, err = client.PaymentOrder.UpdateOneID(order.ID).SetStatus(service.OrderStatusPartiallyRefunded).Save(ctx)
	require.NoError(t, err)
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := svc.ReviewExternalRefund(ctx, queued[0].ID, order.UserID, "recheck", "fixture: order conflict reconciled")
			results <- err
		}()
	}
	for i := 0; i < 2; i++ {
		require.NoError(t, <-results)
	}
	resolved, err := svc.GetExternalRefundEvent(ctx, queued[0].ID)
	require.NoError(t, err)
	require.Equal(t, "applied", resolved.Status)
	attempts, _, err := svc.ExternalRefundEvidence(ctx, order.ID)
	require.NoError(t, err)
	require.NotEmpty(t, attempts)
	require.NoError(t, svc.HandlePaymentNotification(ctx, n, "airwallex"))
	require.NoError(t, svc.HandlePaymentNotification(ctx, n, "airwallex"))
	fresh, err = client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 60.0, fresh.RefundAmount)
	// Each operator's request is auditable, the financial event settles once.
	var requests, settlements int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
SELECT COUNT(*) FILTER (WHERE starts_with(action,'EXTERNAL_REVIEW_')),
       COUNT(*) FILTER (WHERE starts_with(action,'EXTERNAL_REFUND_'))
FROM payment_audit_logs WHERE order_id=$1`, strconv.FormatInt(order.ID, 10)).Scan(&requests, &settlements))
	require.Equal(t, 2, requests)
	require.Equal(t, 1, settlements)
	var events int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM external_refund_events WHERE order_id=$1 AND status='applied'", order.ID).Scan(&events))
	require.Equal(t, 1, events)
}

type refundFixtureTransport struct {
	base     string
	delegate http.RoundTripper
}

func (f *refundFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "api-demo.airwallex.com" {
		return nil, fmt.Errorf("unexpected fixture host")
	}
	cloned := r.Clone(r.Context())
	target, _ := url.Parse(f.base)
	u := *r.URL
	u.Host = target.Host
	u.Scheme = target.Scheme
	u.Path = strings.TrimPrefix(u.Path, "/api/v1")
	cloned.URL = &u
	return f.delegate.RoundTrip(cloned)
}

type failingRefundAffiliate struct{ service.AffiliateRepository }

func (failingRefundAffiliate) ClawbackRebateForRefund(context.Context, int64, float64, float64) (float64, []int64, error) {
	return 0, nil, fmt.Errorf("injected clawback failure")
}
func TestRefundAcceptanceClawbackFailureRollsBackSuccessAndAudit(t *testing.T) {
	ctx := context.Background()
	client := integrationEntClient
	order := mustCreateAttemptOrder(t, ctx, client, "clawback-rollback")
	order, err := client.PaymentOrder.UpdateOneID(order.ID).SetPaymentTradeNo("").Save(ctx)
	require.NoError(t, err)
	aff := service.NewAffiliateService(failingRefundAffiliate{}, nil, nil, nil)
	svc := service.NewPaymentService(client, nil, nil, nil, nil, nil, nil, nil, aff)
	store := NewPaymentRefundAttemptRepository(client)
	svc.SetRefundAttemptStore(store)
	_, err = svc.ExecuteRefund(ctx, &service.RefundPlan{Order: order, OrderID: order.ID, RefundAmount: 20, GatewayAmount: 20, DeductionType: payment.DeductionTypeNone})
	require.ErrorContains(t, err, "injected clawback failure")
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusRefunding, fresh.Status)
	require.Zero(t, fresh.RefundAmount)
	a, err := store.GetOpenAttempt(ctx, order.ID)
	require.NoError(t, err)
	require.NotNil(t, a)
	var audits int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM payment_audit_logs WHERE refund_attempt_id=$1 AND action='REFUND_SUCCESS'", a.ID).Scan(&audits))
	require.Zero(t, audits)
}

func TestRefundAcceptanceClaimFailureRestoresDeduction(t *testing.T) {
	ctx := context.Background()
	client := integrationEntClient
	order := mustCreateAttemptOrder(t, ctx, client, "claim-rollback")
	_, err := client.User.UpdateOneID(order.UserID).SetBalance(100).Save(ctx)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `CREATE FUNCTION refund_acceptance_reject_claim() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected claim failure'; END $$`)
	require.NoError(t, err)
	defer integrationDB.ExecContext(ctx, "DROP FUNCTION refund_acceptance_reject_claim() CASCADE")
	_, err = integrationDB.ExecContext(ctx, `CREATE TRIGGER refund_acceptance_claim BEFORE INSERT ON payment_refund_attempts FOR EACH ROW EXECUTE FUNCTION refund_acceptance_reject_claim()`)
	require.NoError(t, err)
	svc := service.NewPaymentService(client, nil, nil, nil, nil, nil, NewUserRepository(client, integrationDB), nil, nil)
	svc.SetRefundAttemptStore(NewPaymentRefundAttemptRepository(client))
	_, err = svc.ExecuteRefund(ctx, &service.RefundPlan{Order: order, OrderID: order.ID, RefundAmount: 20, GatewayAmount: 20, DeductionType: payment.DeductionTypeBalance, BalanceToDeduct: 20})
	require.ErrorContains(t, err, "injected claim failure")
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusCompleted, fresh.Status)
	user, err := client.User.Get(ctx, order.UserID)
	require.NoError(t, err)
	require.Equal(t, 100.0, user.Balance)
	var attempts int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM payment_refund_attempts WHERE order_id=$1", order.ID).Scan(&attempts))
	require.Zero(t, attempts)
}
