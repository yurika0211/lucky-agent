package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/logger"
)

func hostPluginFingerprint(home string) string {
	shared := pluginIndexFingerprint(filepath.Join(home, "plugins"))
	if !plugins.UsesTencentMapAPICatalog() {
		return shared
	}
	return shared + "\x00" + pluginIndexFingerprint(plugins.TencentMapAPIRoot(home))
}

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

// StartPluginWatch polls the installation index. A change that stays the same
// for one more interval reloads through ReloadPluginsContext; a failed reload
// keeps the previous generation. The watcher belongs to the Agent: Close stops
// it before any other owned resource is released. The returned function stops
// the poll and waits for the goroutine to exit; it is safe to call repeatedly.
func (a *Agent) StartPluginWatch(interval time.Duration) func() {
	if a == nil || a.cfg == nil {
		return func() {}
	}
	if interval <= 0 {
		interval = defaultPluginWatchDebounce
	}
	a.ensureLifecycle()
	if a.lifecycle.State() != LifecycleRunning {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(cancel)
		<-done
	}
	// The baseline is the published generation, so an install that lands
	// between construction and the first poll is still picked up.
	baseline := ""
	if generation := a.currentPlugins(); generation != nil {
		baseline = generation.digest
	}
	a.resources.prependReleaseHook(func() error {
		stop()
		return nil
	})
	go func() {
		defer close(done)
		a.pollPlugins(ctx, interval, baseline)
	}()
	return stop
}

// pluginPoller is the debounce state of the poll: a fingerprint change must be
// observed twice, one interval apart, before it triggers a reload.
type pluginPoller struct {
	interval time.Duration
	last     string
	pending  string
	deadline time.Time
}

// observe takes the current fingerprint at now and reports whether to reload.
// After a reload attempt the caller calls settled with the same fingerprint.
func (p *pluginPoller) observe(current string, now time.Time) bool {
	if current == p.last {
		p.pending = ""
		return false
	}
	if p.pending != current {
		p.pending = current
		p.deadline = now.Add(p.interval)
		return false
	}
	return !now.Before(p.deadline)
}

func (p *pluginPoller) settled(current string) {
	p.last = current
	p.pending = ""
}

func (a *Agent) pollPlugins(ctx context.Context, interval time.Duration, baseline string) {
	poller := &pluginPoller{interval: interval, last: baseline}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			current := hostPluginFingerprint(a.cfg.HomeDir())
			if !poller.observe(current, now) {
				continue
			}
			err := a.ReloadPluginsContext(ctx)
			if ctx.Err() != nil || errors.Is(err, ErrRuntimeClosing) {
				return
			}
			poller.settled(current)
			if err != nil {
				logger.Warn("plugin reload rejected; keeping previous generation", "error", err)
				continue
			}
			logger.Info("plugins reloaded")
		}
	}
}
