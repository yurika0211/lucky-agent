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
| luckyagent-app | root module selects v0.4.8; the agent module does not depend on it |
| luckyagent-orchestrator | root selects v0.1.3; agent selects v0.1.3-0.20261107100058-7e11cb9dd1f3 |
| luckyagent-gateway | root selects v0.2.4; agent selects v0.2.3 |
| luckyagent-api | root selects v0.2.6-0.20261126195125-a950a46a5bdc; agent does not depend on it |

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
| Agent struct fields | 103 | `len(phase1FieldSnapshot)`; ceiling is 103 |
| `func (a *Agent)` methods | 464 | `rg -c --glob '*.go' --glob '!*_test.go' '^func \(a \*Agent\) ' agent`, then sum |
| Agent production Go files | 118 | `find agent -name '*.go' ! -name '*_test.go' \| wc -l` |
| `loopRuntime` methods | 24 | ceiling `phase1LoopRuntimeMethodCeiling` |
| `func (r *agentLoopRuntime)` methods | 36 | `rg -c '^func \(r \*agentLoopRuntime\) '` over production Go |
| Forwarders that select `r.agent` | ceiling 36 | `TestPhase1LoopRuntimeForwardersDoNotGrow` |
| Production files in app v0.4.8 that name `*agent.Agent` | 15 | `rg -l --glob '!*_test.go' '\*agent\.Agent'` |
| Production occurrences of `*agent.Agent` in that app | 40 | same `rg -c` summed |
| Execution paths that build context or run tools on their own | 5 | ordinary, native, simulated, durable, foreground |

Local cost uses two benchmarks. Both use the greeting `你好`, a fake provider,
and no network. Neither runs a tool. Both include context build and the
session `Save` inside the loop finalizer.

Command: `(cd agent && GOWORK=off go test -mod=readonly -bench='BenchmarkPhase1(Fixed|Growing)SessionLocal' -benchtime=20x -run '^$' -count=1 .)`

| Benchmark | History | Time | Bytes | Allocs |
|---|---|---|---|---|
| `BenchmarkPhase1FixedSessionLocal` | new empty session each iteration; ends at 2 messages | 4.138 ms/op | 227764 B/op | 720 allocs/op |
| `BenchmarkPhase1GrowingSessionLocal` | one session appends every iteration | 3.980 ms/op | 262276 B/op | 778 allocs/op |

CPU: AMD Ryzen 7 8700G. These are local samples, not a latency SLO. Do not
average them into one number. The fixed sample includes session creation.
The growing sample includes a longer history load.

## Package direction

```mermaid
flowchart LR
  app["luckyagent-app v0.4.8<br/>HTTP gRPC CLI Telegram QQ SDK"]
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
  Agent["Agent<br/>103 fields, one mutable object"]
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
the completion reviewer. Plain probe text is not a legal proof. That is
current verifier behavior. It is not a product defect and not a future
contract. `TestPhase1DurableIllegalProofDoesNotComplete` checks that the
checkpoint bytes change, the assistant text is not saved, and the task is not
marked done. `TestPhase1DurableLegalProofPersistsAndResumesWithoutReplay`
uses `verifiedAssessment`, compares the checkpoint before and after, checks
the pending list is empty, the operation ledger is completed, and a second
run of the saved checkpoint does not execute the tool again.

Foreground admission is its own invariant. `foregroundActive` rejects a second
turn for the same session and clears the flag when the first turn returns.
`TestPhase1CloseDuringForegroundDoesNotWait` is a minimal reproduction of the
current defect: `Close` returns while the provider call is still blocked.
The expected Phase 2 fix is to cancel the turn, persist its checkpoint, and
wait for the goroutine. The test is not a contract that `Close` must return
early. It uses the provider `entered` channel as the barrier.

## Callback cycle

`bindOptionalExecutionServices` (`agent/execution_services.go`) captures `a`
inside the delegate executor, the autonomy executor, and the collaboration
handler. Those services then call back into `Agent` methods (`loopRunner`,
`prepareDelegatedWorkspace`, `runDelegatedChild`, `planCollaboration`). The
import graph stays acyclic. The runtime graph is service, then Agent, then
service. `TestPhase1ExecutionServiceClosuresDoNotGrow` records that shape as
a ceiling. Deleting a callback does not fail the test.

`contextPlanner.BuildInput` calls `runContextMemoryHygieneHook` unless the
build is read-only, then writes the context cache. `var _ contextRuntime =
(*Agent)(nil)` is the only production implementation. The planner is not a
read-only service today. `TestPhase1ContextRuntimeSelectorsDoNotGrow` allows
that hygiene call to disappear. It fails only when the selector count grows.

## Field inventory

`phase1FieldSnapshot` names all 103 fields. Order is not a contract. A new
field fails `TestPhase1AgentFieldInventoryDoesNotGrow` until the snapshot and
the ceiling move together. Classes mean:

- `process`: one service for the process.
- `session`: state keyed by session and shared by that session's turns.
- `turn`: state that belongs to one turn but currently sits on Agent.
- `task`: a background, cron, delegate, or foreground task independent of the chat turn.

The later owner is a note for a later phase. This phase does not move fields.

| Field | Type | Class | Creator | Writers | Readers | Releaser | Lock | Life | Persistence | Later owner |
|---|---|---|---|---|---|---|---|---|---|---|
| `injectedInputs` | `bool` | process | NewWithInputs | construction | Close | Close | none | process | no | RuntimeResources |
| `closeResources` | `func() error` | process | NewWithInputs on success | construction | Close | Close once | closeOnce | process | no | ResourceOwner |
| `closeOnce` | `sync.Once` | process | zero value | Close | Close | n/a | itself | process | no | ResourceOwner |
| `closeError` | `error` | process | Close | Close | Close caller | process end | closeOnce | process | no | ResourceOwner |
| `foregroundActive` | `sync.Map` | session | zero value | runForeground | runForeground | request return | sync.Map | one request | no | ForegroundTaskController |
| `sessionCalls` | `sync.Map` | turn | zero value | beginSessionCall | CancelSession | finish callback | sync.Map | one call | no | TurnContext |
| `recaps` | `*recapService` | process | newRecapService | queueSessionRecap | recap readers | Close | internal | process | no | process service |
| `loopMu` | `sync.Mutex` | process | zero value | loopRunner | loopRunner | n/a | itself | process | no | facade |
| `loop` | `*Loop` | process | lazy loopRunner | loopRunner | RunLoop | process end | loopMu | process | no | delete with forwarder |
| `cfg` | `*config.Manager` | process | Inputs.Config | config reload | every turn | caller if borrowed | Manager | process | config files | RuntimeResources |
| `soul` | `*soul.Soul` | process | Inputs.Soul | reload | prompt build | process end | none | process | soul files | RuntimeResources |
| `tmplMgr` | `*soul.TemplateManager` | process | Inputs.Templates | template load | prompt build | process end | none | process | template files | RuntimeResources |
| `provider` | `provider.Provider` | process | Inputs.Provider | SetProvider | every model call | caller if borrowed | providerMu | process | no | RuntimeResources |
| `providerMu` | `sync.RWMutex` | process | zero value | provider writers | provider readers | n/a | itself | process | no | stay with provider |
| `registry` | `*provider.Registry` | process | Inputs.ProviderRegistry | provider register | model select | process end | registry lock | process | no | RuntimeResources |
| `catalog` | `*provider.ModelCatalog` | process | Inputs.ModelCatalog | discovery | model select | process end | none | process | catalog cache | RuntimeResources |
| `modelDiscovery` | `*provider.ModelDiscovery` | process | later wiring | discovery | catalog | process end | none | process | no | RuntimeResources |
| `tokenStore` | `*provider.TokenStore` | process | Inputs.TokenStore | token save | provider auth | process end | store lock | process | token file | RuntimeResources |
| `memory` | `memory.RuntimeStore` | process | Inputs.Memory wrapped | memory tools | context build | legacy Close | store lock | process | memory store | RuntimeResources |
| `shortTerms` | `memory.SessionShortTermStore` | session | Inputs.Memory.ShortTerm | turn writes | context build | session forget | store lock | per session | short-term store | SessionService |
| `midTerm` | `memory.MidTermStore` | session | Inputs.Memory.Summaries | summary writes | context build | process end | store lock | per session | summary store | SessionService |
| `sessions` | `*session.Manager` | process | Inputs.Sessions | create and save | every path | caller | manager lock | process | session files | SessionService |
| `tools` | `*tool.Registry` | process | Inputs.Tools | register and reload | execution | process end | registry lock | process | no | RuntimeResources |
| `toolServices` | `*tool.Services` | process | Inputs.ToolServices | service bind | tool handlers | legacy Close | none | process | service stores | RuntimeResources |
| `gateway` | `*tool.Gateway` | process | Inputs or NewGateway | none | tool execution | process end | gateway lock | process | no | ToolExecutor |
| `hitl` | `*HITLGate` | turn | newHITLGate | approval wait | tool gate | process end | gate lock | shared by turns | no | TurnContext |
| `skillInstaller` | `func(ctx context.Context, name, source string) error` | process | optional inject | host | skill install | process end | none | process | no | RuntimeResources |
| `comparisonMeter` | `*skillComparisonMeter` | process | lazy | skill compare | skill compare | process end | none | process | no | process service |
| `collaborationModel` | `func(context.Context, string, string, providerSnapshot) (string, error)` | process | optional inject | host | collab plan | process end | none | process | no | process service |
| `delegatePaused` | `sync.Map` | task | zero value | delegate review | delegate resume | task end | sync.Map | per task | no | TaskExecutionContext |
| `delegateCleanupErr` | `error` | task | DeleteSession | worktree remove | SessionCleanupError | next delete | none | process | no | TaskExecutionContext |
| `hooks` | `*hook.Runner` | process | hook.NewRunner | Reload | tool pre and post | process end | runner lock | process | hook config | RuntimeResources |
| `msgGateway` | `*gateway.GatewayManager` | process | Inputs.Gateway | platform bind | outbound send | caller | manager lock | process | no | RuntimeResources |
| `sessionEvents` | `func(sessionID, content string)` | process | optional inject | host | session notices | process end | none | process | no | SessionService |
| `mcpClient` | `*mcpclient.Manager` | process | Inputs.MCP | Configure | MCP tools | legacy Close | client lock | process | MCP config | RuntimeResources |
| `delegate` | `*tool.DelegateManager` | process | Inputs.Delegate | task create | child runs | process end | manager lock | process | delegate store | TaskExecutionContext |
| `contextWin` | `*contextx.ContextWindow` | process | Inputs or default | none | fit context | process end | none | process | no | RuntimeResources |
| `contextEst` | `*contextx.TokenEstimator` | process | Inputs or default | none | compact estimate | process end | none | process | no | RuntimeResources |
| `ragManager` | `*rag.RAGManager` | process | Inputs.RAG | index writes | retrieval | legacy CloseStore | manager lock | process | RAG store | RuntimeResources |
| `ragPersist` | `*rag.Persistence` | process | Inputs.RAGPersistence | Save | legacy Close | process end | none | process | JSON index | RuntimeResources |
| `streamIndexer` | `*rag.StreamIndexer` | process | Inputs.StreamIndexer | stream index | retrieval | process end | indexer lock | process | index | RuntimeResources |
| `embedderReg` | `*embedder.Registry` | process | Inputs.Embedders | register | RAG embed | process end | registry lock | process | no | RuntimeResources |
| `collabReg` | `*collab.Registry` | process | Inputs.CollabRegistry | register | collab | process end | registry lock | process | no | RuntimeResources |
| `collabMgr` | `*collab.DelegateManager` | process | Inputs.CollabManager | task writes | collab handler | process end | manager lock | process | collab store | TaskExecutionContext |
| `skillMu` | `sync.RWMutex` | process | zero value | skill writers | skill readers | n/a | itself | process | no | stay with skills |
| `skills` | `[]*tool.SkillInfo` | process | LoadSkills | reload | prompt and router | reload replaces | skillMu | process | skill files | RuntimeResources |
| `skillRegistry` | `*tool.SkillRegistry` | process | LoadSkills | reload | skill lookup | reload | skillMu | process | no | RuntimeResources |
| `skillsDir` | `string` | process | config or load | load | skill load | process end | skillMu | process | directory | RuntimeResources |
| `pluginSkills` | `[]*tool.SkillInfo` | process | preparePlugins | plugin load | prompt | process end | skillMu | process | plugin package | RuntimeResources |
| `plugins` | `*pluginRuntime` | process | preparePlugins | none after New | plugin tools | restart | none | process | plugin snapshot | RuntimeResources |
| `skillLoadMu` | `sync.Mutex` | process | zero value | LoadSkills | LoadSkills | n/a | itself | process | no | stay with skills |
| `skillInstall` | `*tool.InstallManager` | process | lazy SkillInstaller | install | install | process end | skillMu | process | installed files | RuntimeResources |
| `metrics` | `*metrics.Metrics` | process | Inputs or NewMetrics | every turn | metrics API | process end | metrics lock | process | no | RuntimeResources |
| `executionMetricsStore` | `*executionMetrics` | process | lazy once | loop and save | metrics API | process end | internal | process | no | RuntimeResources |
| `executionMetricsOnce` | `sync.Once` | process | zero value | first metrics use | first metrics use | n/a | itself | process | no | RuntimeResources |
| `toolMetrics` | `*toolDurationMetrics` | process | newToolDurationMetrics | tool execution | metrics API | process end | internal | process | no | ToolExecutor |
| `skillUsage` | `*skillUsageStore` | process | lazy | skill tool use | skill prompt | process end | store lock | process | usage file | RuntimeResources |
| `skillMutationApprovalMu` | `sync.Mutex` | process | zero value | approval remember | approval check | n/a | itself | process | no | TurnContext |
| `skillMutationApprovals` | `map[string]time.Time` | turn | map init | remember approval | mutation gate | process end | skillMutationApprovalMu | process memory | no | TurnContext |
| `delegateOwnerMu` | `sync.Mutex` | process | zero value | owner map | owner lookup | n/a | itself | process | no | TaskExecutionContext |
| `delegateOwners` | `map[string]string` | task | map init | delegate start | delegate lookup | task forget | delegateOwnerMu | per task | no | TaskExecutionContext |
| `backgroundTerminalOnce` | `sync.Once` | task | zero value | ensure watch | ensure watch | n/a | itself | process | no | TaskExecutionContext |
| `backgroundTerminalStopOnce` | `sync.Once` | task | zero value | Close | Close | n/a | itself | process | no | TaskExecutionContext |
| `backgroundTerminalStop` | `chan struct{}` | task | ensure watch | Close closes | watchers | Close | once | process | no | TaskExecutionContext |
| `backgroundTerminalWG` | `sync.WaitGroup` | task | zero value | watch start | Close waits up to 2s | Close | itself | process | no | TaskExecutionContext |
| `proactiveStore` | `*proactive.Store` | process | Inputs | proactive writes | proactive read | legacy Close | store lock | process | proactive DB | RuntimeResources |
| `proactiveRuntime` | `*proactive.RuntimeService` | process | Inputs | start and stop | scheduler | legacy Close | runtime lock | process | no | RuntimeResources |
| `cronEngine` | `*cron.Engine` | process | Inputs.Cron | job run | cron tools | legacy Stop | engine lock | process | no | TaskExecutionContext |
| `cronStore` | `*cron.Store` | process | Inputs.CronStore | job save | cron tools | process end | store lock | process | cron store | TaskExecutionContext |
| `cronResults` | `*cron.ResultStore` | process | Inputs.CronResults | result save | cron notify | process end | store lock | process | result store | TaskExecutionContext |
| `cronResultMu` | `sync.Mutex` | process | zero value | result maps | result maps | n/a | itself | process | no | TaskExecutionContext |
| `cronResultExecutions` | `map[string]string` | task | NewWithInputs map | cron run | notify | process end | cronResultMu | per execution | no | TaskExecutionContext |
| `cronResultPayloads` | `map[string]cronNotificationPayload` | task | NewWithInputs map | cron run | notify | process end | cronResultMu | per execution | no | TaskExecutionContext |
| `autonomy` | `*autonomy.AutonomyKit` | process | Inputs.Autonomy | start and stop | background workers | legacy Stop | kit lock | process | queue file | TaskExecutionContext |
| `computerMgr` | `*computer.Manager` | process | Inputs.Computer | desktop ops | computer tools | legacy Close | manager lock | process | no | RuntimeResources |
| `sandbox` | `*sandbox.Manager` | process | Inputs.Sandbox | mode change | turn snapshot | process end | manager lock | process | mode file | RuntimeResources |
| `autonomyResultsMu` | `sync.Mutex` | process | zero value | reporter | reporter | n/a | itself | process | no | TaskExecutionContext |
| `autonomyResultsCancel` | `context.CancelFunc` | task | reporter start | stop reporter | reporter goroutine | stop reporter | autonomyResultsMu | reporter life | no | TaskExecutionContext |
| `heartbeatSvc` | `*appheartbeat.Service` | process | later wiring | start and stop | heartbeat | Close | service lock | process | no | RuntimeResources |
| `heartbeatMu` | `sync.Mutex` | process | zero value | heartbeat session | heartbeat session | n/a | itself | process | no | SessionService |
| `heartbeatSessionID` | `string` | session | heartbeat start | heartbeat | heartbeat | stop | heartbeatMu | one session | no | SessionService |
| `recentTarget` | `recentChatTarget` | session | chat send | outbound | reply routing | overwrite | none | last target | no | SessionService |
| `externalReplyAnchors` | `map[string]externalReplyAnchor` | session | map init | outbound reply | reply edit | process end | none | per chat | no | SessionService |
| `contextCache` | `*contextMessageCache` | process | newContextMessageCache | BuildInput | context reuse | process end | cache lock | process | no | process cache |
| `mediaMu` | `sync.RWMutex` | process | zero value | media swap | media read | n/a | itself | process | no | RuntimeResources |
| `mediaProcessor` | `*multimodal.Processor` | process | Inputs.MediaProcessor | swap | attachment prep | process end | mediaMu | process | no | RuntimeResources |
| `taskStore` | `taskstore.Store` | process | Inputs.Tasks | task writes | task read | caller | store lock | process | task DB | TaskExecutionContext |
| `autoCompactMu` | `sync.Mutex` | process | zero value | compact books | compact books | n/a | itself | process | no | SessionService |
| `autoCompactFailures` | `map[string]int` | session | NewWithInputs map | compact failure | shouldAutoCompact | key delete | autoCompactMu | per session | no | SessionService |
| `precompute` | `*compactPrecomputeState` | turn | compact precompute | precompute writer | compact read | invalidate | precomputeMu | one precompute | no | TurnContext |
| `precomputeMu` | `sync.RWMutex` | process | zero value | precompute | precompute | n/a | itself | process | no | TurnContext |
| `measuredSessionID` | `string` | turn | loop finish | setMeasuredSession | metrics | next turn | none | last turn | no | TurnContext |
| `autoCompactNoBenefitUntil` | `map[string]time.Time` | session | map init | compact benefit | shouldAutoCompact | expiry | autoCompactMu | per session | no | SessionService |
| `activeModel` | `string` | turn | NewWithInputs from config | provider switch | prompt and metrics | next switch | providerMu | process | no | TurnContext |
| `activeAPIBase` | `string` | turn | NewWithInputs from config | provider switch | provider calls | next switch | providerMu | process | no | TurnContext |
| `requestProfiles` | `sync.Map` | session | zero value | profile decision | next continue | restart drops | sync.Map | per session | no | SessionService |
| `worktrees` | `delegateWorktreeBook` | task | zero value | delegate start | delegate cleanup | DeleteSession | book lock | per child | git worktree | TaskExecutionContext |
| `parentMessagesOnce` | `sync.Once` | task | zero value | first parent message | box publish | n/a | itself | process | no | TaskExecutionContext |
| `parentMessagesBox` | `*parentMessageQueue` | task | lazy once | parent message | child drain | process end | queue lock | live children | no | TaskExecutionContext |
| `delegateChildRun` | `func(context.Context, *session.Session, UserTurnInput, LoopConfig) (*LoopResult, error)` | process | test inject | tests | delegate child | process end | none | process | no | delete in production |
| `intentCacheOnce` | `sync.Once` | process | zero value | first classify | cache publish | n/a | itself | process | no | process service |
| `intentCacheValue` | `*intentDecisionCache` | process | lazy once | none after publish | classifier | process end | once | process | no | process service |
| `intentFallbackStreak` | `atomic.Int64` | process | zero value | classifier fallback | metrics | process end | atomic | process | no | process service |

`executeToolWithSession` still calls `Gateway.Execute`, which uses
`context.Background()` and skips sandbox argument checks. Production loop,
stream, and durable paths use `executeToolWithSessionDetailedContext`.
`memory_gate.go` still calls `executeToolCallsOrdered`, which passes
`context.Background()`. `cron_task_runtime.go` calls `Gateway.Execute` for
terminal mode. Those three are recorded defects or split policies. #511 owns
sandbox fallback. Phase 5 owns the single executor.

## Edge callers

Production files in luckyagent-app v0.4.8 that name `*agent.Agent`:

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

Architecture scans parse production Go only. A selector hit is a name inside
one function body. It is not a call graph and not a type-checked edge. Keys
are `Receiver.Func`, so two methods with the same name stay separate.

| Test | What it locks |
|---|---|
| `TestPhase1AgentFieldInventoryDoesNotGrow` | 103-field snapshot; count must not exceed 103 |
| `TestPhase1LoopRuntimeForwardersDoNotGrow` | interface and forwarder counts must not grow |
| `TestPhase1ExecutionPathSelectorsDoNotGrow` | path methods may lose recorded names; the AST name count must not grow |
| `TestPhase1ContextRuntimeSelectorsDoNotGrow` | hygiene selector may disappear; BuildInput selector count must not grow |
| `TestPhase1ExecutionServiceClosuresDoNotGrow` | Agent closures may disappear; selector count must not grow |
| `TestPhase1CloseOwnershipBranchesDoNotGrow` | Close selectors stay inside injectedInputs and closeResources |
| `TestPhase1ContextFreeToolSelectorsDoNotGrow` | context-free Execute selectors must not grow |
| `TestPhase1NoTargetArchitectureTypes` | phase gate: production code has none of the Phase 2 type names |
| `TestPhase1OrdinaryLoopToolRoundTrip` | model, tool id, args, order, sandbox, usage, final state; disk reload uses a new Manager |
| `TestPhase1NativeAndSimulatedStreamToolRoundTrip` | native and simulated tool round, event ends on done |
| `TestPhase1DurableLegalProofPersistsAndResumesWithoutReplay` | checkpoint delta, ledger, task done, no replay |
| `TestPhase1DurableIllegalProofDoesNotComplete` | plain text is rejected; checkpoint still changes |
| `TestPhase1ForegroundToolRoundTripPersistsCheckpoint` | foreground tool round writes the queue file |
| `TestPhase1ToolDeniedByRegistry` | static PermDeny; not a user approval |
| `TestPluginScriptRequiresApprovalAndRejectsIso` | existing HITL deny: Resolve deny, script does not run |
| `TestPhase1AcceptanceMap` | every required name is a real Test function |
| `TestPhase1ToolFailureIsRecorded` | tool error is stored and fed back |
| `TestPhase1CancelDuringToolExecution` | cancel during the handler, no final assistant |
| `TestMemoryGateAutoExecutesRequiredToolsBeforeDirectAnswer` | existing memory-gate coverage, not copied |
| `TestAutoCompactCancelStillForceLocal` | existing compact coverage, not copied |
| `TestPhase1ResourceOwnershipTransferAndCleanup` | formal constructor ownership |
| `TestPhase1ConcurrentCloseIsSingle` | concurrent Close runs the owner once |
| `TestPhase1BackgroundWatcherStopsOnClose` | Close signals the background watcher |
| `TestPhase1CloseDuringForegroundDoesNotWait` | defect record, not a future contract |
| `BenchmarkPhase1FixedSessionLocal` | fixed two-message session |
| `BenchmarkPhase1GrowingSessionLocal` | session that appends every iteration |

## Known gaps kept out of the contract

- `Close` returns while `runForeground` is still inside the provider. Minimal reproduction: `TestPhase1CloseDuringForegroundDoesNotWait`. Expected fix: cancel the turn, persist the checkpoint, then wait. The test is not a rule that Close must stay early.
- A probe that returns plain text cannot satisfy the durable verifier. That is a limit of the fixture. `TestPhase1DurableIllegalProofDoesNotComplete` records the rejection. `TestPhase1DurableLegalProofPersistsAndResumesWithoutReplay` covers a legal proof. Do not file the plain-text rejection as a product defect.
- Context-free `Gateway.Execute` remains reachable from cron terminal mode and `executeToolWithSession`. The selector ceiling stops new hits. It does not require the old hits to stay.
- `contextPlanner.BuildInput` writes memory hygiene and the context cache as part of a read.
- `stopBackgroundTerminalWatchers` still waits with a 2 second timeout. `TestPhase1BackgroundWatcherStopsOnClose` uses the stop channel, not that timeout, as its barrier.
- App integration tests are not in this repository. luckyagent-app v0.4.8 is a module dependency. Its test suite was not run here. Any later change that touches app code or production execution must run that suite before it is called verified.

## Commands used for the recount

```bash
GOWORK=off go list -m -mod=readonly github.com/yurika0211/luckyagent-app
(cd agent && GOWORK=off go list -m -mod=readonly github.com/yurika0211/luckyagent-orchestrator github.com/yurika0211/luckyagent-gateway)
rg -c --glob '*.go' --glob '!*_test.go' '^func \(a \*Agent\) ' agent
find agent -name '*.go' ! -name '*_test.go' | wc -l
```

Root and agent modules resolve different orchestrator and gateway versions.
The earlier note that said app v0.4.7 and 109 fields is withdrawn.

## Verification on 2026-12-05

All commands used `GOWORK=off` and `-mod=readonly` from `/tmp/r2-master`.

| Command | Result |
|---|---|
| `(cd agent && go vet ./...)` | exit 0 |
| `(cd agent && go test -count=1 -timeout 40m ./...)` | exit 0. `agent` 36.830s, `artifact` 0.002s, `heartbeat` 0.003s, `intentclassify` 0.002s. `compact`, `plugin`, `textcall` have no tests |
| `(cd agent && go test -race -count=1 -timeout 40m ./...)` | exit 0. `agent` 67.033s, `artifact` 1.015s, `heartbeat` 1.017s, `intentclassify` 1.018s |
| `go test -count=1 -timeout 20m ./...` at the repo root | exit 0 in 0.64s. `cmd/la` and `e2e` have no tests. `scripts` 0.001s |
| `go vet ./...` at the repo root | exit 0 |
| `go build -o /tmp/lh-phase1 ./cmd/la` | exit 0. The binary is scratch and is not part of this change |
| two local benchmarks, `-benchtime=20x -count=1` | fixed session 4137588 ns/op, 227764 B/op, 720 allocs/op; growing session 3979684 ns/op, 262276 B/op, 778 allocs/op. CPU AMD Ryzen 7 8700G |

The luckyagent-app test suite is not in this repository, so it was not run.
Any later change that touches app code or production execution must run that suite before it is called verified.

### Final Phase 1 pass on 2026-12-05

HEAD after `f525aca`. Same flags: `GOWORK=off`, `-mod=readonly`, worktree `/tmp/r2-master`.

| Command | Result |
|---|---|
| `(cd agent && go vet ./...)` | exit 0 |
| `(cd agent && go test -count=1 -timeout 40m ./...)` | exit 0. `agent` 38.219s, `artifact` 0.003s, `heartbeat` 0.004s, `intentclassify` 0.003s |
| `(cd agent && go test -race -count=1 -timeout 40m ./...)` | exit 0. `agent` 66.618s, `artifact` 1.012s, `heartbeat` 1.015s, `intentclassify` 1.017s |
| `go build -o /tmp/lh-phase1 ./cmd/la` | exit 0. Binary deleted after the check |

This pass does not fix the foreground `Close` defect and does not remove context-free `Gateway.Execute`. Phase 2 has not started.

## Phase 2 gate

Start Phase 2 only after this branch is reviewed. Phase 2 may introduce
RuntimeResources, a single ResourceOwner, and TurnContext copies. It must keep
these tests green or change them in the same commit with a note on #562. It
must not start TurnEngine, and it must not delete `agentLoopRuntime`.
