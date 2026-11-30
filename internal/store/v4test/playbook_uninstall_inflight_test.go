package v4test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func pbuSeedTask(t *testing.T, db *store.DB, nsID string, capability *store.CapabilityVersion, phase string) *store.Task {
	t.Helper()
	task := &store.Task{
		NamespaceID:  nsID,
		TraceID:      store.NewEventID(),
		CapabilityID: capability.ID,
		Capability:   capability.Name,
		Version:      capability.Version,
		Digest:       capability.Digest,
		Params:       json.RawMessage(`{}`),
	}
	if err := db.CreateTasks(context.Background(), []*store.Task{task}); err != nil {
		t.Fatalf("建任务行: %v", err)
	}
	if phase != store.TaskPending {
		if _, err := db.Exec(`UPDATE tasks SET phase = ? WHERE id = ?`, phase, task.ID); err != nil {
			t.Fatalf("置相位 %s: %v", phase, err)
		}
	}
	return task
}

// TestPlaybookUninstallInFlightTaskGuard 守住 #803 的第一半：pending / running 任务钉着的能力行不得被卸载软删，
// 拒绝必须 0 写且指出是哪一行、几个任务在飞（同一行上多条在途合并成计数，终态任务不计入）；force 放行后
// 钉住的历史快照（next）仍可读，只有「新触发解析」的那一面不可见。
func TestPlaybookUninstallInFlightTaskGuard(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "pb-uninstall-inflight")

	p := newPBPackage("pb-flight")
	p.caps = []string{"capabilities/review.yaml", "capabilities/fixer.yaml"}
	p.srcs = []string{}
	p.files["capabilities/review.yaml"] = pbCapDoc(pbCapOpts{
		name: "review", next: []string{"fixer"}, runBody: "#!/usr/bin/env bash\ntrue",
	})
	p.files["capabilities/fixer.yaml"] = pbCapDoc(pbCapOpts{
		name: "fixer", next: []string{}, runBody: "#!/usr/bin/env bash\ntrue",
	})
	pbCreate(t, db, ns, p)
	pbuInstall(t, db, ns, "pb-flight", "a", pbValues("p"))
	review := pbLatestCap(t, db, ns, "review")
	pbuSeedTask(t, db, ns, review, store.TaskPending)
	pbuSeedTask(t, db, ns, review, store.TaskRunning)
	pbuSeedTask(t, db, ns, pbLatestCap(t, db, ns, "fixer"), store.TaskSucceeded)

	before := pbuFingerprint(t, db)
	_, err := db.UninstallPlaybookRelease(ctx, ns, "pb-flight", "a", "")
	if !errors.Is(err, store.ErrPlaybookTasksInFlight) {
		t.Fatalf("task 钉着的能力行不得被软删，期望 ErrPlaybookTasksInFlight，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "review@1（2 个在途任务）") {
		t.Fatalf("拒绝要指出是哪一行在飞、几个任务：%v", err)
	}
	if after := pbuFingerprint(t, db); after != before {
		t.Fatal("被挡住的卸载必须 0 写（四张表逐字节比对）")
	}
	if pbuCapDeleted(t, db, ns, "review", 1) {
		t.Fatal("被挡住时能力行不得打 deleted_at")
	}

	res, err := db.UninstallPlaybookReleaseWithOptions(ctx, ns, "pb-flight", "a", "", store.PlaybookUninstallOptions{Force: true})
	if err != nil {
		t.Fatalf("force 卸载应放行: %v", err)
	}
	if !reflect.DeepEqual(res.Removed.Capabilities, []string{"fixer@1", "review@1"}) {
		t.Fatalf("force 卸载仍要撤掉该 release 的行，removed.capabilities = %v", res.Removed.Capabilities)
	}
	if !pbuCapDeleted(t, db, ns, "review", 1) {
		t.Fatal("force 卸载后能力行应软删")
	}
	if _, err := db.GetCapabilityByID(ctx, ns, review.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("软删后新触发解析不得再看到该行，得到 %v", err)
	}
	pinned, err := db.GetCapabilityByIDIncludingDeleted(ctx, ns, review.ID)
	if err != nil {
		t.Fatalf("任务钉住的行软删后仍须可读（next 契约）：%v", err)
	}
	if pinned.ID != review.ID || !reflect.DeepEqual(pinned.Spec.Next, []string{"fixer"}) {
		t.Fatalf("钉住快照的 next 被改写：%+v", pinned.Spec)
	}
}

// TestPlaybookUninstallIgnoresTerminalTasks 守住 #803 的另一半：只有 pending / running 才算在途，
// 终态任务钉过的行照常可删（否则任何跑过一次的 release 都卸载不掉）。
func TestPlaybookUninstallIgnoresTerminalTasks(t *testing.T) {
	db := openTestDB(t)
	ns := newNS(t, db, "pb-uninstall-terminal")

	p := pbuPackage("pb-terminal")
	pbCreate(t, db, ns, p)
	pbuInstall(t, db, ns, "pb-terminal", "a", pbValues("p"))
	x := pbLatestCap(t, db, ns, "x")
	pbuSeedTask(t, db, ns, x, store.TaskSucceeded)

	res := pbuUninstall(t, db, ns, "pb-terminal", "a", "")
	if !reflect.DeepEqual(res.Removed.Capabilities, []string{"x@1"}) {
		t.Fatalf("终态任务不挡卸载，removed.capabilities = %v", res.Removed.Capabilities)
	}
	if !pbuCapDeleted(t, db, ns, "x", 1) {
		t.Fatal("终态任务钉着的行应可软删")
	}
}
