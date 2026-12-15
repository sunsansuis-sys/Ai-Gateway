-- Requires migrations 253-256. READ ONLY: findings are review candidates,
-- never repair instructions. No credentials or user names are selected.
BEGIN TRANSACTION READ ONLY;

-- State-machine anomalies, including legacy pending orders without attempts.
WITH attempts AS (
 SELECT order_id,
        COUNT(*) FILTER (WHERE status IN ('deducted','gateway_pending')) AS open_count,
        COALESCE(SUM(refund_amount::numeric) FILTER (WHERE status='succeeded'),0) AS succeeded_amount
 FROM payment_refund_attempts GROUP BY order_id
), external AS (
 SELECT order_id,SUM(amount::numeric) AS channel_amount
 FROM external_refund_events WHERE status='applied' GROUP BY order_id
)
SELECT o.id AS order_id,o.status,COALESCE(a.open_count,0) AS open_attempts,
       o.refund_amount,COALESCE(a.succeeded_amount,0) AS succeeded_amount,
       COALESCE(e.channel_amount,0) AS external_channel_amount,
       CASE WHEN a.open_count>1 THEN 'multiple_open_attempts'
            WHEN o.status IN ('REFUNDING','REFUND_PENDING') AND COALESCE(a.open_count,0)=0 THEN 'pending_without_open_attempt_review_legacy'
            WHEN a.open_count>0 AND o.status NOT IN ('REFUNDING','REFUND_PENDING') THEN 'open_attempt_order_state_mismatch'
            ELSE 'successful_refund_amount_mismatch' END AS finding
FROM payment_orders o LEFT JOIN attempts a ON a.order_id=o.id
LEFT JOIN external e ON e.order_id=o.id
WHERE a.open_count>1
 OR (o.status IN ('REFUNDING','REFUND_PENDING') AND COALESCE(a.open_count,0)=0)
 OR (a.open_count>0 AND o.status NOT IN ('REFUNDING','REFUND_PENDING'))
 OR (e.channel_amount IS NOT NULL AND o.pay_amount<=0)
 OR ((a.succeeded_amount>0 OR e.channel_amount IS NOT NULL)
     AND ROUND(COALESCE(a.succeeded_amount,0) +
         COALESCE(e.channel_amount*o.amount/NULLIF(o.pay_amount,0),0),2)<>o.refund_amount)
ORDER BY o.id;

-- Invalid identifiers/amounts, and old held attempts (age is not proof of failure).
SELECT id AS attempt_id,order_id,status,refund_request_no,refund_amount,gateway_amount,
       created_at,updated_at
FROM payment_refund_attempts
WHERE refund_request_no='' OR refund_amount<=0
 OR refund_amount::text IN ('NaN','Infinity','-Infinity')
 OR gateway_amount !~ '^[0-9]+([.][0-9]+)?$'
 OR (status IN ('deducted','gateway_pending') AND updated_at<NOW()-INTERVAL '30 minutes')
ORDER BY id;

SELECT a.id AS attempt_id,a.order_id,COUNT(l.id) AS success_audit_count
FROM payment_refund_attempts a
LEFT JOIN payment_audit_logs l ON l.refund_attempt_id=a.id AND l.action='REFUND_SUCCESS'
WHERE a.status='succeeded'
GROUP BY a.id,a.order_id HAVING COUNT(l.id)<>1 ORDER BY a.id;

-- Cumulative refund target versus source-linked rebate clawback. Unknown
-- historical sources are not guessed or silently included in this comparison.
SELECT l.id AS ledger_id,l.user_id,o.id AS order_id,l.amount,l.clawed_amount,
       ROUND(l.amount * LEAST(o.refund_amount,o.amount)/NULLIF(o.amount,0),8) AS expected_clawback
FROM user_affiliate_ledger l
JOIN payment_orders o ON o.id=COALESCE(l.source_order_id,CASE WHEN l.source_type='payment_order' THEN l.source_id END)
WHERE l.action='accrue' AND o.amount>0 AND o.refund_amount>0
 AND o.status IN ('REFUNDED','PARTIALLY_REFUNDED')
 AND l.clawed_amount::numeric(20,8)<>ROUND(l.amount * LEAST(o.refund_amount,o.amount)/NULLIF(o.amount,0),8)
ORDER BY o.id,l.id;

-- Reconstruct only from the stored ledger. Legacy missing/manual entries can
-- explain a difference; a negative available quota can legitimately be debt.
WITH ledger AS (
 SELECT user_id,
  COALESCE(SUM(amount-clawed_amount::numeric(20,8)) FILTER(WHERE action='accrue' AND frozen_until IS NOT NULL),0) AS frozen,
  COALESCE(SUM(amount-clawed_amount::numeric(20,8)) FILTER(WHERE action='accrue' AND frozen_until IS NULL),0)
   -COALESCE(SUM(amount) FILTER(WHERE action IN ('transfer','withdraw')),0) AS available,
  COUNT(*) FILTER(WHERE action='accrue' AND source_type='legacy_unknown') AS unknown_sources
 FROM user_affiliate_ledger GROUP BY user_id
)
SELECT COALESCE(a.user_id,l.user_id) AS user_id,a.user_id IS NULL AS missing_profile,
       a.aff_quota,a.aff_frozen_quota,COALESCE(l.available,0) AS ledger_available,
       COALESCE(l.frozen,0) AS ledger_frozen,COALESCE(l.unknown_sources,0) AS unknown_sources
FROM user_affiliates a FULL JOIN ledger l ON a.user_id=l.user_id
WHERE a.user_id IS NULL OR a.aff_quota<>COALESCE(l.available,0)
 OR a.aff_frozen_quota<>COALESCE(l.frozen,0)
 OR COALESCE(l.unknown_sources,0)>0
ORDER BY COALESCE(a.user_id,l.user_id);
ROLLBACK;
