//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/stretchr/testify/require"
)

type fakeAttemptRecord struct {
	a      *RefundAttempt
	audits []string
}

type fakeRefundAttemptStore struct {
	byOrder map[int64]*RefundAttempt
	audits  []string
	nextID  int64
}

func newFakeRefundAttemptStore() *fakeRefundAttemptStore {
	return &fakeRefundAttemptStore{byOrder: map[int64]*RefundAttempt{}}
}

func (f *fakeRefundAttemptStore) CreateClaimedAttempt(ctx context.Context, orderID int64, refundAmount float64,
	gatewayAmount, reason, deductionType string, subscriptionID int64, subDays int, balanceDeducted float64) (*RefundAttempt, error) {
	f.nextID++
	count := 0
	for _, a := range f.byOrder {
		if a.OrderID == orderID {
			count++
		}
	}
	a := &RefundAttempt{ID: f.nextID, OrderID: orderID, AttemptNo: count + 1, Status: "deducted",
		RefundAmount: refundAmount, GatewayAmount: gatewayAmount, Reason: reason, DeductionType: deductionType,
		SubscriptionID: subscriptionID, SubDaysToDeduct: subDays, BalanceDeducted: balanceDeducted,
		RefundRequestNo: fmt.Sprintf("sub2-rfa-%d", f.nextID)}
	f.byOrder[a.ID] = a
	return a, nil
}

func (f *fakeRefundAttemptStore) GetOpenAttempt(ctx context.Context, orderID int64) (*RefundAttempt, error) {
	for _, a := range f.byOrder {
		if a.OrderID == orderID && (a.Status == "deducted" || a.Status == "gateway_pending") {
			return a, nil
		}
	}
	return nil, nil
}

func (f *fakeRefundAttemptStore) GetAttempt(ctx context.Context, id int64) (*RefundAttempt, error) {
	if a, ok := f.byOrder[id]; ok {
		return a, nil
	}
	return nil, fmt.Errorf("attempt %d missing", id)
}

func (f *fakeRefundAttemptStore) cas(id int64, from, to, providerID, note string) (bool, error) {
	a, ok := f.byOrder[id]
	if !ok || a.Status != from {
		return false, nil
	}
	a.Status = to
	if providerID != "" {
		a.ProviderRefundID = providerID
	}
	if note != "" {
		a.ErrorNote = note
	}
	return true, nil
}

func (f *fakeRefundAttemptStore) MarkGatewayPending(ctx context.Context, id int64, providerID, note string) (bool, error) {
	return f.cas(id, "deducted", "gateway_pending", providerID, note)
}

func (f *fakeRefundAttemptStore) MarkUnknownPending(ctx context.Context, id int64) (bool, error) {
	return f.cas(id, "deducted", "gateway_pending", "", "unknown")
}

func (f *fakeRefundAttemptStore) MarkSucceeded(ctx context.Context, id int64, providerID string) (bool, error) {
	if applied, err := f.cas(id, "deducted", "succeeded", providerID, ""); err != nil || applied {
		return applied, err
	}
	return f.cas(id, "gateway_pending", "succeeded", providerID, "")
}

func (f *fakeRefundAttemptStore) MarkFailed(ctx context.Context, id int64, note string) (bool, error) {
	if applied, err := f.cas(id, "deducted", "failed", "", note); err != nil || applied {
		return applied, err
	}
	return f.cas(id, "gateway_pending", "failed", "", note)
}

func (f *fakeRefundAttemptStore) WriteAttemptAudit(ctx context.Context, attemptID, orderID int64, action, detail, operator string) error {
	f.audits = append(f.audits, fmt.Sprintf("%d/%s", attemptID, action))
	return nil
}

func TestExecuteRefundAttemptSuccessSettlesTogether(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	user, err := client.User.Create().SetEmail("attempt-ok@example.com").SetPasswordHash("h").SetUsername("attempt-ok").Save(ctx)
	require.NoError(t, err)
	order, err := client.PaymentOrder.Create().
		SetUserID(user.ID).SetUserEmail(user.Email).SetUserName(user.Username).
		SetAmount(100).SetPayAmount(100).SetFeeRate(0).SetRechargeCode("ATTEMPT-OK").
		SetOutTradeNo("attempt_ok").SetPaymentType(payment.TypeStripe).SetPaymentTradeNo("").
		SetOrderType(payment.OrderTypeBalance).SetStatus(OrderStatusCompleted).
		SetExpiresAt(time.Now().Add(time.Hour)).SetPaidAt(time.Now()).
		SetClientIP("127.0.0.1").SetSrcHost("api.example.com").Save(ctx)
	require.NoError(t, err)

	repo := &mockUserRepo{deductAvailableBalanceFn: func(_ context.Context, _ int64, _ float64) (float64, error) { return 40, nil }}
	store := newFakeRefundAttemptStore()
	svc := &PaymentService{entClient: client, userRepo: repo, refundAttempts: store}
	plan := &RefundPlan{OrderID: order.ID, Order: order, RefundAmount: 100, GatewayAmount: 100,
		Reason: "ok", Force: true, DeductionType: payment.DeductionTypeBalance, BalanceToDeduct: 100}
	result, err := svc.ExecuteRefund(ctx, plan)
	require.NoError(t, err)
	require.True(t, result.Success)
	require.Equal(t, 40.0, result.BalanceDeducted) // 实扣来自尝试记录，非计划值
	require.Contains(t, store.audits, "1/REFUND_SUCCESS")
	settled, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, OrderStatusRefunded, settled.Status)
	require.Equal(t, "succeeded", store.byOrder[1].Status)
	require.Equal(t, "sub2-rfa-1", plan.Attempt.RefundRequestNo)
}

func TestExecuteRefundAttemptUnknownHoldsBalance(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	user, err := client.User.Create().SetEmail("attempt-unknown@example.com").SetPasswordHash("h").SetUsername("attempt-unknown").Save(ctx)
	require.NoError(t, err)
	order, err := client.PaymentOrder.Create().
		SetUserID(user.ID).SetUserEmail(user.Email).SetUserName(user.Username).
		SetAmount(50).SetPayAmount(50).SetFeeRate(0).SetRechargeCode("ATTEMPT-UNKNOWN").
		SetOutTradeNo("attempt_unknown").SetPaymentType(payment.TypeStripe).SetPaymentTradeNo("pi_nonexistent").
		SetOrderType(payment.OrderTypeBalance).SetStatus(OrderStatusCompleted).
		SetExpiresAt(time.Now().Add(time.Hour)).SetPaidAt(time.Now()).
		SetClientIP("127.0.0.1").SetSrcHost("api.example.com").Save(ctx)
	require.NoError(t, err)

	repo := &mockUserRepo{deductAvailableBalanceFn: func(_ context.Context, _ int64, _ float64) (float64, error) { return 50, nil }}
	store := newFakeRefundAttemptStore()
	svc := &PaymentService{entClient: client, userRepo: repo, refundAttempts: store}
	plan := &RefundPlan{OrderID: order.ID, Order: order, RefundAmount: 50, GatewayAmount: 50,
		Reason: "no instance", Force: true, DeductionType: payment.DeductionTypeBalance, BalanceToDeduct: 50}
	result, err := svc.ExecuteRefund(ctx, plan)
	require.NoError(t, err) // unknown is not an error; state is held for recovery
	require.False(t, result.Success)
	require.Contains(t, result.Warning, "unknown")
	require.Equal(t, "gateway_pending", store.byOrder[1].Status)
	refresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, OrderStatusRefunding, refresh.Status) // stuck-but-recoverable, not REFUND_FAILED
	require.Empty(t, store.audits)                         // no settlement audit written
}

func TestExecuteRefundAttemptRejectsSecondWhileOpen(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	user, err := client.User.Create().SetEmail("attempt-open@example.com").SetPasswordHash("h").SetUsername("attempt-open").Save(ctx)
	require.NoError(t, err)
	order, err := client.PaymentOrder.Create().
		SetUserID(user.ID).SetUserEmail(user.Email).SetUserName(user.Username).
		SetAmount(10).SetPayAmount(10).SetFeeRate(0).SetRechargeCode("ATTEMPT-OPEN").
		SetOutTradeNo("attempt_open").SetPaymentType(payment.TypeStripe).SetPaymentTradeNo("").
		SetOrderType(payment.OrderTypeBalance).SetStatus(OrderStatusCompleted).
		SetExpiresAt(time.Now().Add(time.Hour)).SetPaidAt(time.Now()).
		SetClientIP("127.0.0.1").SetSrcHost("api.example.com").Save(ctx)
	require.NoError(t, err)

	store := newFakeRefundAttemptStore()
	_, err = store.CreateClaimedAttempt(ctx, order.ID, 10, "10.00", "prior", payment.DeductionTypeBalance, 0, 0, 10)
	require.NoError(t, err)
	repo := &mockUserRepo{deductAvailableBalanceFn: func(_ context.Context, _ int64, _ float64) (float64, error) { return 10, nil }}
	svc := &PaymentService{entClient: client, userRepo: repo, refundAttempts: store}
	plan := &RefundPlan{OrderID: order.ID, Order: order, RefundAmount: 10, GatewayAmount: 10,
		Reason: "second", Force: true, DeductionType: payment.DeductionTypeBalance, BalanceToDeduct: 10}
	_, err = svc.ExecuteRefund(ctx, plan)
	require.Error(t, err)
	require.Contains(t, err.Error(), "still open")
	refresh, gErr := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, gErr)
	require.Equal(t, OrderStatusCompleted, refresh.Status) // claim rolled back together with the rejection
}

func TestSettleAttemptFailedReturnsBalanceExactlyOnce(t *testing.T) {
	ctx := context.Background()
	client := newPaymentConfigServiceTestClient(t)
	user, err := client.User.Create().SetEmail("attempt-fail@example.com").SetPasswordHash("h").SetUsername("attempt-fail").SetBalance(10).Save(ctx)
	require.NoError(t, err)
	order, err := client.PaymentOrder.Create().
		SetUserID(user.ID).SetUserEmail(user.Email).SetUserName(user.Username).
		SetAmount(30).SetPayAmount(30).SetFeeRate(0).SetRechargeCode("ATTEMPT-FAIL").
		SetOutTradeNo("attempt_fail").SetPaymentType(payment.TypeStripe).SetPaymentTradeNo("").
		SetOrderType(payment.OrderTypeBalance).SetStatus(OrderStatusRefunding).
		SetExpiresAt(time.Now().Add(time.Hour)).SetPaidAt(time.Now()).
		SetClientIP("127.0.0.1").SetSrcHost("api.example.com").Save(ctx)
	require.NoError(t, err)

	store := newFakeRefundAttemptStore()
	attempt, err := store.CreateClaimedAttempt(ctx, order.ID, 30, "30.00", "r", payment.DeductionTypeBalance, 0, 0, 30)
	require.NoError(t, err)
	fresh, err := client.User.UpdateOneID(user.ID).SetBalance(10 - 30).Save(ctx) // 模拟已扣为 -20？不允许负：直接置 0
	require.NoError(t, err)
	_ = fresh
	_, err = client.User.UpdateOneID(user.ID).SetBalance(0).Save(ctx)
	require.NoError(t, err)

	svc := &PaymentService{entClient: client, refundAttempts: store}
	plan := &RefundPlan{OrderID: order.ID, Order: order, RefundAmount: 30, GatewayAmount: 30,
		Reason: "r", DeductionType: payment.DeductionTypeBalance}
	result, err := svc.settleAttemptFailed(ctx, plan, attempt, fmt.Errorf("channel said code=42 not refundable"))
	require.NoError(t, err)
	require.False(t, result.Success)
	funded, err := client.User.Get(ctx, user.ID)
	require.NoError(t, err)
	require.InDelta(t, 30.0, funded.Balance, 1e-9) // returned once
	_, secondErr := svc.settleAttemptFailed(ctx, plan, attempt, fmt.Errorf("again"))
	require.Error(t, secondErr) // CAS lost: no second return
	funded2, _ := client.User.Get(ctx, user.ID)
	require.InDelta(t, 30.0, funded2.Balance, 1e-9)
	refresh, _ := client.PaymentOrder.Get(ctx, order.ID)
	require.Equal(t, OrderStatusRefundFailed, refresh.Status)
	require.Equal(t, []string{"1/REFUND_FAILED"}, store.audits)
}
