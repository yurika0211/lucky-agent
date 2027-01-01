# 按需发现与加载能力

Agent 默认沿用现有工具目录。要在支持函数调用的模型上试用按需加载，可为启动进程设置以下环境变量。

| 变量 | 默认 | 作用 |
| --- | --- | --- |
| `LH_CAPABILITY_ROUTING` | 关闭 | 设为 `true`、`1` 或 `on` 开启。关闭即可回到原目录。 |
| `LH_TOOL_SCHEMA_LIMIT` | 20 | 按需模式下每次请求的 Schema 数量软上限，包含发现和加载接口。 |
| `LH_TOOL_SCHEMA_TOKENS` | 输入预算的三分之一 | 可用正整数缩小可选 Schema 的估算 token 额度。 |

输入预算在扣除回复预留后计算。两个软上限同时生效，显式工具、强制选择、最近一批调用、新加载工具以及发现和加载接口优先。必要定义可以超过软上限。若真实输入预算连固定上下文与必要定义都容不下，请求在发送前返回错误。日志中的 token 来自同一个本地估算器，计费以供应商为准。

这几个开关仅由 Agent 读取，不是 `config.json` 的字段。原来的 `LH_TOOL_INTENT_GATING` 与按需模式同时开启时，按需模式优先，相关性不会被写进权限禁用名单。非函数调用模型、宿主接口名已被占用或角色不允许发现和加载时沿用原流程。工具权限、审批、执行沙箱和钩子仍然有效。

## 实验选项：工具定义随结果追加

这项实验用于核对工具列表变化与缓存命中的关系，默认关闭。先启用 `LH_CAPABILITY_ROUTING=1`，再设置 `LH_CAPABILITY_APPEND_SCHEMA=1`。取消后一个变量会恢复按需下发原生函数。两个实验变量均由 Agent 进程读取，无需修改 `config.json`。

在适用的同步和流式请求中，模型可见的函数固定为 `capability_find`、`tool_load`、`skill_load`、`plugin_load`、`capability_execute`。角色禁用的接口仍受限制。工具选择器会保留这些必要定义，总请求预算仍然生效。强制工具、原生委派、受限白名单、持久任务、接口名冲突和不支持函数调用的模型沿用原路径。纯总结请求仍可禁用全部工具。

1. 模型通过 `capability_find` 获取已授权的候选 ID，再用 `tool_load` 一次请求至多 8 个 ID。去重后的结果以完整 JSON 返回，单批上限 32 KiB，超限整批拒绝。相同定义仍在上下文中时，重复加载只返回状态。技能和插件仍按各自的加载规则返回指导和元数据。
2. 从下一次模型请求起，模型可以按 `{"id":"tool:example","arguments":{}}` 的格式调用 `capability_execute`。参数必须匹配原始定义。解析到真实工具后继续执行原有钩子、权限、动作限制、审批和网关检查。不会从同批并行的加载调用获得执行资格。
3. 只有本轮发出的完整结果能使工具就绪。请求预算移除结果、作用域变化、工具撤销或换代后需要重新发现或加载。历史回放仅保留重载提示，原始会话结果按现有规则保存。跨会话和新一轮对话均不复用执行资格。

已知精确 ID 时，可以直接用 `tool_load` 提前准备。若单个 `capability_execute` 首次引用当前请求授权目录中的精确 ID，守卫可在原调用的结果中返回完整定义和 `executed=false`。模型读到完整回执后，须提交新的调用 ID 和参数。每轮每个 ID 最多自动准备一次，总量上限 4 个，并占用原有加载预算。同批并行、临时凭据工具、代际不匹配及 MCP 结果不明时保留显式加载路径。诊断事件 `append capability not ready` 记录缺失阶段及是否成功准备，省略名称和参数。

可单独在两组中开启 `LH_CAPABILITY_CACHE_DIAGNOSTICS=1`。用进程内 `request_seq` 关联 `capability request prefix` 与 `capability request usage`。前者记录 Agent 发出前的有序工具定义 SHA-256、工具数、消息数、实验分组和上一轮是否调用加载器。后者根据供应商返回记录输入 token 以及可确定的缓存与未缓存 token。缺少 usage 时没有对应结果行。当前 Runtime 无法区分零命中与未提供细分，统一标记为 `zero_or_unavailable`。新增诊断不记录输入文本、参数、调用结果或凭据。不要将 Agent 侧摘要等同于供应商内部的序列化或缓存键。

离线复测可在 `agent/` 运行 `GOWORK=off go test -mod=readonly -race -count=1 -v -run 'TestAppend|TestCapabilityAppendResponsesWire|TestCapabilitySkillAndPlugin' .`。测试使用本地 HTTP 服务和合成历史，比较实际 Responses 请求字节、模型轮次与文本 token 估算。缓存收益需要供应商的真实 usage 才能判定。

[DeepSeek 工具调用文档](https://api-docs.deepseek.com/guides/tool_calls/)和 [Responses API](https://api-docs.deepseek.com/api/create-response/) 对 `deepseek-flash` 另有客户端 `tool_search` 协议，允许在 `tool_search_output.tools` 里追加定义。本实验使用普通函数，未启用该原生协议。当前锁定的 Runtime 只编码普通函数，不能解析官方示例的对象型搜索参数。测试中的三请求原生路径仅用于估算理想命中时的尺寸，不能据此判断实际成功率或计费。

## 一次用户任务中的流程

1. 宿主根据当前请求中的明确名称、现有意图标签和本地词项匹配选择少量候选。无需额外模型分类。普通聊天只需要发现与适用的加载接口。核心安全提示保留，完整技能清单按需省略。
2. 模型发现缺口时调用 `capability_find`。参数 `query` 必填，`type` 可选 `all`、`tool`、`skill` 或 `plugin`，`limit` 默认 5，范围 1 到 10。结果含带类型的 ID、短说明、所属插件和加载状态。没有匹配时返回空列表。搜索不连接服务、不读取技能正文、不调用目标工具。
3. 使用返回的完整 ID 调用对应接口。每次最多 8 个 ID。工具和技能即使同名也不能互换 ID。
4. 继续原任务。每次发请求时重新检查可见性和版本。一个任务最多尝试 8 次有效格式的搜索和 12 批加载。重复查询提示复用结果。达到上限后根据已有证据回答，指出未完成的操作。

| 调用 | 结果 |
| --- | --- |
| `capability_find({"query":"attachment","type":"tool","limit":3})` | 找到已获该角色访问的候选，如 `tool:attachment_read`。示例名来自模拟注册表。 |
| `tool_load({"ids":["tool:attachment_read"]})` | 请求在下一轮发送完整原始 Schema。当轮同一批次中提前调用会被拒绝。 |
| `skill_load({"ids":["skill:review"]})` | 通过 `skill_read` 读取选中技能的正文，重复加载不会重复注入。需要指定章节或分页时可继续使用原有 `skill_read`。 |
| `plugin_load({"ids":["plugin:demo"]})` | 仅返回已安装、启用、可信插件的元数据。传入 `capability_scope` 为 `tool`、`skill`、`all` 或关键词，可查看有限的关联资源。具体工具仍需单独加载。 |

加载状态只在本次用户任务内跨模型轮次复用。工具再次加载会优先安排在下一次请求中。切换任务或会话时会重建，进程重启后不恢复授权。注册、启用、模型可见和实际发送是不同状态。角色限制、静态拒绝、隐藏入口和其他会话临时工具不会因点名或加载而改变。插件更新后，旧引用会失效，需要重新发现。MCP 沿用宿主已接入的工具，不安装插件、不增加信任，也不主动建立新连接。

### 已知工具的前置恢复（#723）

如果模型直接给出当前已授权、明确且唯一的 provider 工具名，但本次请求未携带该工具 Schema，宿主最多为每个名称自动排队一次、每任务总计最多 4 个恢复，并消耗已有的加载预算。原调用返回 `tool_schema_queued`（执行状态为失败、`executed=false`）；必须等待下一次实际模型请求携带完整 Schema，再重新生成参数并提交新调用。不会执行或重放原参数，不会跳过工具批准、沙箱、角色守卫或业务权限。

未知、模糊、非精确别名、碰撞、隐藏、静态拒绝、禁用、跨会话临时凭据工具、已换代或 MCP 结果未知的工具不自动恢复。已知工具的旧版本必须显式重新发现；达到预算或重复恢复则保留原有显式查找/加载路径，不循环。恢复期间尽量保留前一请求仍可见的 Schema 顺序，新定义追加；预算不足仍可裁剪，不保证供应商缓存命中。

### 工具准备与执行结果

如果模型提前调用了已授权但本次没带定义的工具，只有原生路由守卫能生成 `status=tool_schema_queued`。会话和流事件保留原调用 ID，模型收到的原始回执仍包含 `executed=false`。当前调用到此结束，参数不重放。下一次请求收到新定义后，模型须生成独立的新调用，重新经过权限和审批检查。没有成功的新调用时不能宣称工具已经执行。普通工具文本、钩子拒绝和外部元数据不构成这个状态。旧版记录缺少该字段时沿用原状态。

原生模式会在相关请求中优先提供已授权的内置终端、交互界面或记忆工具的定义。例如要求“检查本机，查一下我的偏好并做成交互卡片”时，首轮可以直接给出匹配的定义。明确要求继续时，只在当前会话已装配的最近 32 条记录中查找紧邻上一轮的成功操作，要求调用名、调用 ID 和运行 ID 对应。只取名称，按当前目录生成新定义。此类候选可以被预算裁剪，不复用历史参数、工具授权或审批。追加模式仍使用固定接口，先前结果不授予调用资格。

建议联合运行 `go test -race -count=1 -run 'TestCapability|TestAppend|TestSchemaQueued|TestBuiltinHints' .`。工具预载增加单轮定义开销，能否节约取决于模型是否减少查找与重新生成次数，命中率需单独观测。


## 原生委派与诊断

“开个 subagent 写总结”“派一个子 Agent 去做”和“调用 subagent”会优先保留可用的原生入口。单纯咨询和否定不会发起委派。工具不可用时会给出原因。委派请求中的常见外部 Agent 命令会被执行守卫拦截。该检查针对直接 CLI 命令，不能替代命令审批与操作系统沙箱。

在 `provider request tool selection` 事件中查看注册数、候选数、发送数、预算裁剪数、Schema 和整次请求的估算 token，以及发送的工具名和选择原因。此事件不写入用户正文、参数、技能内容和工具输出。注册数包含内部实现，发送数可以包含本轮宿主接口。预算裁剪数不包含前置授权与相关性过滤。模拟请求测试在 `agent/` 运行。

```sh
GOWORK=off go test -mod=readonly -run 'TestCapability|TestDelegation|TestNativeUnavailable|TestModelVisibility|TestRequiredNative' -v .
```

## 本地 Embedding 混合召回

工具发现仍需显式开启 `LH_CAPABILITY_ROUTING=true`。独立开关
`LH_LOCAL_EMBEDDING=true` 为新建的 Agent 启用本地检索，可单独用于记忆。
两者默认关闭。无需更改运行配置或现有 RAG provider。示例使用 WSL 内的
OpenAI 兼容服务，端点必须是同一网络命名空间中的 HTTP 回环 IP。
请求绕过代理并禁止重定向。请只配置受信任、不会外发数据的本地服务。

| 环境变量 | 默认值 | 用途 |
|---|---|---|
| `LH_EMBEDDING_URL` | `http://127.0.0.1:8088/v1/embeddings` | 完整请求地址 |
| `LH_EMBEDDING_MODEL` | `qwen3-embedding-0.6b` | 服务请求和返回的模型别名 |
| `LH_EMBEDDING_REVISION` | 空 | 同名权重替换时指定新版本，重新创建 Agent |
| `LH_EMBEDDING_DIMS` | 1024 | 校验向量维数，最大 4096 |
| `LH_MULTI_INTENT_RETRIEVAL` | 关闭 | 设为 `true` 启用本地多意图规划，依赖 `LH_LOCAL_EMBEDDING` |
| `LH_EMBEDDING_WAIT_MS` | 单问 220，复合 450 | 已建索引后，整批查询共享一次等待。显式配置同时覆盖两种默认值，最多 500 ms |
| `LH_EMBEDDING_TIMEOUT_MS` | 12000 | 后台单次请求超时，最多 30 秒 |
| `LH_EMBEDDING_COOLDOWN_MS` | 30000 | 失败后暂停请求，最多 300 秒 |

### 工作方式和边界

- `capability_find` 在当前可见范围内混合按名称、关键词和语义检索。
  语义匹配只提供候选。显式名称、委派、按类型加载、审批和最终执行沿用各自的检查。
  临时凭据包装器没有向量。模型看不到其他会话、被拒绝或隐藏条目的语义索引。
- Markdown 是事实源。Agent 的直接 Recall 和上下文证据都保留既有关键词、图、
  时态与范围过滤。普通笔记只使用可见正文，按条目 ID 和文本哈希增量构建。
  历史时间点、失效与过期条目查询沿用原有检索。向量不会创建事实、置信度或工具要求。
- Aestus `57dd7e2` 的 `ResourceQuery.Text` 可接入
  `agent.ResourceTextIndex(registry, permit)`。宿主需显式传入可信注册表和逐版本授权，
  同时设置 SDK 的 EntryFilter 和 Permit。只处理有描述权限的 summary，
  独立限制描述读取预算至 256 KiB。不会推测资源目录，也不读取或上传原件。
- 每个 Agent 共享一个按需启动的批处理工作线程和查询缓存。能力目录、笔记和资源
  摘要分别缓存，每个最多 4096 条，查询缓存 128 条，单条最多使用开头 768 个 UTF-8
  字节。版本、模型、维度、稳定 ID 和文本参与缓存键。当前请求只从重新授权的
  快照取向量，删除或不可见的旧键不能参与检索。缓存仅驻留内存，进程重启需重建。
- 空索引、增量更新中、超出容量、服务不可用或等待超时都走原检索。冷启动由后台
  完成，首次检索可能不会有语义结果。响应维度或模型不匹配时清空不兼容缓存并熔断。
  相同别名且维度相同的权重替换无法自动识别，需更新 revision 并重建 Agent。
- 打开功能后，授权的查询、可见目录摘要和可检索记忆文字会发给本地回环服务。
  评估服务的日志和保留策略后再启用。关闭开关并重建 Agent 可恢复原路径。

### 多意图检索

例如，`新幹線の予約は何時？ 新幹線の切符を買いたい` 同时询问发车时间和购票方法。
启用后，检索保留完整原问，另外以 `新幹線の予約は何時` 和 `新幹線の切符を買いたい`
分别查找证据。前者可以召回英文发车笔记，后者可以找到购票指南。找到指南不会执行购票。

- 本地规则检查中英日问句、动作谓词和连接语，兼顾缺少标点但重复主语的问句。
  引号、代码、括号和 URL 里的分隔符受到保护。保留原始拼写，避免重写专名。
  该方法可能漏掉隐含意图、代词省略或陌生表达，也可能误判并列短语。
- 仅对不超过 768 字节、至少含两个不同意图的查询扩展，最多三个子问题。
  过长或不确定的输入沿用原路径及长度限制。每个 Agent 缓存最多 128 份查询哈希与
  子句位置。不同检索入口只在文本一致时共享计划及查询向量。模型自行改写的
  `capability_find` 按其实际参数独立检索。规划不会额外调用聊天模型。
- 同批查询复用文档向量，返回前复查当前范围。未命中缓存的查询一起入队，每批最多四条。
  记忆子查询复用原范围、时态和图选项，每个最多取三条，不更新访问统计。
  子查询共享 40 ms 的文字和拓扑检索预算。Aestus 在同步检索前后检查取消，
  已经开始的读操作可能超过该预算。向量故障、冷启动或超时仍可返回已有文字和图结果。
- 结果按稳定 ID 去重，优先保留完整原问的头部记忆和精确能力名，再轮流补入各意图候选。
  子问题在至少三个候选中得分偏低、排名靠前的结果难以区分时，舍弃该组向量命中。
  原有返回数量、上下文和权限上限始终有效。记忆路由策略与必需工具仅使用完整请求。
  子问题不会产生新的授权、加载或执行。技能和插件仍分别通过对应加载器使用。
- 新建索引时首轮可能只有文字结果。首次复合检索可能增加向量输入和命中后的上下文
  token 数。使用独立数据目录比较开启和关闭时的召回、延迟与误召回，再决定是否启用。

### 隔离验证

在 agent 模块执行下列命令。第二条仅用于已准备好上述回环服务的环境。
测试使用临时目录、合成笔记和脚本化聊天 provider，实际调用本地 Embedding。

```bash
GOWORK=off go test -mod=readonly -race -count=1 -run 'TestLocalEmbedding|TestCapability|TestDelegation|TestRetrievalPlan|TestMultiIntent' .
LH_TEST_LOCAL_EMBEDDING=1 GOWORK=off go test -mod=readonly -count=1 -v -run '^TestLocalEmbeddingLive$' .
```

发布前还需在仓库根目录校验 `GOWORK=off go list -mod=readonly -m all`，
运行 `python3 scripts/verify-agent-graph.py` 并构建
`GOWORK=off go build -mod=readonly -o /tmp/lh-check ./cmd/la`。
默认工作区构建会选择本地 agent 源码，不能单独用来判定发布图已包含变更。

在仓库根目录还可用以下命令验证编译后的启动器。它只启动临时回环服务并使用独立 HOME，
通过 HTTP 写入合成笔记，再验证跨语言召回、发现、加载和下一轮实际工具调用。
聊天模型为本地脚本，Embedding 请求使用上表默认服务。

```bash
LH_TEST_LOCAL_EMBEDDING=1 GOWORK=off go test -mod=readonly -count=1 -tags=e2e -run '^TestLauncher(LocalSemantic|MultiIntent)Recall$' -v ./e2e
```

## 检索观测

Agent 在 INFO 级别输出检索汇总。无需新增模型请求，不修改工具结果、Schema、记忆说明或提示词。环境变量 `LH_RETRIEVAL_TRACE_EVERY` 默认为 `1`，每次实际检索或加载记录一条汇总。设为正整数 N 时，记忆、发现、加载三类分别每 N 次保留一次，设为 `0` 关闭这组新增事件。采样不会关闭原有阶段日志。排查完整调用链时使用默认值。

| 事件 | 含义 |
| --- | --- |
| `provider request tool selection` | 本轮模型请求的工具目录。目录中出现发现接口不代表调用。 |
| `retrieval summary` | `domain=tool operation=capability_find` 表示发现调用；`domain=memory` 下的 `recall`、`context`、`resource` 分别对应直接记忆召回、上下文路由和可选的资源摘要检索。 |
| `capability load` | 加载接口调用。`status=ok` 只说明加载操作成功。工具排队后仍要等下一次请求及正常执行检查。 |
| `embedding batch` | 后台本地向量请求，`kind=query` 或 `index`。一次 HTTP 请求可处理多个条目或多个调用。 |
| `memory recall` | 原有的扫描、图谱、读取等阶段耗时。采样时可按 `call_id` 关联直接召回的汇总。 |

用同一进程的 `trace_id` 关联一次聊天，用 `call_id` 定位调用，用 `query_id` 标识本次查询计划（原问和子问题共享）。这些数字由进程生成，重启后重新计数，与用户、会话、模型提供的 ID 和正文无关。多个调用共享同一批请求时，批次用 `owner_calls` 标明各提交方，`call_id` 指第一个采样提交方。复用排队中请求的调用可查 `joined_calls`，其中 0 代表未采样的提交方。采样范围内保留查询批次和失败批次，批量建索引成功时只记录含每组 128 个新文档中首项的批次。不能用抽样日志计费或反推全部请求数。

### 判读一次检索

1. 先看 `status`、`vector_enabled` 和 `vector_state`。开启表示当前入口绑定了本地引擎。`exact` 表示点名直达，`disabled`、`empty_index`、`route_full`、`circuit_open` 等说明跳过原因。`vector_attempted` 表示进入索引及查询缓存检查。配置的模型仅识别默认名称，其余统一显示 `custom`。维度和索引命名空间见 `dimensions` 和 `index_version`。
2. `index_state=cold` 表示授权快照有文档缺失，`warm` 表示快照已齐。两者都无法判断服务端模型是否驻留。`doc_hits/doc_misses/doc_queued` 统计快照复用和新增工作。`query_cache=hit/mixed/miss/unchecked`、`query_hits/query_queued/query_joined` 说明本次查询向量来源。全部命中时可以参与打分且没有新 HTTP 请求。
3. `vector_participated=true` 表示确实计算相似度，`vector_scored` 是打分对数。`below_cutoff` 表示得分未通过既有筛选，`filtered` 表示通过阈值的结果未通过快照复核。`vector_fallback` 表示向量路径未提供候选时仍按原检索路径返回。`queries` 含原问，`intents` 为单意图 1 或拆分后的子问题数。
4. `exact/lexical/graph/vector/route` 分别是精确名称、词项、图谱、向量及后端未拆分来源的候选数。只统计各路径已返回的有权候选，按内部 ID 去重，不代表整个库的匹配总数。直接召回按 DirectScore、GraphScore 和 Paths 区分来源。Aestus 上下文路由只提供合并条目，标为 `route`，不额外扫描推断来源。仅在有该来源时记录非向量计数，缺省为零。
5. `candidates` 为候选并集，`duplicates` 为跨查询和路径重复出现的条目数，`shared` 为至少有两种来源的条目数。`selected` 表示检索入口返回的条目，后续上下文打包仍可能截断。各来源的 `_only` 表示独有，`_selected` 表示入选，`_only_selected` 表示独有且入选。某一路共同入选数等于该路入选数减去独有入选数。比如 `vector_selected=2 vector_only_selected=1` 表示最终有一条向量独有、一条多路命中。独有贡献仅相对这次实际候选集合，不证明回答正确。
6. `elapsed_us` 为检索总耗时，`embedding_us` 含前台缓存、等待和打分，`request_us` 为后台批次耗时。`wait_timeout` 后同一调用的批次仍可能 `result=success`。`request_timeout`、`http_error`、`transport_error`、`shape_mismatch` 属于请求失败，`batch_aborted` 表示尚未发送的排队任务被清除。外层召回超时显示 `incomplete`，只统计已返回的部分条目，此时无法从汇总判断后台向量参与情况。

新增事件仅记录固定枚举、进程内序号、计数和时长，不记录查询、内容、条目名称或 ID、向量、路径、模型自定义字符串、工具参数、密钥和错误正文。无需启用向量服务的请求日志。使用隔离的两维向量和聊天模拟端点可运行 `GOWORK=off go test -mod=readonly -tags=e2e -run '^TestLauncherRetrievalObservation$' ./e2e`。核心回归和 JSON 序列化微基准在 `agent/` 下运行 `GOWORK=off go test -mod=readonly -run '^TestRetrievalObservation' -bench '^BenchmarkRetrievalObservation$' -benchmem .`。

### 凭据模板

工厂可见且获批后，`search_service` 先尝试精确匹配。可选的语义回退复用同一回环模型和限流队列，文档使用独立内存索引 `credential-recipes-v1`。日志中 `operation=credential_find` 记录向量阶段的计数、状态和耗时。不会记录服务、用途、凭据引用、问题文本或 URL。详见[本机浏览器授权与凭据查找](tools/basic/create_ephemeral_credential_tool.md#本机浏览器授权)。

### 原生委派与只读查询

用户要求使用原生子 Agent 或仅咨询该功能时，终端不能代为启动外部 Agent。对单条、参数为字面量的 `git log`、`rg`、`grep` 和 `cat`，可将名称作为普通检索词或文件名。命令包装、可启动程序的选项、复合语句及无法确认的语法沿用原保护。这个判断不授予额外执行权限，后续沙箱与审批规则不变。
