# 本地性能对照

在仓库根目录执行（需要 Python、Docker 和已缓存的 `golang:1.27.4-alpine` 及 Go 依赖）：

```powershell
python tools/performance/run_local.py
```

默认写入 `output/performance/时间戳/`，也可传 `--output 路径`；已有目录会拒绝覆盖。运行顺序为环境记录、行为差分、五轮微基准、三轮连接池负载，任一失败即停止。原始日志、源码指纹、JSON 和 Markdown 汇总一起保留。

容器 `--network none`，源码只读挂载，使用现有 `ai-gateway-test-gomod` / `ai-gateway-test-gobuild` 缓存。不读取支付、模型或飞书凭据，不修改运行服务及数据库。缺少缓存时失败，不自动联网下载依赖。

对照范围：

- 请求体主解析的既有 legacy/scan 实现、reasoning 参数校验、SSE usage 字段解析。相同输入同机五轮，输出耗时、字节分配及分配次数；主解析包含校验的版本作主比较。
- 真实 HTTPUpstream 对本地 HTTP/1.1 SSE 服务发请求，每轮192次，三个场景、两种配置、三轮共3456次。stable 固定账号并发参数8；changing 串行传入1/8/2/8；parallel 固定参数8、8个闭环worker。独立模式连接上限8，各场景保持相同请求数、服务端延迟与worker数。没有模拟AIMD动态窗口，也不经过账号准入。
- 首个数据时间从调用 HTTPUpstream 前到读到响应体第一个字节；不当作真实模型TTFT。连接获取指标包含新建连接时间。

默认 Go 单测跳过负载实验，显式设置 `GATEWAY_LOCAL_PERF=1` 才执行。测试断言连接复用机制、请求成功和计数回收，不对容易受机器调度干扰的耗时设置通过阈值。

这些是组件对照，不能证明完整网关吞吐、真实多账号缓存收益或线上P99。HTTP/2、TLS指纹性能和长时间CPU/内存观测需另设场景。

协议场景可通过在离线 Go 容器中添加 `GATEWAY_PERF_PROTOCOL=h2` 或 `GATEWAY_PERF_PROTOCOL=fingerprint` 执行同一个 `TestLocalPoolPerformance`。两者均使用本地可信测试证书，前者断言 HTTP/2，后者走 DoWithTLS 并断言 HTTP/1.1。每种协议需独立测试进程，避免测试根证书全局状态干扰。不代表指纹与官方客户端逐字节相同。

完整网关压测准备：新增 `mock_upstream.py`，仅监听127.0.0.1:18990，提供固定20输入/1输出token的合成Chat SSE。尚需在隔离测试网关中配置本地上游、测试账号及API key，再通过真实鉴权/调度/计费入口回读用量；不要将此模拟服务配置到真实用户分组。容器访问时需要单独设计隔离网络及监听地址，不应直接把该无认证服务暴露公网。

## 持续负载与资源监测

```powershell
python tools/performance/run_gateway.py --sustained-seconds 60
```

支持0至600秒（0保持原短测），8个闭环worker，每个请求结束后等待250ms，最多20000个持续阶段请求。首先执行原鉴权及阶梯冒烟，再持续施压；请求失败停止新增负载，等待在途请求结束。不是固定到达率压测。

每约5秒采集一次临时网关的Docker CPU%、内存用量/比例、PIDs、网络/块IO累计量，以及容器网络命名空间TCP状态计数（01=ESTABLISHED，06=TIME_WAIT，0A=LISTEN）。采样命令有15秒超时；采样失败记录并使本轮验证失败，不能把缺失数据当零。采样自身耗时会延长间隔。

输出`sustained-requests.jsonl`、`resources.jsonl`和`sustained-summary.json`。最终用量核对包含短测与持续请求，要求request_id唯一，token/账号一致，余额扣减精确匹配费用。异常与成功路径均清理临时资源。

CPU%可超过100%（多核累计）；PIDs包含线程，不等于进程数。TCP状态覆盖网关容器内所有连接，不单指上游连接；TIME_WAIT不代表活跃连接泄漏。此次未采集共享Postgres的资源，避免误归因其他业务。短时采样不能证明没有内存泄漏或确定容量上限。

## 停载恢复观测

```powershell
python tools/performance/run_gateway.py --sustained-seconds 120 --recovery-seconds 120
python tools/performance/summarize_recovery.py ../tests/loadqa_实际运行编号
```

恢复时长0至300秒，默认0。所有worker结束后停止负载采样线程，再开始恢复阶段采样，不发新请求。`resources.jsonl`用`phase=load/recovery`区分；负载吞吐的分母不包含恢复等待。恢复采样错误也导致验证失败；计费核对与清理在恢复后进行。

恢复阶段容器的后台任务仍在运行，内存无需回到起点；比较CPU、连接及内存轨迹时应结合GC、缓存和空闲连接超时，不以单个差值判断泄漏。

恢复测试可加`--smoke-max-workers 8`，将前置阶梯限定到8并发，默认仍保留16并发。2026-12-11首轮恢复任务在前置16并发出现1次429并按设计停止；证据保留在`tests/loadqa_628a305b/`，资源已清理。429根因尚未定位，不将降低前置并发描述为修复。

诊断入口：`python tools/performance/run_gateway.py --diagnose --sustained-seconds 20 --recovery-seconds 10`。诊断模式将模拟事件间隔设为150ms，前置拒绝不立即停止，但保留错误及成功请求计费核对；不是零错误验收模式。`admission-events.json`保存白名单准入事件/时序。`connections_by_remote_port_state`按Redis/Postgres/模拟上游/其他及TCP状态拆分连接，不采集IP或凭据。

固定到达率/双账号：`python tools/performance/run_gateway.py --accounts 2 --arrival-rate 20 --smoke-max-workers 8`。固定30秒，rate范围0..100，最大在途32，超出记generator_dropped；结果在arrival-requests.json与arrival-summary.json。两个账号来自临时库，统一额度/优先级/extra/冷却状态并绑定相同组。分配核验需用HTTP request_id关联admission-events；usage的request_id不是同一标识，不直接等值连接。

账号场景：

- `python tools/performance/run_gateway.py --accounts 2 --scenario failover --arrival-rate 20 --smoke-max-workers 8`：优先账号返回合成503，健康账号备用，测试切换次数2。
- `python tools/performance/run_gateway.py --accounts 2 --scenario unequal --arrival-rate 20 --smoke-max-workers 8`：额度1/8、相同优先级、模拟SSE事件延迟150ms。

`mock-counters.json`含模拟上游按静态标签统计的总尝试数、在途峰值和结束在途数，不输出凭据。包括路径兼容尝试，不能直接等同用户请求数。成功分配由attempt_timing关联HTTP request_id；单次用户请求可以对应多次失败尝试，但只能产生一条成功计费用量。

新增场景（均需`--accounts 2`）：`--scenario recover`首个请求故障后仅触发模拟上游恢复，再发送20个独立请求；`--scenario timeout`设置响应头超时1秒、上游延迟3秒；`--scenario cut`首段文本后截断，保留部分输出失败及实际用量，不要求零日志。失败日志与计费状态均须检查，不能只看HTTP 200或脚本退出码。
