# Phase 2 lifecycle

Base is master `0f5cbd4` (Phase 1 squash of #563). This phase adds one close
coordinator and two execution records. It does not add TurnEngine and does
not rewrite the five execution paths.

## What moved

| Before | After |
|---|---|
| `Agent.Close` had an injected branch and a legacy branch | `Agent.Close` calls `ResourceOwner.Close` only |
| The two release lists | `Agent.releaseOwnedResources`, called once by the owner |
| A new turn could start during Close | `ResourceOwner.Admit` and `Close` share one mutex. Closing rejects admission |
| Close returned while a foreground turn blocked in the provider | Close cancels the admitted turn and waits. Timeout returns `ErrCloseBusy` and does not release |
| No turn-scoped record | `TurnContext` is stored on `LoopConfig.turn` by the loop and the stream entry |
| Durable checkpoint identity lived only inside the queue | `TaskExecutionContext` copies the task id and checkpoint bytes for that slice. The queue remains the store |

`RuntimeResources` aliases the process pointers already stored on Agent
(`Sessions`, `Tools`, `Memory`, `Provider`, `Sandbox`, `Cron`, `Autonomy`,
`MCP`, `RAG`). It has no lookup method and no `*Agent`. Those fields are
marked compat-copy. Agent is still the storage until a later phase moves the
fields. There is one mutable value behind each pointer.

Borrowed inputs keep `closeResources == nil`, so Close does not close them.
`NewWithInputs` still assigns that callback only after the rest of
construction succeeds.

## Close sequence

```text
Running
  Close locks the same mutex as Admit
  state = Closing          new Admit returns ErrRuntimeClosing
  cancel every admitted turn
  wait until inflight is empty, or closeTimeout
       timeout: state = Failed, return ErrCloseBusy, do not release
  persist(new background context with the same timeout)
       persist error: state = Failed, do not release
  releaseOwnedResources once
       release error: state = Failed
       success: state = Closed
```

Concurrent Close callers wait on one leader. A second Close after Closed
returns the same error.

Cancel is not success. The foreground test checks the turn returns an error
and does not store `phase1-final`. Durable completion still goes through the
existing execution `Finish`. Close does not mark a task Done.

## Tests

| Test | Contract |
|---|---|
| `TestPhase2CloseRejectsNewAdmission` | a turn in flight is cancelled; a second turn is denied; state is Closed |
| `TestPhase2CloseDuringToolDoesNotMarkSuccess` | tool cancel does not store a final answer |
| `TestPhase2TurnSnapshotsStayIsolated` | two sessions keep distinct provider snapshots |
| `TestPhase2PersistFailureDoesNotRelease` | checkpoint error skips release and stays Failed |
| `TestPhase2CloseTimeoutKeepsResources` | a turn that ignores cancel yields ErrCloseBusy |
| `TestPhase1CloseDuringForegroundDoesNotWait` | name kept; assertion is now cancel-then-wait |

Phase 1 behavior tests stay. The path selector ceilings rose only for the
three methods that now store the new records: stream 166 to 170, loop 221 to
227, durable 212 to 217.

## Verification on 2026-12-05

Worktree `/tmp/la-562-phase2`, `GOWORK=off`.

| Command | Result |
|---|---|
| `(cd agent && go vet ./...)` | exit 0 |
| `(cd agent && go test -count=1 -timeout 40m ./...)` | exit 0. `agent` 37.401s |
| `(cd agent && go test -race -count=1 -timeout 40m ./...)` | exit 0. `agent` 66.963s |
| `go build -o /tmp/lh-phase2 ./cmd/la` | exit 0 |

App integration used a scratch copy of luckyagent-app v0.4.8 at `/tmp/la-app-phase2`. `go mod edit -replace github.com/yurika0211/lucky-agent/agent=/tmp/la-562-phase2/agent` was applied only there. `go list -m` resolved `github.com/yurika0211/lucky-agent/agent v0.3.5 => /tmp/la-562-phase2/agent`. That replace is not in this repository.

| App command | Result |
|---|---|
| `go test -count=1 ./api/grpc/ ./cli/lhcmd/ .` | exit 0. grpc 0.352s, cli 6.107s, root 0.008s |

The published app v0.4.8 suite without the replace was not run. It would link agent v0.3.5, not this candidate.

## Not done

- TurnEngine is not introduced.
- The five paths still have their own runners.
- Agent still stores the process fields. `RuntimeResources` is an alias.
- `closeOnce` was removed from Agent. `ResourceOwner` owns that idempotence.
- luckyagent-app integration is outside this module. A local replace must be
  used to test the candidate and must not be committed.
