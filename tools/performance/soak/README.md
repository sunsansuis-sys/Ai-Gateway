# 双渠道长稳验收

在 Windows 主机与 Docker Desktop 上运行。需本地已有 `postgres:18-alpine`、`redis:8-alpine`、`python:3.11-slim-bookworm`、`deploy-sub2api:dual-20261213` 和 Linux 网关可执行文件。控制器使用 Python 3.11 及以上标准库。控制器要求接通电源，临时阻止系统自动睡眠，允许显示器熄灭。手动睡眠、合盖、关机或退出 Docker 均可能中断验收。

从 sub2api 根目录执行。先运行 smoke 短测，通过后单独执行 long。每次自动生成新目录。

```powershell
python.exe -B -u tools/performance/soak/run.py smoke output/soak-20261213/sub2api
python.exe -B -u tools/performance/soak/run.py long output/soak-20261213/sub2api
```

控制器创建内部网络、独立数据库和 Redis，网关只读挂载指定二进制，校验 SHA256。容器没有公开端口。所有凭据均为临时随机值，两路上游均由本地脚本模拟。每个请求使用独立下游 HTTP 连接，上游支持连接复用。压测端按固定到达速率发包，最大在途 24 条。首文本时间从请求发起计到解析出首个非空 delta.content，成功要求拼接结果为 OK，包含 stop、预期用量及 [DONE]，且仅有一次上游成功。路由记录 -2/8 表示渠道 2 返回 503，渠道 8 接管成功。

|阶段|时长|目标请求/秒|
|---|---:|---:|
|基线|15 分钟|2|
|逐级加压|每级 10 分钟|4、8、12|
|持续负载|2 小时|4|
|渠道 2 故障及恢复|5 + 10 分钟|3|
|渠道 8 故障及恢复|5 + 10 分钟|3|
|长稳|8 小时|2|
|空载观察|15 分钟|0|

合计 108000 次计划请求，约 11 小时 30 分。SSE 人工首段延时 40 ms，间隔 80 ms。用量和缓存数为固定样本。结果无法衡量供应商网络延迟、缓存命中率、线上节省费用或最大容量。

## 连续故障与资源专项

```powershell
python.exe -B -u tools/performance/soak/run.py rapid2 output/soak-20261214/sub2api
python.exe -B -u tools/performance/soak/run.py rapid8 output/soak-20261214/sub2api
python.exe -B -u tools/performance/soak/run.py resources output/soak-20261214/sub2api
```

rapid2 先让渠道 2 连续 5 秒返回 503，恢复 5 秒后让渠道 8 连续 5 秒返回 503。rapid8 交换两路顺序。每轮计划 175 条请求。首路在第二路故障期间必须接流，两路故障都必须实际命中并切换成功。

resources 预热 5 分钟，按每秒 2 次请求运行 8 小时，再空载 15 分钟。预计发出 58200 条请求。长稳阶段至少需要 440 个主机样本，最大间隔 150 秒，首尾小时各至少需要 50 个样本，并检查空载和内置监控的连续性。报告仅使用本轮实测数据。

## 运行产物

- 二进制所在目录下 `soak-long-*` 或 `soak-smoke-*` 保存独立运行结果。
- `progress.json` 约每 10 秒更新，包含当前阶段、计划和分位数。`requests.csv` 为逐请求结果。
- `resources.jsonl` 约每分钟记录网关和存储资源。`run.json` 有进程、容器标识、对账及清理结果。
- 在本次结果目录中创建空文件 `STOP` 可提前终止。失去交流电、心跳失联、空间或资源不足、错误过多也会中止。正常退出只清理本次创建且归属标签匹配的容器与网络。
- `report.md` 和 `verdict.json` 给出判定。可用 `python.exe -B tools/performance/soak/report.py <结果目录>` 从保存的证据重新生成。验收门槛见 report.py，为本地实验设置。

