# create_ephemeral_credential_tool

根据已经保存的 `credential_ref` 创建一个临时的、限当前会话内本次运行单次使用的 HTTPS 工具。临时工具只保存凭据引用，不保存或返回凭据明文。

需要把凭据用于 CLI 或其他 shell 命令时，使用 `create_ephemeral_credential_terminal_tool`。它创建的临时 terminal 工具只把凭据放进一次受控子进程的环境变量，命令参数、ShellContext、工具结果和日志都不会保存凭据。

## 使用流程

1. 先用 `credential_find` 查找已授权的公开名称。需要新凭据时调用 `request_credential`，由用户填写安全表单。
2. 调用 `create_ephemeral_credential_tool`，提交固定的 HTTP 模板和 `credential_ref`。
3. 用户批准创建后，模型会得到一个 `tmp_credential_*` 工具名。
4. 后续调用这个临时工具时只传业务参数。

## 约束

- 临时工具绑定当前会话及本次运行，默认 10 分钟过期，最长 1 小时。
- 只支持固定主机的声明式 HTTPS 请求。连接前校验目标地址，不跟随重定向。
- 凭据只能注入认证请求头，不能进入 URL、请求体、命令参数、环境变量或 Cookie。
- 创建和执行各自检查[授权范围](../../credentials.md)。全局 `auto_approve` 无法单独跳过确认。
- 临时工具不进入持久化配置、Session transcript 或后台 autonomy 任务。
- 单次消费、运行结束、超时、取消、过期或重启后不能复用。

## 临时 terminal 工具

```json
{
  "credential_ref": "github-main",
  "name": "github_cli",
  "description": "调用已认证的 GitHub CLI",
  "command_template": "gh api user",
  "env_name": "GH_TOKEN",
  "ttl_seconds": 600,
  "timeout_seconds": 30
}
```

命令模板可以使用 `input_schema` 声明业务参数，例如 `{repo}`；参数会经过 shell quoting。凭据必须由命令通过 `env_name` 读取，不能把凭据拼进命令模板。创建和执行分别校验授权，输出和错误流会做凭据脱敏。后台 autonomy 任务不能创建或调用此类工具。

## 示例参数

```json
{
  "credential_ref": "github-main",
  "name": "github_get_user",
  "description": "读取当前 GitHub 用户信息",
  "method": "GET",
  "url_template": "https://api.github.com/user",
  "auth_type": "bearer",
  "ttl_seconds": 600
}
```

支持的认证类型：

- `bearer`：`Authorization: Bearer <credential>`
- `api_key`：`X-API-Key: <credential>`
- `raw_header`：使用经过校验的自定义请求头

`url_template` 的参数必须在 `input_schema` 中声明，使用 `{parameter}` 占位符。`body_template` 只能是渲染后仍然有效的 JSON，并且占位符必须作为 JSON 值使用。

## 跨会话查找

在新会话中，通过可见的 HTTP 工厂单独提交 `{"search_service":"calendar","search_scope":"work"}`。用户批准后，工具按服务或用途精确匹配，至多返回三条已确认的公开模板。范围默认是 `default`。在开启按需发现的会话中，先用 `capability_find` 搜索 OAuth，再按需加载工厂。共享能力索引只包含工厂描述，精确匹配优先，未命中时可尝试独立的本地向量索引。

从结果中取出 `credential_ref`、`credential_scope`、`name`、`description`、`url_template`、`method` 和 `auth_type`，再次请求批准创建临时工具。执行另行审批。搜索不会创建临时工具，其他会话不能继承该工具。旧版宿主不提供搜索参数，仍可按已知引用创建临时工具。

## 用户确认模板

运行 `lh credential add agenda --kind managed_http --scope work`，或通过 `request_credential` 指定相同类型和范围。在本地隐藏输入框中提交单行 JSON。示例使用虚构值。不要在聊天、命令参数或工具参数中传入此文档。

```json
{"recipe":{"alias":"agenda","service":"calendar","purpose":"events","host":"api.example.com","path":"/events","method":"GET","auth_type":"bearer","scope":"work"},"oauth":{"provider":"demo","issuer":"https://auth.example.com","token_endpoint":"https://auth.example.com/token","client_id":"public-client","scope":"events.read","token_type":"Bearer","access_token":"EXAMPLE_ACCESS","refresh_token":"EXAMPLE_REFRESH","expires_at":"2025-01-01T00:00:00Z"}}
```

提交即确认引用和 recipe 可在审批后公开。标签使用 2 到 48 个文字、数字、点、下划线或连字符。路径只用公开的固定资源名，不能含用户标识、秘密、查询参数或片段。只支持 HTTPS GET 和 HEAD。普通 API 密钥可将 oauth 对象替换为顶层 value 字段，选择 api_key 注入 X-API-Key 或 bearer 注入 Authorization。原有普通凭据和表单提示不会自动公开。需要可发现模板时，由用户重新通过隐藏输入导入。

## 到期和撤销

可导入已取得的公共客户端 Bearer 授权，也可在本机登录。自行核实签发方和固定同源令牌端点，选择最小授权范围。到期后，下一次获批调用触发刷新。遇到网络错误进入 backoff，保留旧记录。服务商拒绝授权或返回不同权限范围时，重新授权并再次导入。服务商已轮换但本地写入中断时也可能需要重新授权。

用 `lh credential list` 查看状态，`lh credential revoke agenda` 在本机停用，可按下文申请远端撤销。删除凭据会同步移除模板。旧客户端不能解密新格式，回退时保留数据库和对应的本地密钥。切勿将托管凭据绑定到模型、终端或通用读取接口。

## 本机浏览器授权

在本机交互终端运行 `lh credential login agenda`。从服务商的公开客户端设置中确认授权、令牌及可选的撤销端点，检查最小授权范围，然后在隐藏输入框提交单行 JSON。以下是虚构配置。不要输入客户端密钥、令牌或回调结果。

```json
{"recipe":{"alias":"agenda","service":"calendar","purpose":"events","host":"api.example.com","path":"/events","method":"GET","auth_type":"bearer","scope":"work"},"authorization_endpoint":"https://auth.example.com/authorize","oauth":{"provider":"demo","issuer":"https://auth.example.com","client_id":"public-client","scope":"events.read","token_endpoint":"https://auth.example.com/token","revocation_endpoint":"https://auth.example.com/revoke"}}
```

用同一台电脑的浏览器打开终端显示的一次性链接。核对域名与权限，再在服务商页面确认。不要转发链接。终端只接受一次有效回调，按 Ctrl+C 或等待三分钟可取消。成功后会替换同名凭据，拒绝授权、超时和交换失败会保留旧记录。

当前支持公共客户端授权码流程、S256 PKCE、与 issuer 同源且无查询参数的 HTTPS 端点，以及服务商允许动态端口的 `http://127.0.0.1:<port>/oauth/callback`。令牌响应须包含 Bearer 和有效的 expires_in。需要固定回调端口、机密客户端或跨域授权服务器的服务商不适用。

## 远端撤销

仅在服务商支持公共客户端撤销时配置 revocation_endpoint。显式运行 `lh credential revoke agenda --remote`。先提交本机停用，再按 RFC 7009 发送可用的刷新令牌和访问令牌。未配置、超时、重定向和非 200 响应都会报告远端未确认。本机保持停用。可再次执行或到服务商账户页面核实。若需重试，先不要删除记录。

## 凭据查找的向量回退

启用 `LH_LOCAL_EMBEDDING=true` 后，已批准的工厂查询可复用本地回环模型。按 scope 过滤后，只对 active 状态且服务和用途都为 2 至 24 个字母或汉字的公开标签尝试向量检索。不要用敏感数据填写公开字段或搜索词。索引不含凭据引用、别名、域名、路径、令牌和密文。候选上限 128 条。向量索引冷启动、禁用、故障或候选不明确时，仍可按精确服务或用途查询。唯一高置信度的结果也只是模板，不能代替调用审批。

## 查找旧凭据名称

在新会话中需要受控终端操作、引用失效或不知道名称时，先通过 `capability_find` 搜索终端工具，加载 `credential_find`，再用用户提供的公开关键词查找。例如 `{"query":"admin","kind":"generic","scope":"default"}`。只使用非敏感关键词。不要在工具参数或聊天中提供密码，也不要用终端、文件、脚本或数据库工具查找凭据。安全拦截后应停止该访问路径。

每次查找都需要单独批准。使用当前宿主的凭据库和当前会话，按精确配置域和类型过滤。旧 generic 只显示已有名称、类型、范围和 legacy 状态。legacy 表示没有有效期信息，不代表已验证可用。managed_http 只显示处于有效状态的公开名称、别名、服务和用途。每次最多返回三条，完整名称优先。匹配使用关键词、BM25 及可选的本地向量通道。向量故障或置信度不足时回退到文字匹配。

没有结果时向用户询问公开名称或通过安全表单申请。多个候选时先确认目标。不能根据名称推测具体用途、字段结构或权限。获得名称后，仍要分别检查创建工具和执行操作的授权。旧记录没有发送者归属字段，外部渠道、群组、插件子调用和自主任务不能据此取得宿主目录。共享同一个受信宿主的客户端仍应由宿主在会话入口实施身份认证和会话访问控制。
