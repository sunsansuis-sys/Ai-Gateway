CREATE TABLE IF NOT EXISTS external_refund_events (
 id BIGSERIAL PRIMARY KEY, provider_key TEXT NOT NULL, instance_id TEXT NOT NULL,
 refund_no TEXT NOT NULL, order_id BIGINT, trade_no TEXT NOT NULL,
 amount DOUBLE PRECISION NOT NULL, status TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '',
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 UNIQUE(provider_key,instance_id,refund_no)
);
