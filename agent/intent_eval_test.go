package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/lucky-agent/agent/intentclassify"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

// The labeled set in testdata/intent_eval.json is the request-profile
// accuracy regression. TestIntentEvalFixture runs offline on every test run.
// TestIntentEvalLiveModel calls the chat model from ~/.luckyagent/config.json
// and runs only with LUCKYAGENT_INTENT_EVAL=1. It never opens stored
// sessions, memory, or logs: every case gets its own temp session.
const (
	intentEvalEnv     = "LUCKYAGENT_INTENT_EVAL"
	intentEvalMinEnv  = "LUCKYAGENT_INTENT_EVAL_MIN"
	intentEvalMinDflt = 0.85
	intentEvalWorkers = 4
)

type intentEvalMessage struct {
	Role     string `json:"role"`
	Content  string `json:"content,omitempty"`
	ToolCall string `json:"tool_call,omitempty"`
}

type intentEvalCase struct {
	ID          string              `json:"id"`
	Kind        string              `json:"kind"`
	Label       RequestProfile      `json:"label"`
	Text        string              `json:"text"`
	LastProfile RequestProfile      `json:"last_profile,omitempty"`
	History     []intentEvalMessage `json:"history,omitempty"`
}

func (c intentEvalCase) messages() []provider.Message {
	out := make([]provider.Message, 0, len(c.History))
	for i, row := range c.History {
		msg := provider.Message{Role: row.Role, Content: row.Content}
		if row.ToolCall != "" {
			msg.ToolCalls = []provider.ToolCall{{ID: "call-" + strconv.Itoa(i), Name: row.ToolCall, Arguments: "{}"}}
		}
		if row.Role == "tool" {
			msg.ToolCallID = "call-" + strconv.Itoa(i-1)
		}
		out = append(out, msg)
	}
	return out
}

func intentEvalSession(c intentEvalCase, dir string) (*session.Session, error) {
	sess := session.NewSession("intent-eval-"+c.ID, dir)
	for _, msg := range c.messages() {
		if err := sess.AddProviderMessageWithError(msg); err != nil {
			return nil, err
		}
	}
	return sess, nil
}

func loadIntentEvalCases(t *testing.T) []intentEvalCase {
	t.Helper()
	data, err := os.ReadFile("testdata/intent_eval.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []intentEvalCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

// keywordOnly is the profile from the keyword classifier alone, with the
// previous profile but without the session task state.
func keywordOnly(c intentEvalCase, cfg LoopConfig) RequestProfileDecision {
	cfg.inheritProfile = c.LastProfile
	cfg.inheritTaskState = intentTaskUnknown
	return classifyRequestProfile(c.Text, cfg)
}

// oldShortCircuit reports whether the classifier before #546 returned the
// keyword result without calling the model.
func oldShortCircuit(c intentEvalCase, cfg LoopConfig) bool {
	cfg.inheritProfile = c.LastProfile
	classified := intentclassify.Classify(c.Text)
	if classified.HasRule(intentclassify.RuleProfileCode) || classified.HasRule(intentclassify.RuleProfileTool) {
		return true
	}
	_, ok := continuationProfile(classified.Text, cfg)
	return ok
}

func TestIntentEvalFixture(t *testing.T) {
	cases := loadIntentEvalCases(t)
	cfg := DefaultLoopConfig()
	seen := map[string]bool{}
	perLabel := map[RequestProfile]int{}
	keywordHits, shortWrong := 0, 0
	for _, c := range cases {
		if c.ID == "" || seen[c.ID] {
			t.Fatalf("missing or duplicate id %q", c.ID)
		}
		seen[c.ID] = true
		switch c.Label {
		case RequestProfileChat, RequestProfileToolTask, RequestProfileCodeTask:
		default:
			t.Fatalf("%s: label %q is not a model-reachable profile", c.ID, c.Label)
		}
		if strings.TrimSpace(c.Text) == "" || isExplicitChat(c.Text) {
			t.Fatalf("%s: text never reaches the model", c.ID)
		}
		if c.Kind == "context" && len(c.History) == 0 {
			t.Fatalf("%s: context case without history", c.ID)
		}
		perLabel[c.Label]++
		if keywordOnly(c, cfg).Profile == c.Label {
			keywordHits++
		}
		if oldShortCircuit(c, cfg) && keywordOnly(c, cfg).Profile != c.Label {
			shortWrong++
		}
	}
	for _, label := range []RequestProfile{RequestProfileChat, RequestProfileToolTask, RequestProfileCodeTask} {
		if perLabel[label] < 5 {
			t.Fatalf("label %s has %d cases, want at least 5", label, perLabel[label])
		}
	}
	t.Logf("cases=%d keyword_only_accuracy=%d/%d old_short_circuit_wrong=%d", len(cases), keywordHits, len(cases), shortWrong)
}

type intentEvalResult struct {
	c        intentEvalCase
	got      RequestProfileDecision
	keyword  RequestProfileDecision
	oldShort bool
	elapsed  time.Duration
}

func TestIntentEvalLiveModel(t *testing.T) {
	if os.Getenv(intentEvalEnv) != "1" {
		t.Skipf("set %s=1 to call the configured chat model", intentEvalEnv)
	}
	minAccuracy := intentEvalMinDflt
	if raw := os.Getenv(intentEvalMinEnv); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			t.Fatalf("%s: %v", intentEvalMinEnv, err)
		}
		minAccuracy = v
	}
	snap := liveIntentProviderSnapshot(t)
	cases := loadIntentEvalCases(t)

	// The agent and every session live in temp dirs; only the provider settings
	// are real. The agent must still get those settings, because the classifier
	// derives its own provider from a.cfg and would otherwise call a different
	// endpoint than the snapshot it was handed.
	a, cfg := liveIntentHarness(t)

	results := make([]intentEvalResult, len(cases))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range intentEvalWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				c := cases[i]
				sess, err := intentEvalSession(c, t.TempDir())
				if err != nil {
					t.Errorf("%s: %v", c.ID, err)
					continue
				}
				caseCfg := cfg
				caseCfg.inheritProfile = c.LastProfile
				started := time.Now()
				got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: c.Text, Session: sess}, caseCfg, snap)
				results[i] = intentEvalResult{c: c, got: got, keyword: keywordOnly(c, cfg), oldShort: oldShortCircuit(c, cfg), elapsed: time.Since(started)}
			}
		}()
	}
	for i := range cases {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if t.Failed() {
		return
	}

	type tally struct{ ok, total int }
	byKind := map[string]*tally{}
	var all, keyword, oldFlowCeil tally
	fallbacks := 0
	latencies := make([]time.Duration, 0, len(results))
	var b strings.Builder
	b.WriteString("\nresult id                          label      model      keyword    source                         ms\n")
	for _, r := range results {
		ok := r.got.Profile == r.c.Label
		k := byKind[r.c.Kind]
		if k == nil {
			k = &tally{}
			byKind[r.c.Kind] = k
		}
		k.total++
		all.total++
		keyword.total++
		oldFlowCeil.total++
		if ok {
			k.ok++
			all.ok++
		}
		if r.keyword.Profile == r.c.Label {
			keyword.ok++
		}
		// Before #546 a keyword hit returned without the model, so those
		// rows were decided by keywords no matter what the model would say.
		if !r.oldShort || r.keyword.Profile == r.c.Label {
			oldFlowCeil.ok++
		}
		if strings.HasPrefix(r.got.Source, intentFallbackSourcePrefix) {
			fallbacks++
		}
		latencies = append(latencies, r.elapsed)
		mark := "ok  "
		if !ok {
			mark = "MISS"
		}
		fmt.Fprintf(&b, "%-6s %-28s %-10s %-10s %-10s %-30s %5d\n", mark, r.c.ID, r.c.Label, r.got.Profile, r.keyword.Profile, r.got.Source, r.elapsed.Milliseconds())
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	pct := func(p float64) time.Duration {
		idx := int(float64(len(latencies)-1) * p)
		return latencies[idx]
	}
	kinds := make([]string, 0, len(byKind))
	for kind := range byKind {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		fmt.Fprintf(&b, "kind=%s accuracy=%d/%d\n", kind, byKind[kind].ok, byKind[kind].total)
	}
	m := a.executionMetrics()
	fmt.Fprintf(&b, "model=%s provider=%s\n", snap.model, snap.name())
	fmt.Fprintf(&b, "accuracy=%d/%d (%.1f%%) keyword_only=%d/%d old_flow_upper_bound=%d/%d fallbacks=%d\n",
		all.ok, all.total, 100*float64(all.ok)/float64(all.total), keyword.ok, keyword.total, oldFlowCeil.ok, oldFlowCeil.total, fallbacks)
	fmt.Fprintf(&b, "latency_p50=%dms latency_p95=%dms latency_max=%dms classifier_tokens=%d\n",
		pct(0.50).Milliseconds(), pct(0.95).Milliseconds(), latencies[len(latencies)-1].Milliseconds(), m.intentTokens.Load())
	t.Log(b.String())

	if acc := float64(all.ok) / float64(all.total); acc < minAccuracy {
		t.Fatalf("accuracy %.3f below %.2f", acc, minAccuracy)
	}
}

// liveIntentHarness builds an agent whose provider settings match the live
// config while sessions and memory stay in a temp dir.
func liveIntentHarness(t *testing.T) (*Agent, LoopConfig) {
	t.Helper()
	mgr, err := config.NewManager()
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Load(); err != nil {
		t.Fatalf("load config: %v", err)
	}
	live := mgr.Get()
	// Keep the real provider settings on a throwaway home directory.
	home, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home.SetConfig(live)
	a, err := New(home)
	if err != nil {
		t.Fatalf("build agent: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	cfg := DefaultLoopConfig()
	ApplyAgentLoopConfig(&cfg, live.Agent)
	cfg.AutoApprove = true
	cfg.Foreground = false
	cfg.Execution = nil
	return a, cfg
}

// liveIntentProviderSnapshot builds the same base provider the agent uses for
// a turn, from the user's config file. Credentials stay in memory; only the
// provider name and model are logged.
func liveIntentProviderSnapshot(t *testing.T) providerSnapshot {
	t.Helper()
	mgr, err := config.NewManager()
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Load(); err != nil {
		t.Fatalf("load config: %v", err)
	}
	c := mgr.Get()
	if err := resolveConfiguredCredentials(mgr.HomeDir(), c); err != nil {
		t.Fatalf("resolve credentials: %v", err)
	}
	p, err := buildConfiguredProvider(c, provider.NewRegistry())
	if err != nil || p == nil {
		t.Fatalf("build provider: %v", err)
	}
	return providerSnapshot{provider: wrapProviderWithMiddleware(p, c), model: c.Model, apiBase: c.APIBase}
}
