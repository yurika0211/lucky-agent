package agent

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Phase 1 of lucky-agent#562 records the current Agent shape. These checks
// fail when a field, a loopRuntime forwarder, or an execution entry point
// moves. They do not build RuntimeResources, TurnEngine, or any other later
// phase type. Update the expected lists in the same change that moves the
// production symbol, and record the reason on #562.

func TestPhase1AgentFieldInventory(t *testing.T) {
	fields := agentStructFields(t)
	if len(fields) != len(phase1AgentFields) {
		t.Fatalf("Agent field count = %d, inventory %d\nmissing: %s\nextra: %s",
			len(fields), len(phase1AgentFields),
			missingFieldNames(phase1AgentFields, fields),
			missingFieldNames(fields, phase1AgentFields))
	}
	for i, got := range fields {
		want := phase1AgentFields[i]
		if got != want {
			t.Fatalf("Agent field %d = %s, inventory %s", i+1, got, want)
		}
	}
}

func TestPhase1LoopRuntimeIsAForwarder(t *testing.T) {
	set, methods := parseAgentFiles(t)
	iface := interfaceMethods(t, set, "loop.go", "loopRuntime")
	if len(iface) != 24 {
		t.Fatalf("loopRuntime method count = %d, want 24: %s", len(iface), strings.Join(iface, ","))
	}
	forwards := map[string]bool{}
	for _, fn := range methods {
		matches, isPointer := starRecv(fn, "agentLoopRuntime")
		if !matches {
			continue
		}
		name := fn.Name.Name
		if !isPointer {
			// A value receiver still forwards when its body calls the agent.
			if !forwardsToAgent(fn) {
				t.Fatalf("agentLoopRuntime method %s is not a pointer receiver and does not forward", name)
			}
		}
		if forwardsToAgent(fn) {
			forwards[name] = true
		}
	}
	for _, name := range iface {
		if !forwards[name] {
			t.Errorf("loopRuntime.%s has no agentLoopRuntime method that calls r.agent", name)
		}
	}
	if len(forwards) < 30 {
		t.Fatalf("agentLoopRuntime forwarders = %d, want at least 30 (interface plus type-asserted extras)", len(forwards))
	}
}

func TestPhase1ExecutionPathsStayOnAgent(t *testing.T) {
	set, _ := parseAgentFiles(t)
	calls := methodCalls(t, set)
	// Each path must still reach context construction and a tool-execution
	// helper from the named function. The check is a direct call, not a
	// transitive data-flow proof.
	direct := map[string][]string{
		"ChatWithSessionStreamForSession": {"maybeAutoCompactSessionWithProvider", "buildContextMessagesWithPrefetch", "streamNative", "streamSimulated"},
		"RunWithProviderSnapshot":         {"maybeAutoCompactSessionWithProvider", "buildContextMessagesForInputWithProvider"},
		"runDurableLoop":                  {"buildContextMessagesForInputWithProvider"},
		"executeDurablePending":           {"executeToolWithSessionDetailedContext"},
		"runForegroundTask":               {"applyIntentToolGating", "runDurableLoop"},
	}
	for fn, want := range direct {
		got := calls[fn]
		for _, name := range want {
			if !got[name] {
				t.Errorf("%s does not directly call %s", fn, name)
			}
		}
	}
	// The ordinary loop reaches tools through the runtime interface. The
	// adapter must still land on Agent.processToolCallBatch.
	if !calls["processToolCallBatch"]["executeToolCallsOrderedGuardedContext"] &&
		!calls["processToolCallBatch"]["executeToolCallsOrderedContext"] {
		// Accept either helper. Read the body selector names already collected.
		found := false
		for name := range calls["processToolCallBatch"] {
			if strings.Contains(name, "executeTool") {
				found = true
			}
		}
		if !found {
			t.Errorf("processToolCallBatch does not call an executeTool helper: %v", callNames(calls["processToolCallBatch"]))
		}
	}
}

func TestPhase1ContextRuntimeIsAgent(t *testing.T) {
	set, methods := parseAgentFiles(t)
	foundAssert := false
	ast.Inspect(fileAST(t, set, "context_planner.go"), func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for _, name := range vs.Names {
			if name.Name == "_" {
				foundAssert = true
			}
		}
		return true
	})
	if !foundAssert {
		t.Fatal("context_planner.go no longer has a blank assignment proving a contextRuntime implementation")
	}
	buildCallsHygiene := false
	for _, fn := range methods {
		if fn.Name.Name != "BuildInput" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if ok && sel.Sel.Name == "runContextMemoryHygieneHook" {
				buildCallsHygiene = true
			}
			return true
		})
	}
	if !buildCallsHygiene {
		t.Fatal("contextPlanner.BuildInput no longer calls runContextMemoryHygieneHook; the side-effect baseline changed")
	}
}

func TestPhase1ExecutionServiceClosureCapturesAgent(t *testing.T) {
	set, methods := parseAgentFiles(t)
	var fn *ast.FuncDecl
	for _, method := range methods {
		if method.Name.Name == "bindOptionalExecutionServices" {
			fn = method
		}
	}
	if fn == nil {
		t.Fatal("bindOptionalExecutionServices was removed")
	}
	need := map[string]bool{
		"loopRunner": true, "prepareDelegatedWorkspace": true, "runDelegatedChild": true,
		"planCollaboration": true, "SetExecutor": true, "SetHandler": true,
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok {
			delete(need, sel.Sel.Name)
		}
		return true
	})
	if len(need) > 0 {
		t.Fatalf("bindOptionalExecutionServices lost callback selectors: %v", need)
	}
	_ = set
}

func TestPhase1CloseHasTwoOwnershipBranches(t *testing.T) {
	_, methods := parseAgentFiles(t)
	var fn *ast.FuncDecl
	for _, method := range methods {
		if method.Name.Name == "Close" && starRecvName(method) == "Agent" {
			fn = method
		}
	}
	if fn == nil {
		t.Fatal("Agent.Close was removed")
	}
	sawInjected := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok && sel.Sel.Name == "injectedInputs" {
			sawInjected = true
		}
		return true
	})
	if !sawInjected {
		t.Fatal("Agent.Close no longer branches on injectedInputs; phase 2 owns that change")
	}
}

func TestPhase1ContextFreeToolEntryStillExists(t *testing.T) {
	_, methods := parseAgentFiles(t)
	var fn *ast.FuncDecl
	for _, method := range methods {
		if method.Name.Name == "executeToolWithSession" {
			fn = method
		}
	}
	if fn == nil {
		t.Fatal("executeToolWithSession was removed before phase 5")
	}
	sawExecute := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok && (sel.Sel.Name == "Execute" || sel.Sel.Name == "ExecuteWithShellContext") {
			sawExecute = true
		}
		return true
	})
	if !sawExecute {
		t.Fatal("executeToolWithSession no longer calls Gateway.Execute or ExecuteWithShellContext")
	}
}

func TestPhase1NoTargetArchitectureTypes(t *testing.T) {
	set, _ := parseAgentFiles(t)
	banned := []string{"RuntimeResources", "ResourceOwner", "TurnEngine", "SessionService", "TurnContext", "TaskExecutionContext", "ToolExecutor"}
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
	set, _ := parseAgentFiles(t)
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

func parseAgentFiles(t *testing.T) (map[string]*ast.File, []*ast.FuncDecl) {
	t.Helper()
	set := map[string]*ast.File{}
	var methods []*ast.FuncDecl
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, entry.Name(), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		set[entry.Name()] = parsed
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok {
				methods = append(methods, fn)
			}
		}
	}
	return set, methods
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

func methodCalls(t *testing.T, set map[string]*ast.File) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	for _, file := range set {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			names := out[fn.Name.Name]
			if names == nil {
				names = map[string]bool{}
				out[fn.Name.Name] = names
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fun := call.Fun.(type) {
				case *ast.SelectorExpr:
					names[fun.Sel.Name] = true
				case *ast.Ident:
					names[fun.Name] = true
				}
				return true
			})
		}
	}
	return out
}

func callNames(set map[string]bool) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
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

// phase1AgentFields is the Agent field order at origin/master 6dda0c3.
// The order is part of the baseline so a silent insertion is visible.
var phase1AgentFields = []string{
	"injectedInputs",
	"closeResources",
	"closeOnce",
	"closeError",
	"foregroundActive",
	"sessionCalls",
	"recaps",
	"loopMu",
	"loop",
	"cfg",
	"soul",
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
	"pluginSkills",
	"plugins",
	"skillLoadMu",
	"skillInstall",
	"metrics",
	"executionMetricsStore",
	"executionMetricsOnce",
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
	"measuredSessionID",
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
}

// Keep strconv and bytes referenced only if a future assertion prints nodes.
var _ = strconv.Itoa
var _ = bytes.MinRead
var _ = filepath.Separator
