# Compact 标识符与可恢复性边界

工具结果先按行去重复、进度和空行，再在 rune 上限内优先保留路径、错误、命令等。
这是确定性规则，不是熵模型，也不承诺任意大的证据都能无损放进固定窗口。
保护行本身超过预算时仍会缩短；完整结果保留在会话中，通过工具结果引用读回。

按行选择会改变文本组成，token 数不随 rune cap 严格单调。
`fitToolEvidenceToBudget` 因此逐步收紧 cap 并校验实际候选，而不对这个非单调条件做二分。
压缩过程缓存当前字符数，避免每删一行重扫整个日志；最终分配也不反复扫描全部行找最长项。

摘要校验检查路径、URL、命令、commit、错误首行的有界集合。路径和命令标志区分大小写；
没有路径的命令也参与检查。测量值可以改写，不作为强制逐字回忆条件。
这仍是启发式检查，不是全部事实的正确性证明；最多校验 40 项，长标识符受采集上限限制。
完整证据超过 40 项时，错误、位置（路径与 URL）、命令和提交号轮流取用名额，优先保留各类较新出现的不同条目。截断片段和度量值只填剩余名额。历史错误本身不能证明故障仍在持续。

分块摘要发起前，Agent 用实际分块和工具摘录核对必留项。摘录缺失的原文只补到来源分块，同一块内每项最多补一次。合并前再从同一份清单补充分块摘要漏掉的项。新增文字计入转写上限和请求超时预算。若分块预检发现必留项放不下、跨窗口断开或需要补发含明显凭据的文本，则直接生成本地候选，并继续执行原有的校验和净收益比较。

工具输出中的监控指标声明、可识别源码文件的带行号源码、表示零失败的统计可作背景材料。它们不会仅因含有错误关键词而成为须逐字保留的故障首行，路径和命令等仍各自提取。

本地摘要器只输出少数文件/命令条目，可能遗漏校验要求的来源。ForceLocal 模式补一段
从原文直接抽取的标识符列表，遵守共享引擎的 `MaxSummaryRunes` 上限，不放松校验门槛。
LLM 摘要缺失标识符仍会被拒绝；自动压缩可以再走既有的本地降级流程。

写入 compact boundary 前比对覆盖范围的完整消息指纹，包括工具参数和结构化字段。
这能发现摘要生成期间的改写，但读取、比较、追加并不是存储级原子 compare-and-append；
不宣称能约束其他进程或所有并发写入。

共享 tools 引擎的整体转写窗口、旧轨迹回放指针等仍由配套 PR 处理，
这里不代表 #337 的全部验收已完成。没有新增 runtime 配置字段。

只在能读回全文的会话附 `context_history_read` 引用。无会话不发不可读引用，
prompt 保留原文。

## 摘要模型与端点

`models.active.compact` 为空时，压缩沿用当前回合的 provider。旧的
`context.compact_model` 仍可读取。只选择摘要模型时使用聊天端点，模型 ID
相同则复用当前回合的 provider。

配置 `models.endpoints.compact` 后，即使聊天和摘要使用同一模型 ID，摘要也
使用自己的协议和推理设置。下面的配置沿用聊天端点的地址和凭据，并用 Chat
Completions 发送顶层 `reasoning_effort: "none"`。

```json
{
  "models": {
    "active": {
      "compact": "deepseek-flash"
    },
    "endpoints": {
      "compact": {
        "protocol": "chat_completions",
        "reasoning_effort": "none"
      }
    }
  }
}
```

若把 `protocol` 改为 `responses`，请求会发送嵌套的
`"reasoning": {"effort": "none"}`。摘要设置还可指定
`reasoning_summary` 和 `prompt_cache_key`。

保存旧配置时，运行时可能把当时聊天端点的 `provider`、`api_base`、`api_key`
和 `protocol` 复制到 compact。摘要使用当前聊天端点的 provider、地址、凭据和请求头。
只填 `protocol` 可以覆盖摘要协议。若旧记录仍包含复制的连接信息，
同时设置 `reasoning_effort` 即可显式应用摘要设置。`"auto"` 使用上游默认的推理强度。

可选的 `timeout_seconds` 限制单次摘要请求，父请求的取消和更早的截止时间仍然生效。

摘要预算按本次 `TranscriptRunes` 从 45s 线性升到 180s：0 或负数是 45s，
48000 rune 及以上是 180s。用户取消仍立即停止，不放宽已取消的 deadline。
host 把这个函数传给 tools `Config.SummaryBudget`。实际选中的模块用
`GOWORK=off go list -m` 核对，不把某次功能分支提交写进产品说明。

## 预生成的缓存时限

自动压缩在当前用户消息落库前检查预生成窗口。预测下一次切分位置时会计入本轮输入，按前台相同的保留轮数和 token 预算选择历史前缀。摘要只使用已落库的前缀。后续回答或工具结果如果改变切分位置，原有的范围指纹、模型和尾部预算检查仍会拒绝不匹配的缓存。

后台预生成先检查消息量是否进入提前窗口，再看该会话最近一次完成的模型响应。
本地默认按 300 秒估算缓存寿命，并预留 30 秒。响应年龄达到 270 秒或缺少
完成时间时，跳过预生成。

`context.compact_cache_margin_seconds` 可设为更小的正整数。例如设为 5 秒后，
在默认缓存寿命下，响应年龄小于 295 秒即可通过这项检查。已知端点的缓存寿命时，
可用 `context.compact_cache_lifetime_seconds` 设为实际秒数。该可选键储存在
`extra` 中，删除或设为 `0` 即恢复 300 秒。调整对下一次预生成判断生效。

## 指标口径

`agent/compact_ab.go` 的 `SavedRatio` 是 `(controlBytes-treatmentBytes)/controlBytes`。
control 是旧行压缩器，treatment 是形状改写后再走同一行压缩器。至少 30 对才
`RatioReady`。它只表示新压缩器相对旧行压缩器多省了多少，不是整段会话只省 1.3%。

一份 ForceLocal 样品里，摘要估计 651、压缩前输入估计 111104。651/111104 只是
摘要估算除以被摘要覆盖的输入估算。它不含保留的 tail、附件、system prompt 和
工具 schema，也不能拿来和 `SavedRatio` 比较。

历史 566 条正 input usage、86 个会话，来自 segment_v1 的 assistant usage 元数据。
筛选是正 input，时间落在 2026-09-24 到 2026-11-07。分位数用 nearest-rank：
升序后取 `ceil(n*p)-1`。按这个口径，p50 是 264544，p95 是 2550139，最大是
11590241，grok-4.7 是 303/566。缓存命中比的 p50 约 0.957，均值约 0.879。
其中 565/566 是下一条 user 之前的最后一个 assistant。这不是严格 turn id，
也不是 566 次 provider 请求。正式最终 assistant usage 会把一轮里多次 provider
响应累加。没有逐请求成本流水时，不能把这个 p50 当成单次 prompt。

`SavedRatio` 约 0.013 只表示新压缩器相对旧行压缩器再省约 1.3% 字节。
离线完整请求样品 16593→2048 固定了 system 和 schema，只比较工具正文投影。
它不是线上 p50，也不能说等待已经下降。
这些 before/after 比较同一输入的原文与既有投影，不是本次提交相对主线基线的性能收益。

## 无收益与观测

提交 compact boundary 前，主仓先冻结一次非 history 上下文，再把同一份
system、project、memory、RAG、skill hint 代入压缩前后的 history。history
使用完整 transcript。after 候选复制完整历史，并在末尾追加一个
boundary，与 `AddCompactBoundary` 相同。它不删除 raw，不搬动 retained tail，
也不按正文搜索插入点。`CompactSegments` 用非 boundary 消息计数的绝对
`[From, To)` 读取覆盖范围。旧 boundary 物理位置之前的 retained raw 仍留在
原处。两侧都保留已有 boundary 和它们的附件。不把旧摘要再包一层。比较包含工具 schema 和 `prepareModelRequest` 的最后一层 fit。fit 返回
错误时停止，不把残缺 candidate 当成成功。人工 compact 没有下一条 user 文本。
自动 compact 带上触发该轮的 routing text。比较不包含本轮新附件：没有新的附件
字节，也不为比较重跑媒体解析。ReadOnly 不写 memory hygiene、context cache 或
skill-route 计数。

压缩后的候选请求不小于压缩前时，返回 `ErrCompactNoBenefit`。错误文本包含
`no-benefit: skipped`。不写 backup，不写 boundary，不报 saving。DryRun 同样
返回这个错误，也不写。现有 API 在 `err != nil` 时返回 400，CLI 走既有失败通道。
这个 400 是兼容既有端点处理，不是模型失败。自动路径用 `errors.Is` 识别后跳过，
不计普通 failure，不走 ForceLocal。跳过复用既有自动 cooldown 计数，避免每轮
重复同一次昂贵调用。

成功 compact 的 `pre_token_estimate` / `post_token_estimate` 是同一次完整候选
请求的 before/after。它们包含冻结的非 history 快照、history、schema 和
`prepareModelRequest` 的 fit。这是本地估算，不是 provider usage。
`summary_tokens` 只表示摘要正文。API、`CompactDisplay`、done/degraded/dry-run
进度和 latest trace 都读这一对字段。文案写明 “full request estimate”，不宣称
线上省了 token。

`policy_version` 为 `checkpoint-segments-v2` 的记录用这个口径。更早的
`checkpoint-segments-v1` 记录里，pre 是被覆盖消息的局部估算，post 等于摘要
正文估算。读取旧 session 时保留原数字，不回写。

start/progress 里的 `pre_token_estimate` 仍是摘要输入的局部估算，message 写明
summary-input tokens。它和 done 事件不是同一口径。skip 事件上的 pre/post 已是
完整请求估算，并且 message 写明这一点；skip 不写 metadata。

摘要调用的 usage 只在真正写入 boundary 时进入 `CompactMetadata` /
`CompactTrace` 的 `summary_usage`。没有可见 usage 时这些键省略，不用 0 冒充
完整账。没有首 token 时间，不写 TTFT。失败或 skip 没有 boundary，进度和日志
里仍能看到阶段、回调次数和原因。
