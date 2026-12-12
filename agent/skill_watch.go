package agent

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
)

const defaultSkillWatchDebounce = 2 * time.Second

// skillSnapshot is the directory fingerprint used to ignore unchanged polls
// and half-written saves that have not settled.
type skillSnapshot struct {
	exists bool
	digest string
}

func skillDirSnapshot(dir string) skillSnapshot {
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
		parts = append(parts, rel+"|"+info.ModTime().UTC().Format(time.RFC3339Nano)+"|"+itoa64(info.Size()))
		return nil
	})
	sort.Strings(parts)
	return skillSnapshot{exists: true, digest: joinLines(parts)}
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

func itoa64(n int64) string {
	return strconv.FormatInt(n, 10)
}

func joinLines(parts []string) string {
	out := ""
	for i, part := range parts {
		if i > 0 {
			out += "\n"
		}
		out += part
	}
	return out
}

// reloadSkillsForWatch is nil in production. Tests set it to count reloads
// without parsing a skill on every burst.
func (a *Agent) reloadWatchedSkills() (int, error) {
	if a != nil && a.reloadSkillsForWatch != nil {
		return a.reloadSkillsForWatch()
	}
	return a.ReloadSkills()
}

// StartSkillWatch polls the configured skills directory. A settled change
// reloads through ReloadSkills. A failed reload keeps the previous generation
// and logs the error. The returned function stops the poll.
func (a *Agent) StartSkillWatch(interval time.Duration) func() {
	if a == nil {
		return func() {}
	}
	if interval <= 0 {
		interval = defaultSkillWatchDebounce
	}
	stop := make(chan struct{})
	go a.pollSkills(interval, stop)
	return func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
	}
}

func (a *Agent) pollSkills(interval time.Duration, stop <-chan struct{}) {
	var (
		last     skillSnapshot
		lastDir  string
		lastAuto string
		primed   bool
		pending  skillSnapshot
		deadline time.Time
	)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			dir := resolveSkillsDir(a.cfg)
			if dir == "" {
				continue
			}
			auto := skillAutoEnableKey(a)
			current := skillDirSnapshot(dir)
			if !primed {
				last = current
				lastDir = dir
				lastAuto = auto
				primed = true
				continue
			}
			configChanged := dir != lastDir || auto != lastAuto
			if current == last && !configChanged {
				pending = skillSnapshot{}
				continue
			}
			if configChanged {
				pending = current
				deadline = now
			}
			if pending != current {
				pending = current
				deadline = now.Add(interval)
				continue
			}
			if now.Before(deadline) {
				continue
			}
			if _, err := a.reloadWatchedSkills(); err != nil {
				logger.Warn("skill reload rejected; keeping previous generation", "dir", dir, "error", err)
				last = current
				lastDir = dir
				lastAuto = auto
				pending = skillSnapshot{}
				continue
			}
			logger.Info("skills reloaded", "dir", dir)
			last = current
			lastDir = dir
			lastAuto = auto
			pending = skillSnapshot{}
		}
	}
}
