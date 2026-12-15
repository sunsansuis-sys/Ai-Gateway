# AI Gateway

![Go](https://img.shields.io/badge/Go-1.27-087F9C?logo=go&logoColor=white)
![Vue](https://img.shields.io/badge/Vue-3-247653?logo=vuedotjs&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL-18-336791?logo=postgresql&logoColor=white)
![Redis](https://img.shields.io/badge/Redis-8-B82D22?logo=redis&logoColor=white)
![Docker](https://img.shields.io/badge/Docker-Compose-1769B1?logo=docker&logoColor=white)

基于 [Sub2API](https://github.com/Wei-Shaw/sub2api) 二次开发的 Go 网关。客户端通过同一个 OpenAI 兼容接口访问 DeepSeek 官方和阿里云百炼。网关根据请求前缀和账号负载选择渠道，在流式输出开始前处理可重试故障。

[代码与验收记录](docs/ai-gateway.md) · [压测复现](tools/performance/soak/README.md) · [本地启动](#本地启动) · [Issue 巡检](tools/issue_patrol/README.md)

## 核心改动

| 模块 | 实现 |
| --- | --- |
| [自适应并发](backend/internal/repository/account_aimd.go) | 通过 Redis Lua 在网关实例间共享账号并发窗口。区分并发过载和速率限制，过载时收缩窗口，恢复后逐步放量。 |
| [双渠道调度](backend/internal/service/openai_prefix_affinity.go) | 相同前缀的请求优先复用此前成功的账号。账号繁忙时让位，切换成功后更新绑定。 |
| [请求与流式转发](docs/request-timing.md) | 减少推理参数和 SSE 用量字段的重复解析，分开配置连接池与账号并发上限，补齐 TLS 拨号和握手超时。 |
| [返利风控](backend/internal/repository/affiliate_risk_integration_test.go) | 按流水冻结返利，到期按需解冻。分次退款按累计进度追回返利，重复通知不重复扣减。 |
| [Issue 巡检](tools/issue_patrol/README.md) | 通过 Git 检索和 Go SSA 调用图定位代码，交由模型分两轮核验。支付相关问题保留在飞书人工复核队列。 |

### 两条渠道先后故障时，如何恢复？

在双渠道测试中，第一路已恢复，但仍处于 10 秒短冷却期。此时第二路返回 503，常规调度找不到可用账号。

修复后，若还未开始向客户端发送流式内容，网关会允许对短冷却中的候选账号做[一次受控探测](backend/internal/service/openai_account_model_transient.go)。原有的长冷却和切换次数限制仍然有效。交换故障顺序后各测两轮，**700 次请求全部成功，16 次实际触发的 503 均成功切换**。

## 本地验收

以下实验使用真实网关、PostgreSQL 和 Redis，配合两路本地模拟 SSE 上游。模拟上游等待约 40 ms 后发送首段文本，数据不代表真实供应商的线上延迟。

| 测试场景 | 结果 |
| --- | --- |
| 11.5 小时分阶段压测 | 108,000 次请求全部通过流式校验。末段外部监控中断，另行完成下方资源复验。 |
| 5 分钟预热、8 小时持续负载、15 分钟空载 | 58,200 次请求全部成功，对应 58,200 条唯一用量记录，余额扣减与账单一致。 |
| 首小时与末小时资源对比 | 进程常驻内存中位数从 123.00 增至 123.75 MiB，文件描述符和已建立 TCP 连接的中位数分别保持在 152 和 143。 |

资源复验的 8 小时持续负载按每秒 2 次请求运行，每小时 7,200 次。首个文本延迟（TTFT）整体 P50 为 **55.55 ms**，P99 为 **62.73 ms**。

![8 小时长稳测试，逐小时 TTFT P99 在 61.61 至 63.32 毫秒之间](assets/readme/ttft.svg)

<details>
<summary>查看项目运行截图 · 本地首页</summary>

![AI Gateway 本地运行首页](assets/readme/home.png)

</details>

## 本地启动

准备 Git 和 Docker Compose，首次运行时从源码构建。

```bash
git clone https://github.com/sunsansuis-sys/Ai-Gateway.git
cd Ai-Gateway/deploy
cp .env.example .env
```

编辑 [`.env` 配置](deploy/.env.example)，将 `BIND_HOST` 设为 `127.0.0.1`，替换 `POSTGRES_PASSWORD` 示例值，设置 `ADMIN_EMAIL` 和 `ADMIN_PASSWORD`。为 `JWT_SECRET` 和 `TOTP_ENCRYPTION_KEY` 分别生成独立的 32 字节随机值，使用 64 个十六进制字符填写。

[开发配置](deploy/docker-compose.dev.yml)默认使用宿主机的 `7897` 端口代理上游请求。若无需代理，请在启动前移除该文件中的 `HTTP_PROXY`、`HTTPS_PROXY` 和 `ALL_PROXY` 三项。

```bash
docker compose -f docker-compose.dev.yml up -d --build
docker compose -f docker-compose.dev.yml ps
```

服务就绪后访问 [本地首页](http://127.0.0.1:8080)，在后台配置上游账号和模型映射。AIMD 和前缀亲和需另行启用。

## 致谢与许可

感谢 [Wei-Shaw/Sub2API](https://github.com/Wei-Shaw/sub2api) 及其贡献者。本仓库保留上游提交历史和 [LGPL 许可证](LICENSE)。[上游中文文档](README_CN.md)和[上游英文文档](README_UPSTREAM.md)中的预构建镜像与安装脚本指向上游版本。
