# 运行时请求与恢复选项

## WebSocket 启动恢复

API 模块的 `websocket.RunStore.Restoreable` 扫描会话 ID、任务记录和日志序号，
恢复 `queued`、`running` 任务，不把所有历史事件加载进常驻会话表。扫描同时覆盖
JSON 快照与 JSONL 增量日志，包括尚未生成快照的会话；按序号应用较新的任务
更新，流式跳过事件内容。旧 JSON 字段顺序仍兼容。

已缓存会话与纯内存 store 的行为保留。重连回放或任务更新仍按需读取完整快照
和日志，因此恢复执行中的会话后仍可能加载它的历史。附件、TaskID、MaxIter
和重连游标保持兼容。备份必须同时保留两种文件；旧二进制不能读取未合并日志，
回退前需兼容读取器或导出。启动元数据扫描不代替完整历史校验，回放错误通过
带错误返回值的接口报告。本次没有测量 RSS 或启动耗时。

详细实现说明位于 API 仓库的 `docs/websocket-recovery.md`。

## 提示词缓存 key

可选配置：

```json
{
  "models": {
    "endpoints": {
      "chat": {
        "prompt_cache_key": "luckyagent-project-a"
      }
    }
  }
}
```

```bash
lh config set models.endpoints.chat.prompt_cache_key luckyagent-project-a
lh config set models.endpoints.chat.prompt_cache_key ""
```

默认留空，不发送请求字段；仅在端点支持 `prompt_cache_key` 时填写。主节点的
Chat Completions / Responses 协议、流式 / 非流式请求都会传递该值。
`fallbacks[].prompt_cache_key` 为降级节点独立配置，空值不继承主节点。

降级链按配置顺序尝试。`reasoning_effort` 取值只做枚举校验，不检查端点能力：
`none` 先原样发给上游。部分网关（例如只收 `low` / `high` / `max` 的
`deepseek-v4-flash`）会返回 `400 Model does not support disabling thinking`。
runtime v0.3.15 起，收到这条 400 后把该请求改成 `low` 重试一次，并在进程内
记住这个端点（base URL + 模型），之后发往它的请求直接用 `low`，重启后重新
探测。只改写 `none`，`minimal` 等其他档位原样发送。重试后仍是这条 400 时
请求失败，400 也不会触发降级到下一节点。端点不允许关闭思考时，建议直接配置
`low` 或该端点支持的其他档位，`config.example.json` 的降级节点即用 `low`。降级节点未设置时省略该字段，并保留自己的配置值；主节点在 chat /
tool_task 请求画像下会被改写为 `medium`（显式闲聊或空输入为 `low`），意图
分类器固定用 `low`。例如：

```json
{
  "provider": "openai",
  "api_base": "https://api.example.com/v1",
  "model": "fallback-model",
  "reasoning_effort": "none"
}
```

普通回合在工具门控前用当前聊天 provider 做一次意图分发；该调用不带工具，
失败时沿用规则分发。`model_router.enable` 只负责切换模型，`fallbacks` 不阻止
意图分发。分发同样走当前 provider 的 `fallbacks`，各降级节点沿用自己配置的
`reasoning_effort`。
旧 `llm_provider.prompt_cache_key` 可读取，并迁移到 models 配置。

key 由配置明确指定，不从用户文本或系统提示词自动计算。工具列表按名称排序，
JSON Schema 的 `required` 排序，输入对象与 `enum`、`oneOf` 等顺序保留。
这能减少无意义的请求前缀变化；实际缓存是否命中由服务端决定，本次没有测量
命中率、费用或延迟收益。参考 [OpenAI 缓存说明](https://developers.openai.com/api/docs/guides/prompt-caching)。

详细实现说明位于 runtime 仓库的 `docs/prompt-caching.md`。

## X11 原生截图回退

X11 后端先调用 ImageMagick `import`，缺失或失败时尝试本地 Unix socket 的
GetImage。原生路径仅支持 Linux 本地 DISPLAY、TrueColor 及 8/16/24/32 位像素，
支持当前窗口裁剪，最多 64 Mi 像素；连接和读取受五秒超时及调用取消约束。
认证读取 `XAUTHORITY` 或 `~/.Xauthority` 的 MIT cookie。

输入与窗口定位仍使用 `xdotool`。远程 DISPLAY 仍需 ImageMagick。WSLg 后端独立
处理 Windows 桌面，X11 不会隐式切换桌面。无需新增 computer 配置字段，tools
模块新增 Go 依赖 `github.com/jezek/xgb`。本次未进行真实桌面截屏验证。

详细实现说明位于 tools 仓库的 `docs/x11-capture.md`。
