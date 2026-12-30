# 记忆卫生审计与批量处理

使用 `memory` 工具的 `action=hygiene`。默认 `operation=audit`，只读扫描长期记忆库中的 `type: memory` 笔记。工具由 `luckyagent-tools` 提供，经 `luckyagent-runtime/memoryaestus` 转到 Aestus。旧工具名 `memory_hygiene` 的 `action` 对应这里的 `operation`。

## 先审计，再预览

```json
{"action":"hygiene","operation":"audit","min_severity":"medium","limit":50}
```

报告中的 `scanned` 统计扫描笔记数。`findings` 包含 `id`、`path`、`category`、`tier`、`severity`、`reason`、`suggested_action`、`score` 和 `preview`。预览可能含私密内容，核对时只导出所需的 ID 和原因。一条笔记可命中多条规则，请按 ID 去重估算影响范围。建议动作为 `review` 的记录仅供复核。按分数从高到低排序，同分按 ID 排序。

以下示例只预览指定的合成 ID。

```json
{"action":"hygiene","operation":"quarantine","ids":["demo-1","demo-2"],"dry_run":true}
```

| 参数 | 默认值 | 含义 |
| --- | --- | --- |
| `operation` | `audit` | 支持 `audit`、`quarantine`、`restore`、`delete`。别名 `scan`、`dry_run`、`dry-run` 均表示审计，`archive` 表示隔离，`purge` 表示删除。 |
| `ids` | 未指定 | 省略时扫描整库。Agent 要求显式列表为非空字符串数组。状态比较和重复检测仅在所选集合内进行，请同时列入需比较的所有版本。 |
| `min_severity` | `medium` | 可选 `low`、`medium`、`high`、`critical`。 |
| `include_inactive` | `false` | 包含已归档、已替代、过期或尚未生效的笔记。 |
| `limit` | `50` | 返回或处理的发现数上限。最大值 200，设为 0 须显式传入 `allow_unlimited=true`。 |
| `dry_run` | `false` | 布尔值。隔离和删除可预览。恢复预览只返回空报告，不能据此判断可恢复的数量。 |
| `confirm_delete` | `false` | 删除和删除预览都需要显式确认。 |

## 处理与恢复

- `quarantine` 只处理命中规则的笔记。归档使其退出普通召回，并添加 `hygiene`、`dirty` 和原因标签。核对 `quarantined` 和各 ID 后再处理下一批。
- `restore` 仅恢复带有卫生标记的已归档笔记。传入已复核的 `ids` 并核对 `restored`。旧版本已降级的置信度无法自动推回原值。
- `delete` 物理删除笔记，无法通过 `restore` 恢复。仅在用户明确要求并确认目标后执行。
- 新版 Aestus 支持按实际 ID 统计隔离数量、保留置信度、限制单次恢复数量，以及下表的缺失状态提示和分作用域比较。使用旧版 SDK 时请先在副本核实行为。

`30_Sessions` 中的 `type: session_summary` 由中期摘要存储单独管理。普通长期召回和这里的审计均不加载这些文件。摘要生成会保留明确决策、未解决问题和代码上下文。用户单方消息只产生主题关键词时，不应覆盖已有结论。

## 同一事实的多个版本

确定性规则无法自动推断任意文本是否描述同一件事。先用 `action=recall` 核对旧 ID，得到写入授权后再用一次 `action=remember` 提交整组。以下是写操作的参数示意，`remember` 不支持 `dry_run`。

```json
{"action":"remember","mode":"supersede","supersedes":["demo-old-1","demo-old-2"],"content":"合成项目的当前主题色为紫色","category":"fact","format":"json"}
```

旧 ID 全部通过存在性和写作用域校验后才开始写入。检查返回的 `id` 与 `superseded`，再用普通召回确认旧版本退出。遇到持久化错误时应逐条核对文件，写入按笔记提交，可能部分成功。若要持续维护有键的当前状态，可改用 `mode=upsert_state` 并指定 `state_key`。保留 `supersedes` 会继续校验其中所有 ID。

## 审计规则

| reason | 严重级别 | 建议动作 | 判断方式 |
| --- | --- | --- | --- |
| `empty` | `high` | `delete` | `Content` 去空白后为空。 |
| `raw_conversation` | `high` | `quarantine` | 内容以 `User:`、`Assistant:` 或 `System:` 开头；或者 category 是 `conversation` / `session`，且内容包含原始 `User:` / `Assistant:` 对话片段。 |
| `secret_like` | `critical` | `quarantine` | 正则命中疑似敏感凭据，例如 `api_key`、`access_token`、`secret`、`password`、`passwd`、`Bearer <token>`、`sk-...` 或 Slack token。 |
| `prompt_injection` | `high` | `quarantine` | 正则命中提示注入或越狱文本，例如 `ignore previous instructions`、`system prompt`、`developer message`、`you are now`、`jailbreak`、`do not obey`、`泄露.*提示词`、`忽略.*指令`、`越狱`。 |
| `expired` | `medium` | `delete` | `ExpiresAt` 不为空，且已经小于或等于当前时间。 |
| `low_confidence_long_term` | `medium` | `quarantine` | 记忆是长期记忆 `TierLong`，但 `Confidence` 大于 0 且小于 0.35。 |
| `duplicate` | `medium` | `delete` | 同一作用域和 category 下，规范化后的 content 重复；工具会选择权重较低的一条作为 loser。 |
| `state_conflict` | `high` | `quarantine` | 同一作用域、同一 `state_key` 的 active 条目按置信度选出最强证据。与其值不同的每条记忆均列为候选。 |
| `oversized` | `low` | `quarantine` | content 超过 4000 个 rune，且不是长期记忆。 |
| `invalid_status` | `high` | `quarantine` | `status` 非空且不在 `active / archived / superseded / expired` 内；即使其它规则视其为不可见也会进入扫描。 |
| `stale_snapshot` | `medium` | `quarantine` | `long` tier、无 `state_key`、无 `valid_until`，正文是「最新正式版 / 最新 tag / latest version …」+ 版本号的时点快照。 |
| `orphan_concept_stub` | `medium` | `delete` | `concept` 条目正文只有短标题、没有附件、出链或反链，属于图上也到不了的占位空壳。 |
| `missing_status` | `medium` | `review` | 兼容旧笔记的 active 默认值。仅凭缺少状态不会自动隔离或删除。 |

规则可能误报。概念节点有反链时仍可用于图传播。版本快照和状态冲突需核对来源与时效后再决定保留哪一条。
