package agent

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
)

const defaultSkillWatchDebounce = 2 * time.Second

// skillSnapshot is the directory fingerprint used to ignore unchanged polls
// and half-written saves that have not settled.
type skillSnapshot struct {
	root   string
	exists bool
	digest string
}

// skillDirSnapshot fingerprints dir by relative path, mtime and size. A
// symlinked root is resolved first because filepath.Walk does not follow it.
// Retain the target path so switching between releases with matching file
// metadata invalidates the previous snapshot.
func skillDirSnapshot(dir string) skillSnapshot {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return skillSnapshot{}
	}
	var parts []string
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return nil
		}
		parts = append(parts, rel+"|"+info.ModTime().UTC().Format(time.RFC3339Nano)+"|"+strconv.FormatInt(info.Size(), 10))
		return nil
	})
	sort.Strings(parts)
	return skillSnapshot{root: dir, exists: true, digest: strings.Join(parts, "\n")}
}

func skillAutoEnableKey(a *Agent) string {
	if a == nil || a.cfg == nil || a.cfg.Get() == nil || a.cfg.Get().Skills.AutoEnable == nil {
		return "default"
	}
	if *a.cfg.Get().Skills.AutoEnable {
		return "on"
	}
	return "off"
}

// skillWatchState is everything whose change warrants a reload: the directory
// ReloadSkills would load, the auto-enable switch, and the directory contents.
type skillWatchState struct {
	dir  string
	auto string
	snap skillSnapshot
}

// skillWatcher polls the skills directory and the soul file. Its goroutine is
// owned by the Agent: Agent.Close stops it through a release hook.
type skillWatcher struct {
	a        *Agent
	interval time.Duration
	// reload replaces ReloadSkills; tests inject it to count reloads.
	reload func() (int, error)

	// Poll state. Only poll touches it, from the goroutine or from a test
	// that never started one.
	last       skillWatchState
	pending    skillWatchState
	hasPending bool
	deadline   time.Time

	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// newSkillWatcher takes the baseline synchronously, so an edit made after it
// returns is seen by the first poll instead of becoming the baseline itself.
func newSkillWatcher(a *Agent, interval time.Duration) *skillWatcher {
	if interval <= 0 {
		interval = defaultSkillWatchDebounce
	}
	w := &skillWatcher{
		a:        a,
		interval: interval,
		reload:   a.ReloadSkills,
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
	w.syncSoul()
	w.last = w.observe()
	return w
}

func (w *skillWatcher) observe() skillWatchState {
	dir := w.a.skillsReloadDir()
	if dir == "" {
		return skillWatchState{}
	}
	return skillWatchState{dir: dir, auto: skillAutoEnableKey(w.a), snap: skillDirSnapshot(dir)}
}

// syncSoul re-reads the soul file when its mtime or size moved. It is a stat
// on every poll and a read only on change.
func (w *skillWatcher) syncSoul() {
	if w.a.cfg != nil {
		w.a.reloadSoul(w.a.cfg.Get())
	}
}

// poll is one tick. now is passed in so tests drive the debounce without
// sleeping. A content change reloads on the first poll that sees the same
// snapshot as the previous one at least interval later; a change of directory
// or auto-enable reloads at once. A rejected reload keeps the previous
// generation and is not retried until the state changes again.
func (w *skillWatcher) poll(now time.Time) {
	w.syncSoul()
	cur := w.observe()
	if cur.dir == "" || cur == w.last {
		w.hasPending = false
		return
	}
	if cur.dir == w.last.dir && cur.auto == w.last.auto {
		if !w.hasPending || cur != w.pending {
			w.pending, w.hasPending, w.deadline = cur, true, now.Add(w.interval)
			return
		}
		if now.Before(w.deadline) {
			return
		}
	}
	w.hasPending = false
	w.last = cur
	if _, err := w.reload(); err != nil {
		logger.Warn("skill reload rejected; keeping previous generation", "dir", cur.dir, "error", err)
		return
	}
	logger.Info("skills reloaded", "dir", cur.dir)
}

func (w *skillWatcher) run() {
	defer close(w.done)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stopCh:
			return
		case now := <-ticker.C:
			w.poll(now)
		}
	}
}

// stop ends the poll and waits for the goroutine, including a reload that is
// already running. It is safe to call concurrently and more than once.
func (w *skillWatcher) stop() {
	w.stopOnce.Do(func() { close(w.stopCh) })
	<-w.done
}

// skillsReloadDir is the directory ReloadSkills loads.
func (a *Agent) skillsReloadDir() string {
	a.skillMu.RLock()
	dir, loadedCfg := a.skillsDir, a.skillsCfgDir
	a.skillMu.RUnlock()
	if configured := resolveSkillsDir(a.cfg); dir == "" || configured != loadedCfg {
		return configured
	}
	return dir
}

// StartSkillWatch polls the skills directory and the soul file (soul_path).
// A settled skills change reloads through ReloadSkills; a failed reload keeps
// the previous generation and logs the error. A soul file whose mtime or size
// changed is re-read for subsequent turns. The baseline is taken before this
// returns. The Agent owns the poll: Close stops it, and the returned function
// stops it earlier. Both wait for a reload in flight and may be called
// repeatedly.
func (a *Agent) StartSkillWatch(interval time.Duration) func() {
	if w := a.startSkillWatcher(interval); w != nil {
		return w.stop
	}
	return func() {}
}

// startSkillWatcher returns nil for a nil or already closed Agent.
func (a *Agent) startSkillWatcher(interval time.Duration) *skillWatcher {
	if a == nil {
		return nil
	}
	a.ensureLifecycle()
	if a.lifecycle.State() != LifecycleRunning {
		return nil
	}
	w := newSkillWatcher(a, interval)
	a.resources.AddReleaseHook(func() error {
		w.stop()
		return nil
	})
	go w.run()
	return w
}
