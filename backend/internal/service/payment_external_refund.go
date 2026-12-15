package service

import (
	"context"
	"fmt"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/shopspring/decimal"
	"math"
	"strconv"
	"time"
)

// payment_orders.refund_amount has two decimal places. Convert the whole
// applied channel total only once, so repeated fractions don't accumulate
// rounding error or turn the next valid callback into a history mismatch.
func externalRefundTarget(o *dbent.PaymentOrder, local, external, next float64) (float64, string) {
	for _, v := range []float64{o.Amount, o.PayAmount, local, external, next, priorSuccessfulRefund(o)} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return 0, "invalid refund amount"
		}
	}
	if o.Amount <= 0 || o.PayAmount <= 0 || next <= 0 {
		return 0, "invalid refund amount"
	}
	face, paid := decimal.NewFromFloat(o.Amount), decimal.NewFromFloat(o.PayAmount)
	prior := decimal.NewFromFloat(priorSuccessfulRefund(o))
	base := decimal.NewFromFloat(local).Mul(paid).Add(decimal.NewFromFloat(external).Mul(face))
	if !base.DivRound(paid, 2).Equal(prior) {
		return 0, "legacy refund history requires reconciliation"
	}
	cumulative := base.Add(decimal.NewFromFloat(next).Mul(face))
	if cumulative.GreaterThan(face.Mul(paid)) {
		return 0, "cumulative refund exceeds order"
	}
	rounded := cumulative.DivRound(paid, 2)
	if !rounded.GreaterThan(prior) || (rounded.Equal(face) && cumulative.LessThan(face.Mul(paid))) {
		return 0, "channel refund below local precision requires reconciliation"
	}
	return rounded.InexactFloat64(), ""
}

func (s *PaymentService) handleExternalRefund(ctx context.Context, n *payment.PaymentNotification, pk string) error {
	return s.handleExternalRefundReview(ctx, n, pk, 0, pk)
}

func (s *PaymentService) handleExternalRefundReview(ctx context.Context, n *payment.PaymentNotification, pk string, reviewID int64, operator string) error {
	e := n.ExternalRefund
	if e.InstanceID == "" || e.RefundNo == "" {
		return fmt.Errorf("external refund requires instance and exact refund number; manual verification required")
	}
	if math.IsNaN(n.Amount) || math.IsInf(n.Amount, 0) || (n.Amount <= 0 && e.ReviewReason == "") {
		return fmt.Errorf("invalid external refund amount")
	}
	order, err := s.entClient.PaymentOrder.Query().Where(paymentorder.OutTradeNoEQ(n.OrderID), paymentorder.ProviderInstanceIDEQ(e.InstanceID), paymentorder.PaymentTradeNoEQ(n.TradeNo)).Only(ctx)
	if err != nil {
		return fmt.Errorf("external refund order binding: %w", err)
	}
	if e.ReviewReason != "" {
		if e.RefundNo == "notice:" {
			return fmt.Errorf("missing notification identity")
		}
		_, err = s.entClient.ExecContext(ctx, `INSERT INTO external_refund_events(provider_key,instance_id,refund_no,order_id,trade_no,amount,status,reason) VALUES($1,$2,$3,$4,$5,$6,'review',$7) ON CONFLICT(provider_key,instance_id,refund_no) DO NOTHING`, pk, e.InstanceID, e.RefundNo, order.ID, n.TradeNo, n.Amount, e.ReviewReason)
		return err
	}
	if PaymentOrderCurrency(order) != e.Currency {
		return fmt.Errorf("external refund currency mismatch")
	}
	prov, err := s.getRefundProvider(ctx, order)
	if err != nil {
		return err
	}
	if prov.ProviderKey() != pk {
		return fmt.Errorf("external refund provider mismatch")
	}
	query, ok := prov.(payment.RefundQueryProvider)
	if !ok {
		return fmt.Errorf("external refund query unsupported")
	}
	// A verified callback is a trigger; query the exact refund using the pinned account.
	resp, err := query.QueryRefund(ctx, payment.RefundQueryRequest{OrderID: order.OutTradeNo, TradeNo: order.PaymentTradeNo, RefundNo: e.RefundNo, Amount: formatGatewayRefundAmount(n.Amount, order)})
	if err != nil {
		return err
	}
	if resp == nil || resp.RefundNo != e.RefundNo {
		return fmt.Errorf("external refund identity mismatch")
	}
	if resp.Status == payment.ProviderStatusFailed {
		return nil
	}
	if resp.Status != payment.ProviderStatusSuccess && resp.Status != payment.ProviderStatusRefunded {
		return fmt.Errorf("external refund not confirmed successful")
	}
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	txCtx := dbent.NewTxContext(ctx, tx)
	if _, err = tx.ExecContext(txCtx, "UPDATE payment_orders SET id=id WHERE id=$1", order.ID); err != nil {
		return err
	}
	order, err = tx.PaymentOrder.Get(txCtx, order.ID)
	if err != nil {
		return err
	}
	// Local attempts use their established recovery path; never settle them twice.
	rows, err := tx.QueryContext(txCtx, "SELECT status,refund_amount FROM payment_refund_attempts WHERE order_id=$1 AND refund_request_no=$2", order.ID, e.RefundNo)
	if err != nil {
		return err
	}
	if rows.Next() {
		var status string
		var localAmount float64
		err = rows.Scan(&status, &localAmount)
		rows.Close()
		if err != nil {
			return err
		}
		if reviewID > 0 && (order.PayAmount <= 0 || math.Abs(localAmount-n.Amount*order.Amount/order.PayAmount) > 1e-8) {
			return fmt.Errorf("local refund amount mismatch; manual reconciliation required")
		}
		tx.Rollback()
		if status == "succeeded" {
			if reviewID > 0 {
				// A local attempt already accounts for this refund: link without adding money.
				return s.linkExternalRefundAttempt(ctx, reviewID, order.ID, operator)
			}
			return nil
		}
		if reviewID > 0 {
			return fmt.Errorf("matching local refund attempt is not successful; recover that attempt from the order before linking")
		}
		_, err = s.QueryAndFinalizeRefund(ctx, order.ID)
		return err
	}
	rows.Close()
	// Legacy local refunds without an attempt cannot be distinguished from this
	// callback. Require reconciliation instead of adding the same refund twice.
	history, err := tx.QueryContext(txCtx, `SELECT COALESCE((SELECT SUM(CAST(refund_amount AS NUMERIC)) FROM payment_refund_attempts WHERE order_id=$1 AND status='succeeded'),0),COALESCE((SELECT SUM(CAST(amount AS NUMERIC)) FROM external_refund_events WHERE order_id=$1 AND status='applied'),0)`, order.ID)
	if err != nil {
		return err
	}
	var localTotal, externalTotal float64
	if !history.Next() {
		history.Close()
		return fmt.Errorf("refund history unavailable")
	}
	err = history.Scan(&localTotal, &externalTotal)
	history.Close()
	if err != nil {
		return err
	}
	total, reason := externalRefundTarget(order, localTotal, externalTotal, n.Amount)

	if order.Status != OrderStatusCompleted && order.Status != OrderStatusPartiallyRefunded && order.Status != OrderStatusRefundFailed {
		reason = "order requires reconciliation before external refund"
	}
	if order.OrderType != payment.OrderTypeBalance {
		reason = "subscription external refund requires entitlement review"
	}
	if order.PayAmount <= 0 || order.Amount <= 0 || s.affiliateService == nil {
		reason = "invalid order amount or affiliate service unavailable"
	}
	status := "applied"
	if reason != "" {
		status = "review"
	}
	statement := `INSERT INTO external_refund_events(provider_key,instance_id,refund_no,order_id,trade_no,amount,status,reason) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(provider_key,instance_id,refund_no) DO NOTHING`
	args := []any{pk, e.InstanceID, e.RefundNo, order.ID, n.TradeNo, n.Amount, status, reason}
	if reviewID > 0 {
		statement = `UPDATE external_refund_events SET status=$7,reason=$8 WHERE provider_key=$1 AND instance_id=$2 AND refund_no=$3 AND order_id=$4 AND trade_no=$5 AND amount=$6 AND id=$9 AND status='review'`
		args = append(args, reviewID)
	}
	result, err := tx.ExecContext(txCtx, statement, args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return tx.Commit()
	}
	if reason != "" {
		return tx.Commit()
	}
	if _, err = s.affiliateService.ClawbackRebateForRefund(txCtx, order.ID, total, order.Amount); err != nil {
		return err
	}
	orderStatus := OrderStatusPartiallyRefunded
	if total >= order.Amount-1e-8 {
		total = order.Amount
		orderStatus = OrderStatusRefunded
	}
	if _, err = tx.PaymentOrder.UpdateOneID(order.ID).SetRefundAmount(total).SetRefundAt(time.Now()).SetStatus(orderStatus).Save(txCtx); err != nil {
		return err
	}
	if _, err = tx.PaymentAuditLog.Create().SetOrderID(strconv.FormatInt(order.ID, 10)).SetAction(externalAuditAction("EXTERNAL_REFUND_")).SetDetail(fmt.Sprintf("external refund %s, event=%d, cumulative=%v", e.RefundNo, reviewID, total)).SetOperator(operator).Save(txCtx); err != nil {
		return err
	}
	return tx.Commit()
}
