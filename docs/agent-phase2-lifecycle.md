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
| Durable checkpoint identity lived only inside the queue | `TaskExecutionContext` keeps the task id, session id, and the existing `DurableExecution`. Checkpoint bytes stay in that handle |

`RuntimeResources` was removed. It was an `any` bundle with no consumer.
`bootstrap.Components` remains the construction input through
`InputsFromComponents`. The release function is captured when the
`ResourceOwner` is constructed. `releaseOwnedResources` still reads the Agent
fields that the constructor stored, because borrowed inputs and owned inputs
share one Agent type. It does not invent a second resource list at close time.

Borrowed inputs keep `closeResources == nil`, so Close does not close them.
`NewWithInputs` still assigns that callback only after the rest of
construction succeeds.

## Close sequence

```text
Running
  Close takes the same mutex as Admit
  one leader stores attempt; followers wait on attempt.done
  state = Closing          new Admit returns ErrRuntimeClosing
  cancel every admitted turn
  wait until inflight is empty, or closeTimeout
       timeout: state = Failed under the mutex, return ErrCloseBusy
                do not release, clear attempt so a later Close can lead
  persist on a fresh background context with the same timeout
       session SaveAll, then each runtime/foreground/*.json queue
       persist error: state = Failed, do not release, attempt cleared
  releaseOwnedResources once
       release error: state = Failed, released stays true
       success: state = Closed, released stays true
  leader stores closeErr, clears attempt, closes attempt.done
```

A follower reads `closeErr` under the mutex after `attempt.done` closes.
A later Close after `released` returns `releaseErr` and does not release again.
Drain and persist failures are retryable. A release-phase failure is not.

Cancel is not success. The foreground test checks the turn returns an error
and does not store `phase1-final`. Durable completion still goes through the
existing execution `Finish`. Close does not mark a task Done.

## Tests

| Test | Contract |
|---|---|
| `TestPhase2CloseRejectsNewAdmission` | waits until state leaves Running, then a second turn is denied |
| `TestPhase2CloseDuringToolDoesNotMarkSuccess` | tool cancel does not store a final answer |
| `TestPhase2TurnSnapshotsStayIsolated` | two sessions do not share the first user text |
| `TestPhase2TurnRecordsStayIsolated` | tool records show two sandbox roots and two session ids |
| `TestPhase2CloseRetriesAfterBusy` | timeout releases 0; the next Close releases 1; a third stays at 1 |
| `TestPhase2ConcurrentCloseSharesOneResult` | four Close callers share one release |
| `TestPhase2NilSessionStillAdmits` | RunLoop with a nil session admits, then Close rejects the next one |
| `TestPhase2SessionSaveFailureBlocksRelease` | replacing the session directory with a file makes SaveAll fail and skips release |
| `TestPhase2ForegroundPersistFailureBlocksRelease` | replacing the foreground directory with a file makes the queue flush fail |
| `TestPhase2CancelledTaskIsNotMarkedDone` | a cancelled durable turn stays off Done; reopening the queue file does not rerun the tool |
| `TestPhase2CloseTimeoutKeepsResources` | a turn that ignores cancel yields ErrCloseBusy |
| `TestPhase1CloseDuringForegroundDoesNotWait` | name kept; assertion is now cancel-then-wait |

Phase 1 behavior tests stay. Selector ceilings rose only where execution now
reads `TurnContext`: stream 166 to 176, loop 221 to 235, durable 212 to 217.

## Verification on 2026-12-05, second pass

Worktree `/tmp/la-562-phase2`, `GOWORK=off`. These commands ran on the uncommitted
fix above `6fe2974`. The first pass numbers (37.401s, race 66.963s) belong to
that commit and are not this pass.

| Command | Result |
|---|---|
| `(cd agent && go vet -mod=readonly ./...)` | exit 0 |
| `(cd agent && go test -mod=readonly -count=1 -timeout 40m ./...)` | exit 0. `agent` 37.546s |
| `(cd agent && go test -mod=readonly -race -count=1 -timeout 40m ./...)` | exit 0. `agent` 69.479s |
| `go build -mod=readonly -o /tmp/lh-phase2c ./cmd/la` | exit 0. binary removed |

App integration uses the scratch copy of luckyagent-app v0.4.8 at
`/tmp/la-app-phase2`. The replace
`github.com/yurika0211/lucky-agent/agent=/tmp/la-562-phase2/agent` is only
there. A `go build` of the published module without that replace links agent
v0.3.5 and is not a candidate pass. The published suite was not run.

`go list -m` in the scratch app printed
`github.com/yurika0211/lucky-agent/agent v0.3.5 => /tmp/la-562-phase2/agent`.

| App package | Result |
|---|---|
| `./api/grpc/` | 0.358s |
| `./apiapp/...` | 11.723s |
| `./cli/lhcmd/` | 1.240s |
| `./channelapp/telegram/` | 58.231s |
| `./channelapp/qqofficial/` | 1.016s |
| `./channelapp/websocket/` | 8.094s |
| `./gateway/telegram/` `./gateway/qqofficial/` | no test files |
| module root | 0.010s |

## Admission

`beginSessionCall` admits before it looks at the session. A nil session still
holds a permit. `Loop.Run` is the cron, autonomy, and delegate child entry,
and it calls `RunWithProviderSnapshot`, which admits. Native and simulated
stream both start in `ChatWithSessionStreamForSession`, which admits before
the goroutine. Foreground recovery admits one permit per recovered task and
releases it after `snapshot.Close` and memory finish. `runForeground` admits
again; a live parent permit is reused only when the owner matches and the
permit is still live.

## Not done

- TurnEngine is not introduced. Phase 3 has not started.
- The five paths still have their own runners.
- Close persist flushes `Session.SaveAll` and reopens foreground queue files.
  It does not call `Finish`. A cancelled task is not marked Done.
- `releaseOwnedResources` still branches on `injectedInputs` so borrowed
  inputs are not closed. Heartbeat `Stop` failure no longer skips the rest.
- The published luckyagent-app suite without the replace was not run.
