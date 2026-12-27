# 按需发现与加载能力

Agent 默认沿用现有工具目录。要在支持函数调用的模型上试用按需加载，可为启动进程设置以下环境变量。

| 变量 | 默认 | 作用 |
| --- | --- | --- |
| `LH_CAPABILITY_ROUTING` | 关闭 | 设为 `true`、`1` 或 `on` 开启。关闭即可回到原目录。 |
| `LH_TOOL_SCHEMA_LIMIT` | 20 | 按需模式下每次请求的 Schema 数量软上限，包含发现和加载接口。 |
| `LH_TOOL_SCHEMA_TOKENS` | 输入预算的三分之一 | 可用正整数缩小可选 Schema 的估算 token 额度。 |

输入预算在扣除回复预留后计算。两个软上限同时生效，显式工具、强制选择、最近一批调用、新加载工具以及发现和加载接口优先。必要定义可以超过软上限。若真实输入预算连固定上下文与必要定义都容不下，请求在发送前返回错误。日志中的 token 来自同一个本地估算器，计费以供应商为准。

这几个开关仅由 Agent 读取，不是 `config.json` 的字段。原来的 `LH_TOOL_INTENT_GATING` 与按需模式同时开启时，按需模式优先，相关性不会被写进权限禁用名单。非函数调用模型、宿主接口名已被占用或角色不允许发现和加载时沿用原流程。工具权限、审批、执行沙箱和钩子仍然有效。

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
| `LH_EMBEDDING_WAIT_MS` | 220 | 已建索引时前台查询等待，最多 500 ms |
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

### 隔离验证

在 agent 模块执行下列命令。第二条仅用于已准备好上述回环服务的环境。
测试使用临时目录、合成笔记和脚本化聊天 provider，实际调用本地 Embedding。

```bash
GOWORK=off go test -mod=readonly -race -count=1 -run 'TestLocalEmbedding|TestCapability|TestDelegation' .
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
LH_TEST_LOCAL_EMBEDDING=1 GOWORK=off go test -mod=readonly -count=1 -tags=e2e -run '^TestLauncherLocalSemanticRecall$' -v ./e2e
```
