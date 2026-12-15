-- Historical amounts are not rewritten. Unknown sources remain explicitly unknown.
ALTER TABLE user_affiliate_ledger ADD COLUMN source_type text NOT NULL DEFAULT 'legacy_unknown';
ALTER TABLE user_affiliate_ledger ADD COLUMN source_id bigint;
ALTER TABLE user_affiliate_ledger ADD COLUMN source_event_id text;
UPDATE user_affiliate_ledger SET source_type='payment_order', source_id=source_order_id
WHERE source_order_id IS NOT NULL;
-- Historical duplicates are retained; only new events receive an idempotency key.
CREATE UNIQUE INDEX affiliate_source_event_unique ON user_affiliate_ledger(source_event_id,user_id,action) WHERE source_event_id IS NOT NULL;
CREATE INDEX affiliate_source_lookup ON user_affiliate_ledger(source_type,source_id) WHERE action='accrue';

-- Immutable credit snapshots survive deletion/editing of redeem-code display rows.
CREATE TABLE affiliate_credit_sources (
 source_type text NOT NULL, source_id bigint NOT NULL,
 user_id bigint NOT NULL, amount double precision NOT NULL CHECK(amount>0),
 payment_order_id bigint, actor_id bigint, state text NOT NULL DEFAULT 'active' CHECK(state IN ('active','revoked')),
 created_at timestamptz NOT NULL DEFAULT NOW(), revoked_at timestamptz,
 PRIMARY KEY(source_type,source_id)
);
CREATE FUNCTION snapshot_affiliate_credit_source() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.status='used' AND NEW.used_by IS NOT NULL AND NEW.value>0 AND NEW.type IN ('balance','admin_balance') THEN
  INSERT INTO affiliate_credit_sources(source_type,source_id,user_id,amount,payment_order_id)
  VALUES(CASE WHEN NEW.type='admin_balance' THEN 'admin_adjustment' ELSE 'redeem_code' END,NEW.id,NEW.used_by,NEW.value,(SELECT id FROM payment_orders WHERE recharge_code=NEW.code LIMIT 1))
  ON CONFLICT DO NOTHING;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER snapshot_affiliate_credit_source AFTER INSERT OR UPDATE ON redeem_codes FOR EACH ROW EXECUTE FUNCTION snapshot_affiliate_credit_source();
-- No historical unknown ledger matching is guessed.

CREATE TABLE admin_balance_operations (
 operation_key text PRIMARY KEY, payload text NOT NULL, user_id bigint NOT NULL,
 created_at timestamptz NOT NULL DEFAULT NOW()
);
