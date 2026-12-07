package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/source"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

type replayEnv struct {
	t      *testing.T
	db     *store.DB
	mux    http.Handler
	ns     string
	slug   string
	src    *source.Service
	cookie *http.Cookie
}

func newReplayEnv(t *testing.T) *replayEnv {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	user := &store.User{ID: store.NewUserID(), Username: "replay", CreatedAt: store.Now()}
	ns, err := db.RegisterUser(ctx, user)
	if err != nil {
		t.Fatalf("register user: %v", err)
	}
	capDef := &store.CapabilityVersion{NamespaceID: ns.ID, Name: "review", Version: 1}
	capDef.Spec.Params = json.RawMessage(`{"type":"object"}`)
	capDef.Spec.Run.Entrypoint = "run.sh"
	capDef.Spec.Run.Files = map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"}
	if err := db.CreateCapability(ctx, capDef); err != nil {
		t.Fatalf("create capability: %v", err)
	}
	src := &store.Source{
		NamespaceID: ns.ID, Name: "entry", Kind: store.SourceKindManual, Enabled: true,
		Targets: []sourcespec.Target{{Capability: "review"}},
		Config:  json.RawMessage(`{"payloadSchema":{"type":"object","required":["environment"]}}`),
	}
	if err := db.CreateSource(ctx, src); err != nil {
		t.Fatalf("create source: %v", err)
	}

	router := route.New(db)
	deps := &serverDeps{
		DB: db, Router: router, Sources: source.New(db, router),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: nowMilli,
	}
	sm := auth.NewSessionManager(db, 0, false)
	sess, err := sm.Create(user.ID, "replay test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	deps.Session = sm.Middleware
	mux := http.NewServeMux()
	newTaskAPI(deps).register(mux)
	return &replayEnv{
		t: t, db: db, mux: mux, ns: ns.ID, slug: ns.Slug, src: deps.Sources,
		cookie: &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token},
	}
}

func (e *replayEnv) do(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var req *http.Request
	if body == nil {
		req = httptest.NewRequest(method, path, nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		req = httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(e.cookie)
	rr := httptest.NewRecorder()
	e.mux.ServeHTTP(rr, req)
	return rr
}

func (e *replayEnv) replayPath(eventID string) string {
	return "/v1/namespaces/" + e.slug + "/events/" + eventID + "/replay"
}

func (e *replayEnv) fire(payload string) *source.Receipt {
	e.t.Helper()
	receipt, err := e.src.Fire(context.Background(), e.ns, "entry", json.RawMessage(payload))
	if err != nil {
		e.t.Fatalf("fire: %v", err)
	}
	return receipt
}

func TestReplayEventHTTP(t *testing.T) {
	env := newReplayEnv(t)
	origin := env.fire(`{"environment":"prod"}`)
	if len(origin.Tasks) != 1 {
		t.Fatalf("前置：fire 应建 1 条任务，得到 %+v", origin)
	}

	rr := env.do(http.MethodPost, env.replayPath(origin.EventID), map[string]any{"dryRun": true})
	if rr.Code != http.StatusOK {
		t.Fatalf("dryRun = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc := decodeJSON(t, rr)
	if doc["dryRun"] != true || doc["replayedFromEventId"] != origin.EventID {
		t.Fatalf("dryRun 文档 = %v", doc)
	}
	if doc["eventId"] != "" || doc["traceId"] != "" {
		t.Fatalf("dryRun 不该给 eventId/traceId: %v", doc)
	}
	if targets, _ := doc["targets"].([]any); len(targets) != 1 {
		t.Fatalf("dryRun targets = %v，want 1 条", doc["targets"])
	}

	rr = env.do(http.MethodPost, env.replayPath(origin.EventID), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("replay = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	doc = decodeJSON(t, rr)
	newEventID, _ := doc["eventId"].(string)
	newTraceID, _ := doc["traceId"].(string)
	if doc["dryRun"] != false || doc["replayedFromEventId"] != origin.EventID {
		t.Fatalf("重放文档 = %v", doc)
	}
	if newEventID == "" || newEventID == origin.EventID || newTraceID == origin.TraceID {
		t.Fatalf("重放必须给新的 event/trace: %v", doc)
	}
	if tasks, _ := doc["tasks"].([]any); len(tasks) != 1 {
		t.Fatalf("重放回执 tasks = %v，want 1 条", doc["tasks"])
	}

	rr = env.do(http.MethodGet, "/v1/namespaces/"+env.slug+"/events?trace="+newTraceID, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("list events = %d (body=%s)", rr.Code, rr.Body.String())
	}
	list := decodeJSON(t, rr)
	items, _ := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("新 trace 的事件数 = %d, want 1 (body=%s)", len(items), rr.Body.String())
	}
	spec := nodeObject(t, items[0].(map[string]any), "spec")
	if spec["replayedFromEventId"] != origin.EventID {
		t.Fatalf("spec.replayedFromEventId = %v, want %v", spec["replayedFromEventId"], origin.EventID)
	}

	rr = env.do(http.MethodGet, "/v1/namespaces/"+env.slug+"/events?trace="+origin.TraceID, nil)
	items, _ = decodeJSON(t, rr)["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("原 trace 的事件丢了: %s", rr.Body.String())
	}
	spec = nodeObject(t, items[0].(map[string]any), "spec")
	if spec["replayedFromEventId"] != nil {
		t.Fatalf("非重放事件的 replayedFromEventId 必须是 null，得到 %v", spec["replayedFromEventId"])
	}
}

func TestReplayEventHTTPErrors(t *testing.T) {
	env := newReplayEnv(t)
	origin := env.fire(`{"other":1}`)

	rr := env.do(http.MethodPost, env.replayPath("ev_missing"), nil)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("不存在的事件 = %d, want 404 (body=%s)", rr.Code, rr.Body.String())
	}

	rr = env.do(http.MethodPost, env.replayPath(origin.EventID), map[string]any{"unknown": 1})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("未知字段 = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
	}

	observations, err := env.db.ListEvents(context.Background(), env.ns, origin.TraceID, store.EventPruneSource, 10)
	if err != nil || len(observations) == 0 {
		t.Fatalf("前置：原 trace 必须有剪枝留痕 n=%d err=%v", len(observations), err)
	}
	rr = env.do(http.MethodPost, env.replayPath(observations[0].ID), nil)
	if rr.Code != http.StatusConflict || reasonOf(t, rr) != reasonEventNotReplayable {
		t.Fatalf("重放观察行 = %d reason %q, want 409 %q (body=%s)",
			rr.Code, reasonOf(t, rr), reasonEventNotReplayable, rr.Body.String())
	}
}
