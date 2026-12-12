package agent

import (
	"os"
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/soul"
)

type soulStamp struct {
	path    string
	modTime time.Time
	size    int64
	exists  bool
}

func reloadSoulFile(current *soul.Soul, seen soulStamp, cfg *config.Config) (*soul.Soul, soulStamp, bool) {
	path := ""
	if cfg != nil {
		path = strings.TrimSpace(cfg.SoulPath)
	}
	if path == "" {
		if current == nil {
			return soul.Default(), soulStamp{}, true
		}
		return current, seen, false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		if current == nil {
			return soul.Default(), soulStamp{}, true
		}
		return current, seen, false
	}
	stamp := soulStamp{path: path, modTime: info.ModTime(), size: info.Size(), exists: true}
	if current != nil && seen.exists && seen.path == path && seen.size == stamp.size && seen.modTime.Equal(stamp.modTime) {
		return current, seen, false
	}
	loaded, err := soul.Load(path)
	if err != nil {
		if current == nil {
			return soul.Default(), soulStamp{}, true
		}
		return current, seen, false
	}
	if current != nil && current.FilePath == path && current.Content == loaded.Content {
		return current, stamp, false
	}
	return loaded, stamp, true
}
