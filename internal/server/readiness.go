package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zzjcool/anotify/internal/resultspool"
	"github.com/zzjcool/anotify/internal/store"
)

const (
	readyProbeTimeout     = 2 * time.Second
	readyProbeMaxInFlight = 2
	readyProbeSlotWait    = time.Second
	integrityCheckEvery   = 30 * time.Minute
	integrityCheckTimeout = 60 * time.Second
)

type readyCheck struct {
	Check  string `json:"check"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

type readyBody struct {
	OK     bool         `json:"ok"`
	Boot   string       `json:"boot"`
	Checks []readyCheck `json:"checks"`
}

type readinessChecker struct {
	db        *store.DB
	spool     *resultspool.Store
	integrity *integrityProbe
	boot      string
	schema    int
	schemaErr error

	rl         *fixedWindow
	slots      chan struct{}
	slotWait   time.Duration
	trustProxy bool
}

func newReadinessChecker(db *store.DB, spool *resultspool.Store, integrity *integrityProbe, boot string, rl *rateLimiters) *readinessChecker {
	c := &readinessChecker{
		db: db, spool: spool, integrity: integrity, boot: boot,
		slots:    make(chan struct{}, readyProbeMaxInFlight),
		slotWait: readyProbeSlotWait,
	}
	if rl != nil {
		c.rl = rl.readyz
		c.trustProxy = rl.trustProxy
	}
	if db != nil {
		c.schema, c.schemaErr = db.SchemaVersion()
	}
	return c
}

func (c *readinessChecker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if c == nil {
		http.Error(w, "readiness: not configured", http.StatusServiceUnavailable)
		return
	}
	if rateLimited(w, c.rl, clientIP(r, c.trustProxy)) {
		return
	}
	if !c.acquireSlot(r.Context()) {
		c.writeBusy(w)
		return
	}
	defer c.releaseSlot()
	checks := make([]readyCheck, 0, 4)
	checks = append(checks, c.dbCheck(r.Context()), c.schemaCheck(), c.spoolCheck(), c.integrity.state())
	ok := true
	for _, ch := range checks {
		if !ch.OK {
			ok = false
			break
		}
	}
	body, err := json.Marshal(readyBody{OK: ok, Boot: c.boot, Checks: checks})
	if err != nil {
		http.Error(w, "readiness: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	writeRawBody(w, body)
}

func (c *readinessChecker) acquireSlot(ctx context.Context) bool {
	if c.slots == nil {
		return true
	}
	select {
	case c.slots <- struct{}{}:
		return true
	default:
	}
	timer := time.NewTimer(c.slotWait)
	defer timer.Stop()
	select {
	case c.slots <- struct{}{}:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (c *readinessChecker) releaseSlot() {
	if c.slots == nil {
		return
	}
	select {
	case <-c.slots:
	default:
	}
}

func (c *readinessChecker) writeBusy(w http.ResponseWriter) {
	body, err := json.Marshal(readyBody{OK: false, Boot: c.boot, Checks: []readyCheck{{
		Check:  "probe",
		Detail: fmt.Sprintf("并发探针已达上限 %d，本次未执行检查", readyProbeMaxInFlight),
	}}})
	if err != nil {
		slog.Warn("readiness busy body marshal failed",
			"event", "server.response_write_failed",
			"error", err.Error())
		http.Error(w, "readiness: 服务暂时不可用", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
	writeRawBody(w, body)
}

func (c *readinessChecker) dbCheck(ctx context.Context) readyCheck {
	if c == nil || c.db == nil {
		return readyCheck{Check: "db", Detail: "database not configured"}
	}
	ctx, cancel := context.WithTimeout(ctx, readyProbeTimeout)
	defer cancel()
	if err := c.db.PingContext(ctx); err != nil {
		return readyCheck{Check: "db", Detail: err.Error()}
	}
	return readyCheck{Check: "db", OK: true}
}

func (c *readinessChecker) schemaCheck() readyCheck {
	if c == nil || c.db == nil {
		return readyCheck{Check: "schema", Detail: "database not configured"}
	}
	v, err := c.db.SchemaVersion()
	if err != nil {
		return readyCheck{Check: "schema", Detail: err.Error()}
	}
	if c.schemaErr != nil {
		return readyCheck{Check: "schema", Detail: "启动时读 schema_version 失败: " + c.schemaErr.Error()}
	}
	if v < c.schema {
		return readyCheck{Check: "schema", Detail: fmt.Sprintf("schema_version=%d 低于启动时的 %d", v, c.schema)}
	}
	return readyCheck{Check: "schema", OK: true, Detail: fmt.Sprintf("schema_version=%d", v)}
}

func (c *readinessChecker) spoolCheck() readyCheck {
	if c == nil || c.spool == nil {
		return readyCheck{Check: "spool", Detail: "artifact spool unavailable"}
	}
	if err := c.spool.ProbeWritable(); err != nil {
		return readyCheck{Check: "spool", Detail: err.Error()}
	}
	return readyCheck{Check: "spool", OK: true}
}

type integrityProbe struct {
	db    *store.DB
	log   *slog.Logger
	every time.Duration

	ok     atomic.Bool
	doneAt atomic.Int64
	reason atomic.Value
	runs   atomic.Int64
}

func newIntegrityProbe(db *store.DB, log *slog.Logger) *integrityProbe {
	if log == nil {
		log = slog.Default()
	}
	p := &integrityProbe{db: db, log: log, every: integrityCheckEvery}
	p.reason.Store("")
	return p
}

func (p *integrityProbe) Run(ctx context.Context) error {
	if p == nil || p.db == nil {
		return nil
	}
	p.checkAndLog(ctx)
	ticker := time.NewTicker(p.every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			p.checkAndLog(ctx)
		}
	}
}

func (p *integrityProbe) checkAndLog(ctx context.Context) {
	start := time.Now()
	err := p.Check(ctx)
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		p.log.Warn("integrity check timed out (verdict kept)",
			"event", "server.ready.integrity_timeout",
			"budget", integrityCheckTimeout.String(),
			"elapsed_ms", time.Since(start).Milliseconds(),
		)
		return
	}
	p.log.Warn("integrity check failed",
		"event", "server.ready.integrity_failed",
		"err", err,
	)
}

func (p *integrityProbe) Check(ctx context.Context) error {
	if p == nil || p.db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, integrityCheckTimeout)
	defer cancel()
	p.runs.Add(1)
	report, err := p.db.QuickCheck(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			p.record(err.Error())
		}
		return err
	}
	if !report.OK {
		issues := append(append([]string{}, report.IntegrityIssues...), report.ForeignKeyDetails...)
		detail := strings.Join(issues, "; ")
		if detail == "" {
			detail = "integrity_check 未通过"
		}
		p.record(detail)
		return fmt.Errorf("integrity check: %s", detail)
	}
	p.record("")
	return nil
}

func (p *integrityProbe) record(reason string) {
	p.reason.Store(reason)
	p.ok.Store(reason == "")
	p.doneAt.Store(time.Now().Unix())
}

func (p *integrityProbe) state() readyCheck {
	if p == nil || p.db == nil {
		return readyCheck{Check: "integrity", OK: true, Detail: "not configured"}
	}
	doneAt := p.doneAt.Load()
	if doneAt == 0 {
		return readyCheck{Check: "integrity", OK: true, Detail: "pending"}
	}
	age := time.Since(time.Unix(doneAt, 0)).Round(time.Second)
	if !p.ok.Load() {
		reason, _ := p.reason.Load().(string)
		return readyCheck{Check: "integrity", Detail: fmt.Sprintf("%s（%s 前的 quick_check）", reason, age)}
	}
	return readyCheck{Check: "integrity", OK: true, Detail: fmt.Sprintf("quick_check ok，%s 前", age)}
}
