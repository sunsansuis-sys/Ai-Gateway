# AI Gateway 二次开发说明

本项目基于 [Wei-Shaw/Sub2API](https://github.com/Wei-Shaw/sub2api)，以 [0f6671457](https://github.com/Wei-Shaw/sub2api/commit/0f6671457) 为开发基线，保留原项目提交历史和 [LGPL 许可证](../LICENSE)。下列内容说明本仓库的改动与验证范围。

## 核心改动

| 模块 | 实现与验证入口 |
| --- | --- |
| 账号调度 | [AIMD 窗口](../backend/internal/repository/account_aimd.go)通过 Redis 共享账号并发状态。区分并发拒绝与速率限制，成功反馈后逐步恢复窗口。 |
| 路由与恢复 | [前缀亲和](../backend/internal/service/openai_prefix_affinity.go)支持在账号繁忙时让位。[Chat Completions](../backend/internal/handler/openai_chat_completions.go) 在 503 后无可用备选且尚未开始流式输出时，可尝试[短冷却探测](../backend/internal/service/openai_account_model_transient.go)。 |
| 请求与传输 | [推理参数扫描](../backend/internal/service/openai_reasoning_scan.go)、[SSE 用量解析回归](../backend/internal/service/sse_usage_scan_test.go)、[连接池测试](../backend/internal/repository/http_upstream_performance_test.go)与 [TLS 超时测试](../backend/internal/pkg/tlsfingerprint/dialer_timeout_test.go)。 |
| 返利风控 | [返利仓储](../backend/internal/repository/affiliate_repo.go)按来源追踪冻结和可用额度，支持分次退款追回与重复回调处理。[异常场景测试](../backend/internal/repository/affiliate_risk_integration_test.go)覆盖并发和回滚。[只读对账](../tools/reconciliation/refund_affiliate_readonly.sql)供人工核查。 |
| Issue 巡检 | [巡检工具](../tools/issue_patrol/README.md)结合 Git 检索、Go SSA 调用图、两轮模型核验和飞书复核。支付相关问题保留人工复核入口。 |

## 本地验收

使用隔离的网关、PostgreSQL、Redis 和两路模拟 SSE 上游。模拟上游首段延迟约 40 ms，返回固定用量样本。以下结果仅描述本机实验，无法推断真实供应商延迟、缓存节省、生产容量或线上可用率。

| 实验 | 测试条件 | 实测结果 |
| --- | --- | --- |
| 连续故障 | 渠道 A 故障 5 秒，恢复 5 秒后渠道 B 故障 5 秒。交换故障顺序，每种顺序重复两轮 | 700 次请求均成功，实际触发的 16 次上游 503 均完成切换 |
| 资源专项 | 预热 5 分钟、每秒 2 次请求持续 8 小时、空载 15 分钟 | 58,200 次请求均成功，58,200 条唯一用量记录与余额核对一致 |
| 延迟与资源 | 比较 8 小时首尾各 7,200 次请求及首末小时主机采样 | TTFT P99 从 62.88 ms 到 61.61 ms。RSS 中位数从 123.00 到 123.75 MiB，文件描述符中位数均为 152 |

参见[压测脚本及复现步骤](../tools/performance/soak/README.md)。运行前需自行准备本地网关镜像与可执行文件。测试产物、真实上游凭据、飞书配置、数据库和本机任务配置不随仓库分发。

## 构建与配置

在仓库根目录执行 `docker build -t ai-gateway:local .` 构建当前源码。参考[部署环境变量模板](../deploy/.env.example)配置本地环境，使用自行构建的镜像。高级调度、AIMD 和前缀亲和等功能由配置控制。模型服务、支付和飞书集成需独立授权与配置。
