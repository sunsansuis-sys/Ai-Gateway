-- 254_refund_attempts.sql
-- 退款尝试持久化：崩溃可恢复的退款状态机 + 按尝试区分的审计唯一键。
-- 语义：
--   1) 认领订单、重核余额、扣减/保留余额、记录实扣金额在同一事务内完成（status='deducted'）。
--   2) 提交后才调渠道；refund_request_no 为渠道侧稳定幂等标识（sub2-rfa-<attempt_id>）。
--   3) 超时/网络错=结果未知 → status='gateway_pending'，恢复入口必须先查渠道，不得直接退回余额。
--   4) 成功终态：订单状态 + 返利回收 + 审计同事务；失败终态：CAS 归还且只归还一次。
--   5) 悬挂 REFUNDING 的订单可由 QueryAndFinalizeRefund / 恢复任务按开放尝试收敛。

CREATE TABLE IF NOT EXISTS payment_refund_attempts (
    id                  BIGSERIAL PRIMARY KEY,
    order_id            BIGINT NOT NULL REFERENCES payment_orders(id) ON DELETE CASCADE,
    attempt_no          INT NOT NULL,
    status              TEXT NOT NULL DEFAULT 'deducted',
    refund_amount       DOUBLE PRECISION NOT NULL,
    gateway_amount      TEXT NOT NULL DEFAULT '',
    reason              TEXT NOT NULL DEFAULT '',
    deduction_type      TEXT NOT NULL DEFAULT '',
    subscription_id     BIGINT NOT NULL DEFAULT 0,
    sub_days_to_deduct  INT NOT NULL DEFAULT 0,
    balance_deducted    DOUBLE PRECISION NOT NULL DEFAULT 0,
    refund_request_no   TEXT NOT NULL DEFAULT '',
    provider_refund_id  TEXT NOT NULL DEFAULT '',
    error_note          TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT payment_refund_attempts_status_chk CHECK
        (status IN ('deducted', 'gateway_pending', 'succeeded', 'failed')),
    CONSTRAINT payment_refund_attempts_order_attempt_uniq UNIQUE (order_id, attempt_no)
);

CREATE INDEX IF NOT EXISTS payment_refund_attempts_open_idx
    ON payment_refund_attempts (order_id)
    WHERE status IN ('deducted', 'gateway_pending');

-- 审计行携带尝试归属；历史行为 NULL，保持旧唯一约束的幂等保护。
ALTER TABLE payment_audit_logs ADD COLUMN IF NOT EXISTS refund_attempt_id BIGINT NULL;

-- 旧 (order_id, action) 全表唯一 → 拆成两个部分唯一：
--   无尝试历史行：维持每单每动作一条（旧幂等保护不丢失）；
--   有尝试行：同一次尝试内重复收敛只生效一次，不同尝试可各自记录。
DROP INDEX IF EXISTS idx_payment_audit_logs_order_action_uniq;

CREATE UNIQUE INDEX IF NOT EXISTS payment_audit_logs_order_action_legacy_uq
    ON payment_audit_logs (order_id, action)
    WHERE refund_attempt_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS payment_audit_logs_attempt_action_uq
    ON payment_audit_logs (refund_attempt_id, action)
    WHERE refund_attempt_id IS NOT NULL;
