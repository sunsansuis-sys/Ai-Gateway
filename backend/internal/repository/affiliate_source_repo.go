package repository

import (
	"context"
	"database/sql"
	"fmt"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// RevokeCreditSource reverses the original credit and its rebates atomically.
func (r *affiliateRepository) RevokeCreditSource(ctx context.Context, source service.AffiliateSource) (int64, []int64, error) {
	if source.ID <= 0 || (source.Type != "redeem_code" && source.Type != "admin_adjustment") {
		return 0, nil, fmt.Errorf("unsupported credit source")
	}
	var userID int64
	var inviters []int64
	err := r.withTx(ctx, func(txCtx context.Context, client *dbent.Client) error {
		rows, err := client.QueryContext(txCtx, `SELECT user_id,amount,state,payment_order_id FROM affiliate_credit_sources WHERE source_type=$1 AND source_id=$2 FOR UPDATE`, source.Type, source.ID)
		if err != nil {
			return err
		}
		var amount float64
		var state string
		var paymentOrderID sql.NullInt64
		if !rows.Next() {
			rows.Close()
			return fmt.Errorf("credit source not found; historical sources require manual reconciliation")
		}
		err = rows.Scan(&userID, &amount, &state, &paymentOrderID)
		rows.Close()
		if err != nil {
			return err
		}
		if state == "revoked" {
			return nil
		}
		// Payment-generated codes must go through the channel refund state machine.
		if paymentOrderID.Valid {
			return fmt.Errorf("payment credit requires payment refund")
		}
		res, err := client.ExecContext(txCtx, `UPDATE users SET balance=balance-$1,updated_at=NOW() WHERE id=$2 AND deleted_at IS NULL AND balance >= $1`, amount, userID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return service.ErrBalanceNegative
		}
		_, inviters, err = r.clawbackSource(txCtx, source, amount, amount)
		if err != nil {
			return err
		}
		_, err = client.ExecContext(txCtx, `UPDATE affiliate_credit_sources SET state='revoked',revoked_at=NOW() WHERE source_type=$1 AND source_id=$2`, source.Type, source.ID)
		return err
	})
	return userID, inviters, err
}
