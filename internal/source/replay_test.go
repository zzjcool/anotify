package source

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

func TestReplayReingestsOriginalEvent(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "analyze", `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}`)
	testSource(t, db, ns.ID, "entry", sourceOpts{
		Kind:   sourcespec.KindManual,
		Config: `{"payload":{"static":"base"}}`,
		Targets: []sourcespec.Target{
			{Capability: "analyze", Params: map[string]any{"n": "$(payload.n)"}},
		},
		Enabled: true,
	})
	svc := newService(t, db)
	origin, err := svc.Fire(testCtx(), ns.ID, "entry", json.RawMessage(`{"n":7}`))
	if err != nil {
		t.Fatalf("fire: %v", err)
	}
	if len(origin.Tasks) != 1 {
		t.Fatalf("前置：原事件应建 1 条任务，得到 %+v", origin.Tasks)
	}
	origEvent, err := db.GetEvent(testCtx(), ns.ID, origin.EventID)
	if err != nil {
		t.Fatalf("读原事件: %v", err)
	}

	before, err := db.ListEvents(testCtx(), ns.ID, "", "", 50)
	if err != nil {
		t.Fatalf("list before: %v", err)
	}
	dry, err := svc.Replay(testCtx(), ns.ID, origin.EventID, true)
	if err != nil {
		t.Fatalf("dryRun: %v", err)
	}
	if !dry.DryRun || dry.Preview == nil || dry.Receipt != nil {
		t.Fatalf("dryRun 结果形状不对: %+v", dry)
	}
	if len(dry.Preview.Targets) != 1 || dry.Preview.Targets[0].Capability != "analyze" {
		t.Fatalf("dryRun 目标 = %+v，want 命中 analyze", dry.Preview.Targets)
	}
	if len(dry.Preview.Pruned) != 0 {
		t.Fatalf("dryRun 不该剪枝: %+v", dry.Preview.Pruned)
	}
	after, err := db.ListEvents(testCtx(), ns.ID, "", "", 50)
	if err != nil {
		t.Fatalf("list after dry: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("dryRun 落库了：事件数 %d → %d", len(before), len(after))
	}

	res, err := svc.Replay(testCtx(), ns.ID, origin.EventID, false)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if res.DryRun || res.Receipt == nil || res.Preview != nil {
		t.Fatalf("真实重放结果形状不对: %+v", res)
	}
	if res.ReplayedFromEventID != origin.EventID {
		t.Fatalf("replayedFromEventId = %q, want %q", res.ReplayedFromEventID, origin.EventID)
	}
	if res.Receipt.EventID == origin.EventID || res.Receipt.TraceID == origin.TraceID {
		t.Fatalf("重放必须产生新 event/trace，得到 %+v", res.Receipt)
	}
	if !strings.HasPrefix(res.Receipt.EventID, "evt_") || !strings.HasPrefix(res.Receipt.TraceID, "trc_") {
		t.Fatalf("重放 receipt 前缀必须可区分（evt_ / trc_）: %+v", res.Receipt)
	}
	if res.Receipt.Duplicate || len(res.Receipt.Tasks) != 1 {
		t.Fatalf("重放回执 = %+v，want 非重复 + 1 条任务", res.Receipt)
	}
	replayed, err := db.GetEvent(testCtx(), ns.ID, res.Receipt.EventID)
	if err != nil {
		t.Fatalf("读重放事件: %v", err)
	}
	if replayed.ReplayedFrom != origin.EventID {
		t.Fatalf("重放事件的 replayedFrom = %q，want %q", replayed.ReplayedFrom, origin.EventID)
	}
	if replayed.Type != origEvent.Type || replayed.Source != origEvent.Source {
		t.Fatalf("重放事件的 source/type = %q/%q，want %q/%q",
			replayed.Source, replayed.Type, origEvent.Source, origEvent.Type)
	}
	var gotPayload, wantPayload map[string]any
	if err := json.Unmarshal(replayed.Payload, &gotPayload); err != nil {
		t.Fatalf("decode replayed payload: %v", err)
	}
	if err := json.Unmarshal(origEvent.Payload, &wantPayload); err != nil {
		t.Fatalf("decode original payload: %v", err)
	}
	if len(gotPayload) != len(wantPayload) || gotPayload["n"] != wantPayload["n"] || gotPayload["static"] != wantPayload["static"] {
		t.Fatalf("重放载荷 = %v，want 原样 %v", gotPayload, wantPayload)
	}
}

func TestReplayReevaluatesPrunedEvent(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	testCapability(t, db, ns.ID, "analyze", `{"type":"object"}`)
	testSource(t, db, ns.ID, "entry", sourceOpts{
		Kind:    sourcespec.KindManual,
		Config:  `{"payloadSchema":{"type":"object","required":["environment"]}}`,
		Targets: []sourcespec.Target{{Capability: "analyze"}},
		Enabled: true,
	})
	svc := newService(t, db)
	origin, err := svc.Fire(testCtx(), ns.ID, "entry", json.RawMessage(`{"other":1}`))
	if err != nil {
		t.Fatalf("fire: %v", err)
	}
	if len(origin.Tasks) != 0 || len(origin.Pruned) == 0 {
		t.Fatalf("前置：原事件应被剪枝，得到 %+v", origin)
	}

	res, err := svc.Replay(testCtx(), ns.ID, origin.EventID, false)
	if err != nil {
		t.Fatalf("replay pruned: %v", err)
	}
	if len(res.Receipt.Tasks) != 0 || len(res.Receipt.Pruned) == 0 {
		t.Fatalf("重放必须用**当前**契约重新判定（仍剪枝），得到 %+v", res.Receipt)
	}
	if res.Receipt.Pruned[0].Reason == "" {
		t.Fatalf("剪枝事实必须带原因码: %+v", res.Receipt.Pruned)
	}

	observations, err := db.ListEvents(testCtx(), ns.ID, origin.TraceID, store.EventPruneSource, 10)
	if err != nil || len(observations) == 0 {
		t.Fatalf("前置：原 trace 必须有剪枝留痕行 n=%d err=%v", len(observations), err)
	}
	if _, err := svc.Replay(testCtx(), ns.ID, observations[0].ID, false); !errors.Is(err, ErrEventNotReplayable) {
		t.Fatalf("重放观察留痕行 = %v，want ErrEventNotReplayable", err)
	}
}

func TestReplayRejectsMissingOrDisabledSource(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	src := testSource(t, db, ns.ID, "entry", sourceOpts{
		Kind: sourcespec.KindManual, Config: `{}`, Enabled: true,
	})
	svc := newService(t, db)
	origin, err := svc.Fire(testCtx(), ns.ID, "entry", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("fire: %v", err)
	}
	if _, err := svc.Replay(testCtx(), ns.ID, "ev_missing", false); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("不存在的事件 = %v，want store.ErrNotFound", err)
	}
	if err := db.DeleteSource(testCtx(), ns.ID, src.ID, src.ResourceVersion); err != nil {
		t.Fatalf("删源: %v", err)
	}
	if _, err := svc.Replay(testCtx(), ns.ID, origin.EventID, false); !errors.Is(err, ErrSourceMissing) {
		t.Fatalf("源已删 = %v，want ErrSourceMissing", err)
	}
}

func TestReplayRejectsDisabledSource(t *testing.T) {
	db := testDB(t)
	ns := testNamespace(t, db)
	src := testSource(t, db, ns.ID, "entry", sourceOpts{
		Kind: sourcespec.KindManual, Config: `{}`, Enabled: true,
	})
	svc := newService(t, db)
	origin, err := svc.Fire(testCtx(), ns.ID, "entry", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("fire: %v", err)
	}
	src.Enabled = false
	if err := db.UpdateSource(testCtx(), src); err != nil {
		t.Fatalf("停用源: %v", err)
	}
	if _, err := svc.Replay(testCtx(), ns.ID, origin.EventID, false); !errors.Is(err, ErrSourceDisabled) {
		t.Fatalf("源已停用 = %v，want ErrSourceDisabled", err)
	}
}
