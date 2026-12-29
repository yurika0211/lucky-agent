# 本地凭据

LuckyAgent 支持把模型凭据保存到本地加密凭据库。凭据值通过 TTY 隐藏输入，不作为命令行参数传递。模型需要凭据时调用 `request_credential`，用户在安全表单里填写。表单输入交给宿主凭据服务加密保存。工具结果只包含 `credential_ref` 等非敏感字段。

```bash
lh credential add openai-main --kind llm_api_key
lh config set models.endpoints.chat.credential_ref openai-main
lh credential list
lh credential remove openai-main
```

## 已有存储和安全表单

本地库为每次写入生成独立的 256 位 DEK。AES-256-GCM 加密数据，本地 KEK 用独立 nonce 封装 DEK。记录保存密文、封装结果、两个 nonce、密钥标识和 AAD 版本。认证数据绑定引用、类型、范围和版本。旧记录使用版本 1，托管 HTTP 配置及 OAuth 令牌组整体使用版本 2。持久配置只保存引用。隐藏输入和 `request_credential` 只创建新记录，引用冲突时拒绝覆盖。刷新、轮换和撤销走已有的专用流程。

## 此版本的发现和授权

- 新任务先用 `credential_find` 查询公开的任务名称，例如 `{"query":"find calendar events","kind":"managed_http","scope":"work"}`。每次查找须单独批准，精确过滤宿主、会话、类型和范围。普通旧记录只展示已有名称、类型、范围和 legacy 状态。最多返回三项，有歧义或无匹配时询问用户。不得用普通终端或脚本查库。
- 名称精确匹配优先，再用关键词和 BM25。启用本地向量服务后，只有符合限制的公开查询和托管服务、用途标签进入凭据专用检索通道。密钥、密文、调用参数、令牌及 DEK 不参与检索。向量服务关闭、失败或候选不明确时保留文字匹配。避免将任何秘密填入公开名称、命令模板、查询或用途。
- 创建和执行分别审批。可信本机 CLI 或已认证客户端的审批卡可选择只允许本次、允许当前会话、始终允许此类操作或拒绝。认证密钥相同的客户端视为同一主体。匿名本机连接仍按次询问。未匹配的操作即使启用了 `auto_approve` 也会询问。
- 规则匹配主体、调用方、凭据版本、范围、操作和完整参数摘要。执行还匹配模板指纹，终端匹配工作目录，插件匹配受信安装和绑定版本。会话授权限当前内存会话，最长一小时，重开同名会话不能继承。重启后旧会话规则可能在管理列表保留到到期，但不能再匹配。长期规则可单独撤销。撤销不能撤回已发出的请求。
- [HTTP](tools/basic/create_ephemeral_credential_tool.md) 与 [终端](tools/basic/create_ephemeral_credential_terminal_tool.md) 能力都由宿主为单次运行创建，默认 600 秒，最长 3600 秒。只能使用一次。运行完成、取消、超时或重启后失效。存在规则时每次运行仍要重新创建能力，照常执行权限、范围、隔离和目标校验。

## 插件的只读代理

Gmail 和 Google 日历使用独立的原生只读操作。详见[接入、审批范围与回退](google-plugin-credentials.md)。

插件在 `plugin.json` 顶层声明一个要求。以下是支持的最小操作。`field` 也可以是 `api_key`，必须匹配已确认的认证方式。

```json
{"credential_requirement":{"kind":"managed_http","service":"calendar","purpose":"events","scope":"work","field":"access_token","permission":"http.read_status"}}
```

用户先通过隐藏输入保存匹配的托管凭据。只给已核实并主动信任的安装绑定引用。确认前检查版本、摘要、服务、用途和范围。

```bash
lh credential binding demo
lh credential bind demo agenda --scope work --digest "<已核验的插件摘要>" --confirm
lh credential rules
lh credential revoke-rule "<规则编号>"
lh credential unbind demo
```

管理 API 仅接受已配置的服务端 API 密钥，拒绝匿名、配对密钥和带 Origin 的浏览器请求。`GET /api/v1/credential-bindings/demo` 检查声明与状态。对同一路径 POST 需提交 `credential_id`、`digest`、`scope` 和 `confirm=true`，DELETE 只解除此插件的绑定。已有绑定需先解除。`GET /api/v1/credential-rules` 仅列本主体规则，DELETE 请求体为 `{"id":"规则编号"}`。本机 CLI 能管理所有主体的规则。

重启加载受信安装后，宿主按受信安装生成固定工具，例如 `plugin_credential_status_demo`。它只接收已批准的 `scope`，由宿主代理固定 HTTPS GET 或 HEAD，仅返回成功与否。调用前重新验证安装、版本、信任、摘要、启用状态、绑定版本及凭据范围。令牌刷新沿用托管流程。插件不能自行选择地址、请求头、令牌或正文。禁用后无法调用，更新或重新绑定需重新验证。解绑保留凭据和其他绑定。普通凭据无需插件绑定。

绑定按主体和插件分开保存。本机 CLI 和不同的已认证 API 身份须各自显式绑定。`state` 区分 `unbound`、`active` 和 `revoked`。`bound` 还要检查凭据状态和已安装版本能否匹配。整条凭据撤销时仍保留绑定记录，但所有依赖它的调用立即失去取用资格。重新绑定生成新版本，不能继承旧授权。每次状态检查都限定为本次运行内的一次操作，最长十分钟，实际出站请求最长二十秒。

## 密钥服务和回滚

默认保留本地 KEK 和旧格式读取。可信宿主可以在启动时用 `ConfigureKeyServices` 注册固定的 `KeyService` 实现，或用 `NewStoreWithKeys` 显式打开。打开时不会迁移。宿主确认后可用 `Rewrap(ctx, ids...)` 在单个事务中重新封装指定 DEK，并验证能解封。数据密文保持原样。回滚前保留两套解封服务，选回旧密钥再对同一组引用执行反向封装，验证后才可停用新服务或退回旧二进制。服务不可用时拒绝解封，不回退到猜测密钥。

## 信任边界与未提供的能力

这里提供的是宿主可配置接口。默认没有接入外部 KMS，也没有去除本地 KEK。密钥服务必须受信，因为它处理 DEK。没有供模型设置密钥服务地址、绑定插件或修改授权策略的工具。

宿主配置的 HTTP MCP 保留现有入口。插件清单不能自行选择宿主凭据，带直接引用的插件 MCP 项跳过加载。stdio 清单仍禁止凭据引用。没有通用的插件密钥转发、任意 HTTP 代理或全局环境注入。终端子进程可以读取授权环境变量。只批准已核实的固定程序和参数，输出脱敏无法防御恶意程序主动转发或变换秘密。需要更强隔离时使用固定操作的代理。

## NetEase Mail (read-only managed-mail profile)

NetEase personal email uses a separate provider-generated client authorization code rather than OAuth. The `netease-mail` declarative bundle requests exactly:

```json
{"credential_requirement":{"kind":"managed_mail","service":"netease-mail","purpose":"inbox-read","scope":"netease-mail","field":"client_code","permission":"netease_mail.read"}}
```

Use the local hidden TTY input `lh credential add personal-mail --kind managed_mail --scope netease-mail` (or the existing secure credential form). Enter a JSON object containing only `account` and `client_code` inside that secure prompt; never pass a secret as a command-line argument or tool parameter. It is encrypted as a managed v2 record and inaccessible to generic model, terminal, HTTP, or stdio plugin secret APIs. Confirm plugin install digest and bind the credential for the authenticated principal; CLI and authenticated API subjects remain separate. No provider auth code is printed.

The host registers exactly three native read-only operations: status (connect only), recent INBOX header search (at most 100 scanned, 20 results), bounded plain-text message read by UID+UIDVALIDITY. Each operation requires a pinned installation/binding, authenticated subject, exact approved arguments, live run and generation. IMAP TLS only to fixed NetEase domains on port 993; no arbitrary command/host, plain HTTP/network proxy, or writes. EXAMINE + BODY.PEEK preserve mailbox read state. Provider errors are generic and returned email text is untrusted, bounded, and has reflected authorization codes removed. Local revocation prevents future access and suppresses in-flight results; revoke the authorization code on NetEase independently. SMTP sending, deletion, attachment downloads and arbitrary folder interaction are out of scope.

This is not a general mail proxy. Tests use synthetic NetEase protocol fixtures; real provider behavior remains a separate user-authorized verification.
