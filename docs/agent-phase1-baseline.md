# Agent Phase 1 baseline

Issue: https://github.com/yurika0211/lucky-agent/issues/562

This note records the architecture that the Phase 1 tests lock. It does not
add RuntimeResources, ResourceOwner, TurnEngine, or any other Phase 2 type.

## Scope

| Item | Value |
|---|---|
| Commit under audit | `6dda0c35e794e2dcce684fed50e68dce713590fc` (`origin/master`) |
| Agent module | `github.com/yurika0211/lucky-agent/agent` |
| luckyagent-runtime | v0.3.4 |
| luckyagent-tools | v0.2.8 |
| luckyagent-app | v0.4.7 (root `go.mod`; not imported by `agent/`) |
| luckyagent-orchestrator | v0.1.3-0.20261107100058-7e11cb9dd1f3 |
| luckyagent-gateway | v0.2.3 (indirect) |
| luckyagent-api | not a direct agent dependency; app v0.4.7 uses the published API |

`agent/` must not import `luckyagent-app`. `TestModuleImportBoundary` already
checks that. Runtime, tools, gateway, orchestrator, and API do not import
`lucky-agent/agent` in the versions above. The edge depends on Agent. Agent
does not depend on the edge. That is a one-way source dependency. The cycles
below are runtime callbacks, not import cycles.

Related issues stay outside this phase: #556–#561 delete compatibility code,
#536 changes compact, #511 changes sandbox fallback, #531 changes compact
config, runtime #58 changes proactive dry-run. None of those diffs belong here.

## Counts

Counted on this commit with `rg` over non-test `agent/*.go`, plus the Go test
`TestPhase1AgentFieldInventory`.

| Metric | Value | Command |
|---|---|---|
| Agent struct fields | 109 | `TestPhase1AgentFieldInventory` |
| `func (a *Agent)` methods | 464 | `rg -c '^func \(a \*Agent\) ' agent/*.go` excluding `_test.go` |
| Agent production Go files | 118 | `find agent -name '*.go' ! -name '*_test.go'` |
| `loopRuntime` methods | 24 | `TestPhase1LoopRuntimeIsAForwarder` |
| `func (r *agentLoopRuntime)` methods | 36 | same rg pattern |
| Methods that call `r.agent` | at least 30, including all 24 interface methods | `TestPhase1LoopRuntimeIsAForwarder` |
| Production files in app v0.4.7 that name `*agent.Agent` | 15 | `rg -l` on the module cache |
| Production occurrences of `*agent.Agent` in that app | 40 | `rg -c` |
| Execution paths that build context or run tools on their own | 5 | ordinary, native, simulated, durable, foreground |

Ordinary-loop local cost, one explicit-chat turn, fake provider, no network.
Command: `(cd agent && GOWORK=off go test -mod=readonly -bench=BenchmarkPhase1OrdinaryLoopLocal -benchtime=30x -run '^$' -count=1 .)`

| Metric | Result |
|---|---|
| CPU | AMD Ryzen 7 8700G |
| Time | 4.019 ms/op |
| Allocations | 782 allocs/op |
| Bytes | 282097 B/op |
| Model calls | 1 `Chat` per iteration (the greeting skips the classifier) |

The session grows on every iteration, so this number includes session append
cost. It is a local baseline, not a latency SLO.

## Package direction

```mermaid
flowchart LR
  app["luckyagent-app v0.4.7<br/>HTTP gRPC CLI Telegram QQ SDK"]
  agent["lucky-agent/agent<br/>Agent Loop stream durable foreground"]
  runtime["luckyagent-runtime v0.3.4"]
  tools["luckyagent-tools v0.2.8"]
  orch["luckyagent-orchestrator"]
  gw["luckyagent-gateway"]
  plugins["luckyagent-plugins"]
  app --> agent
  agent --> runtime
  agent --> tools
  agent --> orch
  agent --> gw
  agent --> plugins
  tools --> runtime
```

Runtime, tools, orchestrator, gateway, and API have zero production imports of
`lucky-agent/agent` at the pinned versions. App is the composition root and
returns `*agent.Agent` from `bootstrap.New`.

## Object ownership

```mermaid
flowchart TB
  Agent["Agent<br/>109 fields, one mutable object"]
  Agent --> process["Process: provider registry sessions tools memory RAG cron autonomy sandbox closeResources"]
  Agent --> session["Session: requestProfiles shortTerms foregroundActive delegateOwners"]
  Agent --> turn["Turn data kept on the process object: hitl contextCache activeModel providerMu"]
  Agent --> task["Task: cron results background terminal parent message box worktrees"]
  loop["Loop"]
  adapter["agentLoopRuntime"]
  Agent --> loop
  loop --> adapter
  adapter -->|"36 methods call r.agent"| Agent
```

`Loop` does not name `*Agent` in its struct. `loopRunner` builds
`agentLoopRuntime{agent: a}`, and every `loopRuntime` method forwards. Extra
methods (`beginSessionCall`, prefetch, measured-session) are reached by type
assert. This is a forwarder, not a port.

## Execution paths

```mermaid
flowchart TB
  chat["ChatWithSession"] --> loopRun["Loop.RunWithProviderSnapshot"]
  loopRun -->|"Execution set"| durable["Agent.runDurableLoop"]
  loopRun -->|"Foreground and not ephemeral"| fg["Agent.runForeground"]
  fg --> fgTask["runForegroundTask"]
  fgTask --> durable
  loopRun -->|"else"| ordinary["for loop in loop.go"]
  stream["ChatWithSessionStreamForSession"] --> native["streamNative"]
  stream --> simulated["streamSimulated"]
  ordinary --> tools["executeToolCallsOrderedGuardedContext"]
  native --> tools
  simulated --> tools
  durable --> pending["executeDurablePending"]
  pending --> detailed["executeToolWithSessionDetailedContext"]
  tools --> detailed
  cron["cron terminal mode"] --> bare["Gateway.Execute<br/>context.Background"]
  legacy["executeToolWithSession"] --> bare
```

Shared steps that are copied, not shared:

| Step | Ordinary | Native | Simulated | Durable | Foreground |
|---|---|---|---|---|---|
| Profile | inside Loop | copied in stream | copied in stream | inherited from caller | copied before durable |
| Compact | Loop calls it | stream calls it | stream calls it | not on the fresh checkpoint path | through durable |
| Context build | Loop via runtime | `buildContextMessagesWithPrefetch` | same | `buildContextMessagesForInputWithProvider` | through durable |
| Model call | `Chat` | `ChatStream` | `Chat`, then split | `Chat` | native uses stream chunks when emit is set |
| Tools | guarded ordered | guarded ordered | guarded ordered | `executeDurablePending` | through durable |
| Final assistant write | `loopFinalizer` | `finalizeStream*` | `finalizeStream*` | durable `finish` | durable `finish`, then foreground memory |
| Checkpoint | none | none | none | every transition | queue plus durable checkpoint |

Native versus simulated is a transport difference: native records `ChatStream`,
simulated records `Chat`. Both still save the user message and a final
assistant message for the explicit-chat probe. That part is the shared
invariant. Event chunking is allowed to differ.

Durable is not equivalent to the ordinary loop. A direct answer still enters
the completion reviewer. The probe's plain text is not a valid proof, so
`TestPhase1DurableLoopBaseline` records a blocked turn, a `Chat` call, a
checkpoint, and no saved assistant message. That block is current behavior. It
is not a future contract. Do not weaken the ordinary-loop test to match it.

Foreground admission is its own invariant. `foregroundActive` rejects a second
turn for the same session and clears the flag when the first turn returns.
`TestPhase1CloseWhileForegroundStillRuns` records the current defect: `Close`
returns while that turn is still blocked inside the provider. Phase 2 owns the
fix. This test fails if `Close` starts waiting, which is the intended signal
to update the test and the issue together.

## Callback cycle

`bindOptionalExecutionServices` (`agent/execution_services.go`) captures `a`
inside the delegate executor, the autonomy executor, and the collaboration
handler. Those services then call back into `Agent` methods (`loopRunner`,
`prepareDelegatedWorkspace`, `runDelegatedChild`, `planCollaboration`). The
import graph stays acyclic. The runtime graph is service, then Agent, then
service.

`contextPlanner.BuildInput` calls `runContextMemoryHygieneHook` unless the
build is read-only, then writes the context cache. `var _ contextRuntime =
(*Agent)(nil)` is the only production implementation. The planner is not a
read-only service today.

## Field classes

The full field order is `phase1AgentFields` in
`agent/architecture_baseline_test.go`. Moving or inserting a field fails that
test. Suggested later owners are notes only. This phase does not move fields.

| Class | Fields | Later owner | Persistence | Risk |
|---|---|---|---|---|
| Process resources | `cfg`, `provider`, `registry`, `catalog`, `tokenStore`, `memory`, `sessions`, `tools`, `gateway`, `mcpClient`, `ragManager`, `cronEngine`, `autonomy`, `sandbox`, `closeResources` | RuntimeResources | config, memory, sessions, RAG, cron, sandbox mode already persist elsewhere | Close must gain one owner before any field moves |
| Process locks | `providerMu`, `skillMu`, `skillLoadMu`, `loopMu`, `closeOnce` | stay next to the data they guard | no | do not reorder locks in Phase 2 |
| Session | `requestProfiles`, `shortTerms`, `foregroundActive`, `delegateOwners`, `recentTarget` | SessionService or a session-scoped map | `requestProfiles` is in-memory only | a restart drops the last profile |
| Turn residue on the process object | `hitl`, `contextCache`, `activeModel`, `activeAPIBase`, `measuredSessionID` | TurnContext, except the cache which is process-level | cache is memory only | two turns share `hitl` and `activeModel` |
| Task | `cronResultExecutions`, `backgroundTerminalStop`, `parentMessagesBox`, `worktrees`, `autonomyResultsCancel`, `precompute` | TaskExecutionContext or the matching controller | cron results and foreground queue persist in their stores | Close does not wait for foreground |
| Facade residue | `loop`, `injectedInputs`, `delegateChildRun`, `intentCacheValue` | delete with the forwarder | no | `injectedInputs` selects the Close branch |

`executeToolWithSession` still calls `Gateway.Execute`, which uses
`context.Background()` and skips sandbox argument checks. Production loop,
stream, and durable paths use `executeToolWithSessionDetailedContext`.
`memory_gate.go` still calls `executeToolCallsOrdered`, which passes
`context.Background()`. `cron_task_runtime.go` calls `Gateway.Execute` for
terminal mode. Those three are recorded defects or split policies. #511 owns
sandbox fallback. Phase 5 owns the single executor.

## Edge callers

Production files in luckyagent-app v0.4.7 that name `*agent.Agent`:

- `bootstrap/agent.go`
- `apiapp/server.go`, `apiapp/gateway_runtime.go`, `apiapp/resource_controller.go`
- `api/grpc/server.go`
- `cli/lhcmd/commands.go`, `chat_repl.go`, `chat_stream.go`, `session_cmd.go`
- `channelapp/telegram/handler.go`
- `sdk/agent.go` (`Underlying`)
- `swebench/solver.go`
- `cmd/la-cache-bench`, `cmd/la-context-packer-bench`, `cmd/la-swe-bench`

QQ's hot path is behind a chat interface. The legacy branch still calls
`*agent.Agent`. WebSocket uses the stream method on that same pointer. Phase 7
owns moving these callers. This phase only counts them.

## Tests

| Test | What it locks |
|---|---|
| `TestPhase1AgentFieldInventory` | 109 fields, in order |
| `TestPhase1LoopRuntimeIsAForwarder` | 24 interface methods each forward to `r.agent` |
| `TestPhase1ExecutionPathsStayOnAgent` | stream, Loop, durable, foreground call sites |
| `TestPhase1ContextRuntimeIsAgent` | BuildInput still runs memory hygiene |
| `TestPhase1ExecutionServiceClosureCapturesAgent` | delegate/autonomy/collab callbacks |
| `TestPhase1CloseHasTwoOwnershipBranches` | `injectedInputs` branch remains until Phase 2 |
| `TestPhase1ContextFreeToolEntryStillExists` | `executeToolWithSession` still calls `Execute` |
| `TestPhase1NoTargetArchitectureTypes` | production code has none of the Phase 2 type names |
| `TestPhase1OrdinaryLoopBaseline` | one Chat, user then assistant, response text |
| `TestPhase1NativeAndSimulatedStreamBaseline` | ChatStream versus Chat, both save the answer |
| `TestPhase1DurableLoopBaseline` | Chat plus checkpoint; unproved answer is not saved |
| `TestPhase1ForegroundAdmissionBaseline` | one session, one foreground turn |
| `TestPhase1SessionIsolationBaseline` | another session stays empty |
| `TestPhase1CancelSessionDuringModelCall` | CancelSession stops a blocked Chat |
| `TestPhase1ProviderErrorDoesNotWriteAssistant` | provider error leaves no assistant message |
| `TestPhase1CloseWhileForegroundStillRuns` | Close does not wait; known lifetime gap |
| `BenchmarkPhase1OrdinaryLoopLocal` | local allocation baseline |

## Known gaps kept out of the contract

- `Close` does not cancel or wait for `runForeground`. Recorded, not accepted as the future rule.
- Durable completion review rejects the probe's plain answer. Recorded, not a product requirement.
- Context-free `Gateway.Execute` remains reachable from cron terminal mode and `executeToolWithSession`.
- `contextPlanner.BuildInput` writes memory hygiene and the context cache as part of a read.

## Phase 2 gate

Start Phase 2 only after this branch is reviewed. Phase 2 may introduce
RuntimeResources, a single ResourceOwner, and TurnContext copies. It must keep
these tests green or change them in the same commit with a note on #562. It
must not start TurnEngine, and it must not delete `agentLoopRuntime`.
