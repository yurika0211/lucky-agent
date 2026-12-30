# Google 插件的只读凭据接入

两个可选原生包来自 [luckyagent-plugins 的示例目录](https://github.com/yurika0211/luckyagent-plugins/tree/a855405fb2bd6eee1e4b7d18ac30dc672dd2fb6f/examples)。它们只声明所需权限。安装前须独立审核来源、版本、内容和安装摘要。只有受信且启用的安装才会注册工具。这里没有自动安装、自动迁移或市场切换。

| 原插件 | 新插件与绑定范围 | 可用工具 | 只读结果 |
| --- | --- | --- | --- |
| Gmail | `gmail-managed` | `google_gmail_messages`、`google_gmail_message` | 邮件与线程 ID、匹配数量估计。按邮件 ID 可读主题、发件人、日期 |
| Google Calendar | `google-calendar-managed` | `google_calendar_events`、`google_calendar_event` | 主日历的日程 ID、摘要、状态、起止时间 |

列表默认返回 10 条，`limit` 可选 1 到 50。Gmail 查询 `q` 最多 512 字节。日历列表必须指定带时区的 RFC3339 整秒时间 `timeMin` 与 `timeMax`，跨度最多 31 天。单项查询只接受 `id`。邮件正文、附件、发信、标记已读、邀请和修改日程均未接入。旧插件的工具名与配置保持原样。旧插件如仍启用，仍有自己的独立授权路径。

## 本机接入顺序

以下是供后续经批准迁移使用的操作说明。每个 Google 账号、服务使用独立的凭据 ID。先确认旧授权对应的账号和客户端。离线导入只校验结构与已声明的范围，无法确认实际账号、Google 端授权状态或令牌是否已失效。导入前请关闭旧插件的自动刷新任务，避免同一授权被两端同时轮换。

1. 在本机可信终端检查 `lh credential binding gmail-managed` 的要求，核对安装摘要、用途与范围。日历单独核对 `google-calendar-managed`。
2. 取得明确同意后，才从对应的固定旧目录只读导入。示例使用占位摘要，需换成已审核的真实安装摘要。命令行中不要放令牌、密钥或 OAuth 文件内容。

```sh
lh credential import-google gmail-managed gmail-personal --digest "<已审核的 Gmail 安装摘要>" --confirm
lh credential import-google google-calendar-managed calendar-personal --digest "<已审核的日历安装摘要>" --confirm
```

3. 导入只创建加密记录，不覆盖旧 ID。按需单独授权本机 CLI 身份。

```sh
lh credential bind gmail-managed gmail-personal --scope gmail-managed --digest "<已审核的 Gmail 安装摘要>" --confirm
lh credential bind google-calendar-managed calendar-personal --scope google-calendar-managed --digest "<已审核的日历安装摘要>" --confirm
```

4. 其他身份须各自经过[绑定与审批](credentials.md)。新会话首次获批读取才会刷新访问令牌。审批时复核操作、参数以及可能进入对话的敏感元数据。把邮件和日历中的外部文本当作不可信数据。令牌轮换会使此前记住的审批失效。若返回 401，宿主尝试清除该版本的访问令牌，后续调用需重新审批。
5. 要停止单一连接的使用，执行 `lh credential unbind gmail-managed` 或 `lh credential unbind google-calendar-managed`。要在本机停用整条托管凭据，执行 `lh credential revoke gmail-personal` 或 `lh credential revoke calendar-personal`。已发送的请求不能撤回。解绑和本机撤销不会删除旧文件，也不会撤销 Google 端授权。远端撤销可能影响同一项目下的其他授权，须另行确认。回退前核查旧客户端授权是否仍有效，发生令牌轮换后可能需要重新授权。

## 导入约束和网络边界

- 旧目录分别是 `~/.gmail-mcp`、`~/.google-calendar-mcp`。仅支持具备 `openat2` 的 Linux 或 WSL2。本机 HOME 必须属于当前用户，绝对路径规范，无符号链接，组和其他用户不可写。旧目录和文件均要求私有，推荐权限 0700 和 0600。文件须为单链接普通文件，单份不超过 64 KiB。若校验失败，停止导入，不自动调整权限。
- 只接受 `token.json` 和唯一一份客户端配置（`gcp-oauth.keys.json`、`credentials.json`、`oauth-keys.json` 三选一）。配置须含单一 `installed` 或 `web` 客户端。令牌须含 `refresh_token`、`scope`。客户端 ID、客户端密钥、刷新令牌和范围进入加密库，旧访问令牌、文件中的 URL 和过期时间不参与调度。拒绝缺失范围、重复字段、额外未知字段及歧义来源。
- 旧授权至少包含 Gmail 的 `gmail.readonly` 或 `gmail.modify`，日历的 `calendar.readonly`、`calendar.events` 或 `calendar.events.readonly`。允许列明的旧版增量授权组合，包括 `gmail.send`、`userinfo.email`、`userinfo.profile` 和 `openid`。已有 Google 授权可能比宿主提供的四种操作更宽。新授权应优先使用只读范围。
- 刷新仅向 `https://oauth2.googleapis.com/token` 发送固定表单。Google 返回范围时必须匹配导入集合。资源请求仅可 GET `https://gmail.googleapis.com/gmail/v1/users/me/messages` 或 `https://www.googleapis.com/calendar/v3/calendars/primary/events` 及经验证的单项 ID。禁用代理继承、重定向、自选端点和通用凭据转发。宿主仅返回限定字段，单次响应上限 256 KiB。
- 参考 [Google OAuth 刷新与撤销](https://developers.google.com/identity/protocols/oauth2/web-server#offline)、[Gmail messages](https://developers.google.com/workspace/gmail/api/reference/rest/v1/users.messages/list) 和 [Calendar events](https://developers.google.com/workspace/calendar/api/v3/reference/events/list)。

## 其他旧插件的接入顺序

下表基于[已发布源码](https://github.com/yurika0211/lucky-plugin/tree/3e011d5bb15e2888cb1239d008331b23983ee23b/plugins)。实际安装与授权需在获得同意后另行核对。

| 顺序 | 类型 | 下一项独立验收 |
| --- | --- | --- |
| 现有工作 | 腾讯地图与网易邮箱 | 沿用已有地图宿主代理和独立的托管邮件方案。签名密钥另评审。先确认腾讯地图首次真实迁移的授权和回退方式 |
| 1 | 百度网盘、GitHub | 前者需要应用凭据和刷新令牌，只有短期令牌时重新授权。后者用最小范围的令牌。固定官方域名，区分读写审批 |
| 2 | Tavily、Brave | 按供应商分别绑定 API 密钥。自建 SearXNG 和 GitHub Enterprise 等需先审定目标来源 |
| 3 | Obsidian、OpenCLI、TryCUA | 仅为可选本地 REST 接口评审回环地址和 TLS。文件系统后端无需密钥。保留浏览器和 CLI 原生会话，禁止采集 cookie |
| 按需核实 | RSS、luckyagent-ops | 当前公开声明未见独立凭据要求。先确认具体后端，再决定是否需要适配 |
