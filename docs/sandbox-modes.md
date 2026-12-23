# Agent sandbox modes

`/set` changes the mode used by new turns. A running turn keeps the snapshot
it captured when it started.

| Mode | Workspace | Terminal boundary |
| --- | --- | --- |
| `dev` | Host session directory | Host `sh -c` as the process user. No bubblewrap, no nsjail, no extra namespace. |
| `workspace-write` | Original session directory, with `.git` metadata protected | Bubblewrap boundary, no network. File, MCP, and GUI tools are not inside that jail; restricted mode disables many of them. |
| `iso` | Bounded disposable copy | Bubblewrap boundary, no network, edits are discarded when the turn ends. File, MCP, and GUI tools are not inside that jail. |

There is no default mode. The mode lives in `runtime/security_mode.json` under
the LuckyAgent home. A missing, unreadable, malformed or unknown value is not an
authorization: every turn (`lh chat`, HTTP, Telegram, QQ, cron and autonomy)
is refused before any model or tool call, and the agent error reads
`sandbox mode is not authorized`. A fresh home starts in this state, and
`lh init` does not grant a mode.

An operator grants a mode once per home with `/set dev`, `/set workspace-write`
or `/set iso`. It can be sent from the `lh chat` REPL, from Telegram or QQ, or
over HTTP:

```bash
curl -X POST http://127.0.0.1:9090/api/v1/commands \
  -H 'Content-Type: application/json' \
  -d '{"command":"set","args":"dev"}'
```

Add `X-API-Key` when `server.api_keys` is configured; see
[API.md](API.md#post-apiv1commands). This route grants host command execution,
so it follows the normal API authentication: without `server.api_keys`, only
loopback requests are accepted. Do not expose an unauthenticated API to
another host.

The mode is read again for every turn, so a running `lh serve` or gateway
uses a mode granted from another process on the same home without a restart.

`dev` runs host commands. A reply that only says "sandboxed" is wrong while
the mode is `dev`.

`/set workspace-write` is the ordinary coding boundary. A restricted mode
requires the session to have an explicit working directory; it never falls back
to the server process directory. `iso` also rejects a workspace before copying
when it exceeds the byte, file, or symlink caps.

A substring deny of paths such as `.ssh/` or `/etc/shadow` is a command-text
check. It is not an OS jail, and `dev` does not treat it as one. Do not
describe that check as a sandbox.

The `workspace-write` mode is provided by `luckyagent-tools/sandbox` and is
selected through the runtime sandbox alias. External callers should use the
published module version selected by the launcher instead of a local replace.
