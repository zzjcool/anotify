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
	if got.Draining || got.DrainedAt != nil || got.DrainedBy != "" {
		t.Fatalf("undrain 必须清空排空事实: %+v", got)
	}

	rr = f.do(t, http.MethodPost, path+"/undrain", nil)
	if rr.Code != http.StatusConflict || reasonOf(t, rr) != "node_not_draining" {
		t.Fatalf("重复 undrain = %d reason %q, want 409 node_not_draining (body=%s)",
			rr.Code, reasonOf(t, rr), rr.Body.String())
	}
}

// TestDrainNodeIsIdempotentAndAudited 钉住 #868：排空记录操作人/时间，重复 drain 幂等。
func TestDrainNodeIsIdempotentAndAudited(t *testing.T) {
	env := newNodeTestEnv(t)
	env.createNode("node-drain-audit", nil)
	path := "/v1/nodes/node-drain-audit/drain"

	rr := env.do(http.MethodPost, path, map[string]any{})
	if rr.Code != http.StatusOK {
		t.Fatalf("drain = %d (body=%s)", rr.Code, rr.Body.String())
	}
	status := nodeObject(t, decodeNodeDoc(t, rr), "status")
	if status["draining"] != true || status["online"] != false {
		t.Fatalf("drain 后 status = %v，want draining=true online=false", status)
	}
	drainedAt, _ := status["drainedAt"].(string)
	if drainedAt == "" {
		t.Fatalf("drain 必须投影操作时间: %v", status)
	}
	if status["drainedBy"] != "node-tester" {
		t.Fatalf("drain 必须投影操作人（用户名）: %v", status)
	}

	rr = env.do(http.MethodPost, path, map[string]any{})
	if rr.Code != http.StatusOK {
		t.Fatalf("重复 drain = %d, want 200（幂等） (body=%s)", rr.Code, rr.Body.String())
	}
	again := nodeObject(t, decodeNodeDoc(t, rr), "status")
	if again["drainedAt"] != drainedAt || again["drainedBy"] != "node-tester" {
		t.Fatalf("重复 drain 不得改写审计: %v", again)
	}
}

// TestUndrainNodeOffline：解除排空只清运维意图，不要求活会话（#868）。
func TestUndrainNodeOffline(t *testing.T) {
	f := newUpgradeFixture(t, false)
	path := "/v1/nodes/" + f.node.Name
	rr := f.do(t, http.MethodPost, path+"/drain", map[string]any{})
	if rr.Code != http.StatusOK {
		t.Fatalf("drain = %d (body=%s)", rr.Code, rr.Body.String())
	}
	rr = f.do(t, http.MethodPost, path+"/undrain", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("离线节点 undrain = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	status := nodeObject(t, decodeNodeDoc(t, rr), "status")
	if status["draining"] != false || status["online"] != false {
		t.Fatalf("离线 undrain 后 status = %v，want draining=false online=false", status)
	}
	got, err := f.db.GetNodeByName(context.Background(), f.node.Name)
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.Draining {
		t.Fatalf("库里的 draining 仍为 true: %+v", got)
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

// TestNodeStatusHidesDrainAuditWhenNotDraining 钉住契约：drainedAt / drainedBy 只在 draining=true 时出现。
//
// 正常路径不会露（undrain 会清两列），但 CreateNode / 手工 SQL 能造出「draining=false + 排空列非空」的行；
// 无条件投影会让读面说出「这台没排空，是 X 在某时刻排空的」这种自相矛盾的事实（#868 review r1）。
func TestNodeStatusHidesDrainAuditWhenNotDraining(t *testing.T) {
	env := newNodeTestEnv(t)
	at := store.Now() - 60
	if _, err := env.db.CreateNode(context.Background(), &store.Node{
		Name: "node-stale-audit", DrainedAt: &at, DrainedBy: "ghost",
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	rr := env.do(http.MethodGet, "/v1/nodes/node-stale-audit", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET = %d (body=%s)", rr.Code, rr.Body.String())
	}
	status := nodeObject(t, decodeNodeDoc(t, rr), "status")
	if status["draining"] != false {
		t.Fatalf("夹具必须是「没在排空」: %v", status)
	}
	if _, ok := status["drainedAt"]; ok {
		t.Fatalf("draining=false 不得投影 drainedAt: %v", status)
	}
	if _, ok := status["drainedBy"]; ok {
		t.Fatalf("draining=false 不得投影 drainedBy: %v", status)
	}
}
