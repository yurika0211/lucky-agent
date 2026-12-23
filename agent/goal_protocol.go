package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

// GoalFileStatus describes whether a session's goal files are usable.
type GoalFileStatus string

const (
	GoalStatusReady   GoalFileStatus = "ready"
	GoalStatusMissing GoalFileStatus = "missing"
	GoalStatusInvalid GoalFileStatus = "invalid"
)

// GoalProtocolConfig enables the built-in goal protocol. It is opt-in so
// ordinary chat sessions are never forced to declare a goal.
type GoalProtocolConfig struct {
	Enabled      bool
	WorkspaceDir string
	Target       string
}

// GoalSnapshot is the runtime-owned view of one goal directory. It is read
// fresh from disk on every turn; contents are never cached across turns.
type GoalSnapshot struct {
	Status         GoalFileStatus
	Target         string
	WorkspaceDir   string
	GoalPath       string // slash-separated path relative to WorkspaceDir
	CurrentPath    string
	GoalContent    string
	CurrentContent string
	GoalHash       string
	CurrentHash    string
	Issues         []string
	LoadedAt       time.Time
}

const (
	goalHeaderMarker   = "【目标｜系统生成】"
	goalContextMarker  = "[runtime:goal-snapshot]"
	goalSetupMarker    = "【目标初始化】"
	goalSetupCtxMarker = "[runtime:goal-setup-turn]"
	goalProtocolGuide  = "以下目标由 runtime 在本轮从磁盘读取并注入，直接依据它们作答；" +
		"目标抬头由系统负责展示，不要在回复中重复抄写。"
)

var (
	// ErrGoalConfirmationRequired rejects overall-goal changes without an
	// explicit user confirmation.
	ErrGoalConfirmationRequired = errors.New("goal: 修改整体目标需要用户明确确认")
	// ErrGoalInvalidTarget rejects target names that could escape .note.
	ErrGoalInvalidTarget = errors.New("goal: 目标简称不合法")
	// ErrGoalEmptyContent rejects empty goal writes.
	ErrGoalEmptyContent = errors.New("goal: 目标内容不能为空")
)

// SetGoalProtocol changes the goal protocol configuration for subsequent turns.
func (a *Agent) SetGoalProtocol(cfg GoalProtocolConfig) {
	if a == nil {
		return
	}
	cfg.WorkspaceDir = strings.TrimSpace(cfg.WorkspaceDir)
	cfg.Target = strings.TrimSpace(cfg.Target)
	a.goalMu.Lock()
	a.goalCfg = cfg
	a.goalMu.Unlock()
}

// GoalProtocol returns the current goal protocol configuration.
func (a *Agent) GoalProtocol() GoalProtocolConfig {
	if a == nil {
		return GoalProtocolConfig{}
	}
	a.goalMu.RLock()
	defer a.goalMu.RUnlock()
	return a.goalCfg
}

// ResolveGoalSnapshot reads the snapshot for one session. The second result is
// false when the goal protocol is not enabled for this agent.
func (a *Agent) ResolveGoalSnapshot(sess *session.Session) (GoalSnapshot, bool) {
	cfg := a.GoalProtocol()
	if !cfg.Enabled {
		// Opt-in via environment for deployments that cannot edit config yet.
		if v := strings.TrimSpace(os.Getenv("LUCKYAGENT_GOAL_PROTOCOL")); v == "1" || strings.EqualFold(v, "true") {
			cfg.Enabled = true
			if cfg.WorkspaceDir == "" {
				cfg.WorkspaceDir = strings.TrimSpace(os.Getenv("LUCKYAGENT_GOAL_WORKSPACE"))
			}
			if cfg.Target == "" {
				cfg.Target = strings.TrimSpace(os.Getenv("LUCKYAGENT_GOAL_TARGET"))
			}
		}
	}
	if !cfg.Enabled {
		return GoalSnapshot{}, false
	}
	ws := strings.TrimSpace(cfg.WorkspaceDir)
	if ws == "" && sess != nil {
		ws = strings.TrimSpace(sess.GetCwd())
	}
	if ws == "" {
		return GoalSnapshot{
			Status:      GoalStatusMissing,
			Issues:      []string{"尚未指定工作目录"},
			LoadedAt:    time.Now().UTC(),
			GoalPath:    "",
			CurrentPath: "",
		}, true
	}
	target := strings.TrimSpace(cfg.Target)
	if target == "" {
		target = discoverGoalTarget(ws)
	}
	snap := LoadGoalSnapshot(ws, target)
	return snap, true
}

// LoadGoalSnapshot reads .note/goal-<target>/goal.md and current.md.
func LoadGoalSnapshot(workspaceDir, target string) GoalSnapshot {
	now := time.Now().UTC()
	ws := strings.TrimSpace(workspaceDir)
	target = strings.TrimSpace(target)
	snap := GoalSnapshot{
		Status:       GoalStatusMissing,
		Target:       target,
		WorkspaceDir: ws,
		LoadedAt:     now,
	}
	if ws == "" {
		snap.Issues = append(snap.Issues, "工作目录为空")
		return snap
	}
	if target == "" {
		snap.Issues = append(snap.Issues, "尚未确认目标简称")
		return snap
	}
	relDir := ".note/goal-" + target
	snap.GoalPath = relDir + "/goal.md"
	snap.CurrentPath = relDir + "/current.md"
	if !validGoalTarget(target) {
		snap.Status = GoalStatusInvalid
		snap.Issues = append(snap.Issues, "目标简称非法: "+target)
		return snap
	}
	dir := filepath.Join(ws, ".note", "goal-"+target)
	goalContent, goalOK, goalIssue := readGoalFile(filepath.Join(dir, "goal.md"), "goal.md")
	currentContent, currentOK, currentIssue := readGoalFile(filepath.Join(dir, "current.md"), "current.md")
	if goalIssue != "" {
		snap.Issues = append(snap.Issues, goalIssue)
	}
	if currentIssue != "" {
		snap.Issues = append(snap.Issues, currentIssue)
	}
	if !goalOK || !currentOK {
		if len(snap.Issues) > 0 && !(goalIssue == "" && currentIssue == "") {
			// Distinguish damaged from simply absent: only a damaged file
			// makes the snapshot invalid.
			if isInvalidGoalIssue(goalIssue) || isInvalidGoalIssue(currentIssue) {
				snap.Status = GoalStatusInvalid
				return snap
			}
		}
		snap.Status = GoalStatusMissing
		return snap
	}
	snap.Status = GoalStatusReady
	snap.GoalContent = goalContent
	snap.CurrentContent = currentContent
	snap.GoalHash = hashGoalContent(goalContent)
	snap.CurrentHash = hashGoalContent(currentContent)
	return snap
}

func readGoalFile(path, name string) (content string, ok bool, issue string) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, name + " 缺失"
		}
		return "", false, "无法读取 " + name + ": " + err.Error()
	}
	if !utf8.Valid(data) {
		return "", false, name + " 损坏: 不是有效的 UTF-8 文本"
	}
	content = string(data)
	if strings.TrimSpace(content) == "" {
		return "", false, name + " 损坏: 内容为空"
	}
	return content, true, ""
}

func isInvalidGoalIssue(issue string) bool {
	return strings.Contains(issue, "损坏") || strings.Contains(issue, "无法读取")
}

func validGoalTarget(target string) bool {
	if target == "" || utf8.RuneCountInString(target) > 64 {
		return false
	}
	if strings.ContainsAny(target, `/\`) || strings.Contains(target, "..") {
		return false
	}
	for _, r := range target {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func hashGoalContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func discoverGoalTarget(workspaceDir string) string {
	entries, err := os.ReadDir(filepath.Join(workspaceDir, ".note"))
	if err != nil {
		return ""
	}
	var found []string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "goal-") {
			continue
		}
		target := strings.TrimPrefix(entry.Name(), "goal-")
		if validGoalTarget(target) {
			found = append(found, target)
		}
	}
	if len(found) != 1 {
		return ""
	}
	sort.Strings(found)
	return found[0]
}

// RenderGoalHeader returns the runtime-owned header shown before every final
// answer. Empty when the snapshot is not ready.
func RenderGoalHeader(snap GoalSnapshot) string {
	if snap.Status != GoalStatusReady {
		return ""
	}
	var b strings.Builder
	b.WriteString(goalHeaderMarker)
	b.WriteString("\n整体目标（")
	b.WriteString(snap.GoalPath)
	b.WriteString("）：\n")
	b.WriteString(strings.TrimSpace(snap.GoalContent))
	b.WriteString("\n本轮目标（")
	b.WriteString(snap.CurrentPath)
	b.WriteString("）：\n")
	b.WriteString(strings.TrimSpace(snap.CurrentContent))
	return b.String()
}

// ApplyGoalHeader prepends the runtime header unless the model already wrote
// an equivalent header itself.
func ApplyGoalHeader(response string, snap GoalSnapshot) string {
	header := RenderGoalHeader(snap)
	if header == "" {
		return response
	}
	if strings.Contains(response, goalHeaderMarker) {
		return response
	}
	if snap.GoalPath != "" && snap.CurrentPath != "" &&
		strings.Contains(response, "整体目标") && strings.Contains(response, "本轮目标") &&
		strings.Contains(response, snap.GoalPath) && strings.Contains(response, snap.CurrentPath) {
		return response
	}
	return ApplyGoalHeaderText(response, header)
}

// ApplyGoalHeaderText prepends a header that was already rendered for this
// turn. Used by streaming finalizers that only carry the rendered string.
func ApplyGoalHeaderText(response, header string) string {
	header = strings.TrimSpace(header)
	if header == "" || strings.Contains(response, goalHeaderMarker) {
		return response
	}
	trimmed := strings.TrimSpace(response)
	if trimmed == "" {
		return header
	}
	return header + "\n\n" + trimmed
}

// RenderGoalContext returns the protected system block injected each turn.
func RenderGoalContext(snap GoalSnapshot) string {
	if snap.Status != GoalStatusReady {
		return ""
	}
	var b strings.Builder
	b.WriteString(goalContextMarker)
	b.WriteString("\n")
	b.WriteString(goalProtocolGuide)
	b.WriteString("\n整体目标（")
	b.WriteString(snap.GoalPath)
	b.WriteString("）：\n")
	b.WriteString(strings.TrimSpace(snap.GoalContent))
	b.WriteString("\n本轮目标（")
	b.WriteString(snap.CurrentPath)
	b.WriteString("）：\n")
	b.WriteString(strings.TrimSpace(snap.CurrentContent))
	return b.String()
}

// GoalSetupPrompt forces a first-run setup turn when no goal exists yet.
func GoalSetupPrompt(snap GoalSnapshot) string {
	var b strings.Builder
	b.WriteString(goalSetupMarker + "\n")
	b.WriteString("当前任务会话还没有可用的目标文件，这一轮先不处理具体任务。请确认：\n")
	b.WriteString("1. 整体目标是什么（写入 goal.md，确认后不会再擅自改动）\n")
	if snap.Target == "" {
		b.WriteString("2. 本次任务的目标简称是什么（用于 .note/goal-{简称}/ 目录）\n")
	} else {
		fmt.Fprintf(&b, "2. 目标简称确认为 `%s` 吗（目录 .note/goal-%s/）\n", snap.Target, snap.Target)
	}
	b.WriteString("确认后我会创建或补齐 goal.md 与 current.md，再开始处理本轮任务。")
	return b.String()
}

// GoalInvalidPrompt reports damaged goal files without overwriting them.
func GoalInvalidPrompt(snap GoalSnapshot) string {
	var b strings.Builder
	b.WriteString("【目标文件异常】\n")
	b.WriteString("目标文件存在但不可用，已停止本轮任务，没有覆盖或修改任何目标文件：\n")
	for _, issue := range snap.Issues {
		b.WriteString("- ")
		b.WriteString(issue)
		b.WriteString("\n")
	}
	if snap.GoalPath != "" {
		b.WriteString("请修复或确认以下文件后重试：\n- ")
		b.WriteString(snap.GoalPath)
		b.WriteString("\n- ")
		b.WriteString(snap.CurrentPath)
	}
	return b.String()
}

type goalSnapshotCtxKey struct{}
type goalSetupTurnCtxKey struct{}

func withGoalSetupTurn(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, goalSetupTurnCtxKey{}, true)
}

func isGoalSetupTurn(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(goalSetupTurnCtxKey{}).(bool)
	return v
}

// isGoalSetupConfirmationTurn reports whether the previous assistant message
// was the runtime setup prompt, so the next user reply may drive goal_setup.
func isGoalSetupConfirmationTurn(sess *session.Session) bool {
	if sess == nil {
		return false
	}
	last := sess.LastMessage()
	return last != nil && last.Role == "assistant" && strings.Contains(last.Content, goalSetupMarker)
}

func goalSetupToolInstruction() string {
	return goalSetupCtxMarker + "\n目标尚未初始化：这是用户对目标初始化提示的确认回合。\n" +
		"请从用户最新消息中确认整体目标与目标简称，然后调用 `goal_setup` 工具创建 goal.md 与 current.md；" +
		"创建成功前不要开始处理具体任务。若用户信息不足，只追问缺失项，不要猜测或虚构目标。"
}

func withGoalSnapshot(ctx context.Context, snap GoalSnapshot) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, goalSnapshotCtxKey{}, snap)
}

func goalSnapshotFromContext(ctx context.Context) (GoalSnapshot, bool) {
	if ctx == nil {
		return GoalSnapshot{}, false
	}
	snap, ok := ctx.Value(goalSnapshotCtxKey{}).(GoalSnapshot)
	return snap, ok
}

// injectProtectedGoalContext appends the goal block after history/evidence and
// immediately before the current user message. It is a separate message so the
// system prompt budget cannot truncate it and the stable prefix stays intact.
func injectProtectedGoalContext(ctx context.Context, messages []provider.Message) []provider.Message {
	snap, ok := goalSnapshotFromContext(ctx)
	if !ok {
		return messages
	}
	marker := goalContextMarker
	block := ""
	switch {
	case snap.Status == GoalStatusReady:
		block = RenderGoalContext(snap)
	case snap.Status == GoalStatusMissing && isGoalSetupTurn(ctx):
		marker = goalSetupCtxMarker
		block = goalSetupToolInstruction()
	default:
		return messages
	}
	if block == "" {
		return messages
	}
	for _, msg := range messages {
		if msg.Role == "system" && strings.Contains(msg.Content, marker) {
			return messages
		}
	}
	idx := len(messages)
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			idx = i
			break
		}
	}
	out := make([]provider.Message, 0, len(messages)+1)
	out = append(out, messages[:idx]...)
	out = append(out, provider.Message{Role: "system", Content: block})
	out = append(out, messages[idx:]...)
	return out
}

// blockGoalTurn records the synthesized setup/error answer without calling the
// model, so a missing or damaged goal can never fall through to normal work.
func (a *Agent) blockGoalTurn(sess *session.Session, input UserTurnInput, snap GoalSnapshot) (string, error) {
	response := GoalSetupPrompt(snap)
	if snap.Status == GoalStatusInvalid {
		response = GoalInvalidPrompt(snap)
	}
	if sess != nil {
		if err := sess.AddProviderMessageWithError(input.Message); err != nil {
			return "", sessionError(err)
		}
		if err := sess.AddProviderMessageWithError(provider.Message{Role: "assistant", Content: response}); err != nil {
			return "", sessionError(err)
		}
		if err := a.saveSession(sess); err != nil {
			return "", sessionError(err)
		}
	}
	return response, nil
}

// InitializeGoal creates goal.md and current.md for a session that has no
// usable goal files yet. Existing or damaged files are never overwritten.
func InitializeGoal(workspaceDir, target, goal, current string) error {
	ws := strings.TrimSpace(workspaceDir)
	target = strings.TrimSpace(target)
	if ws == "" {
		return errors.New("goal: 工作目录为空")
	}
	if !validGoalTarget(target) {
		return ErrGoalInvalidTarget
	}
	if strings.TrimSpace(goal) == "" || strings.TrimSpace(current) == "" ||
		!utf8.ValidString(goal) || !utf8.ValidString(current) {
		return ErrGoalEmptyContent
	}
	dir := filepath.Join(ws, ".note", "goal-"+target)
	lock := goalDirLock(dir)
	lock.Lock()
	defer lock.Unlock()
	goalPath := filepath.Join(dir, "goal.md")
	currentPath := filepath.Join(dir, "current.md")
	for _, path := range []string{goalPath, currentPath} {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("goal: %s 已存在，拒绝覆盖", filepath.Base(path))
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	createdGoal := false
	if err := atomicWriteFile(goalPath, []byte(goal), 0o644); err != nil {
		return err
	}
	createdGoal = true
	if err := atomicWriteFile(currentPath, []byte(current), 0o644); err != nil {
		if createdGoal {
			_ = os.Remove(goalPath)
		}
		return err
	}
	return nil
}

var goalFileLocks sync.Map // absolute goal dir -> *sync.Mutex

func goalDirLock(dir string) *sync.Mutex {
	lock, _ := goalFileLocks.LoadOrStore(dir, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// UpdateCurrentGoal backs up current.md to current-{timestamp}.md and then
// atomically replaces it. A colliding backup name gets a numeric suffix.
func UpdateCurrentGoal(workspaceDir, target, content string, now time.Time) (string, error) {
	return writeGoalFileAtomic(workspaceDir, target, "current.md", "current", content, now)
}

// UpdateOverallGoal changes goal.md only when confirmed is true.
func UpdateOverallGoal(workspaceDir, target, content string, confirmed bool, now time.Time) (string, error) {
	if !confirmed {
		return "", ErrGoalConfirmationRequired
	}
	return writeGoalFileAtomic(workspaceDir, target, "goal.md", "goal", content, now)
}

func writeGoalFileAtomic(workspaceDir, target, fileName, backupPrefix, content string, now time.Time) (string, error) {
	ws := strings.TrimSpace(workspaceDir)
	target = strings.TrimSpace(target)
	if ws == "" {
		return "", errors.New("goal: 工作目录为空")
	}
	if !validGoalTarget(target) {
		return "", ErrGoalInvalidTarget
	}
	if strings.TrimSpace(content) == "" || !utf8.ValidString(content) {
		return "", ErrGoalEmptyContent
	}
	if now.IsZero() {
		now = time.Now()
	}
	dir := filepath.Join(ws, ".note", "goal-"+target)
	lock := goalDirLock(dir)
	lock.Lock()
	defer lock.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, fileName)
	backupPath := ""
	if existing, err := os.ReadFile(dest); err == nil {
		if !utf8.Valid(existing) {
			return "", fmt.Errorf("goal: %s 已损坏，拒绝覆盖", fileName)
		}
		backupPath, err = writeGoalBackup(dir, backupPrefix, now, existing)
		if err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := atomicWriteFile(dest, []byte(content), 0o644); err != nil {
		return backupPath, err
	}
	if backupPath != "" {
		if rel, err := filepath.Rel(ws, backupPath); err == nil {
			backupPath = filepath.ToSlash(rel)
		}
	}
	return backupPath, nil
}

func writeGoalBackup(dir, prefix string, now time.Time, data []byte) (string, error) {
	stamp := now.Format("20060102-150405")
	for i := 1; i < 100000; i++ {
		name := fmt.Sprintf("%s-%s.md", prefix, stamp)
		if i > 1 {
			name = fmt.Sprintf("%s-%s-%d.md", prefix, stamp, i)
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return "", err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return "", err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(path)
			return "", err
		}
		return path, nil
	}
	return "", errors.New("goal: 无法生成不冲突的备份文件名")
}

func atomicWriteFile(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, ".goal-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	return os.Rename(tmpName, dest)
}
