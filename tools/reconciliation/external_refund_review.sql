-- Read-only manual review queue. Never infer a refund number from this report.
SELECT id,provider_key,instance_id,refund_no,order_id,trade_no,amount,reason,created_at FROM external_refund_events WHERE status='review' ORDER BY id;
