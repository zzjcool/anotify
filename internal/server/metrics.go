package server

import (
	"crypto/subtle"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/zzjcool/anotify/internal/inflight"
	"github.com/zzjcool/anotify/internal/lease"
	"github.com/zzjcool/anotify/internal/ws"
)

type metricsLabel struct {
	Name  string
	Value string
}

type metricsSample struct {
	Labels []metricsLabel
	Value  float64
}

type metricsFamily struct {
	Name    string
	Help    string
	Type    string
	Samples []metricsSample
}

type metricsCollector struct {
	bp      backpressureStatsSource
	hub     hubStatsSource
	sweeper leaseStatsSource
	tails   inflightStatsSource
	poll    pollStatsSource
}

type backpressureStatsSource interface {
	snapshot() backpressureSnapshot
}

type hubStatsSource interface {
	Metrics() ws.HubMetrics
}

type leaseStatsSource interface {
	Counters() lease.Counters
}

type inflightStatsSource interface {
	Stats() inflight.Stats
}

type pollStatsSource interface {
	InflightStats() inflight.Stats
}

type metricsGuard struct {
	next       http.Handler
	rl         *fixedWindow
	token      string
	trustProxy bool
}

func (g *metricsGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g == nil || g.next == nil {
		http.NotFound(w, r)
		return
	}
	if rateLimited(w, g.rl, clientIP(r, g.trustProxy)) {
		return
	}
	if !g.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="anotify metrics"`)
		http.Error(w, "metrics: 非回环来源需要 ANOTIFY_METRICS_TOKEN", http.StatusUnauthorized)
		return
	}
	g.next.ServeHTTP(w, r)
}

func (g *metricsGuard) authorized(r *http.Request) bool {
	if loopbackRemote(r) {
		return true
	}
	if g.token == "" {
		return false
	}
	presented := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	return subtle.ConstantTimeCompare([]byte(presented), []byte(g.token)) == 1
}

func loopbackRemote(r *http.Request) bool {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (m *metricsCollector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if err := renderMetrics(w, m.families()); err != nil {
		logResponseWriteFailed(w, err)
	}
}

func (m *metricsCollector) families() []metricsFamily {
	if m == nil {
		return nil
	}
	families := make([]metricsFamily, 0, 8)
	if m.bp != nil {
		snap := m.bp.snapshot()
		families = append(families,
			metricsFamily{
				Name: "anotify_pending_oldest_age_seconds",
				Help: "Age in seconds of the oldest pending dispatch task (backpressure judgement signal).",
				Type: "gauge",
				Samples: []metricsSample{{
					Value: float64(snap.AgeSec),
				}},
			},
			metricsFamily{
				Name: "anotify_backpressure_rejected_total",
				Help: "New-event requests refused with 503 by the dispatch backpressure guard.",
				Type: "counter",
				Samples: []metricsSample{{
					Value: float64(snap.Rejected),
				}},
			},
			metricsFamily{
				Name:    "anotify_backpressure_rejecting",
				Help:    "1 when new-event writes are currently refused with 503, 0 otherwise.",
				Type:    "gauge",
				Samples: []metricsSample{{Value: boolValue(snap.Rejecting)}},
			},
		)
	}

	tables := map[string]inflight.Stats{}
	if m.hub != nil {
		hm := m.hub.Metrics()
		families = append(families,
			metricsFamily{
				Name:    "anotify_dispatch_no_candidate_total",
				Help:    "Scans of a waiting task that found no eligible node, by waiting reason (counted once per waiting task per scan, so rate() grows with the blocked backlog).",
				Type:    "counter",
				Samples: labelledCounts("reason", hm.NoCandidate),
			},
			metricsFamily{
				Name:    "anotify_ws_sessions",
				Help:    "Authenticated node WebSocket sessions currently registered in the hub.",
				Type:    "gauge",
				Samples: []metricsSample{{Value: float64(hm.Sessions)}},
			},
			metricsFamily{
				Name:    "anotify_ws_session_total",
				Help:    "Node WebSocket sessions established since this process started, by node.",
				Type:    "counter",
				Samples: labelledCounts("node", hm.SessionTotal),
			},
		)
		for _, st := range hm.Inflight {
			tables[st.Name] = st
		}
	}
	if m.tails != nil {
		st := m.tails.Stats()
		tables[st.Name] = st
	}
	if m.poll != nil {
		st := m.poll.InflightStats()
		tables[st.Name] = st
	}
	families = append(families, inflightFamilies(tables)...)

	if m.sweeper != nil {
		counters := m.sweeper.Counters()
		families = append(families,
			metricsFamily{
				Name:    "anotify_lease_requeued_total",
				Help:    "Tasks whose expired lease returned them to pending.",
				Type:    "counter",
				Samples: []metricsSample{{Value: float64(counters.Requeued)}},
			},
			metricsFamily{
				Name:    "anotify_lease_abandoned_total",
				Help:    "Tasks that entered a terminal state because their lease expired without budget left.",
				Type:    "counter",
				Samples: []metricsSample{{Value: float64(counters.Abandoned)}},
			},
		)
	}
	return families
}

func inflightFamilies(tables map[string]inflight.Stats) []metricsFamily {
	names := make([]string, 0, len(tables))
	for name := range tables {
		if name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	kinds := []struct {
		name string
		help string
		pick func(inflight.Stats) int
	}{
		{"anotify_inflight_rejected_total", "In-flight entries refused because the table was full, by table.", func(s inflight.Stats) int { return s.Rejected }},
		{"anotify_inflight_expired_total", "In-flight entries dropped because they outlived their TTL, by table.", func(s inflight.Stats) int { return s.Expired }},
		{"anotify_inflight_evicted_total", "In-flight entries evicted to make room for a newer one, by table.", func(s inflight.Stats) int { return s.Evicted }},
	}
	out := make([]metricsFamily, 0, len(kinds))
	for _, kind := range kinds {
		samples := make([]metricsSample, 0, len(names))
		for _, name := range names {
			samples = append(samples, metricsSample{
				Labels: []metricsLabel{{Name: "table", Value: name}},
				Value:  float64(kind.pick(tables[name])),
			})
		}
		out = append(out, metricsFamily{Name: kind.name, Help: kind.help, Type: "counter", Samples: samples})
	}
	return out
}

func labelledCounts(label string, counts map[string]int64) []metricsSample {
	if len(counts) == 0 {
		return nil
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	samples := make([]metricsSample, 0, len(keys))
	for _, key := range keys {
		samples = append(samples, metricsSample{
			Labels: []metricsLabel{{Name: label, Value: key}},
			Value:  float64(counts[key]),
		})
	}
	return samples
}

func renderMetrics(w io.Writer, families []metricsFamily) error {
	var b strings.Builder
	for _, family := range families {
		if len(family.Samples) == 0 {
			continue
		}
		fmt.Fprintf(&b, "# HELP %s %s\n", family.Name, family.Help)
		fmt.Fprintf(&b, "# TYPE %s %s\n", family.Name, family.Type)
		for _, sample := range family.Samples {
			b.WriteString(family.Name)
			if len(sample.Labels) > 0 {
				b.WriteByte('{')
				for i, label := range sample.Labels {
					if i > 0 {
						b.WriteByte(',')
					}
					b.WriteString(label.Name)
					b.WriteString(`="`)
					b.WriteString(escapeLabelValue(label.Value))
					b.WriteByte('"')
				}
				b.WriteByte('}')
			}
			b.WriteByte(' ')
			b.WriteString(strconv.FormatFloat(sample.Value, 'g', -1, 64))
			b.WriteByte('\n')
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func boolValue(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

func escapeLabelValue(v string) string {
	if !strings.ContainsAny(v, "\\\"\n") {
		return v
	}
	return strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n").Replace(v)
}
