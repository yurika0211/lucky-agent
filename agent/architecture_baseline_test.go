package agent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
)

// Phase 1 of lucky-agent#562 records the Agent shape at origin/master
// 6dda0c3. The checks are governance ratchets: the debt lists may shrink,
// and they fail when the debt grows. They are not a requirement that Close
// keep two branches or that loopRuntime keep forwarding. A later phase that
// removes a listed item must delete that name from the snapshot in the same
// commit. These tests parse selectors. A selector hit is not a call graph
// and not a type-checked edge.

func TestPhase1AgentFieldInventoryDoesNotGrow(t *testing.T) {
	fields := agentStructFields(t)
	if len(fields) != len(phase1FieldSnapshot) {
		t.Fatalf("update phase1FieldSnapshot in the same commit: struct has %d fields, snapshot has %d\nmissing from struct: %s\nnot in snapshot: %s",
			len(fields), len(phase1FieldSnapshot),
			missingFieldNames(phase1FieldSnapshot, fields),
			missingFieldNames(fields, phase1FieldSnapshot))
	}
	if len(phase1FieldSnapshot) > phase1FieldCeiling {
		t.Fatalf("snapshot %d exceeds the published ceiling %d; lower the snapshot or raise the ceiling in the same reviewed commit", len(phase1FieldSnapshot), phase1FieldCeiling)
	}
	snapshot := map[string]bool{}
	for _, name := range phase1FieldSnapshot {
		snapshot[name] = true
	}
	for _, name := range fields {
		if !snapshot[name] {
			t.Errorf("Agent field %s is not in the phase 1 snapshot", name)
		}
	}
	if len(fields) > phase1FieldCeiling {
		t.Fatalf("Agent field count %d exceeds ratchet %d", len(fields), phase1FieldCeiling)
	}
}

func TestPhase1LoopRuntimeForwardersDoNotGrow(t *testing.T) {
	set, methods := parseProductionAgentFiles(t)
	iface := interfaceMethods(t, set, "loop.go", "loopRuntime")
	if len(iface) > phase1LoopRuntimeMethodCeiling {
		t.Fatalf("loopRuntime grew to %d methods, ceiling %d: %s", len(iface), phase1LoopRuntimeMethodCeiling, strings.Join(iface, ","))
	}
	forwards := map[string]bool{}
	for _, fn := range methods {
		matches, _ := starRecv(fn, "agentLoopRuntime")
		if !matches || !forwardsToAgent(fn) {
			continue
		}
		forwards[fn.Name.Name] = true
	}
	if len(forwards) > phase1ForwarderCeiling {
		names := make([]string, 0, len(forwards))
		for name := range forwards {
			names = append(names, name)
		}
		sort.Strings(names)
		t.Fatalf("agentLoopRuntime forwarders grew to %d, ceiling %d: %s", len(forwards), phase1ForwarderCeiling, strings.Join(names, ","))
	}
	// The snapshot names the forwarders that existed at 6dda0c3. Removing one
	// is allowed and requires deleting it here. Adding one fails the ceiling.
	for _, name := range iface {
		if !forwards[name] {
			t.Logf("loopRuntime.%s no longer has an agentLoopRuntime selector that reads r.agent; remove it from the debt list when the interface method goes", name)
		}
	}
}

func TestPhase1ExecutionPathSelectorsDoNotGrow(t *testing.T) {
	set, _ := parseProductionAgentFiles(t)
	calls := methodCallsByReceiver(t, set)
	// Historical audit of the names inside each method at f525aca. The count
	// is every selector and ident in the body, not a call graph. A later
	// phase may delete a recorded coupling. Growth fails. Absence is a log.
	recorded := map[string][]string{
		"Agent.ChatWithSessionStreamForSession": {"maybeAutoCompactSessionWithProvider", "buildContextMessagesWithPrefetch", "streamNative", "streamSimulated"},
		"Loop.RunWithProviderSnapshot":          {"maybeAutoCompactSessionWithProvider", "buildContextMessagesForInputWithProvider"},
		"Agent.runDurableLoop":                  {"buildContextMessagesForInputWithProvider"},
		"Agent.executeDurablePending":           {"executeToolWithSessionDetailedContext"},
		"Agent.runForegroundTask":               {"applyIntentToolGating", "runDurableLoop"},
		"Agent.processToolCallBatch":            {"executeToolCallsOrderedGuardedContext"},
	}
	for fn, snapshot := range recorded {
		ceiling, ok := phase1PathSelectorCeilings[fn]
		if !ok {
			t.Fatalf("missing selector ceiling for %s", fn)
		}
		got := calls[fn]
		if got == nil {
			t.Logf("production method %s is gone; delete its ceiling when the method is removed", fn)
			continue
		}
		if len(got) > ceiling {
			t.Errorf("%s selector/ident names grew to %d, ceiling %d; this count is an AST name scan, not a call graph", fn, len(got), ceiling)
		}
		for _, name := range snapshot {
			if !got[name] {
				t.Logf("audit: %s no longer contains name %s; a later phase may delete this coupling", fn, name)
			}
		}
	}
}

func TestPhase1ContextRuntimeSelectorsDoNotGrow(t *testing.T) {
	set, methods := parseProductionAgentFiles(t)
	// The blank assignment and the hygiene selector are historical debt.
	// Removing either is allowed. Adding another selector inside BuildInput
	// is not.
	blank := 0
	ast.Inspect(fileAST(t, set, "context_planner.go"), func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for _, name := range vs.Names {
			if name.Name == "_" {
				blank++
			}
		}
		return true
	})
	if blank > 1 {
		t.Fatalf("context_planner.go blank assignments grew to %d", blank)
	}
	if blank == 0 {
		t.Log("context_planner.go no longer has the blank contextRuntime assignment")
	}
	hygiene := 0
	seen := map[string]bool{}
	for _, fn := range methods {
		matches, _ := starRecv(fn, "contextPlanner")
		if !matches || fn.Name.Name != "BuildInput" || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			seen[sel.Sel.Name] = true
			if sel.Sel.Name == "runContextMemoryHygieneHook" {
				hygiene++
			}
			return true
		})
	}
	if hygiene > 1 {
		t.Fatalf("contextPlanner.BuildInput hygiene selectors grew to %d", hygiene)
	}
	if len(seen) > phase1BuildInputSelectorCeiling {
		t.Fatalf("contextPlanner.BuildInput selectors grew to %d, ceiling %d; this is a name scan, not a call graph", len(seen), phase1BuildInputSelectorCeiling)
	}
	if hygiene == 0 {
		t.Log("audit: contextPlanner.BuildInput no longer selects runContextMemoryHygieneHook")
	}
}

func TestPhase1ExecutionServiceClosuresDoNotGrow(t *testing.T) {
	_, methods := parseProductionAgentFiles(t)
	var fn *ast.FuncDecl
	for _, method := range methods {
		if method.Name.Name == "bindOptionalExecutionServices" && starRecvName(method) == "Agent" {
			fn = method
		}
	}
	if fn == nil {
		t.Log("bindOptionalExecutionServices is gone; the closure audit no longer applies")
		return
	}
	// Names recorded at f525aca. Losing one is allowed. The ceiling is the
	// current selector count, so a new name fails and a deletion does not.
	recorded := []string{
		"loopRunner", "prepareDelegatedWorkspace", "runDelegatedChild",
		"planCollaboration", "SetExecutor", "SetHandler",
	}
	seen := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok {
			seen[sel.Sel.Name] = true
		}
		return true
	})
	if len(seen) > phase1ExecutionServiceSelectorCeiling {
		t.Fatalf("bindOptionalExecutionServices selectors grew to %d, ceiling %d; this is a name scan, not a call graph", len(seen), phase1ExecutionServiceSelectorCeiling)
	}
	for _, name := range recorded {
		if !seen[name] {
			t.Logf("audit: bindOptionalExecutionServices no longer selects %s", name)
		}
	}
}

func TestPhase1CloseOwnershipBranchesDoNotGrow(t *testing.T) {
	_, methods := parseProductionAgentFiles(t)
	var closeFn, releaseFn *ast.FuncDecl
	for _, method := range methods {
		if starRecvName(method) != "Agent" {
			continue
		}
		switch method.Name.Name {
		case "Close":
			closeFn = method
		case "releaseOwnedResources":
			releaseFn = method
		}
	}
	if closeFn == nil {
		t.Fatal("Agent.Close was removed")
	}
	// Phase 2: Agent.Close delegates to ResourceOwner and releaseOwnedResources
	// delegates to RuntimeResources release hooks. Neither may branch on
	// injectedInputs or closeResources.
	selectors := map[string]bool{}
	ast.Inspect(closeFn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok {
			selectors[sel.Sel.Name] = true
		}
		return true
	})
	if !selectors["Close"] {
		t.Fatal("Agent.Close no longer delegates to ResourceOwner.Close")
	}
	if selectors["injectedInputs"] || selectors["closeResources"] {
		t.Fatal("Agent.Close still branches on injectedInputs or closeResources")
	}
	if releaseFn != nil {
		for _, selName := range closeBranchSelectors(releaseFn) {
			t.Fatalf("Agent.releaseOwnedResources still branches on %s", selName)
		}
	}
}

func TestPhase1ContextFreeToolSelectorsDoNotGrow(t *testing.T) {
	_, methods := parseProductionAgentFiles(t)
	hits := map[string]bool{}
	for _, method := range methods {
		if starRecvName(method) != "Agent" || method.Body == nil {
			continue
		}
		ast.Inspect(method.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if sel.Sel.Name == "Execute" || sel.Sel.Name == "ExecuteWithShellContext" {
				hits[method.Name.Name+"."+sel.Sel.Name] = true
			}
			return true
		})
	}
	// Recorded at 6dda0c3. Deleting executeToolWithSession is allowed and
	// should remove its row. A new production method that selects Execute
	// fails this ceiling.
	if len(hits) > phase1ContextFreeExecuteCeiling {
		names := make([]string, 0, len(hits))
		for name := range hits {
			names = append(names, name)
		}
		sort.Strings(names)
		t.Fatalf("context-free Execute selectors grew to %d, ceiling %d: %s", len(hits), phase1ContextFreeExecuteCeiling, strings.Join(names, ","))
	}
}

func TestPhase1NoTargetArchitectureTypes(t *testing.T) {
	set, _ := parseProductionAgentFiles(t)
	// Phase 1 forbids adding these types. Phase 2 is allowed to add the
	// resource types and must replace this list in that commit. The ban is a
	// phase gate, not a permanent product rule.
	// Phase 2 owns RuntimeResources, ResourceOwner, TurnContext, and
	// TaskExecutionContext. TurnEngine, SessionService, and ToolExecutor stay
	// banned until their phases.
	banned := []string{"TurnEngine", "SessionService", "ToolExecutor"}
	for name, file := range set {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.TypeSpec:
				for _, ban := range banned {
					if node.Name.Name == ban {
						t.Errorf("%s declares %s; phase 1 must not add it", name, ban)
					}
				}
			}
			return true
		})
	}
}

func agentStructFields(t *testing.T) []string {
	t.Helper()
	set, _ := parseProductionAgentFiles(t)
	file := fileAST(t, set, "agent.go")
	var fields []string
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "Agent" {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			t.Fatal("Agent is not a struct")
		}
		for _, field := range st.Fields.List {
			for _, name := range field.Names {
				fields = append(fields, name.Name)
			}
		}
		return false
	})
	if len(fields) == 0 {
		t.Fatal("Agent struct not found")
	}
	return fields
}

func parseProductionAgentFiles(t *testing.T) (map[string]*ast.File, []*ast.FuncDecl) {
	t.Helper()
	set, methods := parseAgentFiles(t, true)
	return set, methods
}

func parseAgentFiles(t *testing.T, productionOnly bool) (map[string]*ast.File, []*ast.FuncDecl) {
	t.Helper()
	set := map[string]*ast.File{}
	var methods []*ast.FuncDecl
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		if productionOnly && strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		set[name] = parsed
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok {
				methods = append(methods, fn)
			}
		}
	}
	return set, methods
}

// methodCallsByReceiver keys selector and ident names by Receiver.Func.
// Two methods that share a function name stay separate. A function with no
// receiver uses the key "Func". Names come from AST selectors, not from type
// checking, so a hit is not a resolved call.
func methodCallsByReceiver(t *testing.T, set map[string]*ast.File) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	for _, file := range set {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key := fn.Name.Name
			if recv := starRecvName(fn); recv != "" {
				key = recv + "." + fn.Name.Name
			} else if fn.Recv != nil && len(fn.Recv.List) > 0 {
				key = "?" + "." + fn.Name.Name
			}
			names := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.SelectorExpr:
					names[node.Sel.Name] = true
				case *ast.Ident:
					names[node.Name] = true
				}
				return true
			})
			out[key] = names
		}
	}
	return out
}

// closeBranchSelectors lists ownership selectors inside Agent.Close. The scan
// walks if statements whose condition mentions injectedInputs, plus direct
// selector calls. It does not prove which branch runs.
func closeBranchSelectors(fn *ast.FuncDecl) []string {
	if fn == nil || fn.Body == nil {
		return nil
	}
	seen := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil {
			return true
		}
		switch sel.Sel.Name {
		case "injectedInputs", "closeResources":
			seen[sel.Sel.Name] = true
		}
		return true
	})
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func fileAST(t *testing.T, set map[string]*ast.File, name string) *ast.File {
	t.Helper()
	file := set[name]
	if file == nil {
		t.Fatalf("missing %s", name)
	}
	return file
}

func interfaceMethods(t *testing.T, set map[string]*ast.File, fileName, typeName string) []string {
	t.Helper()
	var names []string
	ast.Inspect(fileAST(t, set, fileName), func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != typeName {
			return true
		}
		it, ok := ts.Type.(*ast.InterfaceType)
		if !ok {
			t.Fatalf("%s is not an interface", typeName)
		}
		for _, field := range it.Methods.List {
			for _, name := range field.Names {
				names = append(names, name.Name)
			}
		}
		return false
	})
	sort.Strings(names)
	return names
}

// starRecv reports whether fn's receiver is typeName. The second result is
// true when that receiver is a pointer.
func starRecv(fn *ast.FuncDecl, typeName string) (matches bool, pointer bool) {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return false, false
	}
	switch recv := fn.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		id, ok := recv.X.(*ast.Ident)
		return ok && id.Name == typeName, true
	case *ast.Ident:
		return recv.Name == typeName, false
	default:
		return false, false
	}
}

func starRecvName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return ""
	}
	id, ok := star.X.(*ast.Ident)
	if !ok {
		return ""
	}
	return id.Name
}

func forwardsToAgent(fn *ast.FuncDecl) bool {
	if fn.Body == nil {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil {
			return true
		}
		inner, ok := sel.X.(*ast.SelectorExpr)
		if ok && inner.Sel.Name == "agent" {
			found = true
		}
		return true
	})
	return found
}

func missingFieldNames(want, got []string) string {
	have := map[string]bool{}
	for _, name := range got {
		have[name] = true
	}
	var missing []string
	for _, name := range want {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	return strings.Join(missing, ",")
}

// phase1FieldCeiling is the field count at origin/master 6dda0c3, lowered when
// fields leave the struct. It must not rise without a reviewed change to this
// ceiling. Order is not part of the contract. #579 sets it to the live count
// of 101 after proactivePauseMu and proactivePauseCheck left Agent. It then
// rises to 106: proactivePauseChecker (#587, the checker is owned by *Agent and
// released with it), pluginMu (#592, guards the published plugin generation),
// and skillsCfgDir, soulFile and soulMu (#588, follow a moved skills directory
// and reload SOUL.md without a restart). Next-Gen OpenUI adds usageLedger
// (persistent JSONL usage insights ledger).
const (
	phase1FieldCeiling                    = 107
	phase1LoopRuntimeMethodCeiling        = 24
	phase1ForwarderCeiling                = 36
	phase1ContextFreeExecuteCeiling       = 8
	phase1BuildInputSelectorCeiling       = 32
	phase1ExecutionServiceSelectorCeiling = 62
)

// phase1PathSelectorCeilings is the selector-plus-ident count inside each
// method. The scan is not a call graph. The count may fall.
// Phase 2 raised three methods because they now store a TurnContext or a
// TaskExecutionContext: stream 166 to 176, loop 221 to 235, durable 212 to 217.
// The loop and stream rose again when execution reads moved onto TurnContext
// after profile routing, RunID generation, and sandbox preparation.
// #579 lowers runDurableLoop from 217 to the live AST name count of 214.
// The count was 222 while proactivePauseMu and proactivePauseCheck were fields.
// #589 raises runDurableLoop to 217: the durable path strips inline thinking
// tags from model output and keeps them as reasoning instead of content.
var phase1PathSelectorCeilings = map[string]int{
	"Agent.ChatWithSessionStreamForSession": 176,
	"Loop.RunWithProviderSnapshot":          235,
	"Agent.runDurableLoop":                  217,
	"Agent.executeDurablePending":           139,
	"Agent.runForegroundTask":               88,
	"Agent.processToolCallBatch":            116,
}

// phase1FieldSnapshot is the Agent field set at origin/master 6dda0c3.
// Order in this slice is historical and is not asserted. A field that leaves
// the struct must leave this slice in the same commit. A new field fails the
// test until it is added here and the ceiling is reviewed.
var phase1FieldSnapshot = []string{
	"resources",
	"lifecycle",
	"closeError",
	"foregroundActive",
	"sessionCalls",
	"recaps",
	"loopMu",
	"loop",
	"cfg",
	"soul",
	"soulMu",
	"soulFile",
	"tmplMgr",
	"provider",
	"providerMu",
	"registry",
	"catalog",
	"modelDiscovery",
	"tokenStore",
	"memory",
	"shortTerms",
	"midTerm",
	"sessions",
	"tools",
	"toolServices",
	"gateway",
	"hitl",
	"skillInstaller",
	"comparisonMeter",
	"collaborationModel",
	"delegatePaused",
	"delegateCleanupErr",
	"hooks",
	"msgGateway",
	"sessionEvents",
	"mcpClient",
	"delegate",
	"contextWin",
	"contextEst",
	"ragManager",
	"ragPersist",
	"streamIndexer",
	"embedderReg",
	"collabReg",
	"collabMgr",
	"skillMu",
	"skills",
	"skillRegistry",
	"skillsDir",
	"skillsCfgDir",
	"pluginSkills",
	"pluginMu",
	"plugins",
	"skillLoadMu",
	"skillInstall",
	"metrics",
	"executionMetricsStore",
	"executionMetricsOnce",
	"usageLedger",
	"toolMetrics",
	"skillUsage",
	"skillMutationApprovalMu",
	"skillMutationApprovals",
	"delegateOwnerMu",
	"delegateOwners",
	"backgroundTerminalOnce",
	"backgroundTerminalStopOnce",
	"backgroundTerminalStop",
	"backgroundTerminalWG",
	"proactiveStore",
	"proactiveRuntime",
	"cronEngine",
	"cronStore",
	"cronResults",
	"cronResultMu",
	"cronResultExecutions",
	"cronResultPayloads",
	"autonomy",
	"computerMgr",
	"sandbox",
	"autonomyResultsMu",
	"autonomyResultsCancel",
	"heartbeatSvc",
	"heartbeatMu",
	"heartbeatSessionID",
	"recentTarget",
	"externalReplyAnchors",
	"contextCache",
	"mediaMu",
	"mediaProcessor",
	"taskStore",
	"autoCompactMu",
	"autoCompactFailures",
	"precompute",
	"precomputeMu",
	"autoCompactNoBenefitUntil",
	"activeModel",
	"activeAPIBase",
	"requestProfiles",
	"worktrees",
	"parentMessagesOnce",
	"parentMessagesBox",
	"delegateChildRun",
	"intentCacheOnce",
	"intentCacheValue",
	"intentFallbackStreak",
	// lucky-agent#587 moved the pause checker off a package-level map keyed
	// by *Agent so Close releases it with the Agent.
	"proactivePauseChecker",
}
