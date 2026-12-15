# DeepSeek真实SSE回归样本

来源：2026-12-11经用户授权的三次真实DeepSeek调用，输入为固定合成提示词。官方返回model=deepseek-flash。原始录制位于本机Git忽略的output/sse-capture目录，不随样本提交。

脱敏仅替换顶层id（sample-场景名）、created（0）、system_fingerprint（redacted）；不重新序列化事件，因此保留原始文本片段、转义、字段顺序、空字段、usage和SSE帧格式。已审阅拼接文本，均为合成内容。manifest记录原始及脱敏SHA-256、实际token和完整文本期望。

固定期望：text输入11/输出4；unicode输入27/输出15；multi_turn输入29/输出1；缓存命中均0。不能据此验证非零缓存计量、工具调用、Claude/Anthropic事件或断流。

测试TestRealDeepSeekSSEOfflineRegression调用生产extractCCStreamUsage以及forwardAsRawChatCompletions。每条样本分别按1/7/4096字节读取，结合原始LF与人工派生CRLF，共18种转发组合；比较事件顺序、所有data载荷、DONE、文本及计量。CRLF和读取分片是派生测试扰动，不宣称真实供应商采用这些TCP分块。

运行：`go test -tags unit ./internal/service -run '^TestRealDeepSeekSSEOfflineRegression$' -count=1`。不联网，无模型费用。不能将该Chat协议回归写成Anthropic新旧解析器差分验证。

重新导出：`python tools/sse_capture/export_fixtures.py`（需要本机原始录制）。导出脚本不调用API；变更黄金样本时应审阅文本与manifest，而不是为了让测试通过重生成期望。
