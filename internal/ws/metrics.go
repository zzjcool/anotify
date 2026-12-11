package ws

import (
	"math"

	"github.com/zzjcool/anotify/internal/inflight"
)

const metricsLabelCardinalityMax = 1024

type HubMetrics struct {
	Sessions     int
	NoCandidate  map[string]int64
	SessionTotal map[string]int64
	Inflight     []inflight.Stats
}

func (h *Hub) Metrics() HubMetrics {
	if h == nil {
		return HubMetrics{NoCandidate: map[string]int64{}, SessionTotal: map[string]int64{}}
	}
	h.statsMu.Lock()
	noCandidate := make(map[string]int64, len(h.noCandidate))
	for reason, n := range h.noCandidate {
		noCandidate[reason] = n
	}
	sessionTotal := make(map[string]int64, len(h.sessionTotals))
	for nodeID, n := range h.sessionTotals {
		sessionTotal[nodeID] = n
	}
	h.statsMu.Unlock()

	h.mu.Lock()
	sessions := len(h.sessions)
	h.mu.Unlock()

	return HubMetrics{
		Sessions:     sessions,
		NoCandidate:  noCandidate,
		SessionTotal: sessionTotal,
		Inflight:     []inflight.Stats{h.logs.Stats(), h.cfgNudges.Stats()},
	}
}

func (h *Hub) countNoCandidate(reason string) {
	if h == nil || reason == "" {
		return
	}
	h.statsMu.Lock()
	if h.noCandidate == nil {
		h.noCandidate = map[string]int64{}
	}
	bumpBounded(h.noCandidate, reason)
	h.statsMu.Unlock()
}

func (h *Hub) countSession(nodeID string) {
	if h == nil || nodeID == "" {
		return
	}
	h.statsMu.Lock()
	if h.sessionTotals == nil {
		h.sessionTotals = map[string]int64{}
	}
	bumpBounded(h.sessionTotals, nodeID)
	h.statsMu.Unlock()
}

func bumpBounded(counts map[string]int64, key string) {
	counts[key]++
	if len(counts) <= metricsLabelCardinalityMax {
		return
	}
	victim, lowest := "", int64(math.MaxInt64)
	for k, n := range counts {
		if k == key || n >= lowest {
			continue
		}
		victim, lowest = k, n
	}
	delete(counts, victim)
}
