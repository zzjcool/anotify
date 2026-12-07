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

func parseConfig(src *store.Source, log *slog.Logger) sourcespec.Config {
	cfg, warnings := sourcespec.ParseConfigChecked(src.Kind, src.Config)
	configFallbacks.report(log, src, warnings)
	return cfg
}

func (s *Service) configOf(src *store.Source) sourcespec.Config {
	return parseConfig(src, s.log)
}

func (r *Poller) configOf(src *store.Source) sourcespec.Config {
	return parseConfig(src, r.log)
}

func (c *configFallbackLog) report(log *slog.Logger, src *store.Source, warnings []string) {
	text := strings.Join(warnings, "；")
	if !c.due(src.ID, text) {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	log.Warn("source config fallback",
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
