package store

import (
	"context"
	"encoding/json"
	"testing"
)

func TestAcceptSourceEventRecordsReplayCorrelation(t *testing.T) {
	e := newIngressEnv(t)
	ctx := context.Background()

	in := e.inputs("", "tr_replay_new", "entry", 2000)
	in.ReplayedFromEventID = "ev_origin_1"
	in.Origin = EventOriginTest
	raw, first, err := e.db.AcceptSourceEvent(ctx, in)
	if err != nil || !first {
		t.Fatalf("accept replay: first=%v err=%v", first, err)
	}
	var rec SourceEventReceipt
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	if rec.ReplayedFrom != "ev_origin_1" {
		t.Fatalf("receipt.replayedFromEventId = %q, want ev_origin_1", rec.ReplayedFrom)
	}
	got, err := e.db.GetEvent(ctx, e.nsID, rec.EventID)
	if err != nil {
		t.Fatalf("get replayed event: %v", err)
	}
	if got.ReplayedFrom != "ev_origin_1" {
		t.Fatalf("GetEvent.replayedFrom = %q, want ev_origin_1（行投影必须与 receipt 同源）", got.ReplayedFrom)
	}
	if got.TraceID != "tr_replay_new" || got.Origin != EventOriginTest {
		t.Fatalf("重放事件的事实 = trace %q origin %q，want tr_replay_new / %s", got.TraceID, got.Origin, EventOriginTest)
	}
	rows, err := e.db.ListEventsWithOrigin(ctx, e.nsID, "", "", EventOriginTest, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list events: n=%d err=%v", len(rows), err)
	}
	if rows[0].ReplayedFrom != "ev_origin_1" {
		t.Fatalf("列表投影丢掉了 replayedFrom（%q）", rows[0].ReplayedFrom)
	}

	plain := e.inputs("", "tr_plain", "entry", 2001)
	raw, _, err = e.db.AcceptSourceEvent(ctx, plain)
	if err != nil {
		t.Fatalf("accept plain: %v", err)
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode plain receipt: %v", err)
	}
	got, err = e.db.GetEvent(ctx, e.nsID, rec.EventID)
	if err != nil {
		t.Fatalf("get plain event: %v", err)
	}
	if got.ReplayedFrom != "" {
		t.Fatalf("非重放事件的 replayedFrom = %q，必须为空", got.ReplayedFrom)
	}
}
