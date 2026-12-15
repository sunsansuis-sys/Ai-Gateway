-- Read-only. Run with a read-only database role; no repair is performed.
BEGIN TRANSACTION READ ONLY;
WITH paid AS (
 SELECT user_id, SUM(GREATEST(amount-bonus_amount,0)) AS credited_paid_usd,
        SUM(refund_amount) AS channel_refund_amount
 FROM payment_orders WHERE order_type='balance' AND completed_at IS NOT NULL
 GROUP BY user_id
), moved AS (
 SELECT user_id,SUM(amount) AS affiliate_transfers
 FROM user_affiliate_ledger WHERE action='transfer' GROUP BY user_id
), unknown AS (
 SELECT user_id,COUNT(*) AS unknown_accruals FROM user_affiliate_ledger
 WHERE action='accrue' AND source_type='legacy_unknown' GROUP BY user_id
)
SELECT u.id,u.total_recharged,COALESCE(p.credited_paid_usd,0) AS reconstructable_paid_usd,
 u.total_recharged-COALESCE(p.credited_paid_usd,0) AS unexplained_difference,
 COALESCE(m.affiliate_transfers,0) AS known_internal_transfers,
 COALESCE(x.unknown_accruals,0) AS unknown_accruals
FROM users u LEFT JOIN paid p ON p.user_id=u.id LEFT JOIN moved m ON m.user_id=u.id
LEFT JOIN unknown x ON x.user_id=u.id ORDER BY u.id;
ROLLBACK;
-- A difference is a review candidate, NOT an automatically correct repair amount.
-- Missing/deleted orders and legacy fulfillment records can prevent reconstruction.
