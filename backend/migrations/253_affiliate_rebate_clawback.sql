-- 253_affiliate_rebate_clawback.sql
-- 返利回收：ledger 行级已回收金额 + 按订单归属查询索引。
-- 资金语义：退款终态在同一事务内按订单比例回收返利；accrue 行保持不可变事实，
-- clawed_amount 记录行级回收净额，解冻/上限/展示一律按 (amount - clawed_amount) 计算。

ALTER TABLE user_affiliate_ledger
    ADD COLUMN IF NOT EXISTS clawed_amount double precision NOT NULL DEFAULT 0;

ALTER TABLE user_affiliate_ledger
    DROP CONSTRAINT IF EXISTS user_affiliate_ledger_clawed_bounds;

ALTER TABLE user_affiliate_ledger
    ADD CONSTRAINT user_affiliate_ledger_clawed_bounds
    CHECK (clawed_amount >= 0 AND clawed_amount <= amount);

CREATE INDEX IF NOT EXISTS user_affiliate_ledger_source_order_accrue
    ON user_affiliate_ledger (source_order_id)
    WHERE action = 'accrue' AND source_order_id IS NOT NULL;
