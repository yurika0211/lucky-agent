# create_ephemeral_credential_tool

根据已经保存的 `credential_ref` 创建一个临时的、当前会话可见的 HTTP 工具。临时工具只保存凭据引用，不保存或返回凭据明文。

需要把凭据用于 CLI 或其他 shell 命令时，使用 `create_ephemeral_credential_terminal_tool`。它创建的临时 terminal 工具只把凭据放进一次受控子进程的环境变量，命令参数、ShellContext、工具结果和日志都不会保存凭据。

## 使用流程

1. 先调用 `request_credential`，由用户在安全表单中保存凭据。
2. 调用 `create_ephemeral_credential_tool`，提交固定的 HTTP 模板和 `credential_ref`。
3. 用户批准创建后，模型会得到一个 `tmp_credential_*` 工具名。
4. 后续调用这个临时工具时只传业务参数。

## 约束

- 临时工具绑定当前 session，默认 10 分钟过期，最长 1 小时。
- 只支持声明式 HTTP 请求，不执行脚本、命令或表达式。
- 凭据只能注入认证请求头，不能进入 URL、请求体、命令参数、环境变量或 Cookie。
- 临时工具创建和每次执行都需要审批；不能被全局 `auto_approve` 绕过。
- 临时工具不进入持久化配置、Session transcript 或后台 autonomy 任务。
- 过期、删除 session 或 Agent 关闭时，临时工具会被撤销。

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

命令模板可以使用 `input_schema` 声明业务参数，例如 `{repo}`；参数会经过 shell quoting。凭据必须由命令通过 `env_name` 读取，不能把凭据拼进命令模板。创建和每次执行都需要审批，输出和错误流会做凭据脱敏。后台 autonomy 任务不能创建或调用此类工具。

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

在新会话中，通过可见的 HTTP 工厂单独提交 `{"search_service":"calendar","search_scope":"work"}`。用户批准后，工具按服务或用途精确匹配，至多返回三条已确认的公开模板。范围默认是 `default`。在开启按需发现的会话中，先用 `capability_find` 搜索 OAuth，再按需加载工厂。共享能力索引只包含工厂描述，凭据模板由本机独立检索，不参与向量化。

从结果中取出 `credential_ref`、`credential_scope`、`name`、`description`、`url_template`、`method` 和 `auth_type`，再次请求批准创建临时工具。执行另行审批。搜索不会创建临时工具，其他会话不能继承该工具。旧版宿主不提供搜索参数，仍可按已知引用创建临时工具。

## 用户确认模板

运行 `lh credential add agenda --kind managed_http --scope work`，或通过 `request_credential` 指定相同类型和范围。在本地隐藏输入框中提交单行 JSON。示例使用虚构值。不要在聊天、命令参数或工具参数中传入此文档。

```json
{"recipe":{"alias":"agenda","service":"calendar","purpose":"events","host":"api.example.com","path":"/events","method":"GET","auth_type":"bearer","scope":"work"},"oauth":{"provider":"demo","issuer":"https://auth.example.com","token_endpoint":"https://auth.example.com/token","client_id":"public-client","scope":"events.read","token_type":"Bearer","access_token":"EXAMPLE_ACCESS","refresh_token":"EXAMPLE_REFRESH","expires_at":"2025-01-01T00:00:00Z"}}
```

提交即确认引用和 recipe 可在审批后公开。标签使用 2 到 48 个文字、数字、点、下划线或连字符。路径只用公开的固定资源名，不能含用户标识、秘密、查询参数或片段。只支持 HTTPS GET 和 HEAD。普通 API 密钥可将 oauth 对象替换为顶层 value 字段，选择 api_key 注入 X-API-Key 或 bearer 注入 Authorization。原有普通凭据和表单提示不会自动公开。需要可发现模板时，由用户重新通过隐藏输入导入。

## 到期和撤销

只导入用户已取得的公共客户端 Bearer 授权。自行核实签发方和固定同源令牌端点，选择最小授权范围。当前无浏览器登录或回调。到期后，下一次获批调用触发刷新。遇到网络错误进入 backoff，保留旧记录。服务商拒绝授权或返回不同权限范围时，重新授权并再次导入。服务商已轮换但本地写入中断时也可能需要重新授权。

用 `lh credential list` 查看状态，`lh credential revoke agenda` 在本机停用，远程撤销需在服务商处操作。删除凭据会同步移除模板。旧客户端不能解密新格式，回退时保留数据库和对应的本地密钥。切勿将托管凭据绑定到模型、终端或通用读取接口。
