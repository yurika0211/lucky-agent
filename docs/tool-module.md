# Tool module and Agent integration

`luckyagent-tools` retains tool contracts, registry, builtins, Skills, MCP tool
adapters and execution packages such as hitl, skillroute, execpolicy, compact,
workflow, cron and autonomy. These packages do not import the Agent core.

The public Agent is `github.com/yurika0211/lucky-agent/agent`. Its runtime-owned
adapters for tool choice, context, approvals and convergence stay with the core.
Actual model, session, memory and RAG implementations are public packages in
`luckyagent-runtime`; the full product's CLI/API/channel operations and default
assembly live in `luckyagent-app`.

`luckyagent-runtime/tool` retains small aliases and the host credential backend
adapter. MCP connection lifecycle is in runtime/mcpclient. The Aestus SDK remains
inside runtime/memoryaestus; public memory contracts come from tools/memory.
Tool command parsing and HTTP/platform rendering stay outside the Agent.

New embedding code can pass an `agent.Inputs` value by pointer to
`agent.NewWithInputs`. Default full applications use app/bootstrap.New.
Resource activation is explicit and ownership is transferred only after a
successful core construction.

Use published tools/runtime/Agent/app versions for independent builds. The
portable go.work selects this repository's root and Agent. An optional ignored
go.local.work can select external checkouts for joint development; it must not
leak machine-specific paths into committed manifests. Test each changed module,
then verify `GOWORK=off go build -o lh ./cmd/la` in the launcher repository.

The migration adds no tool name or runtime configuration key. Existing JSON and
wire fields remain unchanged. See [Agent core and launcher modules](core-modules.md).

## Hot reload of skills, SOUL and MCP

`Agent.StartConfigWatch` (called by `lh serve` and `lh msg-gateway start`) also
starts `Agent.StartSkillWatch`; neither depends on the other starting. The poll
is owned by the Agent: `Close` stops it and waits for a reload in flight.

- Skills: the baseline is taken when the watch starts. A change under the
  skills directory (symlinked roots are followed) reloads once the fingerprint
  has stayed the same for one poll interval, so it applies within about two
  intervals (10 seconds with the 5 second default). A changed `skills.dir` or
  `skills.auto_enable` reloads on the next poll, and `ReloadSkills` follows the
  new `skills.dir` instead of the directory loaded before. A directory that
  fails parsing or validation leaves the previous generation registered and logs
  a warning; it is retried only after the files change again. A tool call the
  model emitted before a reload that removed the tool fails with tool not
  found; a handler already looked up keeps running.
- SOUL: the file named by `soul_path` is re-read when its mtime or size changes,
  at the poll interval and on config reload. `AGENTS.md` is still read by
  mtime and size when the prompt is built.
- MCP: config reload reconciles `mcp.servers` with the connected set (host
  servers plus the current plugin runtime's trusted servers, host wins on a name
  collision) without redialing unchanged servers.

Plugin install, enable, update and trust changes still require a restart. The
published runtime classifies `skills`, `mcp` and `soul_path` as
`runtime_services` / restart required, so reload responses still list them; see
[API](API.md#post-apiv1configreload). This adds no configuration key.
