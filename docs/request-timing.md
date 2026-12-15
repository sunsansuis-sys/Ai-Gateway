# Chat Completions 请求耗时观测

本轮在 OpenAI 网关的 Chat Completions handler 中启用，每次选号/转发尝试写一条 INFO 结构化日志：`openai_chat_completions.attempt_timing`。无需新增数据库字段或配置；日志级别须允许 INFO。其他入口暂不启用收集器。

## 字段与口径

| 字段 | 含义 |
| --- | --- |
| `request_id` / `client_request_id` | 沿用请求日志中间件的关联 ID |
| `attempt` | 本次逻辑请求内的尝试序号，从 1 开始；重试、账号切换、利润否决后重选各增加一次 |
| `account_id` | 最终选中账号；选号失败时为 0 |
| `outcome` | success / selection_failed / slot_failed / profit_vetoed / forward_failed / forward_incomplete |
| `client_canceled` | 记录日志时原始请求上下文是否取消或到期 |
| `account_slot_wait_ms` | 本次尝试中账号许可申请和排队退避的累计耗时，浮点毫秒；包含调度器预先抢槽、快速抢槽与排队，不重复计算排队中的轮询 |
| `http_connection_wait_ms` | 本次尝试内模型上游 HTTP 的 GetConn 到 GotConn 累计耗时，浮点毫秒；连接获取失败/取消时计至 HTTP 调用返回 |
| `http_connection_requests` | GetConn 事件次数，含未成功取得连接的请求 |
| `http_connections` | GotConn 次数 |
| `http_connections_reused` | GotConn 中 Reused=true 的次数 |
| `forward_ttft_ms` | 直接沿用本次转发结果的 FirstTokenMs；没有观测值时为 null，绝不填 0；流中错误携带结果时仍记录 |

`account_slot_wait_ms` 不包含用户并发等待、选号评分、余额校验和上游生成。一次选号可能尝试多个候选账号，此值覆盖这次选号的全部账号抢槽操作，不能解读为只在最终账号上等待的时间。

`http_connection_wait_ms` 包含连接池等待，以及新连接所需的 DNS/TCP/TLS，不等于纯连接池排队。取得连接后的上游响应头等待、生成、SSE 读取和 usage 收尾均不计入。一次转发内部重试或重定向的连接获取会累加。自定义 Transport 若不发 httptrace 回调，计数为 0，表示未观测到连接，不能据此认定没有等待。

TTFT 保持原有转发分支的语义：原生 Chat 路径目前记录首个非 usage-only 数据帧，Responses 桥接可能记录首个事件；它不保证等于首个有效文本 token，也不等于客户端从发起请求到收到文本的端到端耗时。本轮只关联现有 TTFT，不修改协议解析或计费。连接等待通常已包含在转发 TTFT 中，不应再相加；账号许可等待位于转发之前。失败重试不能简单求和各尝试的 TTFT。

## 查看与定位

在项目 deploy 目录运行：

```powershell
docker compose -f docker-compose.dev.yml logs --no-color sub2api | Select-String 'openai_chat_completions.attempt_timing'
```

用同一个 `request_id` 关联尝试，按 `attempt` 排序：

- 许可等待长：优先检查窗口、在途请求及排队。
- 连接等待长：结合连接获取和复用次数检查连接池、DNS、TCP/TLS。
- 两段等待短、TTFT 长：进一步检查上游响应及转发处理。
- `forward_ttft_ms=null`：非流式、首段前失败或该分支未返回 TTFT；不要作为 0 纳入分位数。

每次尝试一条日志，不逐 token 写日志，不记录 prompt、密钥或上游 URL。正常完成、取消收尾、失败和重试均保留记录；记录在转发完成后生成，因此长时间流式请求需要等结束或收尾超时。

## 针对性验证

在 backend 目录使用 Go 1.27.4：

```sh
go test -tags unit -count=1 -timeout=120s -run 'TestSlotNestedAndAttemptIsolation|TestHTTPWait|TestHTTPAbortedWait|TestChatAttemptTiming|TestChatTiming|TestUpstreamConnection|TestStreamingAccountSlotHeldThroughDrain|TestAcquireResponsesAccountSlotProfitRecheck|TestHTTPUpstreamDrain|TestUpstreamDrain|TestAccountAIMD' ./internal/pkg/gatewaytiming ./internal/handler ./internal/repository ./internal/service ./internal/pkg/httputil
```

独立端到端验收：部署本轮源码，用 QA 账号并发上限 1 制造第二请求排队，确认第二请求许可等待增长；以低 MaxConnsPerHost 和占用连接制造连接等待；观察冷连接与复用连接计数；触发一次账号切换，确认相同 request_id 下产生两条不同 attempt，前一次计时不污染后一次。复测 SSE 取消收尾和 usage 只入账一次。

本轮不新增前端图表或持久化查询接口。单元测试和本地 HTTP 集成测试不能代替部署后的独立验收。

## 本轮验证结果

2026-12-06，基于 c25fbef 工作区，在本地 golang:1.27.4-alpine 容器中执行上述命令：gatewaytiming、handler、repository、service、httputil 五个包的针对性测试全部通过，命令退出码为 0。覆盖计时嵌套去重、尝试隔离、连接复用、真实连接池排队和取消、上下文脱离后的埋点保留、TTFT 缺失及流中错误、SSE 许可收尾与 AIMD 回归。git diff --check 通过。本轮未重建或部署网关，端到端验收仍由独立测试执行。
