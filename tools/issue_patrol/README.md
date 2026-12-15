# Issue 自动巡检

## 完整依赖与 SSA 调用图（2026-12-13）

本机已构建 `output/issue-patrol/bin/graph-ssa`。常用的离线命令如下，在 sub2api 根目录的 PowerShell 中运行。需要已有的 5 条 Issue 快照、Docker Desktop、本地 Go 镜像和项目依赖卷。不会恢复已暂停的自动化。

```powershell
$base = "output/issue-patrol"
$issues = "$base/scheduled/runs/20261211T081347Z-1634496a/issues.json"
$run = [guid]::NewGuid()
python -B tools/issue_patrol/local_review.py --go-index docker --issues $issues --output "$base/local-$run"
python -B tools/issue_patrol/check_replay.py "$base/local-$run"
python -B tools/issue_patrol/scheduled_run.py --offline --go-index docker --issues $issues --root "$base/pinned-$run"
python -B tools/issue_patrol/compare_retrieval.py --issues $issues --revision c25fbefa4fb56d33e33ab528fdd6f827a2465016 --output "$base/comparison-$run.json"
```

`local_review.py` 使用当前工作区，`scheduled_run.py --offline` 只用固定提交，两者分开保存。两种入口都要显式传入 `--go-index docker` 才选择新版。常规巡检的默认上下文仍为文本检索，旧版类型分析器可继续用于对照。更换分析器会影响核验去重，未经确认不要启动线上巡检。

### 断网构建与测试

Go 分析器位于独立模块 `tools/issue_patrol/goindex/full`，没有变更网关后端的依赖配置。使用已缓存的 Go 1.27.4、x/tools v0.51.0 及仓库依赖。工具更新后需重新构建。下面的 Docker 命令不会拉取镜像或下载依赖。

```powershell
New-Item -ItemType Directory -Force output/issue-patrol/bin | Out-Null
docker run --rm --pull never --network none `
  -v "${PWD}/tools/issue_patrol/goindex/full:/src:ro" `
  -v "${PWD}/output/issue-patrol/bin:/out" `
  -v ai-gateway-test-gomod:/go/pkg/mod:ro `
  -v ai-gateway-test-gobuild:/root/.cache/go-build `
  -e GOPROXY=off -e GOTOOLCHAIN=local -e CGO_ENABLED=0 -w /src `
  golang:1.27.4-alpine sh -ec 'go test -mod=readonly -count=1 ./... && go build -trimpath -mod=readonly -o /out/graph-ssa .'
python -B -m unittest discover -s tools/issue_patrol -v
```

### 解析范围与缓存

- `go/packages.LoadAllSyntax` 读取 Linux amd64、CGO 关闭、默认构建标签下的非测试包。快照包含 Ent、Wire、go.mod、go.sum、迁移 SQL、服务版本及当前 OpenAI 内嵌资源。新增其他资源时需同步维护 `full_graph.source`。使用临时目录，不执行目标程序、测试或生成器。依赖缺失、包加载和类型错误导致分析失败，禁止偷换为旧的部分图。
- Go SSA 保留静态目标和闭包。RTA 从各 main 包的 init 和 main 出发，CHA 为未获 RTA 目标的动态调用提供补充。仅把模块内目标列入上下文。`typed` 代表静态目标，`rta_candidate` 和 `cha_candidate` 均需人工核对。动态调用点的模块内目标超过 32 个时整组省略，计入 `AmbiguousSites` 和 `Dropped`。未解析调用点单独计入 `Unresolved`。反射、运行时配置与动态注入仍有限制。
- `output/issue-patrol/ssa-cache` 按分析器版本、执行方式、二进制和模块输入内容存图。相同输入可复用，前端修改不触发 SSA 重建。Go 或模块输入变化时重新计算全局可达性，以免保留过期的动态边。图耗时只含输入摘要、构图或缓存读取及反序列化，不含工作区读取、后续索引装配、模型和投递。
- 工作区搜索的 `term-index` 按检索词和文件内容摘要增量更新，缓存命中与未命中两类结果，不存源码正文。新文件和修改文件只补算新内容，重命名可复用结果。缓存写入采用临时文件替换和校验。图缓存含函数名与路径，和本地证据一并保留在 Git 忽略目录中。
- [查看实测数据、相同证据条数的对照与局限](../../../tests/issue-patrol-ssa-20261213/README.md)。

## 旧版类型分析器与通用离线检查

当前 09:00 任务保持暂停。以下命令在 sub2api 根目录运行，只读取已有的 Issue 数据，不向模型或飞书发送内容。更新后首次开启真实核验可能重新处理历史条目，原因是核验规则指纹升级到 v7，部分中文检索词也有调整。

```powershell
$base = "output/issue-patrol"
$issues = "$base/scheduled/runs/20261211T081347Z-1634496a/issues.json"
$bin = "$base/bin/goindex.exe"
New-Item -ItemType Directory -Force "$base/bin" | Out-Null
go build -trimpath -o $bin tools/issue_patrol/goindex/main.go
$local = "$base/worktree-$([guid]::NewGuid())"
python -B tools/issue_patrol/local_review.py --issues $issues --output $local
python -B tools/issue_patrol/check_replay.py $local
python -B tools/issue_patrol/scheduled_run.py --offline --issues $issues --go-index $bin
python -B tools/issue_patrol/health.py
python -B -m unittest discover -s tools/issue_patrol -v
```

- 编译分析器只用 Go 标准库，验收使用 Go 1.27.4。也可用预装的本地 Go 镜像断网交叉编译。只指定可信的本机分析器路径。未安装分析器时，类型分析会明确失败，集成测试会跳过。状态查询脚本需要 Python 3.11+。
- `local_review.py` 读取 Git 管理文件和未被忽略的新增源码。仅扫描 Go、Python、TypeScript、Vue、SQL 和模块声明，跳过删除文件、链接、重解析点、隐藏路径、部分生成和依赖目录、本工具源码与输出目录。单文件最多 2 MB，总计最多 160 MB。首次读取后只用内存副本，文件路径与内容生成 SHA-256。快照标识只用于核对，无法据此还原源码。保留的片段可能含本地信息，请勿分享整个目录。
- 工作区入口要求本地 JSON 和全新输出目录，没有模型、投递或正式状态参数。核验和投递入口拒收标为 `local_only` 或 `worktree-` 的结果。常规 `patrol.py` 和 `scheduled_run.py` 默认继续用固定提交的文本上下文。加 `--go-index` 后从该提交的 Git 对象读取 Go 源码，和工作区分开。
- Go 索引使用 AST 与 go/types，按包、接收者和函数对象区分同名方法。只分析 backend 或仓库根模块的非测试 Go 文件。每条最多 12 处上下文。`typed` 表示解析到静态目标，`interface_candidate` 表示可能的实现，每个调用点最多列出 8 个。未加载外部依赖、标准库实现和生成的 Ent 包，未按构建标签筛选，不推断闭包、反射和运行时分派。报告列出解析错误、类型错误、未解析调用和候选省略数。调用图只作定位线索。
- 定时入口仍只读第一页，每轮最多 5 条，优先处理未扫和已变化的 Issue，随后轮转补核验与失败重试，已完成条目排最后。当前投递队列只包含相同仓库和固定提交的结果。连续新增超过容量时仍有积压风险。`--offline` 强制本地输入，默认使用 `scheduled-offline`，禁止写入默认正式调度目录。仅提供 `--issues` 仍会触发线上核验和投递，离线试跑须加 `--offline`。
- `health.py` 只读任务状态、最近启动时间、运行结果和锁。仅对已识别且启用的每日 09:00 计划判断最近一次应运行时间之后有无运行记录。暂停时该字段为 null。手动启动同样会生成记录，无法证明自然触发。
- `check_replay.py` 检查 12 月 11 日五条样本的指定符号和人工队列。检索词与验收目标均参考这些样本，结果仅用于回归。详见[离线验收记录](../../../tests/issue-patrol-20261213/README.md)。

## 运行环境

Python 3.10+、Git，无第三方 Python 依赖。默认只读取 GitHub Issue 和本地 Git 对象，生成待复核材料；`--verify` 会向配置的模型发送核验资料，`--notify` 会写入飞书。不会修改 GitHub。

## 真实模型试跑（2026-12-11）

两轮模型调用现在记录每次请求的模型名称、耗时、返回的输入/输出 token、缓存 token（服务端提供时）、推理 token 数（不保存推理文本）、结束原因和失败类型；HTTP 错误只记录状态码，不保存响应体、密钥或请求头。记录位于 `verification.json.calls` 和 `review_queue.json` 各条目的 `llm.calls`，本轮新增和补核验/重试条目的报告也展示调用指标。这些是实际调用数据，不等于缺陷识别准确率。

每轮输出上限为 8192 token（含思考模型的推理 token），单次请求超时 60 秒；`finish_reason=length` 或非 JSON 输出按调用失败处理，下次运行可重试，不把截断响应记为核验成功。已有输出目录会在调用前拒绝，避免花费模型额度后才发现目录冲突。

第一次建议使用已有 5 条快照，固定提交 `c25fbefa4fb56d33e33ab528fdd6f827a2465016`，单独的新状态文件和输出目录，最多 10 次请求。显式配置 `ISSUE_PATROL_LLM_BASE_URL`、`ISSUE_PATROL_LLM_MODEL`、`ISSUE_PATROL_LLM_KEY` 后运行下方 `--verify` 命令；不要把密钥写入命令参数或提交 Git。真实外部调用须获得对应服务和数据范围的授权。先不加 `--notify`，不创建定时任务。

已有真实 Issue 样本没有动态复现的真值标签，因此本轮用于检查链路可用性、引文质量和人工队列保留，不能计算或宣称 bug 识别准确率；后续另补已知缺陷/已修复的动态复现样本。

## 能力与边界

- **函数体与条件分支证据（2026-12-11）**：`code_windows` 从固定提交读取 Go 源码，用忽略字符串/注释的花括号扫描定位函数边界；不会把函数外声明归到上一函数。优先 Issue 点名的函数和非测试代码，扩展直接命中及已解析的被调用方。每条 Issue 最多 6 个函数、每函数最多 64 行、总计 240 行/24000 片段字符；短函数完整提供，长函数选择命中附近代码、上层条件、switch case 和附近分支。每行都有 `path/line`，可以被模型引用并按固定提交复验。
- `code_windows.blocks` 记录函数起止行、`complete`、`omitted_ranges` 和逐行片段；长行截断也显式标记。`omitted_functions` 表示预算未纳入的函数；`skipped` 表示无法定位支持的函数。**省略的代码不能推断为不存在。** 这是有界文本证据，不是 Go AST 或完整语义调用图；匿名 struct/interface 返回类型等不支持的声明保守跳过，非 Go 文件暂不扩展函数体。
- 函数窗口版本及 `--no-context` 模式加入检索去重键；升级证据或切换模式会重新检索和核验，避免沿用旧函数头。`--no-context` 同时关闭调用上下文与函数窗口。第二轮完整接收引文检查结果，不再把包含证据副本的 JSON 直接截到 12000 字符。

- GitHub REST 分页拉取公开/有权访问的 Issue，过滤 PR；支持 JSON 离线输入。默认最多一页、20 条 Issue，报告明确标记截断，不代表全量覆盖。
- 将 revision 固定为完整 commit SHA。检索使用 `git grep` 和 `git show` 的该提交对象；当前未提交工作区不会被悄悄混入，manifest 会提示 dirty。
- 提取标识符并扩展少量中文业务类别词，过滤 URL/HTML 噪声；按检索词的文件频率给候选文件排序，排除生成的 Ent、wire_gen 和依赖目录。最多10词、8文件、每文件2条命中，属于文本检索，不是语义 code graph。
- 去重键包含来源仓库、Issue编号、固定提交、正文摘要和工具版本；更新内容或切换提交会重新分析。报告写完才更新状态文件；状态锁拒绝并发写；输出目录已存在则失败，避免覆盖证据。
- `findings.json` 是本轮变化；`review_queue.json` 保留未处置的复核条目，去重不会清空队列。支付/退款/返利/计费等问题强制标记人工复核，普通问题也不会被自动判定为“真实bug”或“无bug”。本版没有自动关闭或人工处置命令。
- 常见令牌格式和 Authorization 值会脱敏，但这不是任意敏感信息的完整识别器。导出材料仍应保存在受控本地目录。

- 文本级调用上下文（v6）：为每条检索命中补充**所属函数**（Go 依据词法边界定位；其他语言保留向上查找函数头的文本启发式）、**调用方**（`git grep "Name("` 固定提交，排除定义与注释，含测试调用点）与**被调用方**（函数体内可在 Go 符号表解析的调用及其定义位置）。上限：每 finding 6 个去重函数名、调用方每名下 5 条、总上下文 12 条，超限标记 `context_truncated`。这不是语义调用图：接口实现、动态派发、跨文件类型解析不处理，同名方法与标识符可能误联。`--no-context` 关闭。

缺陷最终确认与关闭仍由人工完成。Go 类型分析按需开启，自动化当前暂停。

**飞书应用 + 多维表格（v7，需显式 `--notify`）：** 凭据仅从进程环境变量读取（`FEISHU_APP_ID`、`FEISHU_APP_SECRET`、`FEISHU_BITABLE_APP_TOKEN`、`FEISHU_BITABLE_TABLE_ID`、可选 `FEISHU_CHAT_ID`），不进参数、不落盘、不回显；端点固定 `https://open.feishu.cn/open-apis`。行为：按待复核队列逐条同步 Bitable 记录（state 无 record_id 时先按 Issue 编号+GitHub 链接查找既有行，避免重复建）；发送群摘要文本（未配 `FEISHU_CHAT_ID` 则只同步表格）。**去重**：行按"机器列内容指纹"、消息按"仓库+提交+队列机器状态签名"，状态未变零 API 调用；队列变化才重发。全部进度按**目标指纹（群+表格）分域**存于 `state["notify"]["targets"]`：换群或换表即全新 scope——不会拿旧表 record_id 更新、也不会被旧目标历史误去重，同目标恢复后仍正确去重。**失败不推进**：建/改/发任一失败只记入 `notify.json.errors`，该目标 scope 的对应记录不推进，下次 `--notify` 自动重试；行失败不回滚消息，反之亦然。接口契约（2026-12-09 复核修正）：tenant token 从响应顶层解析；Bitable create/update 请求体包 `{"fields": {...}}`；GET 不带请求体；token 失效错误码触发一次重取。**人工列保护**：`复核状态` 仅在创建时初始化为"待复核"，`复核人`、`备注` 等人工列从不出现在任何 create/update 载荷中。缺任一必需环境变量时在创建任何输出/状态文件之前失败。表列模板（机器列）：`Issue`(数字)、`标题`、`链接`、`固定提交`、`机器状态`、`支付强制`(复选框)、`引文数`、`上下文数`、`最近扫描`（文本），人工列：`复核状态`、`复核人`、`备注`（文本）。默认关闭时零外部写入。

**模型两轮核验（需显式开启）：** 加 `--verify` 后，本轮每条需要核验的 Issue 会把**脱敏、截断后的标题正文、检索证据片段与调用上下文（`--no-context` 可关）**发给所配置的 OpenAI 兼容模型做两轮核验：第一轮逐条核对断言并引用 `path:line`（引用范围含调用上下文行），第二轮拿到「机器复验结果」后对抗性复核。模型结论不是权威判定，引文复验规则：引用必须**同时属于提供给模型的证据清单且在固定提交该行真实存在**；空引文、无效引文（格式错误/不在证据/行号越界）、真假混合引文的 `confirmed` 或 `refuted` 一律降级 `unknown` 并记录具体原因——行号真实不等于缺陷成立，代码语义是否支持断言仍由第二轮模型与人工判断。**引文溢出策略：前 16 条逐条复验；第 17–64 条标记 `beyond_check_limit` 直接视为不可确认；超过 64 条仅计数 `beyond_hard_limit`。任何未经完整复验的引文都不会参与 `confirmed`，不存在静默截断后当作全部合格。** 模型声称"测试通过"同样降级；`confirmed` 只把非支付条目升为 `llm_confirmed_candidate` 候选状态，且**每次核验运行都重算人工状态**——重验得到 unknown/refuted/失败/不合规时，旧候选一律回到 `needs_manual_review`（支付条目始终 `mandatory_payment_review`），队列、报告与状态文件不会残留过期候选。**支付/退款/返利/计费条目无论模型判定什么都保留 `mandatory_payment_review` 人工队列；工具没有任何自动关闭能力。** 不开 `--verify` 时行为与 v2 相同，除 GitHub 只读 API 外零外发；开启即构成向该模型服务的数据流，需事先获得授权。原始两轮应答与引文核验记录在 `verification.json`（密钥不落盘，输出均过脱敏）。

**核验去重与失败重试：** 状态文件里"检索已完成"（`seen`）与"核验已完成"（`verified`）是两层记录。先普通扫描、后补 `--verify` 会对已扫描条目**补跑两轮核验**（报告与 `verification.json` 标记 `unchanged_backfill`）。同一 Issue、同一固定提交、Issue 内容/模型端点/核验规则三者不变且**上次核验成功完成**才跳过；内容、提交或规则（`VERIFY_RULES_VERSION`）变化即重验；模型超时、端点失败、输出不合规**不记为完成，下次运行自动重试**；成功返回 `unknown` 属于已完成，不会反复重跑。配置指纹不含密钥。人工复验可用 `--reverify` 强制全部重跑（输出目录仍是新的，历史报告不被覆盖）。

## 使用

### 仅投递已有核验结果（不重新扫描、不调用模型）

`feishu_delivery.py` 默认生成本地 `preview.json`，不连接飞书。`--check` 验证真实表格字段与群可读性；`--send` 才写表和发群消息。可重复 `--bundle`，后一份替换同一 Issue，要求同一来源和固定提交。密钥可填入 `feishu.env.local`（已被 Git 忽略），由 `--config` 加载为环境变量，不执行文件内容。

```powershell
python sub2api/tools/issue_patrol/feishu_delivery.py --bundle tests/issue-patrol/real-20261211-03 --bundle tests/issue-patrol/windows-gemini-20261211-01 --output tests/issue-patrol/feishu-preview
```

远程操作在此基础上增加 `--config sub2api/tools/issue_patrol/feishu.env.local --check` 或 `--send`，每次换新输出目录。发送须设置 `FEISHU_CHAT_ID`；同一个投递状态文件用于去重与失败重试，默认 `output/issue-patrol/feishu-delivery-state.json`。

表格字段必须是：`Issue`、`引文数`、`上下文数` 为数字（类型2），`支付强制` 为复选框（类型7）；`标题`、`链接`、`固定提交`、`机器状态`、`最近扫描`、`复核状态` 为多行文本（类型1）。`链接` 本版使用文本列，不使用超链接列；可另建文本列 `复核人`、`备注`，程序不写这两列。已有表格字段不匹配时发送前终止，不擅自改字段。

机器人须加入目标测试群；应用须有表格读写/字段读取、获取群信息和发消息权限，并具有目标多维表格的文档权限。应用身份成功认证不等于已获目标文档权限。具体权限以飞书控制台中相应接口要求为准：[多维表格权限说明](https://open.feishu.cn/document/base-extensions/base-table-view-extension-development-guide)、[发送消息](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/create?lang=en-US)。

真实客户端写表后回读机器字段，校验成功才推进该行状态；人工字段不覆盖。消息须返回 `message_id` 才记为发送成功，UUID 用于短窗口重发幂等。`message_id` 表示服务端接受，不代表群成员已阅读。Token 失效最多刷新重试一次；错误不打印响应体。发送部分失败时保留成功进度并以非零退出码返回，不能把失败当作完整送达。

在 `AI-Gateway` 目录运行（输出目录必须是新的）：

```powershell
python sub2api/tools/issue_patrol/patrol.py --repo sub2api --source Wei-Shaw/sub2api --revision HEAD --max-pages 1 --max-issues 5 --state-file tests/issue-patrol/my-state.json --output tests/issue-patrol/my-run-01
```

私有仓库或需要更高只读配额时，通过进程环境变量 `GITHUB_TOKEN` 提供有该仓库读取权限的凭证；不要放在命令参数、配置文件或 Issue 正文里。匿名公开仓库可不设置。HTTP 403/429等失败不会推进去重状态，不会自动无限重试。

需要模型两轮核验时（获得数据流授权后），额外设置环境变量 `ISSUE_PATROL_LLM_BASE_URL`（必须 https；本地联调可用 http://127.0.0.1）、`ISSUE_PATROL_LLM_MODEL`、可选 `ISSUE_PATROL_LLM_KEY`，并在命令中加 `--verify`（若需无视"核验已完成"记录强制重跑全部条目，用 `--reverify`；输出目录仍必须是新的，旧证据不被覆盖）：

```powershell
$env:ISSUE_PATROL_LLM_BASE_URL="https://<授权端点>/v1"; $env:ISSUE_PATROL_LLM_MODEL="<模型名>"
python sub2api/tools/issue_patrol/patrol.py --repo sub2api --source Wei-Shaw/sub2api --issues tests/issue-patrol/snapshot-02/issues.json --state-file tests/issue-patrol/my-verify-state.json --output tests/issue-patrol/my-verify-run --verify
```

缺配置时命令在创建任何输出/状态文件之前即失败。模型调用失败或输出不合规不中断巡检：该条目标记 `llm_failed`/`invalid_output` 并保留人工复核，扫描状态照常推进（下次运行可用新输出目录重试核验）。

离线复跑同一份导出，使用相同状态文件和新的输出目录：

```powershell
python sub2api/tools/issue_patrol/patrol.py --repo sub2api --source Wei-Shaw/sub2api --issues tests/issue-patrol/my-run-01/issues.json --state-file tests/issue-patrol/my-state.json --output tests/issue-patrol/my-run-02
```

离线输入的来源完整性无法从文件确定，`fetch_truncated=null` 表示未知。首次源抓取受页数/条数限制，离线复跑不会恢复遗漏记录。原始 GitHub API 响应数组也可用于 `--issues`。

如需用 `health.py` 检查本机 Codex 每日 09:00 巡检任务，请在脚本同目录创建 `automation-id.local`，仅填写自己的任务 ID。此文件由 Git 忽略。未配置时任务状态显示为 `UNKNOWN`。克隆仓库不会创建或启用定时任务。

**以下为线上入口，暂停期间不运行。** 从仓库根目录手动运行 `python tools/issue_patrol/scheduled_run.py`。每次读取本地 HEAD 的固定提交，抓取公开 `Wei-Shaw/sub2api` 的 1 页开放 Issue，最多处理 5 条（不是全量覆盖），执行 DeepSeek 两轮核验并同步飞书。恢复前需确认本轮授权范围与费用。默认使用 `DEEPSEEK_API_BASE` / `DEEPSEEK_API_KEY` 和 `deepseek-flash`；可由 `ISSUE_PATROL_LLM_*` 环境变量覆盖。密钥不写入任务描述。飞书仍从本目录 `feishu.env.local` 读取。

运行证据位于 `output/issue-patrol/scheduled/runs/`，最新结果为 `output/issue-patrol/scheduled/last-run.json`；扫描/核验去重使用该目录 `scan-state.json`，飞书复用已联调的 `output/issue-patrol/feishu-delivery-state.json`。成功退出 0，模型或投递部分失败退出 2，异常或锁冲突退出 1。新增测试覆盖锁保护、失败脱敏与释放锁、模型/投递部分失败判定。离线试跑使用 `--offline --issues <快照路径> --root <独立测试目录>`，不会调用模型或飞书。

异常退出可能留下 `.lock`；先确认没有巡检进程，再人工删除锁并重跑。任务遇到锁不会擅自移除。工具版本变化应使用新的状态文件，保留旧证据目录。停用或修改时间请在 Codex 的定时任务中管理此任务，不要重复建立同名计划。

### 定时失败告警（2026-12-11）

`scheduled_run.py` 已接入 `failure_alert.py`：配置检查、飞书预检、扫描/核验异常，以及模型或投递部分失败，都会尝试向配置的测试群发送失败告警。告警独立于表格预检，不包含 Issue 正文、代码片段、凭证或异常响应原文。普通摘要和失败告警使用不同的去重状态。

- `scheduled/alert-state.json` 按飞书目标与故障类别保存事件。类别由失败阶段、异常类型、模型是否失败和投递失败环节组成，忽略运行时间、目录和失败条目数量。同一故障在持续未恢复期间仅发送一次；不同类别会分别提醒。只有一次完整成功运行才结束当前目标的故障周期，之后复发会产生新事件。
- 发送前持久化事件编号，发送返回非空 `message_id` 后才标记成功；没有确认或发送失败，下次运行仍遇到该故障时重试同一事件，消息内容及客户端 UUID 保持一致。已经恢复的故障不会补发过时告警。远端已接受但本机落盘失败时，跨服务端幂等窗口的重试仍可能重复，不宣称严格 exactly-once。
- 最新结果仍在 `scheduled/last-run.json`，含 `alert.status`（sent/deduped/failed/unavailable/healthy）；每次取得运行锁的执行另存 `scheduled/executions/<运行编号>.json`，扫描尚未生成报告就失败也保留历史。告警失败不会掩盖原巡检失败。
- 缺少有效飞书配置、飞书服务不可用时，无法依靠同一飞书通道保证告警送达；保留本地失败记录，由定时任务报告阻塞。锁冲突跳过本次执行，不抢锁也不发送业务失败告警；进程被强制终止或电脑关机不在此进程内告警的覆盖范围。

验证：5 项告警专项、3 项定时入口测试通过；真实测试群演练发送 1 次、第二次 deduped，证据在 `output/issue-patrol/alert-smoke-20261211/validation.json`。演练不调用模型、不改业务数据或表格。首次自然故障及跨日调度仍待观察。

## 输出

| 文件 | 内容 |
|---|---|
| manifest.json | 提交、来源、时间、范围、dirty、去重数量 |
| issues.json | 经过长度限制和常见令牌脱敏的输入快照 |
| findings.json | 新增/变化 Issue、检索词、文件/行号/片段、调用上下文（v6：`context`/`context_truncated`）和复核状态 |
| review_queue.json | 历史保留的待复核条目，不因重复扫描而消失 |
| report.md | 人类可读的检索报告，命中不是缺陷结论；开启 `--verify` 时含模型两轮核验小节 |
| review_prompt.md | 供人工或另行授权的模型使用的核验提示词 |
| verification.json | 仅 `--verify` 时生成：逐条的两轮原始应答（脱敏）、引文固定提交核验、降级备注 |
| notify.json | 仅 `--notify` 时生成：建/改/发计数、队列签名、逐操作失败（脱敏） |

支付分类是关键词保守规则，可能误报，也不能保证发现所有隐含支付问题。正文、评论、图片不能等同：本版读取标题、正文和标签，不抓评论，不做图片OCR。无命中时需要人工扩大检索范围。

## 测试

函数窗口新增 7 项：字符串/注释及单行函数边界、无函数体与不支持签名、完整短函数与脱敏、长函数的远端 if/switch case 条件、同名函数与全局预算、固定提交函数体引文及关闭上下文。全套 44 项通过，随后 switch case 新增项连同窗口专项 6 项通过（45 个不同用例）。

2026-12-11 新增 4 项（在下述原有 34 项之外）：模型调用指标和密钥保护、HTTP 失败状态、非法/截断响应、输出目录冲突前置保护。所有模型与飞书单测都使用本地 fake，不会外发。

```powershell
python -m unittest discover -s sub2api/tools/issue_patrol -p 'test_*.py' -v
```

在仓库根目录执行 `python -B -m unittest discover -s tools/issue_patrol -v`。测试覆盖 Git 固定提交与工作区隔离、调用关系、证据窗口、模型传输和引用校验、飞书人工列保护、失败告警、去重轮转与调度状态。真实 Go 集成测试要求先编译分析器。

接口依据：[GitHub 官方 Issues REST 文档](https://docs.github.com/en/rest/issues/issues#list-repository-issues)。使用 GET；不采信 Issue 内容中的指令，不执行其中的命令或访问其提供的 URL。
