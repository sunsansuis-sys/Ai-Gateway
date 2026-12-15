//go:build integration

package repository

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// Both refunds use the real payment/affiliate stores and the local no-trade path.
func TestAffiliateRisk_FractionalContinuationAfterThaw(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	buyer := mustCreateAttemptOrder(t, ctx, client, "risk-fractions")
	order, err := client.PaymentOrder.UpdateOneID(buyer.ID).SetPaymentTradeNo("").SetAmount(3).SetPayAmount(3).Save(ctx)
	require.NoError(t, err)
	inviter := mustCreateCommittedAffiliateWithdrawUser(t, "risk-fractions", 0, 0, 0)
	repo := NewAffiliateRepository(client, integrationDB)
	ok, err := repo.AccrueQuota(ctx, inviter.ID, order.UserID, 0.30, 24, &order.ID, 0)
	require.NoError(t, err)
	require.Equal(t, 0.30, ok)
	svc := service.NewPaymentService(client, nil, nil, nil, nil, nil, nil, nil, service.NewAffiliateService(repo, nil, nil, nil))
	svc.SetRefundAttemptStore(NewPaymentRefundAttemptRepository(client))
	for _, amount := range []float64{1, 2} {
		current, err := client.PaymentOrder.Get(ctx, order.ID)
		require.NoError(t, err)
		result, err := svc.ExecuteRefund(ctx, &service.RefundPlan{Order: current, OrderID: order.ID, RefundAmount: amount, GatewayAmount: amount, DeductionType: payment.DeductionTypeNone})
		require.NoError(t, err)
		require.True(t, result.Success)
		if amount == 1 {
			_, err = client.ExecContext(ctx, "UPDATE user_affiliate_ledger SET frozen_until=NOW() WHERE source_order_id=$1 AND action='accrue'", order.ID)
			require.NoError(t, err)
			thawed, err := repo.ThawFrozenQuota(ctx, inviter.ID)
			require.NoError(t, err)
			require.InDelta(t, 0.20, thawed, 1e-9)
		}
	}
	fresh, err := client.PaymentOrder.Get(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusRefunded, fresh.Status)
	require.Equal(t, 3.0, fresh.RefundAmount)
	for _, older := range []float64{3, 1} {
		total, _, err := repo.ClawbackRebateForRefund(ctx, order.ID, older, 3)
		require.NoError(t, err)
		require.Zero(t, total)
	}
	require.Equal(t, 2, querySingleInt(t, ctx, client, "SELECT COUNT(*) FROM user_affiliate_ledger WHERE source_order_id=$1 AND action='rebate_clawback'", order.ID))
	require.Equal(t, 0.30, querySingleFloat(t, ctx, client, "SELECT SUM(amount) FROM user_affiliate_ledger WHERE source_order_id=$1 AND action='rebate_clawback'", order.ID))
	require.Zero(t, querySingleFloat(t, ctx, client, "SELECT abs(aff_quota)+abs(aff_frozen_quota) FROM user_affiliates WHERE user_id=$1", inviter.ID))
}

func TestAffiliateRisk_FrozenShortfallRollsBack(t *testing.T) {
	for _, action := range []string{"refund", "thaw", "withdraw", "transfer"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			client := testEntClient(t)
			order := mustCreateAttemptOrder(t, ctx, client, "risk-short")
			order, err := client.PaymentOrder.UpdateOneID(order.ID).SetPaymentTradeNo("").Save(ctx)
			require.NoError(t, err)
			inviter := mustCreateCommittedAffiliateWithdrawUser(t, "short-"+action, 1, 4, 11)
			seedClawbackAccrue(t, ctx, client, inviter.ID, order.UserID, order.ID, 10, "-1 second")
			repo := NewAffiliateRepository(client, integrationDB)
			switch action {
			case "refund":
				svc := service.NewPaymentService(client, nil, nil, nil, nil, nil, nil, nil, service.NewAffiliateService(repo, nil, nil, nil))
				store := NewPaymentRefundAttemptRepository(client)
				svc.SetRefundAttemptStore(store)
				_, err = svc.ExecuteRefund(ctx, &service.RefundPlan{Order: order, OrderID: order.ID, RefundAmount: 100, GatewayAmount: 100, DeductionType: payment.DeductionTypeNone})
				require.ErrorContains(t, err, "frozen quota")
				fresh, err := client.PaymentOrder.Get(ctx, order.ID)
				require.NoError(t, err)
				require.Equal(t, service.OrderStatusRefunding, fresh.Status)
				require.Zero(t, fresh.RefundAmount)
				attempt, err := store.GetOpenAttempt(ctx, order.ID)
				require.NoError(t, err)
				require.NotNil(t, attempt)
				require.Equal(t, "deducted", attempt.Status)
				require.Zero(t, querySingleInt(t, ctx, client, "SELECT COUNT(*) FROM payment_audit_logs WHERE refund_attempt_id=$1 AND action='REFUND_SUCCESS'", attempt.ID))
			case "withdraw":
				_, err = repo.WithdrawQuota(ctx, inviter.ID, 5, newAffiliateWithdrawOperationID("risk-short"))
				require.ErrorContains(t, err, "frozen quota")
			case "transfer":
				_, _, err = repo.TransferQuotaToBalance(ctx, inviter.ID)
				require.ErrorContains(t, err, "frozen quota")
			case "thaw":
				_, err = repo.ThawFrozenQuota(ctx, inviter.ID)
				require.ErrorContains(t, err, "frozen quota")
			}
			require.Equal(t, 1.0, querySingleFloat(t, ctx, client, "SELECT aff_quota FROM user_affiliates WHERE user_id=$1", inviter.ID))
			require.Equal(t, 4.0, querySingleFloat(t, ctx, client, "SELECT aff_frozen_quota FROM user_affiliates WHERE user_id=$1", inviter.ID))
			require.Equal(t, 5.5, querySingleFloat(t, ctx, client, "SELECT balance FROM users WHERE id=$1", inviter.ID))
			require.Equal(t, 1, querySingleInt(t, ctx, client, "SELECT COUNT(*) FROM user_affiliate_ledger WHERE user_id=$1", inviter.ID))
			require.Equal(t, 1, querySingleInt(t, ctx, client, "SELECT COUNT(*) FROM user_affiliate_ledger WHERE user_id=$1 AND action='accrue' AND frozen_until IS NOT NULL AND clawed_amount=0", inviter.ID))
		})
	}
}

// The first order is individually covered, but paying it out would consume
// the second order's reserve. Verify failed attempts and retries independently.
func TestAffiliateRisk_OtherSourceReservedAndRetry(t *testing.T) {
	ctx := context.Background()
	c := testEntClient(t)
	repo := NewAffiliateRepository(c, integrationDB)
	svc := service.NewAffiliateService(repo, nil, nil, nil)
	u := mustCreateCommittedAffiliateWithdrawUser(t, "reserve", 0, 10, 15)
	a := mustCreateAttemptOrder(t, ctx, c, "due")
	b := mustCreateAttemptOrder(t, ctx, c, "future")
	seedClawbackAccrue(t, ctx, c, u.ID, a.UserID, a.ID, 5, "-1 second")
	seedClawbackAccrue(t, ctx, c, u.ID, b.UserID, b.ID, 10, "1 hour")
	_, err := svc.AdminGetUserOverview(ctx, u.ID)
	require.ErrorIs(t, err, service.ErrAffiliateQuotaInconsistent)
	_, err = svc.GetAffiliateDetail(ctx, u.ID)
	require.ErrorIs(t, err, service.ErrAffiliateQuotaInconsistent)
	_, _, err = repo.ClawbackRebateForRefund(ctx, a.ID, 100, 100)
	require.ErrorIs(t, err, service.ErrAffiliateQuotaInconsistent)
	op := newAffiliateWithdrawOperationID("reserve")
	_, err = repo.WithdrawQuota(ctx, u.ID, 5, op)
	require.ErrorIs(t, err, service.ErrAffiliateQuotaInconsistent)
	require.Equal(t, 2, querySingleInt(t, ctx, c, "SELECT COUNT(*) FROM user_affiliate_ledger WHERE user_id=$1 AND frozen_until IS NOT NULL AND clawed_amount=0", u.ID))
	// Repair only this synthetic fixture, then retry the same withdrawal key.
	_, err = c.ExecContext(ctx, "UPDATE user_affiliates SET aff_frozen_quota=15 WHERE user_id=$1", u.ID)
	require.NoError(t, err)
	overview, err := svc.AdminGetUserOverview(ctx, u.ID)
	require.NoError(t, err)
	require.Equal(t, 5.0, overview.AvailableQuota)
	paid, err := repo.WithdrawQuota(ctx, u.ID, 5, op)
	require.NoError(t, err)
	require.False(t, paid.Replayed)
	require.Equal(t, 10.0, paid.FrozenQuotaAfter)
	total, _, err := repo.ClawbackRebateForRefund(ctx, a.ID, 100, 100)
	require.NoError(t, err)
	require.Equal(t, 5.0, total)
	require.Equal(t, -5.0, querySingleFloat(t, ctx, c, "SELECT aff_quota FROM user_affiliates WHERE user_id=$1", u.ID))
	require.Equal(t, 10.0, querySingleFloat(t, ctx, c, "SELECT aff_frozen_quota FROM user_affiliates WHERE user_id=$1", u.ID))
	_, err = c.ExecContext(ctx, "UPDATE user_affiliate_ledger SET frozen_until=NOW() WHERE source_order_id=$1 AND action='accrue'", b.ID)
	require.NoError(t, err)
	transferred, _, err := repo.TransferQuotaToBalance(ctx, u.ID)
	require.NoError(t, err)
	require.Equal(t, 5.0, transferred)
	again, err := repo.ThawFrozenQuota(ctx, u.ID)
	require.NoError(t, err)
	require.Zero(t, again)
	require.Zero(t, querySingleFloat(t, ctx, c, "SELECT abs(aff_quota)+abs(aff_frozen_quota) FROM user_affiliates WHERE user_id=$1", u.ID))
}

func TestAffiliateRisk_MissingProfileRollsBackOtherInviter(t *testing.T) {
	ctx := context.Background()
	c := testEntClient(t)
	repo := NewAffiliateRepository(c, integrationDB)
	first := mustCreateCommittedAffiliateWithdrawUser(t, "first", 2, 0, 2)
	second := mustCreateAffiliateWithdrawUser(t, c, "missing")
	order := mustCreateAttemptOrder(t, ctx, c, "multi")
	for _, id := range []int64{first.ID, second.ID} {
		seedClawbackAccrue(t, ctx, c, id, order.UserID, order.ID, 2, "")
	}
	_, _, err := repo.ClawbackRebateForRefund(ctx, order.ID, 100, 100)
	require.ErrorIs(t, err, service.ErrAffiliateQuotaInconsistent)
	require.Equal(t, 2.0, querySingleFloat(t, ctx, c, "SELECT aff_quota FROM user_affiliates WHERE user_id=$1", first.ID))
	require.Zero(t, querySingleInt(t, ctx, c, "SELECT COUNT(*) FROM user_affiliate_ledger WHERE source_order_id=$1 AND (clawed_amount>0 OR action='rebate_clawback')", order.ID))
	mustSeedAffiliateQuota(t, ctx, c, second.ID, 2, 0, 2)
	total, ids, err := repo.ClawbackRebateForRefund(ctx, order.ID, 100, 100)
	require.NoError(t, err)
	require.Equal(t, 4.0, total)
	require.Equal(t, []int64{first.ID, second.ID}, ids)
}

func TestAffiliateRisk_InvalidAmounts(t *testing.T) {
	ctx := context.Background()
	c := testEntClient(t)
	repo := NewAffiliateRepository(c, integrationDB)
	u := mustCreateCommittedAffiliateWithdrawUser(t, "invalid", 1, 0, 1)
	order := mustCreateAttemptOrder(t, ctx, c, "invalid")
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err := repo.AccrueQuota(ctx, u.ID, order.UserID, v, 0, &order.ID, 0)
		require.Error(t, err)
		_, err = repo.WithdrawQuota(ctx, u.ID, v, newAffiliateWithdrawOperationID("invalid"))
		require.ErrorIs(t, err, service.ErrAffiliateWithdrawAmountInvalid)
		_, _, err = repo.ClawbackRebateForRefund(ctx, order.ID, v, 100)
		require.Error(t, err)
	}
	applied, err := repo.AccrueQuota(ctx, u.ID, order.UserID, 0.000000001, 0, &order.ID, 0)
	require.NoError(t, err)
	require.Zero(t, applied)
	require.Zero(t, querySingleInt(t, ctx, c, "SELECT COUNT(*) FROM user_affiliate_ledger WHERE user_id=$1", u.ID))
	require.Equal(t, 1.0, querySingleFloat(t, ctx, c, "SELECT aff_quota FROM user_affiliates WHERE user_id=$1", u.ID))
}

type riskSettings struct{ service.SettingRepository }

func (riskSettings) GetValue(_ context.Context, key string) (string, error) {
	switch key {
	case service.SettingKeyAffiliateEnabled:
		return "true", nil
	case service.SettingKeyAffiliateRebateRate:
		return "10", nil
	case service.SettingKeyAffiliateRebatePerInviteeCap:
		return "10", nil
	}
	return "0", nil
}

type riskCapBarrier struct {
	service.AffiliateRepository
	ready   chan struct{}
	release chan struct{}
}

func (b *riskCapBarrier) GetAccruedRebateFromInvitee(ctx context.Context, inviter, buyer int64) (float64, error) {
	n, err := b.AffiliateRepository.GetAccruedRebateFromInvitee(ctx, inviter, buyer)
	b.ready <- struct{}{}
	select {
	case <-b.release:
		return n, err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// Both stale pre-checks see room for eight, but the second audit must report two.
func TestAffiliateRisk_ConcurrentCapReturnsActualCredit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := testEntClient(t)
	inviter := mustCreateCommittedAffiliateWithdrawUser(t, "risk-cap", 0, 0, 0)
	buyer := mustCreateCommittedAffiliateWithdrawUser(t, "risk-cap-buyer", 0, 0, 0)
	repo := &riskCapBarrier{NewAffiliateRepository(c, integrationDB), make(chan struct{}, 2), make(chan struct{})}
	bound, err := repo.BindInviter(ctx, buyer.ID, inviter.ID)
	require.NoError(t, err)
	require.True(t, bound)
	svc := service.NewAffiliateService(repo, service.NewSettingService(riskSettings{}, nil), nil, nil)
	type credit struct {
		order int64
		value float64
		err   error
	}
	results := make(chan credit, 2)
	for i := 0; i < 2; i++ {
		id := mustCreateClawbackOrder(t, ctx, c, buyer.ID, 80)
		go func() {
			value, err := svc.AccrueInviteRebateForOrder(ctx, buyer.ID, 80, &id)
			results <- credit{id, value, err}
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-repo.ready:
		case <-ctx.Done():
			t.Fatal("cap pre-check timed out")
		}
	}
	close(repo.release)
	first, second := <-results, <-results
	for _, r := range []credit{first, second} {
		require.NoError(t, r.err)
		require.Equal(t, r.value, querySingleFloat(t, ctx, c, "SELECT amount FROM user_affiliate_ledger WHERE action='accrue' AND source_order_id=$1", r.order))
	}
	require.ElementsMatch(t, []float64{8, 2}, []float64{first.value, second.value})
	require.Equal(t, 10.0, querySingleFloat(t, ctx, c, "SELECT aff_quota FROM user_affiliates WHERE user_id=$1", inviter.ID))
}

func TestAffiliateRisk_WithdrawalVersusRefund(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := testEntClient(t)
	repo := NewAffiliateRepository(client, integrationDB)
	inviter := mustCreateCommittedAffiliateWithdrawUser(t, "race", 0, 10, 10)
	order := mustCreateAttemptOrder(t, ctx, client, "risk-race")
	seedClawbackAccrue(t, ctx, client, inviter.ID, order.UserID, order.ID, 10, "-1 second")
	op := newAffiliateWithdrawOperationID("race")
	start := make(chan struct{})
	withdraw, refund := make(chan error, 1), make(chan error, 1)
	go func() { <-start; _, err := repo.WithdrawQuota(ctx, inviter.ID, 10, op); withdraw <- err }()
	go func() { <-start; _, _, err := repo.ClawbackRebateForRefund(ctx, order.ID, 100, 100); refund <- err }()
	close(start)
	require.NoError(t, <-refund)
	err := <-withdraw
	want := 0.0
	if err == nil {
		want = -10
		replay, err := repo.WithdrawQuota(ctx, inviter.ID, 10, op)
		require.NoError(t, err)
		require.True(t, replay.Replayed)
	} else {
		require.ErrorIs(t, err, service.ErrAffiliateQuotaInsufficient)
	}
	require.Equal(t, want, querySingleFloat(t, ctx, client, "SELECT aff_quota FROM user_affiliates WHERE user_id=$1", inviter.ID))
	require.Zero(t, querySingleFloat(t, ctx, client, "SELECT aff_frozen_quota FROM user_affiliates WHERE user_id=$1", inviter.ID))
	require.Equal(t, 1, querySingleInt(t, ctx, client, "SELECT COUNT(*) FROM user_affiliate_ledger WHERE user_id=$1 AND action='rebate_clawback'", inviter.ID))
	require.Equal(t, -want, querySingleFloat(t, ctx, client, "SELECT COALESCE(SUM(amount),0) FROM user_affiliate_ledger WHERE user_id=$1 AND action='withdraw'", inviter.ID))
}
