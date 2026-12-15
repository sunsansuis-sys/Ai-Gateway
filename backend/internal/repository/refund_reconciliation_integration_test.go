//go:build integration

package repository

import (
	"context"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"os"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/stretchr/testify/require"
)

// Exercise the shipped read-only report against the migrated PostgreSQL schema,
// including a positive finding rather than only validating an empty database.
func TestRefundReconciliationReadOnlyReport(t *testing.T) {
	ctx := context.Background()
	client := integrationEntClient
	order := mustCreateAttemptOrder(t, ctx, client, "reconciliation")
	store := NewPaymentRefundAttemptRepository(client)
	attempt, err := store.CreateClaimedAttempt(ctx, order.ID, 20, "20.00", "report fixture", payment.DeductionTypeBalance, 0, 0, 20)
	require.NoError(t, err)
	applied, err := store.MarkSucceeded(ctx, attempt.ID, "report-refund")
	require.NoError(t, err)
	require.True(t, applied)
	// Mixed local + external totals use the same rounding as payment_orders.
	// A linked local event must not be counted a second time.
	mixed := mustCreateAttemptOrder(t, ctx, client, "mixed-report")
	_, err = client.PaymentOrder.UpdateOneID(mixed.ID).SetPayAmount(300).SetRefundAmount(43.33).Save(ctx)
	require.NoError(t, err)
	a, err := store.CreateClaimedAttempt(ctx, mixed.ID, 10, "30.00", "mixed", payment.DeductionTypeNone, 0, 0, 0)
	require.NoError(t, err)
	_, err = store.MarkSucceeded(ctx, a.ID, "rf_report")
	require.NoError(t, err)
	_, err = client.ExecContext(ctx, `INSERT INTO external_refund_events(provider_key,instance_id,refund_no,order_id,trade_no,amount,status)
        VALUES ('fixture','1','applied-' || $1::text,$1::bigint,'t',100,'applied'),
               ('fixture','1','linked-' || $1::text,$1::bigint,'t',30,'linked')`, mixed.ID)
	require.NoError(t, err)
	orphan := mustCreateAffiliateWithdrawUser(t, client, "report-missing")
	seedClawbackAccrue(t, ctx, client, orphan.ID, order.UserID, order.ID, 1, "1 hour")
	script, err := os.ReadFile("../../../tools/reconciliation/refund_affiliate_readonly.sql")
	require.NoError(t, err)
	conn, err := integrationDB.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	// Ensure the read-only transaction is released even on assertion failure.
	defer conn.ExecContext(ctx, "ROLLBACK")
	rows, err := conn.QueryContext(ctx, string(script))
	require.NoError(t, err)
	defer rows.Close()
	found, missingProfile, orderMismatch := false, false, false
	for {
		columns, err := rows.Columns()
		require.NoError(t, err)
		for rows.Next() {
			values := make([]any, len(columns))
			dest := make([]any, len(columns))
			for i := range values {
				dest[i] = &values[i]
			}
			require.NoError(t, rows.Scan(dest...))
			byName := make(map[string]any, len(columns))
			for i, name := range columns {
				byName[name] = values[i]
			}
			if byName["user_id"] == orphan.ID && byName["missing_profile"] == true {
				missingProfile = true
			}
			if byName["finding"] != nil {
				require.NotEqual(t, mixed.ID, byName["order_id"], "valid mixed refund should reconcile")
				if byName["order_id"] == order.ID {
					orderMismatch = true
				}
			}
			idIndex, countIndex := -1, -1
			for i, name := range columns {
				if name == "attempt_id" {
					idIndex = i
				}
				if name == "success_audit_count" {
					countIndex = i
				}
			}
			if idIndex >= 0 && countIndex >= 0 && values[idIndex] == attempt.ID {
				require.Equal(t, int64(0), values[countIndex])
				found = true
			}
		}
		require.NoError(t, rows.Err())
		if !rows.NextResultSet() {
			break
		}
	}
	require.NoError(t, rows.Err())
	require.True(t, found, "missing success audit must be reported")
	require.True(t, missingProfile, "orphaned ledger must be reported")
	require.True(t, orderMismatch, "unrecorded local success must be reported")
	fresh, err := store.GetOpenAttempt(ctx, order.ID)
	require.NoError(t, err)
	require.Nil(t, fresh)
	var audits int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM payment_audit_logs WHERE refund_attempt_id=$1", attempt.ID).Scan(&audits))
	require.Zero(t, audits, "report must not repair the missing audit")
}

func TestPaymentRefundAttemptStore_ConcurrentTerminalAndRollback(t *testing.T) {
	ctx := context.Background()
	client := integrationEntClient
	store := NewPaymentRefundAttemptRepository(client)
	order := mustCreateAttemptOrder(t, ctx, client, "terminal-race")
	a, err := store.CreateClaimedAttempt(ctx, order.ID, 20, "20.00", "race", payment.DeductionTypeBalance, 0, 0, 20)
	require.NoError(t, err)
	start := make(chan struct{})
	var wg sync.WaitGroup
	applied := make([]bool, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if i == 0 {
				applied[i], errs[i] = store.MarkSucceeded(ctx, a.ID, "rf")
			} else {
				applied[i], errs[i] = store.MarkFailed(ctx, a.ID, "closed")
			}
		}(i)
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.NotEqual(t, applied[0], applied[1], "exactly one terminal transition wins")
	fresh, err := store.GetAttempt(ctx, a.ID)
	require.NoError(t, err)
	if applied[0] {
		require.Equal(t, "succeeded", fresh.Status)
	} else {
		require.Equal(t, "failed", fresh.Status)
	}
	order = mustCreateAttemptOrder(t, ctx, client, "settle-rollback")
	a, err = store.CreateClaimedAttempt(ctx, order.ID, 20, "20.00", "rollback", payment.DeductionTypeBalance, 0, 0, 20)
	require.NoError(t, err)
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	txCtx := dbent.NewTxContext(ctx, tx)
	ok, err := store.MarkSucceeded(txCtx, a.ID, "rf")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, store.WriteAttemptAudit(txCtx, a.ID, order.ID, "REFUND_SUCCESS", "{}", "test"))
	require.NoError(t, tx.Rollback())
	fresh, err = store.GetAttempt(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, "deducted", fresh.Status)
	var audits int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM payment_audit_logs WHERE refund_attempt_id=$1", a.ID).Scan(&audits))
	require.Zero(t, audits)
}
