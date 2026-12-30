package agent

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
	compactlib "github.com/yurika0211/luckyagent-tools/compact"
)

const (
	defaultCompactMaxChunkTokens = compactlib.DefaultMaxChunkTokens
	defaultCompactMaxParallel    = compactlib.DefaultMaxParallel
)

func (a *Agent) compactConfigLimits() (maxChunkTokens, maxParallel int) {
	maxChunkTokens = defaultCompactMaxChunkTokens
	maxParallel = defaultCompactMaxParallel
	if a == nil || a.cfg == nil {
		return maxChunkTokens, maxParallel
	}
	cfg := a.cfg.Get().Context
	if cfg.CompactMaxChunkTokens > 0 {
		maxChunkTokens = cfg.CompactMaxChunkTokens
	}
	if cfg.CompactMaxParallel > 0 {
		maxParallel = cfg.CompactMaxParallel
	}
	return maxChunkTokens, maxParallel
}

// resolveCompactProvider applies compact request settings to the configured
// chat connection, even when the turn uses the same model ID.
func (a *Agent) resolveCompactProvider(turnProvider providerSnapshot) providerSnapshot {
	if !turnProvider.valid() {
		return turnProvider
	}
	if a == nil || a.cfg == nil {
		return turnProvider
	}
	cfg := a.cfg.Get()
	if cfg == nil {
		return turnProvider
	}
	model := strings.TrimSpace(cfg.Context.CompactModel)
	if selected, ok := cfg.ModelSelection(config.ModelKindCompact); ok && strings.TrimSpace(selected.ID) != "" {
		model = strings.TrimSpace(selected.ID)
	}
	if model == "" {
		return turnProvider
	}
	endpoint, configured := compactEndpointOverride(cfg)
	if !configured && model == strings.TrimSpace(turnProvider.model) {
		return turnProvider
	}
	a.providerMu.RLock()
	registry := a.registry
	a.providerMu.RUnlock()
	if registry == nil {
		return turnProvider
	}

	pCfg := toProviderConfig(cfg, model, "")
	credential := cfg.ModelEndpoint(config.ModelKindChat)
	if configured {
		// Normalization can persist a previous chat connection under compact.
		// Apply only the compact request settings to the current connection.
		if protocol := strings.TrimSpace(endpoint.Protocol); protocol != "" {
			pCfg.LlmProvider.Protocol = protocol
		}
		pCfg.LlmProvider.ReasoningSummary = endpoint.ReasoningSummary
		pCfg.LlmProvider.ReasoningEffort = endpoint.ReasoningEffort
		pCfg.LlmProvider.PromptCacheKey = endpoint.PromptCacheKey
	}
	if strings.TrimSpace(pCfg.LlmProvider.Name) == "" {
		if !configured {
			return turnProvider
		}
		// Match Registry.Resolve's default for an omitted chat provider.
		pCfg.LlmProvider.Name = "openai"
	}
	if strings.TrimSpace(credential.CredentialRef) != "" {
		// Resolve only the chat connection's credential for this request.
		authCfg := &config.Config{Models: config.ModelsConfig{
			Endpoints: map[config.ModelKind]config.ModelEndpointConfig{config.ModelKindChat: credential},
		}}
		if err := resolveConfiguredCredentials(a.cfg.HomeDir(), authCfg); err != nil {
			logger.Warn("compact model: resolve credentials failed, using turn provider", "error", err)
			return turnProvider
		}
		credential = authCfg.Models.Endpoints[config.ModelKindChat]
	}
	pCfg.LlmProvider.APIKey = credential.APIKey

	var p provider.Provider
	var err error
	if configured {
		// Create replaces the provider cached by name. Use a separate registry
		// for compact request settings so chat keeps its own provider.
		p, err = provider.NewRegistry().Create(pCfg.LlmProvider.Name, pCfg)
	} else {
		// Model-only configurations historically use the caller's factory, which
		// can be an override of a built-in name and cannot be copied by the runtime.
		a.providerMu.Lock()
		p, err = registry.Create(pCfg.LlmProvider.Name, pCfg)
		a.providerMu.Unlock()
	}
	if err != nil || p == nil {
		logger.Warn("compact model: create provider failed, using turn provider",
			"model", model, "error", err)
		return turnProvider
	}
	apiBase := strings.TrimSpace(pCfg.LlmProvider.BaseURL)
	if !configured && apiBase == "" {
		apiBase = turnProvider.apiBase
	}
	return providerSnapshot{
		budget:         turnProvider.budget,
		provider:       wrapProviderWithMiddleware(p, cfg),
		model:          model,
		apiBase:        apiBase,
		requestTimeout: compactConfigDuration(endpoint.TimeoutSeconds),
	}
}

func compactEndpointOverride(cfg *config.Config) (config.ModelEndpointConfig, bool) {
	endpoint := cfg.Models.Endpoints[config.ModelKindCompact]
	if strings.TrimSpace(endpoint.ReasoningEffort) != "" ||
		strings.TrimSpace(endpoint.ReasoningSummary) != "" || strings.TrimSpace(endpoint.PromptCacheKey) != "" ||
		endpoint.TimeoutSeconds > 0 {
		return endpoint, true
	}
	// Legacy records may also contain a copied protocol. Treat a bare openai
	// provider as a placeholder so config set still supports protocol alone.
	name := strings.TrimSpace(endpoint.Provider)
	hasConnection := (name != "" && name != "openai") ||
		strings.TrimSpace(endpoint.APIBase) != "" || strings.TrimSpace(endpoint.APIKey) != ""
	return endpoint, !hasConnection && strings.TrimSpace(endpoint.Protocol) != ""
}

func (a *Agent) callCompactProvider(ctx context.Context, messages []provider.Message, snap providerSnapshot) (*provider.Response, error) {
	if snap.requestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, snap.requestTimeout)
		defer cancel()
	}
	return a.chatLoopIteration(ctx, messages, provider.CallOptions{}, true, snap)
}

// generateMapReduceCompactSummary owns only host provider/config assembly.
// The shared engine does not receive Agent, session state, or credentials.
func (a *Agent) generateMapReduceCompactSummary(ctx context.Context, messages []provider.Message, turnProvider providerSnapshot, opts CompactSessionOptions) (string, string, error) {
	return a.generateMapReduceCompactSummaryObserved(ctx, messages, turnProvider, opts, nil)
}

// compactSummaryMaxAttempts bounds retries across the entire task. Successful
// segments are never re-sent just because a later segment or the merge failed.
const compactSummaryMaxAttempts = 3

func (a *Agent) summarizeCompactRange(ctx context.Context, messages []provider.Message, snap providerSnapshot, opts CompactSessionOptions) (summary, evidence, source string, err error) {
	body := renderCompactTranscript(messages)
	limit := compactTranscriptLimit()
	if utf8.RuneCountInString(body) > limit && !a.compactSettings().ChunkFallback {
		return "", "", "", fmt.Errorf("compact session: transcript exceeds %d runes and chunk fallback is off: %w", limit, compactlib.ErrTranscriptBudget)
	}
	retries := compactSummaryMaxAttempts - 1
	request := func(prompt string) (string, error) {
		for {
			text, err := a.chatCompactPrompt(ctx, prompt, snap, opts)
			if err == nil || retries == 0 || (ctx != nil && ctx.Err() != nil) {
				return text, err
			}
			logger.Warn("compact task failed", "retries_left", retries, "error", err)
			retries--
		}
	}

	parts := splitCompactTranscript(body, limit)
	source = "llm"
	if len(parts) > 1 {
		source = "llm-mapreduce"
	}
	for i, part := range parts {
		if len(parts) > 1 {
			emitCompactProgress(opts, CompactProgress{Phase: "progress", Chunk: i + 1, Chunks: len(parts), Model: snap.model})
		}
		parts[i], err = request(compactlib.SegmentPrompt(part, "LuckyAgent"))
		if err != nil {
			break
		}
	}
	if err == nil {
		summary, err = mergeCompactParts(parts, limit, request)
	}
	if err == nil {
		return summary, compactEvidenceBlock(messages), source, nil
	}
	// Never publish a partial set of segments. A local fallback starts over
	// from the original range, preserving the existing degraded-source signal.
	local := generateLocalCompactSummary(messages, a.contextEst)
	if strings.TrimSpace(local) == "" {
		return "", "", "", err
	}
	logger.Warn("compact task fell back to local summary after retries", "error", err)
	return local, compactEvidenceBlock(messages), "local", nil
}

// Split the already rendered text, so tool excerpts and reasoning are decided
// once with their full context. Prefer a line break, then a word boundary.
// A single unbroken message can span multiple requests without losing a rune.
func splitCompactTranscript(body string, limit int) []string {
	var parts []string
	for {
		cut, line, word, n := len(body), 0, 0, 0
		for i, r := range body {
			if n == limit {
				cut = i
				if line > 0 {
					cut = line
				} else if word > 0 {
					cut = word
				}
				break
			}
			n++
			if n >= limit/2 {
				switch r {
				case '\n':
					line = i + 1
				case ' ', '\t':
					word = i + 1
				}
			}
		}
		parts = append(parts, body[:cut])
		if cut == len(body) {
			return parts
		}
		body = body[cut:]
	}
}

// Merge complete summaries in order. If two adjacent summaries cannot share
// a request, fail the task instead of silently dropping a segment.
func mergeCompactParts(parts []string, limit int, request func(string) (string, error)) (string, error) {
	for len(parts) > 1 {
		var next []string
		for len(parts) > 0 {
			n, size := 1, utf8.RuneCountInString(parts[0])
			for n < len(parts) {
				size += 2 + utf8.RuneCountInString(parts[n])
				if size > limit {
					break
				}
				n++
			}
			if n == 1 {
				if len(parts) > 1 {
					return "", compactlib.ErrTranscriptBudget
				}
				next = append(next, parts[0])
				break
			}
			text, err := request(compactlib.MergePrompt(strings.Join(parts[:n], "\n\n"), "LuckyAgent"))
			if err != nil {
				return "", err
			}
			next = append(next, text)
			parts = parts[n:]
		}
		parts = next
	}
	return parts[0], nil
}

// compactTranscriptLimit is the rune cap for one summarizer transcript.
func compactTranscriptLimit() int {
	if budget := compactTextOptions().TranscriptBudget; budget > 0 {
		return budget
	}
	return compactlib.TranscriptMaxRunes
}

// renderCompactTranscript renders messages without Transcript's own cap. When
// the join is over the cap, Transcript drops the oldest lines and the summary
// silently loses the start of the range. Callers measure this full rendering
// and split instead, then send it unchanged.
func renderCompactTranscript(messages []provider.Message) string {
	opts := compactTextOptions()
	opts.TranscriptBudget = math.MaxInt
	return compactlib.Transcript(toCompactMessages(messages), opts)
}

// chatCompactSummary sends one rendered transcript. body must already fit the
// transcript cap; it is not cut again here.
func (a *Agent) chatCompactSummary(ctx context.Context, body string, snap providerSnapshot, opts CompactSessionOptions) (string, error) {
	return a.chatCompactPrompt(ctx, compactlib.SegmentPrompt(body, "LuckyAgent"), snap, opts)
}

func (a *Agent) chatCompactPrompt(ctx context.Context, prompt string, snap providerSnapshot, opts CompactSessionOptions) (string, error) {
	if !snap.valid() {
		return "", fmt.Errorf("compact session: provider is not initialized")
	}
	response, err := a.callCompactProvider(ctx, []provider.Message{{Role: "system", Content: "Summarize the conversation. Output the required headings only."}, {Role: "user", Content: prompt}}, snap)
	if opts.observe != nil {
		opts.observe.noteCall(response)
	}
	if err != nil {
		return "", err
	}
	if response == nil || strings.TrimSpace(response.Content) == "" {
		return "", fmt.Errorf("compact session: empty summary")
	}
	text := strings.TrimSpace(response.Content)
	if !compactSummaryAccepted(text) {
		logger.Warn("compact summary missing headings, retrying once")
		retry, retryErr := a.callCompactProvider(ctx, []provider.Message{{Role: "user", Content: prompt + "\n\nThe previous summary missed a required heading. Repeat it with every heading present."}}, snap)
		if opts.observe != nil {
			opts.observe.noteCall(retry)
		}
		if retryErr != nil || retry == nil || !compactSummaryAccepted(retry.Content) {
			logger.Warn("compact summary kept invalid model output", "output", text)
			return "", fmt.Errorf("compact session: summary headings incomplete")
		}
		text = strings.TrimSpace(retry.Content)
	}
	emitCompactProgress(opts, CompactProgress{Phase: "progress", Message: "Summarizing conversation context…", Model: snap.model})
	return text, nil
}

func compactSummaryAccepted(summary string) bool {
	if compactlib.Validate(summary, nil).Valid {
		return true
	}
	return compactHeadingsPresent(summary)
}

func compactHeadingsPresent(summary string) bool {
	lower := strings.ToLower(summary)
	for _, heading := range []string{"current user goal", "completed work", "pending work", "key files and functions", "commands and test results", "user constraints", "uncertain facts"} {
		if !strings.Contains(lower, heading) {
			return false
		}
	}
	return true
}

func (a *Agent) generateMapReduceCompactSummaryObserved(ctx context.Context, messages []provider.Message, turnProvider providerSnapshot, opts CompactSessionOptions, observed *compactSummaryObservation) (string, string, error) {
	if len(messages) == 0 {
		return "", "", fmt.Errorf("compact session: no textual content to summarize")
	}
	snap := a.resolveCompactProvider(turnProvider)
	if !snap.valid() {
		return "", "", fmt.Errorf("compact session: provider is not initialized")
	}
	est := a.contextEst
	if est == nil {
		est = contextx.NewTokenEstimator(4096)
	}
	maxChunk, maxParallel := a.compactConfigLimits()
	input := toCompactMessages(messages)
	evidence, err := planCompactEvidence(ctx, input, est, maxChunk, requiredCompactIdentifiers(messages))
	if err != nil {
		return "", "", err
	}
	if evidence == nil {
		if ctx != nil && ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		emitCompactProgress(opts, CompactProgress{Phase: "progress", Message: "Using a local summary because the map inputs cannot preserve all required source evidence"})
		return generateLocalCompactSummary(messages, est), "local", nil
	}
	engine := compactlib.New(compactlib.Config{
		MaxChunkTokens: maxChunk, MaxParallel: maxParallel, Model: snap.model, AgentName: "LuckyAgent",
		Estimator: est, Text: compactTextOptions(), Logger: logger.GetLogger(),
		SummaryBudget: func(request compactlib.ChatRequest) time.Duration {
			prepared, _ := evidence.prepare(request)
			return compactSummaryBudgetForRunes(prepared.TranscriptRunes)
		},
		OnProgress: func(progress compactlib.Progress) { emitCompactProgress(opts, progress) },
		Chat: func(ctx context.Context, request compactlib.ChatRequest) (string, error) {
			request, ok := evidence.prepare(request)
			if !ok {
				return "", fmt.Errorf("compact request cannot carry the required source evidence within budget")
			}
			response, err := a.callCompactProvider(ctx, []provider.Message{{Role: "system", Content: request.SystemPrompt}, {Role: "user", Content: request.UserPrompt}}, snap)
			if observed != nil {
				observed.add(response)
			}
			if err != nil {
				return "", err
			}
			if response == nil {
				return "", nil
			}
			return response.Content, nil
		},
	})
	return engine.Generate(ctx, input)
}

const (
	compactSummaryBudgetMin = 45 * time.Second
	compactSummaryBudgetMax = 180 * time.Second
	// compactSummaryBudgetRunes is the transcript size that reaches the 180s cap.
	// Smaller transcripts stay at 45s. The scale is linear and does not look at
	// the model name.
	compactSummaryBudgetRunes = 48_000
)

// compactSummaryBudget maps one summarizer request onto 45s..180s.
// Zero and negative rune counts stay at the floor. The tools engine also
// treats a non-positive duration as 45s, so this host never sends one.
func compactSummaryBudgetForRunes(runes int) time.Duration {
	if runes <= 0 {
		return compactSummaryBudgetMin
	}
	if runes >= compactSummaryBudgetRunes {
		return compactSummaryBudgetMax
	}
	span := compactSummaryBudgetMax - compactSummaryBudgetMin
	extra := time.Duration(runes) * span / compactSummaryBudgetRunes
	return compactSummaryBudgetMin + extra
}
