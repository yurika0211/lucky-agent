package agent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const testWatchInterval = time.Second

var testWatchEpoch = time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

// settle polls until the watcher has had every chance to reload a content
// change: one poll to see it, one more to confirm it did not move.
func settle(w *skillWatcher, at time.Time) time.Time {
	w.poll(at)
	at = at.Add(testWatchInterval)
	w.poll(at)
	return at.Add(testWatchInterval)
}

// touch writes body and pins the mtime so a snapshot differs without sleeping.
func touch(t *testing.T, path, body string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func countingReload(a *Agent, reloads *atomic.Int32, errs *atomic.Int32) func() (int, error) {
	return func() (int, error) {
		reloads.Add(1)
		n, err := a.ReloadSkills()
		if err != nil {
			errs.Add(1)
		}
		return n, err
	}
}

func TestSkillDirSnapshotSeesSettledFile(t *testing.T) {
	dir := t.TempDir()
	before := skillDirSnapshot(dir)
	if !before.exists {
		t.Fatal("missing dir")
	}
	path := filepath.Join(dir, "demo", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("name: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	after := skillDirSnapshot(dir)
	if after == before || after.digest == "" {
		t.Fatalf("snapshot did not change: %#v", after)
	}
}

func TestSkillDirSnapshotFollowsSymlinkedRoot(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "skills")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	before := skillDirSnapshot(link)
	if !before.exists {
		t.Fatal("symlinked root reported missing")
	}
	touch(t, filepath.Join(target, "demo", "SKILL.md"), "# demo\n", testWatchEpoch)
	if after := skillDirSnapshot(link); after == before {
		t.Fatalf("edit behind a symlinked root was not seen: %q", after.digest)
	}
}

func TestSkillWatchKeepsPreviousGenerationWhenReloadFails(t *testing.T) {
	dir := t.TempDir()
	writeTestSkill(t, dir, "keep")
	a := &Agent{tools: tool.NewRegistry(), cfg: skillWatchConfig(t, dir)}
	defer a.Close()
	if _, err := a.LoadSkills(dir); err != nil {
		t.Fatal(err)
	}
	w := newSkillWatcher(a, testWatchInterval)
	var reloads, failures atomic.Int32
	w.reload = countingReload(a, &reloads, &failures)

	// Two tools with one name fail ValidateAll, after the directory parsed.
	touch(t, filepath.Join(dir, "keep", "SKILL.md"), "# keep\n\nDesc.\n\n## Tools\n\n- `do`: Do\n- `do`: Do again\n", testWatchEpoch)
	settle(w, testWatchEpoch)

	if reloads.Load() != 1 || failures.Load() != 1 {
		t.Fatalf("reloads=%d failures=%d, want one rejected reload", reloads.Load(), failures.Load())
	}
	if got := a.Skills(); len(got) != 1 || got[0].Name != "keep" {
		t.Fatalf("generation replaced: %#v", got)
	}
	if _, ok := a.Tools().Get("skill_keep_do"); !ok {
		t.Fatal("previous generation's tool was dropped")
	}
	// The rejected state is not retried until it changes again.
	settle(w, testWatchEpoch.Add(10*time.Second))
	if reloads.Load() != 1 {
		t.Fatalf("rejected state retried: reloads=%d", reloads.Load())
	}
}

func TestSkillWatchReloadsOnceAfterSettledSaves(t *testing.T) {
	dir := t.TempDir()
	writeTestSkill(t, dir, "keep")
	a := &Agent{tools: tool.NewRegistry(), cfg: skillWatchConfig(t, dir)}
	if _, err := a.LoadSkills(dir); err != nil {
		t.Fatal(err)
	}
	w := newSkillWatcher(a, testWatchInterval)
	var reloads atomic.Int32
	w.reload = func() (int, error) { reloads.Add(1); return 1, nil }
	path := filepath.Join(dir, "keep", "SKILL.md")

	now := testWatchEpoch
	for i := 0; i < 3; i++ {
		// A burst of saves: every poll sees a snapshot that moved again.
		touch(t, path, "# keep\n\nwave\n", testWatchEpoch.Add(time.Duration(i+1)*time.Minute))
		w.poll(now)
		now = now.Add(testWatchInterval)
		if reloads.Load() != 0 {
			t.Fatalf("reloaded mid-burst after save %d", i)
		}
	}
	// now is one interval after the last save was first seen. Half an interval
	// earlier is too soon; at the interval the unchanged snapshot is settled.
	w.poll(now.Add(-testWatchInterval / 2))
	if reloads.Load() != 0 {
		t.Fatalf("reloaded before the interval passed")
	}
	w.poll(now)
	w.poll(now.Add(testWatchInterval))
	w.poll(now.Add(2 * testWatchInterval))
	if got := reloads.Load(); got != 1 {
		t.Fatalf("reloads=%d, want 1", got)
	}
}

func TestSkillWatchSeesEditAfterBaseline(t *testing.T) {
	dir := t.TempDir()
	writeTestSkill(t, dir, "alpha")
	a := &Agent{tools: tool.NewRegistry(), cfg: skillWatchConfig(t, dir)}
	if _, err := a.LoadSkills(dir); err != nil {
		t.Fatal(err)
	}
	// The edit lands after the watcher is created and before its first poll.
	w := newSkillWatcher(a, testWatchInterval)
	var reloads atomic.Int32
	w.reload = func() (int, error) { reloads.Add(1); return a.ReloadSkills() }
	if err := os.RemoveAll(filepath.Join(dir, "alpha")); err != nil {
		t.Fatal(err)
	}
	writeTestSkill(t, dir, "beta")

	settle(w, testWatchEpoch)
	if reloads.Load() != 1 {
		t.Fatalf("reloads=%d, want 1: the edit before the first tick was absorbed into the baseline", reloads.Load())
	}
	if _, ok := a.Tools().Get("skill_beta_do"); !ok {
		t.Fatal("skill_beta_do not loaded")
	}
}

func TestSkillWatchClearsRenamedTool(t *testing.T) {
	dir := t.TempDir()
	writeTestSkill(t, dir, "alpha")
	a := &Agent{tools: tool.NewRegistry(), cfg: skillWatchConfig(t, dir)}
	if _, err := a.LoadSkills(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Tools().Get("skill_alpha_do"); !ok {
		t.Fatal("skill_alpha_do missing")
	}
	w := newSkillWatcher(a, testWatchInterval)
	if err := os.RemoveAll(filepath.Join(dir, "alpha")); err != nil {
		t.Fatal(err)
	}
	writeTestSkill(t, dir, "beta")
	settle(w, testWatchEpoch)
	_, old := a.Tools().Get("skill_alpha_do")
	_, next := a.Tools().Get("skill_beta_do")
	if old || !next {
		t.Fatalf("rename not applied: old=%v next=%v", old, next)
	}
}

func TestSkillWatchFollowsChangedSkillsDir(t *testing.T) {
	root := t.TempDir()
	dirA, dirB := filepath.Join(root, "a"), filepath.Join(root, "b")
	writeTestSkill(t, dirA, "alpha")
	writeTestSkill(t, dirB, "beta")
	cfg := skillWatchConfig(t, dirA)
	a := &Agent{tools: tool.NewRegistry(), cfg: cfg}
	if _, err := a.LoadSkills(dirA); err != nil {
		t.Fatal(err)
	}
	w := newSkillWatcher(a, testWatchInterval)

	next := *cfg.Get()
	next.Skills.Dir = dirB
	if err := cfg.Replace(&next); err != nil {
		t.Fatal(err)
	}
	// A moved skills.dir reloads on the next poll, with no settle delay.
	w.poll(testWatchEpoch)
	if got := a.SkillsDir(); got != dirB {
		t.Fatalf("loaded %q, want %q", got, dirB)
	}
	if _, ok := a.Tools().Get("skill_alpha_do"); ok {
		t.Fatal("old directory's tool survived the move")
	}
	if _, ok := a.Tools().Get("skill_beta_do"); !ok {
		t.Fatal("new directory's tool missing")
	}
	// The watcher now fingerprints B: an edit there reloads.
	var reloads atomic.Int32
	w.reload = func() (int, error) { reloads.Add(1); return a.ReloadSkills() }
	touch(t, filepath.Join(dirB, "beta", "SKILL.md"), "# beta\n\nDesc.\n\n## Tools\n\n- `do`: Do\n- `more`: More\n", testWatchEpoch)
	settle(w, testWatchEpoch.Add(time.Minute))
	if reloads.Load() != 1 {
		t.Fatalf("edit in the new directory: reloads=%d, want 1", reloads.Load())
	}
	if _, ok := a.Tools().Get("skill_beta_more"); !ok {
		t.Fatal("edit in the new directory not loaded")
	}
}

func TestReloadSkillsKeepsExplicitDirUntilConfigMoves(t *testing.T) {
	root := t.TempDir()
	dirCfg, dirExplicit, dirNext := filepath.Join(root, "cfg"), filepath.Join(root, "explicit"), filepath.Join(root, "next")
	writeTestSkill(t, dirCfg, "cfgskill")
	writeTestSkill(t, dirExplicit, "explicit")
	writeTestSkill(t, dirNext, "next")
	cfg := skillWatchConfig(t, dirCfg)
	a := &Agent{tools: tool.NewRegistry(), cfg: cfg}
	if _, err := a.LoadSkills(dirExplicit); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ReloadSkills(); err != nil {
		t.Fatal(err)
	}
	if a.SkillsDir() != dirExplicit {
		t.Fatalf("a path loaded by hand was abandoned: %q", a.SkillsDir())
	}
	moved := *cfg.Get()
	moved.Skills.Dir = dirNext
	if err := cfg.Replace(&moved); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ReloadSkills(); err != nil {
		t.Fatal(err)
	}
	if a.SkillsDir() != dirNext {
		t.Fatalf("ReloadSkills loaded %q after skills.dir moved to %q", a.SkillsDir(), dirNext)
	}
}

func TestSkillWatchReloadsEditedSoulWithoutConfigChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SOUL.md")
	touch(t, path, "first persona", testWatchEpoch)
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	next := *cfg.Get()
	next.SoulPath = path
	if err := cfg.Replace(&next); err != nil {
		t.Fatal(err)
	}
	a := &Agent{tools: tool.NewRegistry(), cfg: cfg}
	w := newSkillWatcher(a, testWatchInterval)
	if got := soulContent(a.Soul()); got != "first persona" {
		t.Fatalf("baseline soul=%q", got)
	}
	touch(t, path, "second persona", testWatchEpoch.Add(time.Minute))
	w.poll(testWatchEpoch)
	if got := soulContent(a.Soul()); got != "second persona" {
		t.Fatalf("soul=%q after editing only SOUL.md", got)
	}
}

func TestSkillWatchIsOwnedByAgentClose(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{tools: tool.NewRegistry(), cfg: skillWatchConfig(t, dir)}
	w := a.startSkillWatcher(time.Millisecond)
	if w == nil {
		t.Fatal("watcher not started")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.done:
	default:
		t.Fatal("poll goroutine survived Close")
	}
	if again := a.startSkillWatcher(time.Millisecond); again != nil {
		t.Fatal("watcher started on a closed Agent")
	}
}

func TestSkillWatchStopIsIdempotentAndWaitsForReload(t *testing.T) {
	root := t.TempDir()
	dirA, dirB := filepath.Join(root, "a"), filepath.Join(root, "b")
	writeTestSkill(t, dirA, "alpha")
	writeTestSkill(t, dirB, "beta")
	cfg := skillWatchConfig(t, dirA)
	a := &Agent{tools: tool.NewRegistry(), cfg: cfg}
	defer a.Close()
	if _, err := a.LoadSkills(dirA); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	w := newSkillWatcher(a, time.Millisecond)
	w.reload = func() (int, error) {
		close(entered)
		<-release
		return 0, errors.New("stub")
	}
	go w.run()

	moved := *cfg.Get()
	moved.Skills.Dir = dirB
	if err := cfg.Replace(&moved); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("reload never started")
	}
	var stopped sync.WaitGroup
	returned := make(chan struct{}, 4)
	for i := 0; i < 4; i++ {
		stopped.Add(1)
		go func() { defer stopped.Done(); w.stop(); returned <- struct{}{} }()
	}
	select {
	case <-returned:
		t.Fatal("stop returned while a reload was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	stopped.Wait()
	w.stop() // a further call after shutdown must not panic or block
}

func TestInFlightSkillCallKeepsHandlerCapturedBeforeReload(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	writeTestSkill(t, dirA, "alpha")
	writeTestSkill(t, dirB, "beta")
	a := &Agent{tools: tool.NewRegistry()}
	if _, err := a.LoadSkills(dirA); err != nil {
		t.Fatal(err)
	}
	handler, ok := a.Tools().Get("skill_alpha_do")
	if !ok || handler.Handler == nil {
		t.Fatal("handler missing")
	}
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(started)
		<-release
		_, _ = handler.Handler(nil)
		close(done)
	}()
	<-started
	if _, err := a.LoadSkills(dirB); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Tools().Get("skill_alpha_do"); ok {
		t.Fatal("old tool still registered")
	}
	close(release)
	<-done
}

func skillWatchConfig(t *testing.T, dir string) *config.Manager {
	t.Helper()
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	next := *cfg.Get()
	next.Skills.Dir = dir
	if err := cfg.Replace(&next); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSkillWatchReloadsRetargetedReleaseDirectory(t *testing.T) {
	root := t.TempDir()
	for _, release := range []string{"alpha", "bravo"} {
		dir := filepath.Join(root, release)
		skill := filepath.Join(dir, "demo")
		// Reproducible releases preserve timestamps and file sizes even
		// when the new manifest replaces a tool with an equal-length name.
		touch(t, filepath.Join(skill, "SKILL.md"), "# demo\n\nSample.\n\n## Tools\n\n- `"+release+"`: Sample\n", testWatchEpoch)
		for _, path := range []string{skill, dir} {
			if err := os.Chtimes(path, testWatchEpoch, testWatchEpoch); err != nil {
				t.Fatal(err)
			}
		}
	}
	link := filepath.Join(root, "current")
	if err := os.Symlink(filepath.Join(root, "alpha"), link); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	a := &Agent{tools: tool.NewRegistry(), cfg: skillWatchConfig(t, link)}
	if _, err := a.LoadSkills(link); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Tools().Get("skill_demo_alpha"); !ok {
		t.Fatal("original tool not registered")
	}
	stop := a.StartSkillWatch(10 * time.Millisecond)
	defer stop()
	for _, change := range []struct{ from, to string }{{"alpha", "bravo"}, {"bravo", "alpha"}} {
		next := filepath.Join(root, "next")
		if err := os.Symlink(filepath.Join(root, change.to), next); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, link); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("atomic directory symlink replacement unavailable: %v", err)
			}
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			_, oldTool := a.Tools().Get("skill_demo_" + change.from)
			_, newTool := a.Tools().Get("skill_demo_" + change.to)
			if newTool && !oldTool {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("switch %s to %s: old tool registered=%t, new tool registered=%t", change.from, change.to, oldTool, newTool)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}
