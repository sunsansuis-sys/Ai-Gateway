//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/stretchr/testify/require"
)

func TestRefundOutcomeAmbiguityNeverReleasesFunds(t *testing.T) {
	for _, message := range []string{"code=SYSTEM_ERROR", "refund returned unknown status", "already refunded", "code=503 timeout", "refund amount exceeded", "insufficient balance"} {
		require.False(t, classifyGatewayRefundError(errors.New(message)), message)
	}
	require.False(t, classifyGatewayRefundError(validateRefundProviderResponse(&payment.RefundResponse{Status: "unrecognized"})))
	require.False(t, classifyGatewayRefundError(validateRefundProviderResponse(nil)))
	failure := validateRefundProviderResponse(&payment.RefundResponse{Status: payment.ProviderStatusFailed})
	require.True(t, classifyGatewayRefundError(fmt.Errorf("wrapped: %w", failure)))
}

func TestRefundRecoveryPlanUsesPersistedAttempt(t *testing.T) {
	svc := &PaymentService{}
	order := &dbent.PaymentOrder{Amount: 100, PayAmount: 700, RefundAmount: 0}
	attempt := &RefundAttempt{ID: 1, RefundAmount: 20, GatewayAmount: "140.00", Reason: "persisted", DeductionType: payment.DeductionTypeSubscription, SubscriptionID: 8, SubDaysToDeduct: 3, BalanceDeducted: 7}
	plan, err := svc.refundAttemptFinalizePlan(order, attempt)
	require.NoError(t, err)
	require.Equal(t, 140.0, plan.GatewayAmount)
	require.Equal(t, 20.0, plan.RefundAmount)
	require.Equal(t, attempt.DeductionType, plan.DeductionType)
	require.Equal(t, int64(8), plan.SubscriptionID)
	require.Equal(t, 3, plan.SubDaysToDeduct)
	require.Equal(t, 7.0, plan.BalanceToDeduct)
	require.True(t, plan.deductionHeld)
	for _, bad := range []string{"", "NaN", "+Inf", "-1", "0", "broken"} {
		attempt.GatewayAmount = bad
		_, err = svc.refundAttemptFinalizePlan(order, attempt)
		require.Error(t, err)
	}
}

type recoverySafetyProvider struct {
	refundProviderTestDouble
	status        string
	queryErr      error
	query         payment.RefundQueryRequest
	refund        payment.RefundRequest
	refundCalls   int
	wrongIdentity bool
}

func (p *recoverySafetyProvider) QueryRefund(_ context.Context, req payment.RefundQueryRequest) (*payment.RefundResponse, error) {
	p.query = req
	if p.queryErr != nil {
		return nil, p.queryErr
	}
	refundNo := req.RefundNo
	if p.wrongIdentity {
		refundNo = "another-attempt"
	}
	return &payment.RefundResponse{Status: p.status, RefundNo: refundNo}, nil
}
func (p *recoverySafetyProvider) Refund(_ context.Context, req payment.RefundRequest) (*payment.RefundResponse, error) {
	p.refund = req
	p.refundCalls++
	return &payment.RefundResponse{Status: payment.ProviderStatusPending, RefundID: "rf_pending"}, nil
}

func TestRefundRecoveryUnknownAndFailedQuery(t *testing.T) {
	for _, status := range []string{"", "unrecognized", payment.ProviderStatusPending, payment.ProviderStatusFailed} {
		t.Run("status_"+status, func(t *testing.T) {
			ctx := context.Background()
			client := newPaymentConfigServiceTestClient(t)
			order := createCompletedRefundableOrderForTest(t, ctx, client, "recovery-query")
			order, err := client.PaymentOrder.UpdateOneID(order.ID).SetStatus(OrderStatusRefundPending).Save(ctx)
			require.NoError(t, err)
			store := newFakeRefundAttemptStore()
			attempt, err := store.CreateClaimedAttempt(ctx, order.ID, 20, "140.00", "persisted", payment.DeductionTypeBalance, 0, 0, 20)
			require.NoError(t, err)
			attempt.Status = "gateway_pending"
			prov := &recoverySafetyProvider{status: status}
			restore := replacePaymentProviderFactoryForTest(t, prov)
			defer restore()
			svc := &PaymentService{entClient: client, refundAttempts: store, loadBalancer: &captureLoadBalancer{}}
			result, err := svc.recoverRefundAttempt(ctx, order, attempt)
			require.NoError(t, err)
			require.False(t, result.Success)
			user, err := client.User.Get(ctx, order.UserID)
			require.NoError(t, err)
			fresh, err := client.PaymentOrder.Get(ctx, order.ID)
			require.NoError(t, err)
			if status == payment.ProviderStatusFailed {
				require.Equal(t, 20.0, user.Balance)
				require.Equal(t, OrderStatusRefundFailed, fresh.Status)
				_, err = svc.settleAttemptFailed(ctx, svc.refundFinalizePlan(order), attempt, errRefundProviderFailed)
				require.Error(t, err)
				user, _ = client.User.Get(ctx, order.UserID)
				require.Equal(t, 20.0, user.Balance)
			} else {
				require.Zero(t, user.Balance)
				require.Equal(t, "gateway_pending", attempt.Status)
				require.Equal(t, OrderStatusRefundPending, fresh.Status)
				require.Empty(t, store.audits)
			}
			require.Equal(t, "140.00", prov.query.Amount)
			require.Zero(t, prov.refundCalls)
		})
	}
}

func TestRefundRecoveryReissuePreservesAmountAndIdempotencyKey(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createCompletedRefundableOrderForTest(t, ctx, client, "recovery-reissue")
	order, err := client.PaymentOrder.UpdateOneID(order.ID).SetStatus(OrderStatusRefunding).Save(ctx)
	require.NoError(t, err)
	store := newFakeRefundAttemptStore()
	attempt, err := store.CreateClaimedAttempt(ctx, order.ID, 20, "140.00", "persisted", payment.DeductionTypeBalance, 0, 0, 20)
	require.NoError(t, err)
	prov := &recoverySafetyProvider{queryErr: payment.ErrRefundNotFound}
	restore := replacePaymentProviderFactoryForTest(t, prov)
	defer restore()
	svc := &PaymentService{entClient: client, refundAttempts: store, loadBalancer: &captureLoadBalancer{}}
	result, err := svc.recoverRefundAttempt(ctx, order, attempt)
	require.NoError(t, err)
	require.True(t, result.Pending)
	require.Equal(t, 1, prov.refundCalls)
	require.Equal(t, "140.00", prov.refund.Amount)
	require.Equal(t, attempt.RefundRequestNo, prov.refund.RefundNo)
}

func TestRefundClaimRejectsBalanceRaceWithoutForce(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createCompletedRefundableOrderForTest(t, ctx, client, "claim-balance-race")
	store := newFakeRefundAttemptStore()
	_, err := client.User.UpdateOneID(order.UserID).SetBalance(5).Save(ctx)
	require.NoError(t, err)
	repo := &mockUserRepo{deductAvailableBalanceFn: func(txCtx context.Context, id int64, amount float64) (float64, error) {
		tx := dbent.TxFromContext(txCtx)
		require.NotNil(t, tx)
		_, err := tx.User.UpdateOneID(id).SetBalance(0).Save(txCtx)
		return 5, err
	}}
	svc := &PaymentService{entClient: client, userRepo: repo, refundAttempts: store}
	plan := &RefundPlan{Order: order, OrderID: order.ID, RefundAmount: 20, GatewayAmount: 20, DeductionType: payment.DeductionTypeBalance, BalanceToDeduct: 20}
	_, err = svc.executeRefundAttempt(ctx, plan)
	require.ErrorContains(t, err, "balance changed")
	require.Empty(t, store.byOrder)
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, OrderStatusCompleted, fresh.Status)
	user, err := client.User.Get(ctx, order.UserID)
	require.NoError(t, err)
	require.Equal(t, 5.0, user.Balance, "claim rollback must restore the actual deduction")
}

func TestRefundRecoveryUncertainIdentityNeverReissuesOrSettles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wrong    bool
		queryErr error
	}{
		{name: "wrong_success", wrong: true},
		{name: "text_not_found", queryErr: errors.New("refund not found")},
		{name: "inconclusive", queryErr: payment.ErrRefundQueryInconclusive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := newPaymentConfigServiceTestClient(t)
			order := createCompletedRefundableOrderForTest(t, ctx, client, "identity-"+tc.name)
			order, err := client.PaymentOrder.UpdateOneID(order.ID).SetStatus(OrderStatusRefunding).Save(ctx)
			require.NoError(t, err)
			store := newFakeRefundAttemptStore()
			attempt, err := store.CreateClaimedAttempt(ctx, order.ID, 20, "140.00", "persisted", payment.DeductionTypeBalance, 0, 0, 20)
			require.NoError(t, err)
			prov := &recoverySafetyProvider{status: payment.ProviderStatusSuccess, wrongIdentity: tc.wrong, queryErr: tc.queryErr}
			restore := replacePaymentProviderFactoryForTest(t, prov)
			defer restore()
			svc := &PaymentService{entClient: client, refundAttempts: store, loadBalancer: &captureLoadBalancer{}}
			result, err := svc.recoverRefundAttempt(ctx, order, attempt)
			require.NoError(t, err)
			require.False(t, result.Success)
			require.Zero(t, prov.refundCalls)
			require.Empty(t, store.audits)
			fresh, err := client.PaymentOrder.Get(ctx, order.ID)
			require.NoError(t, err)
			require.Equal(t, OrderStatusRefunding, fresh.Status)
			user, err := client.User.Get(ctx, order.UserID)
			require.NoError(t, err)
			require.Zero(t, user.Balance)
		})
	}
}

type noQuerySafetyProvider struct {
	refundProviderTestDouble
	calls int
}

func (p *noQuerySafetyProvider) Refund(context.Context, payment.RefundRequest) (*payment.RefundResponse, error) {
	p.calls++
	return nil, errors.New("unexpected refund")
}
func TestRefundRecoveryWithoutQueryNeverReplays(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createCompletedRefundableOrderForTest(t, ctx, client, "no-query")
	store := newFakeRefundAttemptStore()
	attempt, err := store.CreateClaimedAttempt(ctx, order.ID, 20, "20.00", "hold", payment.DeductionTypeBalance, 0, 0, 20)
	require.NoError(t, err)
	prov := &noQuerySafetyProvider{}
	restore := replacePaymentProviderFactoryForTest(t, prov)
	defer restore()
	svc := &PaymentService{entClient: client, refundAttempts: store, loadBalancer: &captureLoadBalancer{}}
	result, err := svc.recoverRefundAttempt(ctx, order, attempt)
	require.NoError(t, err)
	require.False(t, result.Success)
	require.Zero(t, prov.calls)
	require.Empty(t, store.audits)
}
func TestRefundClaimPersistsForceBeforeGateway(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createCompletedRefundableOrderForTest(t, ctx, client, "persist-force")
	store := newFakeRefundAttemptStore()
	prov := &recoverySafetyProvider{}
	restore := replacePaymentProviderFactoryForTest(t, prov)
	defer restore()
	svc := &PaymentService{entClient: client, refundAttempts: store, loadBalancer: &captureLoadBalancer{}}
	plan := &RefundPlan{Order: order, OrderID: order.ID, RefundAmount: 20, GatewayAmount: 20, Force: true}
	result, err := svc.executeRefundAttempt(ctx, plan)
	require.NoError(t, err)
	require.True(t, result.Pending)
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.True(t, fresh.ForceRefund)
}

func TestRefundContinuationAccumulatesSuccessfulAmount(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	order := createCompletedRefundableOrderForTest(t, ctx, client, "continuation")
	order, err := client.PaymentOrder.UpdateOneID(order.ID).SetAmount(100).SetRefundAmount(30).SetRefundAt(time.Now()).SetStatus(OrderStatusRefunding).Save(ctx)
	require.NoError(t, err)
	store := newFakeRefundAttemptStore()
	a, err := store.CreateClaimedAttempt(ctx, order.ID, 20, "20.00", "second", payment.DeductionTypeNone, 0, 0, 0)
	require.NoError(t, err)
	svc := &PaymentService{entClient: client, refundAttempts: store}
	p := &RefundPlan{Order: order, OrderID: order.ID, RefundAmount: 20}
	result, err := svc.settleAttemptSucceeded(ctx, p, a, &payment.RefundResponse{RefundID: "second"})
	require.NoError(t, err)
	require.True(t, result.Success)
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 50.0, fresh.RefundAmount)
	require.Equal(t, OrderStatusPartiallyRefunded, fresh.Status)
	p.Order = fresh
	p.RefundAmount = 50
	a, err = store.CreateClaimedAttempt(ctx, order.ID, 50, "50.00", "last", payment.DeductionTypeNone, 0, 0, 0)
	require.NoError(t, err)
	_, err = svc.settleAttemptSucceeded(ctx, p, a, &payment.RefundResponse{RefundID: "last"})
	require.NoError(t, err)
	fresh, err = client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, 100.0, fresh.RefundAmount)
	require.Equal(t, OrderStatusRefunded, fresh.Status)
}
func TestRefundSubscriptionSnapshotDetectsInterveningChanges(t *testing.T) {
	expiry := time.Now()
	deleted := expiry.Add(-time.Hour)
	original := refundSubscriptionState{Expires: expiry, Status: "active", Deleted: &deleted}
	require.True(t, sameRefundSubscription(original, original))
	renewed := original
	renewed.Expires = expiry.Add(24 * time.Hour)
	require.False(t, sameRefundSubscription(original, renewed))
	restored := original
	restored.Deleted = nil
	require.False(t, sameRefundSubscription(original, restored))
	suspended := original
	suspended.Status = "expired"
	require.False(t, sameRefundSubscription(original, suspended))
}

func TestRefundSubscriptionRestoresExactExpiredSnapshot(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	for _, q := range []string{"DROP TABLE user_subscriptions", "CREATE TABLE user_subscriptions(id INTEGER PRIMARY KEY,expires_at datetime,status TEXT,deleted_at datetime,updated_at datetime)", "DROP TABLE payment_audit_logs", "CREATE TABLE payment_audit_logs(refund_attempt_id INTEGER,action TEXT,detail TEXT)"} {
		_, err := client.ExecContext(ctx, q)
		require.NoError(t, err)
	}
	expiry := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	deleted := expiry.Add(time.Hour)
	snapshot := refundSubscriptionSnapshot{Before: refundSubscriptionState{Expires: expiry, Status: "active"}, After: refundSubscriptionState{Expires: expiry, Status: "active", Deleted: &deleted}}
	raw, err := json.Marshal(snapshot)
	require.NoError(t, err)
	_, err = client.ExecContext(ctx, "INSERT INTO user_subscriptions(id,expires_at,status,deleted_at) VALUES(1,$1,'active',$2)", expiry, deleted)
	require.NoError(t, err)
	_, err = client.ExecContext(ctx, "INSERT INTO payment_audit_logs VALUES(1,'SUBSCRIPTION_REFUND_SNAPSHOT',$1)", string(raw))
	require.NoError(t, err)
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	require.NoError(t, restoreRefundSubscription(ctx, tx, 1, 1))
	state, err := readRefundSubscription(ctx, tx, 1, false)
	require.NoError(t, err)
	require.True(t, state.Expires.Equal(expiry))
	require.Nil(t, state.Deleted)
	require.ErrorContains(t, restoreRefundSubscription(ctx, tx, 1, 1), "changed")
	require.NoError(t, tx.Rollback())
	tx, err = client.Tx(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "UPDATE user_subscriptions SET expires_at=$1 WHERE id=1", expiry.Add(72*time.Hour))
	require.NoError(t, err)
	require.ErrorContains(t, restoreRefundSubscription(ctx, tx, 1, 1), "changed")
}
