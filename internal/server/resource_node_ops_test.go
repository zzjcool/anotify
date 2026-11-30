package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func TestUndrainNodeHTTP(t *testing.T) {
	f := newUpgradeFixture(t, false)
	path := "/v1/nodes/" + f.node.Name
	f.connectNode(t, "")

	rr := f.do(t, http.MethodPost, path+"/drain", map[string]any{})
	if rr.Code != http.StatusOK {
		t.Fatalf("drain = %d (body=%s)", rr.Code, rr.Body.String())
	}
	if status := nodeObject(t, decodeNodeDoc(t, rr), "status"); status["draining"] != true {
		t.Fatalf("drain 的响应必须投影新的 draining 事实: %v", status)
	}

	rr = f.do(t, http.MethodPost, path+"/undrain", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("undrain = %d (body=%s)", rr.Code, rr.Body.String())
	}
	status := nodeObject(t, decodeNodeDoc(t, rr), "status")
	if status["draining"] != false || status["online"] != true {
		t.Fatalf("undrain 之后的 status = %v，want draining=false online=true", status)
	}
	got, err := f.db.GetNodeByName(context.Background(), f.node.Name)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.Status != store.NodeStatusOnline {
		t.Fatalf("库里的节点状态 = %q，want %q", got.Status, store.NodeStatusOnline)
	}

	rr = f.do(t, http.MethodPost, path+"/undrain", nil)
	if rr.Code != http.StatusConflict || reasonOf(t, rr) != "node_not_draining" {
		t.Fatalf("重复 undrain = %d reason %q, want 409 node_not_draining (body=%s)",
			rr.Code, reasonOf(t, rr), rr.Body.String())
	}
}

func TestUndrainNodeOffline(t *testing.T) {
	f := newUpgradeFixture(t, false)
	path := "/v1/nodes/" + f.node.Name
	rr := f.do(t, http.MethodPost, path+"/drain", map[string]any{})
	if rr.Code != http.StatusOK {
		t.Fatalf("drain = %d (body=%s)", rr.Code, rr.Body.String())
	}
	rr = f.do(t, http.MethodPost, path+"/undrain", nil)
	if rr.Code != http.StatusConflict || reasonOf(t, rr) != "node_offline" {
		t.Fatalf("离线节点 undrain = %d reason %q, want 409 node_offline (body=%s)",
			rr.Code, reasonOf(t, rr), rr.Body.String())
	}
}

func TestUndrainNodeRejectsBody(t *testing.T) {
	env := newNodeTestEnv(t)
	env.createNode("node-undrain", nil)
	rr := env.do(http.MethodPost, "/v1/nodes/node-undrain/undrain", map[string]any{"status": "online"})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("undrain 带 body = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
	}
}

func TestReclaimNodeSlotHTTP(t *testing.T) {
	env := newNodeTestEnv(t)
	env.createNode("node-slot", nil)
	ctx := context.Background()
	node, err := env.db.GetNodeByName(ctx, "node-slot")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if _, err := env.db.UpsertInstances(ctx, node.ID, []store.InstanceSpec{{Slot: 0}}); err != nil {
		t.Fatalf("upsert instances: %v", err)
	}
	if _, err := env.db.LeaseSlot(ctx, node.ID, "task_busy", 2, "lease_busy", 0); err != nil {
		t.Fatalf("lease slot: %v", err)
	}
	path := "/v1/nodes/node-slot/slots/0/reclaim"

	rr := env.do(http.MethodPost, path, map[string]any{"reason": "dead machine"})
	if rr.Code != http.StatusBadRequest || reasonOf(t, rr) != "confirmation_required" {
		t.Fatalf("缺 confirm = %d reason %q, want 400 confirmation_required", rr.Code, reasonOf(t, rr))
	}
	rr = env.do(http.MethodPost, path, map[string]any{"confirm": true})
	if rr.Code != http.StatusBadRequest || reasonOf(t, rr) != "reason_required" {
		t.Fatalf("缺 reason = %d reason %q, want 400 reason_required", rr.Code, reasonOf(t, rr))
	}
	rr = env.do(http.MethodPost, path, map[string]any{"confirm": true, "reason": "  "})
	if rr.Code != http.StatusBadRequest || reasonOf(t, rr) != "reason_required" {
		t.Fatalf("空白 reason = %d reason %q, want 400 reason_required", rr.Code, reasonOf(t, rr))
	}
	rr = env.do(http.MethodPost, "/v1/nodes/node-slot/slots/abc/reclaim", map[string]any{"confirm": true, "reason": "x"})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("坏槽号 = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
	}
	rr = env.do(http.MethodPost, "/v1/nodes/node-missing/slots/0/reclaim", map[string]any{"confirm": true, "reason": "x"})
	if rr.Code != http.StatusNotFound {
		t.Fatalf("节点不存在 = %d, want 404 (body=%s)", rr.Code, rr.Body.String())
	}
	rr = env.do(http.MethodPost, "/v1/nodes/node-slot/slots/5/reclaim", map[string]any{"confirm": true, "reason": "x"})
	if rr.Code != http.StatusNotFound {
		t.Fatalf("槽位不存在 = %d, want 404 (body=%s)", rr.Code, rr.Body.String())
	}
	rr = env.do(http.MethodPost, path, map[string]any{"confirm": true, "reason": "dead machine", "force": true})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("未知字段 = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
	}

	rr = env.do(http.MethodPost, path, map[string]any{"confirm": true, "reason": "dead machine"})
	if rr.Code != http.StatusOK {
		t.Fatalf("reclaim = %d (body=%s)", rr.Code, rr.Body.String())
	}
	doc := decodeNodeDoc(t, rr)
	if doc["status"] != "reclaimed" || doc["reclaimReason"] != store.ReclaimReasonManual ||
		doc["reason"] != "dead machine" || doc["released"] != true || doc["reaped"] != false {
		t.Fatalf("强释文档 = %v", doc)
	}
	if doc["taskId"] != "task_busy" || doc["attempt"] != float64(2) || doc["attemptMissing"] != true {
		t.Fatalf("强释文档 = %v，want task_busy/2/attemptMissing", doc)
	}
	insts, err := env.db.ListInstances(ctx, node.ID)
	if err != nil || len(insts) != 1 {
		t.Fatalf("list instances: n=%d err=%v", len(insts), err)
	}
	if insts[0].BusyTask != nil {
		t.Fatalf("强释后槽位仍绑着 %v", *insts[0].BusyTask)
	}

	rr = env.do(http.MethodPost, path, map[string]any{"confirm": true, "reason": "again"})
	if rr.Code != http.StatusOK {
		t.Fatalf("重复强释 = %d (body=%s)", rr.Code, rr.Body.String())
	}
	if status := decodeNodeDoc(t, rr)["status"]; status != "already_idle" {
		t.Fatalf("重复强释 status = %v，want already_idle", status)
	}
}
