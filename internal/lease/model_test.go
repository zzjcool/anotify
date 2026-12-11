package lease

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

type leaseBudget string

const (
	budgetWithin    leaseBudget = "within"
	budgetExhausted leaseBudget = "exhausted"
)

// @count go test ./internal/lease/... -run TestLeaseDecisionMatrixIsComplete -v
var leaseCellPhases = []string{
	store.TaskPending, store.TaskRunning, store.TaskSucceeded,
	store.TaskFailed, store.TaskCancelled, store.TaskAbandoned,
}

var leaseCellIntents = []string{"", store.StopIntentCancel, store.StopIntentAbandon}

var leaseCellBudgets = []leaseBudget{budgetWithin, budgetExhausted}

const (
	cellCancelReason         = "e2e 运行中取消"
	cellAbandonReason        = "运维放弃这单"
	convergeAfterGrace int64 = 601
)

type leaseCell struct {
	Phase      string
	StopIntent string
	Budget     leaseBudget
}

func (c leaseCell) id() string {
	intent := c.StopIntent
	if intent == "" {
		intent = "none"
	}
	return c.Phase + "|" + intent + "|" + string(c.Budget)
}

func (c leaseCell) reason() string {
	switch c.StopIntent {
	case store.StopIntentCancel:
		return cellCancelReason
	case store.StopIntentAbandon:
		return cellAbandonReason
	}
	return ""
}

func leaseCells() []leaseCell {
	cells := make([]leaseCell, 0, len(leaseCellPhases)*len(leaseCellIntents)*len(leaseCellBudgets))
	for _, phase := range leaseCellPhases {
		for _, intent := range leaseCellIntents {
			for _, budget := range leaseCellBudgets {
				cells = append(cells, leaseCell{Phase: phase, StopIntent: intent, Budget: budget})
			}
		}
	}
	return cells
}

type leaseLedger struct {
	Phase        string
	Reason       string
	Error        string
	Waiting      string
	StopIntent   string
	Attempt      int
	AttemptPhase string
	Reaped       bool
	LeaseID      string
	TokenHash    string
	SlotBusy     bool
	AttemptRows  int
	ActiveRows   int
}

func (f *fixture) ledgerOf(t *testing.T, taskID string, attempt int) leaseLedger {
	t.Helper()
	ctx := context.Background()
	task, err := f.db.GetTask(ctx, f.ns.ID, taskID)
	if err != nil {
		t.Fatalf("读任务 %s: %v", taskID, err)
	}
	att, err := f.db.GetTaskAttempt(ctx, taskID, attempt)
	if err != nil {
		t.Fatalf("读 attempt %s/%d: %v", taskID, attempt, err)
	}
	rows, err := f.db.Query(`SELECT reaped_at FROM task_attempts WHERE task_id = ?`, taskID)
	if err != nil {
		t.Fatalf("读 attempt 账本 %s: %v", taskID, err)
	}
	defer rows.Close()
	total, active := 0, 0
	for rows.Next() {
		var reaped *int64
		if err := rows.Scan(&reaped); err != nil {
			t.Fatalf("扫描 attempt 账本 %s: %v", taskID, err)
		}
		total++
		if reaped == nil {
			active++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 attempt 账本 %s: %v", taskID, err)
	}
	instances, err := f.db.ListInstances(ctx, f.node.ID)
	if err != nil {
		t.Fatalf("列槽位: %v", err)
	}
	busy := false
	for _, instance := range instances {
		if instance.BusyTask != nil && *instance.BusyTask == taskID {
			busy = true
		}
	}
	return leaseLedger{
		Phase: task.Phase, Reason: task.CancelReason, Error: task.Error, Waiting: task.WaitingReason,
		StopIntent: task.StopIntent, Attempt: task.Attempt,
		AttemptPhase: att.Phase, Reaped: att.ReapedAt != nil,
		LeaseID: task.LeaseID, TokenHash: task.AttemptTokenHash, SlotBusy: busy,
		AttemptRows: total, ActiveRows: active,
	}
}

type leasePrediction struct {
	Candidate    bool
	Phase        string
	Reason       string
	Error        string
	Waiting      string
	AttemptPhase string
	Reaped       bool
	SlotHeld     bool
}

func predictLeaseCell(c leaseCell) leasePrediction {
	if c.Phase != store.TaskRunning {
		return leasePrediction{Phase: c.Phase}
	}
	switch c.StopIntent {
	case store.StopIntentCancel:
		return leasePrediction{Candidate: true, Phase: store.TaskCancelled, Reason: c.reason(), Error: c.reason(),
			AttemptPhase: store.TaskCancelled, SlotHeld: true}
	case store.StopIntentAbandon:
		return leasePrediction{Candidate: true, Phase: store.TaskAbandoned, Reason: c.reason(), Error: c.reason(),
			AttemptPhase: store.TaskAbandoned, SlotHeld: true}
	}
	if c.Budget == budgetWithin {
		return leasePrediction{Candidate: true, Phase: store.TaskPending, Waiting: store.WaitingRetryBackoff,
			AttemptPhase: store.AttemptPhaseRequeued, SlotHeld: true}
	}
	return leasePrediction{Candidate: true, Phase: store.TaskAbandoned, Error: protocol.ReasonMaxAttemptsExceeded,
		AttemptPhase: store.TaskAbandoned, Reaped: true}
}

func seedLeaseCell(t *testing.T, f *fixture, taskID string, c leaseCell, now int64) {
	t.Helper()
	if _, err := f.db.Exec(`UPDATE tasks SET lease_until = ? WHERE id = ?`, now-1, taskID); err != nil {
		t.Fatalf("造过期租约: %v", err)
	}
	if c.StopIntent != "" {
		if _, err := f.db.Exec(
			`UPDATE tasks SET cancel_reason = ?, cancel_requested_at = ?, stop_intent = ? WHERE id = ?`,
			c.reason(), now-1, c.StopIntent, taskID); err != nil {
			t.Fatalf("造停止意图: %v", err)
		}
	}
	if c.Phase == store.TaskRunning {
		return
	}
	var finished any
	if store.IsTerminalPhase(c.Phase) {
		finished = now - 1
	}
	if _, err := f.db.Exec(`UPDATE tasks SET phase = ?, finished_at = ? WHERE id = ?`,
		c.Phase, finished, taskID); err != nil {
		t.Fatalf("造相位 %s: %v", c.Phase, err)
	}
}

func assertLeaseLedgerInvariants(t *testing.T, l leaseLedger) {
	t.Helper()
	if l.AttemptRows > l.Attempt {
		t.Fatalf("attempt 账本出现第 %d 代却只走到 attempt %d：%+v", l.AttemptRows, l.Attempt, l)
	}
	if l.ActiveRows > 1 {
		t.Fatalf("未回收的 attempt 行 = %d，want ≤ 1：%+v", l.ActiveRows, l)
	}
	if !store.IsTerminalPhase(l.Phase) {
		return
	}
	if l.Reaped == l.SlotBusy {
		t.Fatalf("终态两本账不收敛：reaped=%v slotBusy=%v（%+v）", l.Reaped, l.SlotBusy, l)
	}
	if l.SlotBusy && l.StopIntent == "" {
		t.Fatalf("终态仍占槽却没有落库的停止意图：%+v", l)
	}
}

func TestLeaseDecisionMatrixIsComplete(t *testing.T) {
	cells := leaseCells()
	if len(cells) != 36 {
		t.Fatalf("判定面格数 = %d，want 36（6 相位 × 3 停示意向 × 2 预算分支）", len(cells))
	}
	seen := make(map[string]bool, len(cells))
	candidates := 0
	for _, c := range cells {
		if seen[c.id()] {
			t.Fatalf("重复格 %s", c.id())
		}
		seen[c.id()] = true
		if predictLeaseCell(c).Candidate {
			candidates++
		}
	}
	if candidates != 6 {
		t.Fatalf("候选格数 = %d，want 6（只有 running × 3 停示意向 × 2 预算会进回收）", candidates)
	}
}

func TestLeaseDecisionMatrixMatchesStore(t *testing.T) {
	for _, c := range leaseCells() {
		c := c
		t.Run(c.id(), func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			now := store.Now()
			maxAttempts := 3
			if c.Budget == budgetExhausted {
				maxAttempts = 1
			}
			capability := f.capability(t, "matrix", false, maxAttempts)
			task := f.runningTask(t, capability, now)
			seedLeaseCell(t, f, task.ID, c, now)
			before := f.ledgerOf(t, task.ID, 1)
			want := predictLeaseCell(c)

			requeued, abandoned, err := f.db.RecoverLostLeasesTracking(ctx, now)
			if err != nil {
				t.Fatalf("回收过期租约: %v", err)
			}
			after := f.ledgerOf(t, task.ID, 1)

			if !want.Candidate {
				if requeued != 0 || len(abandoned) != 0 {
					t.Fatalf("非候选格的 %s 被处理了：requeued=%d abandoned=%d", c.Phase, requeued, len(abandoned))
				}
				if after != before {
					t.Fatalf("非候选格被改写：%+v → %+v", before, after)
				}
			} else {
				wantRequeued, wantTerminal := 0, 1
				if want.Phase == store.TaskPending {
					wantRequeued, wantTerminal = 1, 0
				}
				if requeued != wantRequeued || len(abandoned) != wantTerminal {
					t.Fatalf("回收计数 requeued=%d abandoned=%d，want %d/%d",
						requeued, len(abandoned), wantRequeued, wantTerminal)
				}
				if after.Phase != want.Phase || after.Reason != want.Reason || after.Waiting != want.Waiting ||
					after.Error != want.Error {
					t.Fatalf("任务相位/原因 = %q/%q/%q/%q，want %q/%q/%q/%q",
						after.Phase, after.Reason, after.Error, after.Waiting,
						want.Phase, want.Reason, want.Error, want.Waiting)
				}
				if after.AttemptPhase != want.AttemptPhase || after.Reaped != want.Reaped {
					t.Fatalf("attempt 账本 = %q/reaped=%v，want %q/%v",
						after.AttemptPhase, after.Reaped, want.AttemptPhase, want.Reaped)
				}
				if after.SlotBusy != want.SlotHeld {
					t.Fatalf("物理槽占用 = %v，want %v", after.SlotBusy, want.SlotHeld)
				}
				if after.Attempt != before.Attempt {
					t.Fatalf("回收动了 attempt：%d → %d（重排不许丢 attempt）", before.Attempt, after.Attempt)
				}
				if want.Phase == store.TaskPending && (after.LeaseID != "" || after.TokenHash != "") {
					t.Fatalf("重排必须作废旧一代授权：lease=%q token=%q", after.LeaseID, after.TokenHash)
				}
				assertLeaseLedgerInvariants(t, after)
			}

			if _, cerr := f.db.ConvergeTerminalLedgers(ctx, now+convergeAfterGrace); cerr != nil {
				t.Fatalf("终态账本收敛: %v", cerr)
			}
			converged := f.ledgerOf(t, task.ID, 1)
			if store.IsTerminalPhase(after.Phase) {
				if !converged.Reaped || converged.SlotBusy {
					t.Fatalf("终态过期后两本账必须收敛：%+v", converged)
				}
			} else if !converged.SlotBusy || converged.Reaped {
				t.Fatalf("非终态任务的物理槽被收敛阶段释放了：%+v", converged)
			}
		})
	}
}

type leaseEvent string

const (
	eventRenew  leaseEvent = "renew"
	eventCancel leaseEvent = "cancel"
	eventSweep  leaseEvent = "sweep"
)

func leaseEventOrders() [][]leaseEvent {
	return [][]leaseEvent{
		{eventRenew, eventCancel, eventSweep},
		{eventRenew, eventSweep, eventCancel},
		{eventCancel, eventRenew, eventSweep},
		{eventCancel, eventSweep, eventRenew},
		{eventSweep, eventCancel, eventRenew},
		{eventSweep, eventRenew, eventCancel},
	}
}

func orderKey(order []leaseEvent) string {
	parts := make([]string, 0, len(order))
	for _, ev := range order {
		parts = append(parts, string(ev))
	}
	return strings.Join(parts, ">")
}

type interleavingWant struct {
	RenewOK      bool
	CancelOK     bool
	Phase        string
	Error        string
	AttemptPhase string
	SlotBusy     bool
	Reaped       bool
	Decisions    int
}

func predictInterleaving(order []leaseEvent, budget leaseBudget) interleavingWant {
	want := interleavingWant{Phase: store.TaskRunning, AttemptPhase: store.AttemptPhaseRunning, SlotBusy: true}
	renewed, cancelRequested := false, false
	for _, ev := range order {
		switch ev {
		case eventRenew:
			if want.Phase == store.TaskRunning && !cancelRequested {
				want.RenewOK = true
				renewed = true
			}
		case eventCancel:
			switch want.Phase {
			case store.TaskRunning:
				want.CancelOK = true
				cancelRequested = true
			case store.TaskPending:
				want.CancelOK = true
				want.Phase = store.TaskCancelled
				want.Error = cellCancelReason
			}
		case eventSweep:
			if want.Phase != store.TaskRunning || renewed {
				continue
			}
			want.Decisions++
			switch {
			case cancelRequested:
				want.Phase = store.TaskCancelled
				want.Error = cellCancelReason
				want.AttemptPhase = store.TaskCancelled
			case budget == budgetWithin:
				want.Phase = store.TaskPending
				want.AttemptPhase = store.AttemptPhaseRequeued
			default:
				want.Phase = store.TaskAbandoned
				want.Error = protocol.ReasonMaxAttemptsExceeded
				want.AttemptPhase = store.TaskAbandoned
				want.Reaped = true
				want.SlotBusy = false
			}
		}
	}
	return want
}

func TestLeaseInterleavingsAreEnumerated(t *testing.T) {
	orders := leaseEventOrders()
	keys := make([]string, 0, len(orders))
	for _, order := range orders {
		keys = append(keys, orderKey(order))
	}
	sort.Strings(keys)
	if len(keys) != 6 {
		t.Fatalf("交错顺序数 = %d，want 6（过期 / 续租 / 取消三个事件的全排列）", len(keys))
	}
	for i := 1; i < len(keys); i++ {
		if keys[i] == keys[i-1] {
			t.Fatalf("重复顺序 %s（漏了一种交错仍凑满 6 条）", keys[i])
		}
	}
	decided := 0
	for _, budget := range leaseCellBudgets {
		for _, order := range orders {
			if predictInterleaving(order, budget).Decisions > 0 {
				decided++
			}
		}
	}
	if decided != 8 {
		t.Fatalf("会走到回收的顺序数 = %d，want 8（sweep 在前且未被续租救回的 4 种 × 2 预算）", decided)
	}
}

func TestLeaseInterleavingsNeverDoubleAuthorize(t *testing.T) {
	for _, budget := range leaseCellBudgets {
		for _, order := range leaseEventOrders() {
			budget, order := budget, order
			t.Run(string(budget)+"/"+orderKey(order), func(t *testing.T) {
				f := newFixture(t)
				ctx := context.Background()
				now := store.Now()
				maxAttempts := 3
				if budget == budgetExhausted {
					maxAttempts = 1
				}
				capability := f.capability(t, "interleave", false, maxAttempts)
				task := f.newTask(t, capability)
				auth, leaseID, attempt := f.startTask(t, task, "asg_interleave", 1, now)
				running, err := f.db.GetTask(ctx, f.ns.ID, task.ID)
				if err != nil {
					t.Fatalf("回读 running 任务: %v", err)
				}
				if running.LeaseUntil == nil {
					t.Fatal("grant 之后必须有 lease_until")
				}
				expiry := *running.LeaseUntil
				if expiry-now < 3 {
					t.Fatalf("租约时长 %ds 太短，排不出 renew 与 expire 的先后", expiry-now)
				}
				renewAt, cancelAt, sweepAt := expiry-1, expiry-1, expiry+1

				want := predictInterleaving(order, budget)
				decisions := 0
				for _, ev := range order {
					switch ev {
					case eventRenew:
						_, err := f.db.RenewLeaseAuthorized(ctx, auth, task.ID, attempt, leaseID, renewAt)
						if (err == nil) != want.RenewOK {
							t.Fatalf("%s 时续租 err=%v，want ok=%v", orderKey(order), err, want.RenewOK)
						}
					case eventCancel:
						err := f.db.RequestCancel(ctx, task.ID, cellCancelReason, cancelAt)
						if (err == nil) != want.CancelOK {
							t.Fatalf("%s 时取消 err=%v，want ok=%v", orderKey(order), err, want.CancelOK)
						}
					case eventSweep:
						requeued, abandoned, err := f.db.RecoverLostLeasesTracking(ctx, sweepAt)
						if err != nil {
							t.Fatalf("回收过期租约: %v", err)
						}
						decisions += requeued + len(abandoned)
					}
				}
				if decisions != want.Decisions {
					t.Fatalf("%s 的回收次数 = %d，want %d（一次失联只许裁一次）", orderKey(order), decisions, want.Decisions)
				}

				after := f.ledgerOf(t, task.ID, attempt)
				if after.Phase != want.Phase || after.Error != want.Error {
					t.Fatalf("%s 终相位/原因 = %q/%q，want %q/%q",
						orderKey(order), after.Phase, after.Error, want.Phase, want.Error)
				}
				if after.AttemptPhase != want.AttemptPhase || after.Reaped != want.Reaped || after.SlotBusy != want.SlotBusy {
					t.Fatalf("%s attempt 账本 = %q/reaped=%v/slotBusy=%v，want %q/%v/%v",
						orderKey(order), after.AttemptPhase, after.Reaped, after.SlotBusy,
						want.AttemptPhase, want.Reaped, want.SlotBusy)
				}
				if after.Attempt != attempt {
					t.Fatalf("%s 动了 attempt：%d → %d", orderKey(order), attempt, after.Attempt)
				}
				if after.AttemptPhase == store.AttemptPhaseRequeued && (after.LeaseID != "" || after.TokenHash != "") {
					t.Fatalf("%s 重排后旧授权仍然有效：lease=%q token=%q", orderKey(order), after.LeaseID, after.TokenHash)
				}
				assertLeaseLedgerInvariants(t, after)

				if _, err := f.db.ConvergeTerminalLedgers(ctx, sweepAt+convergeAfterGrace); err != nil {
					t.Fatalf("终态账本收敛: %v", err)
				}
				converged := f.ledgerOf(t, task.ID, attempt)
				if store.IsTerminalPhase(after.Phase) {
					if !converged.Reaped || converged.SlotBusy {
						t.Fatalf("%s 终态过期后两本账必须收敛：%+v", orderKey(order), converged)
					}
				} else if !converged.SlotBusy {
					t.Fatalf("%s 非终态任务的物理槽被收敛阶段释放了：%+v", orderKey(order), converged)
				}
			})
		}
	}
}
