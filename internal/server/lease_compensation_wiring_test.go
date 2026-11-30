package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/store"
)

// TestTerminalCompensationWiredThroughNewApp 钉住真实装配上的补偿接线（#802 第 1 轮 review
// 指出的覆盖缺口）：lease 用例只注册 stub 回调、route 用例直调 DispatchTerminal，于是
// NewApp 里 sweeper.OnTerminalPending → router.DispatchTerminal 这根线断了也没人红。
func TestTerminalCompensationWiredThroughNewApp(t *testing.T) {
	app := newProductionAppForTest(t)
	ctx := context.Background()
	db := app.DB
	if app.LeaseSweeper() == nil {
		t.Fatal("NewApp 没接上租约巡检器：补偿接线在真实装配上无法验证")
	}
	ns, err := db.CreateNamespace(ctx, "default", "Default")
	if err != nil {
		t.Fatalf("建命名空间: %v", err)
	}
	create := func(name string, next ...string) *store.CapabilityVersion {
		c := &store.CapabilityVersion{
			NamespaceID: ns.ID, Name: name, Version: 1,
			Spec: artifact.Spec{
				Next: append([]string{}, next...),
				Run:  artifact.Run{Entrypoint: "run.sh", Files: map[string]string{"run.sh": "#!/bin/sh\n"}},
			},
		}
		if cerr := db.CreateCapability(ctx, c); cerr != nil {
			t.Fatalf("建能力 %s: %v", name, cerr)
		}
		got, cerr := db.GetCapability(ctx, ns.ID, name, 1)
		if cerr != nil {
			t.Fatalf("回读能力 %s: %v", name, cerr)
		}
		return got
	}
	routerCap := create("wire-router", "wire-close")
	create("wire-close")

	const traceID = "trace-wire-compensation"
	task := &store.Task{
		NamespaceID: ns.ID, TraceID: traceID,
		CapabilityID: routerCap.ID, Capability: routerCap.Name,
		Version: routerCap.Version, Digest: routerCap.Digest,
		Params:   json.RawMessage(`{}`),
		Outcomes: json.RawMessage(`{"close":[{"capability":"wire-close"}]}`),
	}
	if err := db.CreateTasks(ctx, []*store.Task{task}); err != nil {
		t.Fatalf("建任务: %v", err)
	}
	now := store.Now()
	if _, err := db.Exec(`UPDATE tasks SET phase = ?, decision = ?, finished_at = ?, result_accepted_at = ? WHERE id = ?`,
		store.TaskSucceeded, `{"outcome":"close","params":{},"at":0}`, now, now, task.ID); err != nil {
		t.Fatalf("置终态（漏掉结局派发）: %v", err)
	}

	report, err := app.LeaseSweeper().RunOnce(ctx, now)
	if err != nil {
		t.Fatalf("巡检: %v", err)
	}
	if report.TerminalCompensated != 1 {
		t.Fatalf("真实装配上的补偿没补成：report=%+v", report)
	}
	tasks, err := db.ListTasksByTrace(ctx, ns.ID, traceID)
	if err != nil {
		t.Fatalf("读 trace: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("结局子任务没建出来：trace 任务数 = %d，want 2", len(tasks))
	}
}
