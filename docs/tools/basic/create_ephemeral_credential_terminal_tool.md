# create_ephemeral_credential_terminal_tool

根据已保存的 `credential_ref` 创建一个仅限当前会话内本次运行使用的临时 terminal 工具。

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

`command_template` 在创建时固定。参数占位符须独占未加引号的参数位置，值会经过 shell quoting。复杂命令应使用经过审核的固定脚本。避免把其他用户可修改的脚本或工作目录授予长期权限。

- 仅受控子进程通过 `env_name` 取得凭据。宿主不会把凭据拼进命令行或持久化的 `ShellContext.Env`。输出有长度限制，标准输出和错误流会清理原值。子进程可读环境变量，不能把任意 shell 当成保密边界。
- 创建与执行各自检查授权。全局 `auto_approve` 无法单独放行。详见[授权范围和撤销](../../credentials.md)。
- TTL 默认 10 分钟，最长 1 小时。单次命令默认超时 30 秒，最长 5 分钟。
- 使用一次或本次运行结束即失效，取消、过期、关闭、重启后也不能复用。后台自主任务不能创建或调用。
