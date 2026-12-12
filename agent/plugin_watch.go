package agent

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
)

func pluginIndexFingerprint(root string) string {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	var parts []string
	if st, err := os.Lstat(filepath.Join(root, "index.json")); err == nil && st.Mode().IsRegular() {
		parts = append(parts, "index|"+st.ModTime().UTC().Format(time.RFC3339Nano)+"|"+strconv.FormatInt(st.Size(), 10))
	}
	bundles := filepath.Join(root, "bundles")
	entries, err := os.ReadDir(bundles)
	if err != nil {
		return joinPluginFingerprint(parts)
	}
	for _, plugin := range entries {
		if !plugin.IsDir() {
			continue
		}
		digests, err := os.ReadDir(filepath.Join(bundles, plugin.Name()))
		if err != nil {
			continue
		}
		for _, digest := range digests {
			if !digest.IsDir() {
				continue
			}
			st, err := digest.Info()
			if err != nil {
				continue
			}
			parts = append(parts, plugin.Name()+"/"+digest.Name()+"|"+st.ModTime().UTC().Format(time.RFC3339Nano))
		}
	}
	return joinPluginFingerprint(parts)
}

func joinPluginFingerprint(parts []string) string {
	sort.Strings(parts)
	out := ""
	for i, part := range parts {
		if i > 0 {
			out += "\n"
		}
		out += part
	}
	return out
}

const defaultPluginWatchDebounce = 2 * time.Second

// StartPluginWatch polls the installation index. A settled change reloads
// through ReloadPlugins. A failed reload keeps the previous generation.
// The returned function stops the poll.
func (a *Agent) StartPluginWatch(interval time.Duration) func() {
	if a == nil || a.cfg == nil {
		return func() {}
	}
	if interval <= 0 {
		interval = defaultPluginWatchDebounce
	}
	stop := make(chan struct{})
	go a.pollPlugins(interval, stop)
	return func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
	}
}

func (a *Agent) pollPlugins(interval time.Duration, stop <-chan struct{}) {
	var (
		last     string
		primed   bool
		pending  string
		deadline time.Time
	)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			root := filepath.Join(a.cfg.HomeDir(), "plugins")
			current := pluginIndexFingerprint(root)
			if !primed {
				last = current
				primed = true
				continue
			}
			if current == last {
				pending = ""
				continue
			}
			if pending != current {
				pending = current
				deadline = now.Add(interval)
				continue
			}
			if now.Before(deadline) {
				continue
			}
			if err := a.ReloadPlugins(); err != nil {
				logger.Warn("plugin reload rejected; keeping previous generation", "error", err)
				last = current
				pending = ""
				continue
			}
			logger.Info("plugins reloaded")
			last = current
			pending = ""
		}
	}
}
