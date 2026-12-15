# SSE真实样本录制工具（准备完成，尚未真实调用）

数据路径：测试客户端 → 隔离网关 → 录制代理 → DeepSeek。代理保存上游原始SSE；客户端保存网关输出。固定三个合成样本：短文本、Unicode/转义、多轮文本。工具调用、真实缓存命中、Claude协议及主动取消样本尚需后续扩充。

## 预算和凭据

默认代理一生最多3次上游调用（含网关重试），最大可设10次；每次请求max_tokens不超过256，单响应2MiB，socket空闲超时20秒，读取循环总时长检查60秒（阻塞读可能再等待一个socket超时）。这限制请求/token，不是货币金额硬上限，也不保证包含所有供应商推理token；真实执行前仍需确认模型和费用预算。

上游地址固定HTTPS api.deepseek.com，不接受任意转发目标。凭据仅从环境读取：`SSE_UPSTREAM_KEY`真实上游密钥、`SSE_GATEWAY_KEY`测试网关Key。认证头不写入输出，不把凭据发到聊天。

## 隔离接入

正式录制时使用临时数据库、Redis、网关和专用测试分组，不修改现有业务账号。将测试账号base_url指向录制代理（端口18991），模型按现有DeepSeek配置填写。代理同时接受/chat/completions和/v1/chat/completions。

同机原生网关可用默认127.0.0.1。Docker网关无法直接访问宿主机的127.0.0.1：应把代理放入隔离Docker网络，使用`--bind 0.0.0.0`，不发布宿主机端口，并设置`SSE_CAPTURE_TOKEN`；测试账号的api_key填该录制令牌，真实供应商密钥只放在代理环境内。代理校验录制令牌后重新添加供应商认证头。

本轮未创建真实调用环境、未读取真实密钥、未发外部请求。上述接入会在获得本轮调用授权后完成。

## 命令（仅在真实调用授权后执行）

```powershell
python tools/sse_capture/capture.py proxy --out output/sse-capture/run01/upstream --max-requests 3 --allow-real-calls
# 另一个终端，环境已设置SSE_GATEWAY_KEY，网关地址为隔离实例
python tools/sse_capture/capture.py client --gateway http://127.0.0.1:18290 --model <已配置模型> --case text --out output/sse-capture/run01/client-text --allow-real-calls
```

输出目录必须不存在，防止覆盖。每次client执行只发1次请求；代理的总预算包含网关重试。顺序逐个录制并核对；代理生成的case前缀用于配对，同一case重试可能产生多个文件，不能随意挑一个当唯一上游结果。

```powershell
python tools/sse_capture/capture.py inspect output/sse-capture/run01/client-text/text.sse
python tools/sse_capture/capture.py compare <上游.sse路径> <客户端.sse路径>
python -m unittest discover -s tools/sse_capture -p test_capture.py -v
```

inspect识别data事件、DONE、usage、错误事件和尾部不完整帧；compare逐事件比较。网关可能合法改写字段，差异需核对，不能自动认定bug。本工具不是Go新旧解析器差分回归的替代，真实样本录好后再接入对应Go用例。

## 数据与录制精度

`.sse`保留应用层响应字节；`.json`保留状态、哈希、读取分块及时间。分块是Python读取边界，不是原始TCP包边界。当前不保存请求头、Cookie或完整请求体；仅允许固定合成messages及少量指定请求参数。

原始响应仍可能包含供应商请求ID等标识，因此仅保存在被Git忽略的output下；它不是自动脱敏后的可公开样本。脱敏导出前人工检查响应ID、错误内容及生成文本；原始记录保留供字节级比较，脱敏副本需记录变换。不得用真实用户对话替换固定样本。

测试覆盖本地双段采集一致性、请求预算、认证头不落盘、非合成输入拒绝、token上限、CRLF、多行data及不完整尾帧。没有真实供应商样本，所以暂不能标记“真实SSE回归通过”。
