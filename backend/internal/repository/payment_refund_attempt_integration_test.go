//go:build integration

package repository

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func mustCreateAttemptOrder(t *testing.T, ctx context.Context, client *dbent.Client, label string) *dbent.PaymentOrder {
	t.Helper()
	u := mustCreateAffiliateWithdrawUser(t, client, "att-"+label)
	order, err := client.PaymentOrder.Create().
		SetUserID(u.ID).
		SetUserEmail(u.Email).
		SetUserName(u.Username).
		SetAmount(100).
		SetPayAmount(100).
		SetFeeRate(0).
		SetRechargeCode(fmt.Sprintf("ATTEMPT-%d", time.Now().UnixNano())).
		SetOutTradeNo(fmt.Sprintf("sub2_attempt_%d", time.Now().UnixNano())).
		SetPaymentType(payment.TypeAlipay).
		SetPaymentTradeNo(fmt.Sprintf("trade_attempt_%d", time.Now().UnixNano())).
		SetOrderType(payment.OrderTypeBalance).
		SetStatus(service.OrderStatusCompleted).
		SetExpiresAt(time.Now().Add(time.Hour)).
		SetClientIP("127.0.0.1").
		SetSrcHost("api.example.com").
		Save(ctx)
	require.NoError(t, err)
	return order
}

func TestPaymentRefundAttemptStore_LifecycleAndAuditUniqueness(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	txCtx := dbent.NewTxContext(ctx, tx)
	client := tx.Client()
	store := NewPaymentRefundAttemptRepository(client)
	order := mustCreateAttemptOrder(t, txCtx, client, "lifecycle")

	a1, err := store.CreateClaimedAttempt(txCtx, order.ID, 100, "100.00", "r1", payment.DeductionTypeBalance, 0, 0, 100)
	require.NoError(t, err)
	require.Equal(t, 1, a1.AttemptNo)
	require.Equal(t, fmt.Sprintf("sub2-rfa-%d", a1.ID), a1.RefundRequestNo)
	a2, err := store.CreateClaimedAttempt(txCtx, order.ID, 60, "60.00", "r2", payment.DeductionTypeBalance, 0, 0, 60)
	require.NoError(t, err)
	require.Equal(t, 2, a2.AttemptNo)

	open, err := store.GetOpenAttempt(txCtx, order.ID)
	require.NoError(t, err)
	require.NotNil(t, open) // newest open attempt wins

	applied, err := store.MarkSucceeded(txCtx, a1.ID, "ch-1")
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = store.MarkSucceeded(txCtx, a1.ID, "ch-1")
	require.NoError(t, err)
	require.False(t, applied) // exactly-once settlement CAS

	applied, err = store.MarkGatewayPending(txCtx, a2.ID, "ch-2", "waiting")
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = store.MarkSucceeded(txCtx, a2.ID, "ch-2")
	require.NoError(t, err)
	require.True(t, applied) // CAS second branch: gateway_pending -> succeeded
	applied, err = store.MarkFailed(txCtx, a2.ID, "late")
	require.NoError(t, err)
	require.False(t, applied) // already terminal

	open, err = store.GetOpenAttempt(txCtx, order.ID)
	require.NoError(t, err)
	require.Nil(t, open)

	// Audit: same (attempt, action) twice -> one row; different attempts -> independent rows.
	require.NoError(t, store.WriteAttemptAudit(txCtx, a1.ID, order.ID, "REFUND_SUCCESS", "{}", "admin"))
	require.NoError(t, store.WriteAttemptAudit(txCtx, a1.ID, order.ID, "REFUND_SUCCESS", "{}", "admin"))
	require.NoError(t, store.WriteAttemptAudit(txCtx, a2.ID, order.ID, "REFUND_SUCCESS", "{}", "admin"))
	rows, err := client.QueryContext(txCtx,
		`SELECT COUNT(*) FROM payment_audit_logs WHERE action='REFUND_SUCCESS' AND order_id=$1 AND refund_attempt_id IS NOT NULL`,
		strconv.FormatInt(order.ID, 10))
	require.NoError(t, err)
	require.True(t, rows.Next())
	var count int
	require.NoError(t, rows.Scan(&count))
	require.NoError(t, rows.Close())
	require.Equal(t, 2, count)

	// Legacy (attempt_id NULL) rows keep the old (order_id, action) single-row guarantee.
	_, err = client.PaymentAuditLog.Create().
		SetOrderID(strconv.FormatInt(order.ID, 10)).SetAction("REFUND_SUCCESS").SetDetail("{}").SetOperator("legacy").Save(txCtx)
	if err == nil { // first legacy row succeeds
		_, err = client.PaymentAuditLog.Create().
			SetOrderID(strconv.FormatInt(order.ID, 10)).SetAction("REFUND_SUCCESS").SetDetail("{}").SetOperator("legacy2").Save(txCtx)
		require.Error(t, err, "legacy partial unique must reject the second NULL-attempt row")
	}
}

// helper: committed edges must never contain a cycle.
func affiliateEdgesAcyclic(t *testing.T, ctx context.Context, client *dbent.Client, ids []int64) {
	t.Helper()
	inviters := map[int64]int64{}
	for _, id := range ids {
		inv := queryAffiliateInviter(t, ctx, client, id)
		if inv != nil {
			inviters[id] = *inv
		}
	}
	for start := range inviters {
		cur, seen := start, map[int64]bool{}
		for hop := 0; hop <= len(ids); hop++ {
			if seen[cur] {
				require.FailNowf(t, "affiliate cycle", "cycle reachable from %d", start)
			}
			seen[cur] = true
			nxt, ok := inviters[cur]
			if !ok {
				break
			}
			cur = nxt
		}
	}
}

func TestAffiliateRepository_BindInviter_ConcurrentTriangleNoCycle(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := NewAffiliateRepository(client, integrationDB)

	a := mustCreateCommittedAffiliateWithdrawUser(t, "tri-a", 0, 0, 0)
	b := mustCreateCommittedAffiliateWithdrawUser(t, "tri-b", 0, 0, 0)
	c := mustCreateCommittedAffiliateWithdrawUser(t, "tri-c", 0, 0, 0)
	ids := []int64{a.ID, b.ID, c.ID}

	edges := [][2]int64{{a.ID, b.ID}, {b.ID, c.ID}, {c.ID, a.ID}}
	errs := make([]error, 3)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, e := range edges {
		wg.Add(1)
		go func(i int, e [2]int64) { defer wg.Done(); <-start; _, errs[i] = repo.BindInviter(ctx, e[0], e[1]) }(i, e)
	}
	close(start)
	wg.Wait()

	affiliatesEdges := 0
	for _, id := range ids {
		if inv := queryAffiliateInviter(t, ctx, client, id); inv != nil {
			affiliatesEdges++
		}
	}
	require.Less(t, affiliatesEdges, 3) // the closing edge must be rejected
	affiliateEdgesAcyclic(t, ctx, client, ids)
	failed := 0
	for _, err := range errs {
		if err != nil {
			require.ErrorIs(t, err, service.ErrAffiliateCycleDetected)
			failed++
		}
	}
	require.GreaterOrEqual(t, failed, 1)
}

func TestAffiliateRepository_BindInviter_ConcurrentFourRingNoCycle(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := NewAffiliateRepository(client, integrationDB)

	users := make([]*service.User, 4)
	for i := range users {
		users[i] = mustCreateCommittedAffiliateWithdrawUser(t, fmt.Sprintf("ring4-%d", i), 0, 0, 0)
	}
	ids := []int64{users[0].ID, users[1].ID, users[2].ID, users[3].ID}
	edges := [][2]int64{{ids[0], ids[1]}, {ids[1], ids[2]}, {ids[2], ids[3]}, {ids[3], ids[0]}}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, e := range edges {
		wg.Add(1)
		go func(e [2]int64) { defer wg.Done(); <-start; _, _ = repo.BindInviter(ctx, e[0], e[1]) }(e)
	}
	close(start)
	wg.Wait()
	bound := 0
	for _, id := range ids {
		if inv := queryAffiliateInviter(t, ctx, client, id); inv != nil {
			bound++
		}
	}
	require.Less(t, bound, 4)
	affiliateEdgesAcyclic(t, ctx, client, ids)
}
