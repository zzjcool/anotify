package source

import (
	"log/slog"
	"strings"
	"sync"

	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

const configFallbackCap = 1024

type configFallbackLog struct {
	mu   sync.Mutex
	seen map[string]string
}

var configFallbacks configFallbackLog

func configOf(src *store.Source) sourcespec.Config {
	cfg, warnings := sourcespec.ParseConfigChecked(src.Kind, src.Config)
	configFallbacks.report(src, warnings)
	return cfg
}

func (c *configFallbackLog) report(src *store.Source, warnings []string) {
	text := strings.Join(warnings, "；")
	if !c.due(src.ID, text) {
		return
	}
	slog.Warn("source config fallback",
		"event", "source.config.fallback",
		"source_id", src.ID, "namespace_id", src.NamespaceID, "source", src.Name,
		"warnings", text)
}

func (c *configFallbackLog) due(id, text string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]string{}
	}
	prev, seen := c.seen[id]
	if text == "" {
		delete(c.seen, id)
		return false
	}
	if !seen && len(c.seen) >= configFallbackCap {
		c.seen = map[string]string{}
	}
	c.seen[id] = text
	return !seen || prev != text
}
