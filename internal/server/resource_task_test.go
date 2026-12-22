package server

// Task / Event / Trace / logs / emissions / console events 的 HTTP 验收（W-task）。
//
// 覆盖的**契约点**（不是实现细节）：
//   - Task 是只读系统对象：信封四键 + metadata 无 resourceVersion（无 CAS 事实）+ status.phase 小写；
//   - 未解析派发失败（downstream_missing）：attempt=0、没有 nodeName/lease/startedAt、
//     result.error.reason 是封闭码、**不公开 version 0 / 不造 digest**（S1/E1）；
//   - 空列表恒 `[]`（items / lines / artifacts），不是 null；
//   - cancel / abandon 走 store.RequestCancel：未知 task 404、已知 pending 任务落终态且相位可读回；
//   - logs 参数域封闭（tailLines 0..5000、sinceSeconds >= 0），无档案 = 200 + attempt 0 + lines []；
//   - emissions 形状 `{metadata, items}`、默认最新在前、limit+continue 可翻页、游标绑 task；
//   - console events：缺 namespace 400、`*` 跨 ns 汇总、坏游标 400、游标不能跨 ns 复用。
//
// 本文件的夹具全部用**真库 + 真 ServeMux**（不起 WebSocket）：日志的「无档案」分支
// 用空 Hub 就能验（帧内容属于 ws 包自己的测试）。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/store"
	"github.com/zzjcool/anotify/internal/ws"
)

// taskResUserID 是夹具里那个已登录用户（AuthorizeNamespace 会核它存在）。
const taskResUserID = "usr_taskres"

// taskResEnv 是一套跑起来的执行事实读取域。
type taskResEnv struct {
	t   *testing.T
	db  *store.DB
	mux *http.ServeMux
	ns  string // 主命名空间 id（store 事实表引用）
	ns2 string // 第二个命名空间 id（隔离 / 跨 ns 汇总用例）
	// nsSlug 是主命名空间的对外名字（URL 与 metadata.namespace）。
	nsSlug string
	cap    string // 主命名空间里的能力行 id（tasks.capability_id 有外键）
	// deps 是装配指针：logs 用例要把 taskAPI 的 Hub 换成「背后有真 WebSocket 会话」
	// 的那一个（handler 在请求期读 a.d.Hub，注册后再改也生效）。
	deps *serverDeps
	// api 是挂到 mux 上的那个 taskAPI：并发上限等进程级状态在它身上，用例要能预占。
	api *taskAPI
	// savedTails 是后台写者落库后的信号（断言等它，不轮询）。
	savedTails chan store.TaskLogTail
}

// newTaskResEnv 建库 / 用户 / 两个命名空间 + 一条能力行 + 挂好路由。
func newTaskResEnv(t *testing.T) *taskResEnv {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "anotify.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.CreateUser(&store.User{ID: taskResUserID, Username: "task-res-tester", CreatedAt: store.Now()}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	primary, err := db.CreateNamespace(ctx, "taskres", "Task 资源")
	if err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	second, err := db.CreateNamespace(ctx, "taskres-b", "Task 资源 B")
	if err != nil {
		t.Fatalf("create second namespace: %v", err)
	}
	env := &taskResEnv{t: t, db: db, ns: primary.ID, ns2: second.ID, nsSlug: primary.Slug}
	env.cap = env.seedCapability(primary.ID, "review", 1, "sha256:taskres")

	deps := &serverDeps{
		DB:  db,
		Hub: ws.NewHub(db, nil),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		// serverDeps.Now 是毫秒（D1）。会话中间件直接注入已登录身份：本文件的验收点是
		// 资源语义，「路由确实被 session 包裹」由 TestTaskResourceRoutesAreSessionWrapped 单独证明。
		Now: func() int64 { return store.Now() * 1000 },
		Session: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserID(r.Context(), taskResUserID)))
			})
		},
	}
	// 尾段快照由后台写者落库（#810 review）：断言要用 env.waitLogTail 等信号。
	env.savedTails = make(chan store.TaskLogTail, 16)
	deps.LogTails = startTestLogTails(t, db, env.savedTails)
	api := newTaskAPI(deps)
	mux := http.NewServeMux()
	api.register(mux)
	env.mux = mux
	env.deps = deps
	env.api = api
	return env
}

// startTestLogTails 起一条生产同形的尾段写者；published 用于让断言等落库信号。
func startTestLogTails(t *testing.T, db *store.DB, saved chan<- store.TaskLogTail) *logTailWriter {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	writer := newLogTailWriter(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	writer.published = func(tail store.TaskLogTail) {
		select {
		case saved <- tail:
		default:
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return writer
}

// waitLogTail 等后台写者真的把 (task, attempt) 的快照落库，再按库里的结果断言。
func (e *taskResEnv) waitLogTail(taskID string, attempt int) *store.TaskLogTail {
	e.t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case tail := <-e.savedTails:
			if tail.TaskID != taskID || tail.Attempt != attempt {
				continue
			}
			stored, err := e.db.GetTaskLogTail(context.Background(), taskID, attempt)
			if err != nil {
				e.t.Fatalf("写者报告已落库但读不到（task=%s attempt=%d）：%v", taskID, attempt, err)
			}
			return stored
		case <-timeout.C:
			e.t.Fatalf("尾段快照没有落库（task=%s attempt=%d）", taskID, attempt)
			return nil
		}
	}
}

// do 发一个请求（body 为 string 时按原样发送，便于构造坏 JSON）。
func (e *taskResEnv) do(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, path, taskResRequestBody(e.t, body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	e.mux.ServeHTTP(rr, req)
	return rr
}

// tasksPath 是主命名空间的任务集合路径。
func (e *taskResEnv) tasksPath() string { return "/v1/namespaces/" + e.ns + "/tasks" }

// taskPath 是某条任务在**指定**命名空间下的路径。
func (e *taskResEnv) taskPath(ns, id, suffix string) string {
	return "/v1/namespaces/" + ns + "/tasks/" + id + suffix
}

// seedCapability 直接插一条能力行（tasks.capability_id 的外键目标）。
//
// 不走 CreateCapability：本文件的用例不关心能力正文，只关心任务行钉住的身份。
func (e *taskResEnv) seedCapability(ns, name string, version int, digest string) string {
	e.t.Helper()
	return e.seedCapabilitySpec(ns, name, version, digest, `{}`)
}

func (e *taskResEnv) seedCapabilitySpec(ns, name string, version int, digest, spec string) string {
	e.t.Helper()
	id := "capv_" + strings.ReplaceAll(digest, ":", "_") + "_" + name
	if _, err := e.db.Exec(
		`INSERT INTO capability_versions (id, namespace_id, name, version, spec, digest, fold_key, created_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		id, ns, name, version, spec, digest, "fold_"+id, store.Now()); err != nil {
		e.t.Fatalf("seed capability: %v", err)
	}
	return id
}

// seededTask 是插一条任务行时可改的字段（零值 = 该列的默认值）。
type seededTask struct {
	ns         string
	trace      string
	capID      string // 空串 + unresolved = 未解析派发失败（落 NULL）
	unresolved bool
	capName    string
	version    int
	digest     string
	params     string
	phase      string
	attempt    int
	parent     string
	nodeName   string
	summary    string
	errText    string
	artifacts  string // 空 = []
	result     string // 空 = 没有结果事实
	waiting    string
	nextAt     *int64
	startedAt  *int64
	finished   *int64
	leaseAt    *int64
	configRev  int64
	nsVarsRev  int64
	createdAt  int64
}

// insertTask 插一条真实任务行并返回它的 id。
func (e *taskResEnv) insertTask(in seededTask) string {
	e.t.Helper()
	if in.ns == "" {
		in.ns = e.ns
	}
	if in.trace == "" {
		in.trace = "trace_taskres"
	}
	if in.capName == "" {
		in.capName = "review"
	}
	if in.capID == "" && !in.unresolved {
		in.capID = e.cap
	}
	if in.version == 0 && in.capID != "" {
		in.version = 1
	}
	if in.digest == "" && in.capID != "" {
		in.digest = "sha256:taskres"
	}
	if in.phase == "" {
		in.phase = store.TaskPending
	}
	if in.params == "" {
		in.params = `{"file":"a.go"}`
	}
	if in.artifacts == "" {
		in.artifacts = "[]"
	}
	if in.createdAt == 0 {
		in.createdAt = store.Now()
	}
	id := store.NewTaskID()
	var capID any
	if in.capID != "" {
		capID = in.capID
	}
	var parent any
	if in.parent != "" {
		parent = in.parent
	}
	if _, err := e.db.Exec(
		`INSERT INTO tasks
		   (id, namespace_id, trace_id, parent_task_id, capability_id, capability, version, digest, params,
		    phase, attempt, node_id, node_name, config_revision, max_attempts, lease_until,
		    waiting_reason, next_attempt_at, summary, artifacts, error, created_at, started_at, finished_at,
		    namespace_vars_revision, result_json)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, in.ns, in.trace, parent, capID, in.capName, in.version, in.digest, in.params,
		in.phase, in.attempt, in.nodeName, in.configRev, 3, in.leaseAt,
		in.waiting, in.nextAt, in.summary, in.artifacts, in.errText, in.createdAt, in.startedAt, in.finished,
		in.nsVarsRev, in.result); err != nil {
		e.t.Fatalf("insert task: %v", err)
	}
	return id
}

// seedEmit 插一条 emit 落库事实（回执原样进 result 列）。
func (e *taskResEnv) seedEmit(taskID string, emitID *string, toRef, result string, createdAt int64) string {
	e.t.Helper()
	id := "emt_" + toRef + "_" + store.NewTaskID()
	if _, err := e.db.Exec(
		`INSERT INTO emits (id, task_id, emit_id, to_ref, data, result, created_at) VALUES (?,?,?,?,?,?,?)`,
		id, taskID, emitID, toRef, `{}`, result, createdAt); err != nil {
		e.t.Fatalf("seed emit: %v", err)
	}
	return id
}

// seedEvent 插一条事件行（source='route' 即剪枝留痕）。
func (e *taskResEnv) seedEvent(ns, traceID, source, eventType, payload, reason string, createdAt int64) string {
	e.t.Helper()
	if ns == "" {
		ns = e.ns
	}
	if payload == "" {
		payload = "{}"
	}
	if reason == "" {
		reason = store.EventReasonIngested
	}
	id := store.NewEventID()
	if _, err := e.db.Exec(
		`INSERT INTO events (id, namespace_id, trace_id, source, type, payload, reason, created_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		id, ns, traceID, source, eventType, payload, reason, createdAt); err != nil {
		e.t.Fatalf("seed event: %v", err)
	}
	return id
}

// trBody 解码响应体。
func trBody(t testFailer, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v (code=%d body=%s)", err, rr.Code, rr.Body.String())
	}
	return out
}

// trWant 断言状态码并解码。
func trWant(t testFailer, rr *httptest.ResponseRecorder, code int) map[string]any {
	t.Helper()
	if rr.Code != code {
		t.Fatalf("status = %d, want %d (body=%s)", rr.Code, code, rr.Body.String())
	}
	return trBody(t, rr)
}

func trObject(t *testing.T, doc map[string]any, path ...string) map[string]any {
	t.Helper()
	cur := trValue(t, doc, path...)
	obj, ok := cur.(map[string]any)
	if !ok {
		t.Fatalf("path %v 不是对象: %T", path, cur)
	}
	return obj
}

// trValue 按路径取任意值（缺失即失败）。
func trValue(t testFailer, doc map[string]any, path ...string) any {
	t.Helper()
	var cur any = doc
	for _, key := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("path %v 在 %q 处不是对象: %T", path, key, cur)
		}
		v, ok := obj[key]
		if !ok {
			t.Fatalf("path %v 缺键 %q（doc=%v）", path, key, doc)
		}
		cur = v
	}
	return cur
}

// trArray 按路径取数组。
func trArray(t *testing.T, doc map[string]any, path ...string) []any {
	t.Helper()
	cur := trValue(t, doc, path...)
	arr, ok := cur.([]any)
	if !ok {
		t.Fatalf("path %v 不是数组: %T (%v)", path, cur, cur)
	}
	return arr
}

// trString 按路径取字符串。
func trString(t testFailer, doc map[string]any, path ...string) string {
	t.Helper()
	cur := trValue(t, doc, path...)
	s, ok := cur.(string)
	if !ok {
		t.Fatalf("path %v 不是字符串: %T (%v)", path, cur, cur)
	}
	return s
}

// trNumber 按路径取数字。
func trNumber(t *testing.T, doc map[string]any, path ...string) float64 {
	t.Helper()
	cur := trValue(t, doc, path...)
	n, ok := cur.(float64)
	if !ok {
		t.Fatalf("path %v 不是数字: %T (%v)", path, cur, cur)
	}
	return n
}

// trReason 断言 Status 响应体的 code/reason。
func trReason(t testFailer, rr *httptest.ResponseRecorder, code int, reason string) map[string]any {
	t.Helper()
	doc := trWant(t, rr, code)
	if got := trString(t, doc, "kind"); got != kindStatus {
		t.Fatalf("kind = %q, want %q (body=%s)", got, kindStatus, rr.Body.String())
	}
	if got := trString(t, doc, "reason"); got != reason {
		t.Fatalf("reason = %q, want %q (body=%s)", got, reason, rr.Body.String())
	}
	return doc
}

// taskResRequestBody 把 body 编成 io.Reader（string 原样发）。
func taskResRequestBody(t *testing.T, body any) io.Reader {
	t.Helper()
	switch v := body.(type) {
	case nil:
		return nil
	case string:
		return strings.NewReader(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("encode body: %v", err)
		}
		return strings.NewReader(string(raw))
	}
}

// ---------- 用例 ----------

// TestTaskResourceListEmptyIsArray 空列表是 `[]` 而不是 null（前端把它当"未连接"）。
func TestTaskResourceListEmptyIsArray(t *testing.T) {
	env := newTaskResEnv(t)
	rr := env.do(http.MethodGet, env.tasksPath(), nil)
	if !strings.Contains(rr.Body.String(), `"items":[]`) {
		t.Fatalf("空列表必须是 items:[]（不是 null）: %s", rr.Body.String())
	}
	doc := trWant(t, rr, http.StatusOK)
	if got := trString(t, doc, "kind"); got != "TaskList" {
		t.Fatalf("kind = %q, want TaskList", got)
	}
	if got := trString(t, doc, "apiVersion"); got != apiVersionV1 {
		t.Fatalf("apiVersion = %q, want %q", got, apiVersionV1)
	}
	if items := trArray(t, doc, "items"); len(items) != 0 {
		t.Fatalf("items 应空，得到 %d 条", len(items))
	}
}

// TestTaskResourceGetEnvelopeFacts 单 Task 信封：四键 + 事实投影（无 resourceVersion）。
func TestTaskResourceGetEnvelopeFacts(t *testing.T) {
	env := newTaskResEnv(t)
	now := store.Now()
	nextAt := now + 30
	parent := env.insertTask(seededTask{phase: store.TaskSucceeded, attempt: 1, errText: ""})
	taskID := env.insertTask(seededTask{
		phase:     store.TaskPending,
		parent:    parent,
		waiting:   store.WaitingForSlot,
		nextAt:    &nextAt,
		configRev: 7,
		nsVarsRev: 12,
		createdAt: now,
	})

	doc := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, ""), nil), http.StatusOK)
	for _, key := range []string{"apiVersion", "kind", "metadata", "spec", "status"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("信封缺 %q 键: %v", key, doc)
		}
	}
	if got := trString(t, doc, "kind"); got != "Task" {
		t.Fatalf("kind = %q, want Task", got)
	}
	meta := trObject(t, doc, "metadata")
	if got := trString(t, meta, "name"); got != taskID {
		t.Fatalf("metadata.name = %q, want %q", got, taskID)
	}
	if got := trString(t, meta, "namespace"); got != env.nsSlug {
		t.Fatalf("metadata.namespace = %q, want 路径身份（slug）%q", got, env.nsSlug)
	}
	if got := trString(t, meta, "uid"); got != taskID {
		t.Fatalf("metadata.uid = %q, want %q", got, taskID)
	}
	if got := trString(t, meta, "creationTimestamp"); got == "" {
		t.Fatal("metadata.creationTimestamp 不能为空（有真实 created_at）")
	}
	// Task 没有 resource_version 列（无 CAS）：不得编造令牌。
	if rv, ok := meta["resourceVersion"]; ok {
		t.Fatalf("Task 不该有 metadata.resourceVersion（无 CAS 事实），得到 %v", rv)
	}

	spec := trObject(t, doc, "spec")
	if got := trString(t, spec, "traceUID"); got != "trace_taskres" {
		t.Fatalf("spec.traceUID = %q", got)
	}
	if got := trString(t, spec, "parentTaskId"); got != parent {
		t.Fatalf("spec.parentTaskId = %q, want %q", got, parent)
	}
	capRef := trObject(t, spec, "capability")
	if got := trString(t, capRef, "name"); got != "review" {
		t.Fatalf("spec.capability.name = %q", got)
	}
	if got := trNumber(t, capRef, "version"); got != 1 {
		t.Fatalf("spec.capability.version = %v, want 1", got)
	}
	if got := trString(t, capRef, "digest"); got != "sha256:taskres" {
		t.Fatalf("spec.capability.digest = %q", got)
	}
	params := trObject(t, spec, "params")
	if got := trString(t, params, "file"); got != "a.go" {
		t.Fatalf("spec.params.file = %q", got)
	}

	status := trObject(t, doc, "status")
	if got := trString(t, status, "phase"); got != store.TaskPending {
		t.Fatalf("status.phase = %q, want %q（小写）", got, store.TaskPending)
	}
	if got := trString(t, status, "waitingReason"); got != store.WaitingForSlot {
		t.Fatalf("status.waitingReason = %q", got)
	}
	if got := trString(t, status, "nextAttemptAt"); got == "" {
		t.Fatal("status.nextAttemptAt 有真实事实时必须给时间")
	}
	if got := trNumber(t, status, "attempt"); got != 0 {
		t.Fatalf("status.attempt = %v, want 0", got)
	}
	if got := trNumber(t, status, "maxAttempts"); got != 3 {
		t.Fatalf("status.maxAttempts = %v, want 3", got)
	}
	if got := trString(t, status, "configRevision"); got != "7" {
		t.Fatalf("status.configRevision = %q, want \"7\"（配置生效版本是字符串）", got)
	}
	if got := trString(t, status, "namespaceVarsRevision"); got != "12" {
		t.Fatalf("status.namespaceVarsRevision = %q, want \"12\"", got)
	}
	if got := status["nodeName"]; got != nil {
		t.Fatalf("没有执行节点时 status.nodeName 必须是 null，得到 %v", got)
	}
	if got := status["startedAt"]; got != nil {
		t.Fatalf("没有执行时间时 status.startedAt 必须是 null，得到 %v", got)
	}
	result := trObject(t, status, "result")
	if got := trArray(t, result, "artifacts"); len(got) != 0 {
		t.Fatalf("result.artifacts 应为空数组，得到 %v", got)
	}
	if got := result["error"]; got != nil {
		t.Fatalf("没有失败事实时 result.error 必须是 null，得到 %v", got)
	}
}

// TestTaskResourceDownstreamMissingShape 未解析派发失败：attempt 0 + 无执行事实 + 不公开 version 0。
func TestTaskResourceDownstreamMissingShape(t *testing.T) {
	env := newTaskResEnv(t)
	finished := store.Now()
	taskID := env.insertTask(seededTask{
		unresolved: true, // 未解析：capability_id 落 NULL
		capName:    "fixer",
		version:    0,
		digest:     "",
		phase:      store.TaskFailed,
		attempt:    0,
		errText:    "downstream_missing",
		finished:   &finished,
	})

	doc := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, ""), nil), http.StatusOK)
	spec := trObject(t, doc, "spec")
	// S1/E1：失败 Task 必须保留**请求 basename**（否则「想调什么」这个事实就丢了），
	// 但没有解析出能力行 → version / digest 必须省略，不能公开哨兵 0 或编一个 hash。
	capi := trObject(t, spec, "capability")
	if got := trString(t, capi, "name"); got != "fixer" {
		t.Fatalf("spec.capability.name = %q, want 请求 basename fixer", got)
	}
	if got, ok := capi["version"]; ok && got != nil {
		t.Fatalf("未声明版本必须省略 version，得到 %v", got)
	}
	if got, ok := capi["digest"]; ok && got != nil && got != "" {
		t.Fatalf("未解析能力必须省略 digest，得到 %v", got)
	}
	status := trObject(t, doc, "status")
	if got := trString(t, status, "phase"); got != store.TaskFailed {
		t.Fatalf("status.phase = %q, want failed", got)
	}
	if got := trNumber(t, status, "attempt"); got != 0 {
		t.Fatalf("status.attempt = %v, want 0", got)
	}
	for _, key := range []string{"nodeName", "leaseExpiresAt", "startedAt"} {
		if got := status[key]; got != nil {
			t.Fatalf("未解析失败没有 %s 事实，必须是 null，得到 %v", key, got)
		}
	}
	if got := trArray(t, status, "result", "artifacts"); len(got) != 0 {
		t.Fatalf("result.artifacts 应为空数组，得到 %v", got)
	}
	errDoc := trObject(t, status, "result", "error")
	if got := trString(t, errDoc, "reason"); got != "downstream_missing" {
		t.Fatalf("result.error.reason = %q, want downstream_missing", got)
	}
}

// TestTaskResourceCancelUnknownIs404 未知 / 跨命名空间的任务 id 一律 404（不可探测）。
func TestTaskResourceCancelUnknownIs404(t *testing.T) {
	env := newTaskResEnv(t)
	trReason(t, env.do(http.MethodPost, env.taskPath(env.ns, "tsk_doesnotexist", "/cancel"), nil),
		http.StatusNotFound, reasonNotFound)

	// 任务真实存在，但不在这个命名空间：同样 404（不是 403）。
	taskID := env.insertTask(seededTask{})
	trReason(t, env.do(http.MethodPost, env.taskPath(env.ns2, taskID, "/cancel"), nil),
		http.StatusNotFound, reasonNotFound)
	if task, err := env.db.GetTask(context.Background(), env.ns, taskID); err != nil || task.Phase != store.TaskPending {
		t.Fatalf("跨 ns 的取消请求不得改动任务: err=%v task=%+v", err, task)
	}
}

// TestTaskResourceCancelHumanReasonIsCancelled 契约：TaskActionRequest.reason 是**人话**，
// 不是封闭码。取消必须落 cancelled，人话原因作为取消事实/响应说明可读
// （#336：`{"reason":"e2e 运行中取消"}` 曾被误判成 abandoned）。
func TestTaskResourceCancelHumanReasonIsCancelled(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{})

	const human = "e2e 运行中取消"
	doc := trWant(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/cancel"),
		map[string]any{"reason": human}), http.StatusOK)
	if got := trString(t, doc, "status", "phase"); got != store.TaskCancelled {
		t.Fatalf("status.phase = %q，want cancelled（人话 reason 不是放弃）", got)
	}
	// 人话原因不冒充封闭码：reason 为空，说明段是人话。
	errDoc := trObject(t, doc, "status", "result", "error")
	if got := trString(t, errDoc, "reason"); got != "" {
		t.Fatalf("人话原因不该冒充 reason 码: %q（%#v）", got, errDoc)
	}
	if got := trString(t, errDoc, "message"); got != human {
		t.Fatalf("status.result.error.message = %q，want %q", got, human)
	}
	stored, err := env.db.GetTask(context.Background(), env.ns, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Phase != store.TaskCancelled {
		t.Fatalf("库里的 phase = %q，want cancelled", stored.Phase)
	}
	if stored.CancelReason != human {
		t.Fatalf("cancel_reason = %q，want 原样人话 %q", stored.CancelReason, human)
	}
	// 终态任务不能再停：仍是调用方可理解的 409。
	trReason(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/cancel"), nil),
		http.StatusConflict, reasonConflict)
}

// TestTaskResourceCancelPendingBecomesCancelled pending 任务：取消直接终态（没有执行者要等 ack）。
func TestTaskResourceCancelPendingBecomesCancelled(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{})

	doc := trWant(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/cancel"), nil), http.StatusOK)
	if got := trString(t, doc, "kind"); got != "Task" {
		t.Fatalf("kind = %q, want Task", got)
	}
	if got := trString(t, doc, "status", "phase"); got != store.TaskCancelled {
		t.Fatalf("响应里的 status.phase = %q, want cancelled", got)
	}
	stored, err := env.db.GetTask(context.Background(), env.ns, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Phase != store.TaskCancelled {
		t.Fatalf("库里的 phase = %q, want cancelled", stored.Phase)
	}
	if stored.CancelReason != "cancelled_by_user" {
		t.Fatalf("cancel_reason = %q, want cancelled_by_user", stored.CancelReason)
	}
	if stored.StopIntent != store.StopIntentCancel {
		t.Fatalf("stop_intent = %q, want %q", stored.StopIntent, store.StopIntentCancel)
	}
	// 终态任务不能再取消：这是调用方可理解的冲突，不是 500。
	trReason(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/cancel"), nil),
		http.StatusConflict, reasonConflict)
}

// TestTaskResourceAbandonPendingBecomesAbandoned abandon 用 abandoned_by_user，不走 cancel 的原因码。
func TestTaskResourceAbandonPendingBecomesAbandoned(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{})

	doc := trWant(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/abandon"), `{"reason":"give up"}`), http.StatusOK)
	if got := trString(t, doc, "status", "phase"); got != store.TaskAbandoned {
		t.Fatalf("status.phase = %q, want abandoned", got)
	}
	stored, err := env.db.GetTask(context.Background(), env.ns, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Phase != store.TaskAbandoned {
		t.Fatalf("库里的 phase = %q, want abandoned", stored.Phase)
	}
	if stored.CancelReason != "give up" {
		t.Fatalf("cancel_reason = %q, want 调用方给的 reason（不被覆盖）", stored.CancelReason)
	}
	if stored.StopIntent != store.StopIntentAbandon {
		t.Fatalf("stop_intent = %q, want %q", stored.StopIntent, store.StopIntentAbandon)
	}
}

// TestTaskResourceLogsParamBounds 参数域封闭：越界一律 400（不归一成「0 = 不限」）。
func TestTaskResourceLogsParamBounds(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{})
	base := env.taskPath(env.ns, taskID, "/logs")
	for _, q := range []string{
		"?tailLines=-1",
		"?tailLines=5001",
		"?tailLines=abc",
		"?sinceSeconds=-1",
	} {
		trReason(t, env.do(http.MethodGet, base+q, nil), http.StatusBadRequest, reasonBadRequest)
	}
	// 边界值是合法的（0 = 不限，5000 = 上限），不该 400。
	for _, q := range []string{"?tailLines=0", "?tailLines=5000", "?sinceSeconds=0"} {
		if rr := env.do(http.MethodGet, base+q, nil); rr.Code == http.StatusBadRequest {
			t.Fatalf("%s 是合法参数，不该 400: %s", q, rr.Body.String())
		}
	}
	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns, "tsk_missing", "/logs"), nil),
		http.StatusNotFound, reasonNotFound)
}

// TestTaskResourceLogsPreviousNoneIs200Empty 钉住 G3-D3 的**唯一**空结果例外：
// `previous=true` 且没有上一次执行 → 200 + attempt 0 + lines []。
func TestTaskResourceLogsPreviousNoneIs200Empty(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{}) // 还没 grant：没有 attempt 行，也没有「上一次」

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?previous=true", nil)
	if !strings.Contains(rr.Body.String(), `"lines":[]`) {
		t.Fatalf("previous-none 时 lines 必须是 []（不是 null）: %s", rr.Body.String())
	}
	doc := trWant(t, rr, http.StatusOK)
	if got := trNumber(t, doc, "attempt"); got != 0 {
		t.Fatalf("previous-none 时 attempt = %v, want 0", got)
	}
	if got := doc["truncated"]; got != false {
		t.Fatalf("previous-none 时 truncated 必须是 false，得到 %v", got)
	}
	if got := trString(t, doc, "taskId"); got != taskID {
		t.Fatalf("taskId = %q, want %q", got, taskID)
	}
}

// TestTaskResourceLogsNoAttemptIs410 任务还没有任何 attempt 行 = **没有档案** → 410。
//
// 这是 G3-D3 的 noarchive410：以前这里回 200 空 lines，把「日志根本不存在」伪装成
// 「这次脚本什么都没打印」——两种情况的处置完全不同（前者查节点/GC，后者查脚本）。
// 唯一允许的 200 空只有上面的 previous-none（见上一条用例）。
func TestTaskResourceLogsNoAttemptIs410(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{}) // 还没 grant：没有 attempt 行

	for _, q := range []string{"", "?tailLines=10&sinceSeconds=60"} {
		rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+q, nil)
		body := trWant(t, rr, http.StatusGone)
		if got := trNumber(t, body, "code"); got != http.StatusGone {
			t.Fatalf("Status.code = %v, want 410", got)
		}
		if got := trString(t, body, "reason"); got != protocol.LogsErrNoLocalArchive {
			t.Fatalf("reason = %q, want %q", got, protocol.LogsErrNoLocalArchive)
		}
		if strings.Contains(rr.Body.String(), `"lines"`) {
			t.Fatalf("410 不该伪造 lines：%s", rr.Body.String())
		}
	}
}

// TestTaskResourceEmissionsEmptyShape 空是 `{metadata:{},items:[]}`。
func TestTaskResourceEmissionsEmptyShape(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{})

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/emissions"), nil)
	if !strings.Contains(rr.Body.String(), `"items":[]`) {
		t.Fatalf("空 emissions 必须是 items:[]（不是 null）: %s", rr.Body.String())
	}
	doc := trWant(t, rr, http.StatusOK)
	if meta := trObject(t, doc, "metadata"); len(meta) != 0 {
		t.Fatalf("首页没有更旧的行时 metadata 应为空对象，得到 %v", meta)
	}
	if items := trArray(t, doc, "items"); len(items) != 0 {
		t.Fatalf("items 应空，得到 %d 条", len(items))
	}
	// 未知任务 / 跨 ns 的任务 id → 404（子资源同样按命名空间作用域）。
	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns, "tsk_missing", "/emissions"), nil),
		http.StatusNotFound, reasonNotFound)
	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns2, taskID, "/emissions"), nil),
		http.StatusNotFound, reasonNotFound)
}

// TestTaskResourceEmissionsShapeAndCursor 默认最新在前 + 回执字段原样投影 + limit/continue 翻页。
func TestTaskResourceEmissionsShapeAndCursor(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{})
	otherTask := env.insertTask(seededTask{})
	base := store.Now() - 100

	// 三条真实回执：正常派发 / 剪枝（taskId=null）/ 回执坏掉（只能回退到行上确定的事实）。
	env.seedEmit(taskID, taskResPtr("emit-1"), "fixer",
		`{"taskId":"tsk_child","eventId":"evt_1","to":"fixer@2","version":2}`, base)
	env.seedEmit(taskID, nil, "notify",
		`{"taskId":null,"eventId":"evt_2","to":"notify","pruned":{"reason":"param_missing","detail":"缺少 x"}}`, base+1)
	env.seedEmit(taskID, taskResPtr("emit-3"), "broken", `not-json`, base+2)

	doc := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/emissions"), nil), http.StatusOK)
	items := trArray(t, doc, "items")
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3 (body=%s)", len(items), "")
	}
	// 最新在前：坏回执那条（created_at 最大）排第一。
	first := trObject(t, items[0].(map[string]any))
	if got := trString(t, first, "to"); got != "broken" {
		t.Fatalf("items[0].to = %q, want broken（最新在前）", got)
	}
	if got := trString(t, first, "id"); got != "emit-3" {
		t.Fatalf("items[0].id = %q, want emit-3", got)
	}
	if got := first["taskId"]; got != nil {
		t.Fatalf("回执解析失败时 taskId 必须是 null，得到 %v", got)
	}
	if got := first["pruned"]; got != nil {
		t.Fatalf("回执解析失败时 pruned 必须是 null，得到 %v", got)
	}
	if _, ok := first["eventId"]; !ok {
		t.Fatal("每条 item 必须有 eventId 键（可以为空串）")
	}

	pruned := items[1].(map[string]any)
	if got := pruned["taskId"]; got != nil {
		t.Fatalf("剪枝回执的 taskId 必须是 null（已接收、没派发），得到 %v", got)
	}
	if got := trString(t, pruned, "eventId"); got != "evt_2" {
		t.Fatalf("items[1].eventId = %q, want evt_2", got)
	}
	if got := trString(t, pruned, "pruned", "reason"); got != "param_missing" {
		t.Fatalf("items[1].pruned.reason = %q", got)
	}

	dispatched := items[2].(map[string]any)
	if got := trString(t, dispatched, "eventId"); got != "evt_1" {
		t.Fatalf("items[2].eventId = %q, want evt_1", got)
	}
	if got := trString(t, dispatched, "to"); got != "fixer@2" {
		t.Fatalf("items[2].to = %q, want 回执里的 fixer@2（不是请求里的 toRef）", got)
	}
	if got := trNumber(t, dispatched, "version"); got != 2 {
		t.Fatalf("items[2].version = %v, want 2", got)
	}
	if got := trString(t, dispatched, "taskId"); got != "tsk_child" {
		t.Fatalf("items[2].taskId = %q, want tsk_child", got)
	}

	// limit=1：只给一条 + 一个不透明 continue。
	page1 := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/emissions")+"?limit=1", nil), http.StatusOK)
	if items := trArray(t, page1, "items"); len(items) != 1 {
		t.Fatalf("limit=1 应只回一条，得到 %d", len(items))
	}
	cursor := trString(t, page1, "metadata", "continue")
	if cursor == "" {
		t.Fatal("还有更旧的行时 metadata.continue 必须非空")
	}
	page2 := trWant(t, env.do(http.MethodGet,
		env.taskPath(env.ns, taskID, "/emissions")+"?limit=1&continue="+cursor, nil), http.StatusOK)
	items2 := trArray(t, page2, "items")
	if len(items2) != 1 {
		t.Fatalf("第二页应回 1 条，得到 %d", len(items2))
	}
	if got := trString(t, items2[0].(map[string]any), "eventId"); got != "evt_2" {
		t.Fatalf("第二页第一条 eventId = %q, want evt_2（紧接游标之后）", got)
	}

	// 坏游标 / 别的任务的游标 → 400（不静默回退成第一页）。
	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/emissions")+"?continue=%21%21", nil),
		http.StatusBadRequest, reasonBadRequest)
	otherCursor := encodeCursor(emissionCursorBinding(env.ns, otherTask), "emt_x", store.Now())
	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/emissions")+"?continue="+otherCursor, nil),
		http.StatusBadRequest, reasonBadRequest)
}

// TestTaskResourceConsoleEventsNamespaceScopes 跨 ns 汇总 / 缺 ns 400 / 游标绑 ns。
func TestTaskResourceConsoleEventsNamespaceScopes(t *testing.T) {
	env := newTaskResEnv(t)
	base := store.Now() - 100
	// ns A：3 条外部事件 + 1 条剪枝留痕（事件流默认不含 route）。
	aIDs := []string{
		env.seedEvent(env.ns, "trace_a", "github", "push", `{"n":1}`, "", base),
		env.seedEvent(env.ns, "trace_a", "github", "push", `{"n":2}`, "", base+1),
		env.seedEvent(env.ns, "trace_a", "gitlab", "tag", `{"n":3}`, "", base+2),
	}
	env.seedEvent(env.ns, "trace_a", store.EventPruneSource, "no_target", `{"reason":"no_target"}`, store.EventReasonPruned, base+3)
	bIDs := []string{
		env.seedEvent(env.ns2, "trace_b", "github", "push", `{"n":4}`, "", base+4),
		env.seedEvent(env.ns2, "trace_b", "github", "push", `{"n":5}`, "", base+5),
	}

	// 缺 namespace → 400（不回退默认命名空间）。
	trReason(t, env.do(http.MethodGet, consoleEventsPath, nil), http.StatusBadRequest, reasonBadRequest)

	// 单 ns：只看得到本 ns 的 3 条（剪枝行被 store 的事件流规则过滤掉）。
	doc := trWant(t, env.do(http.MethodGet, consoleEventsPath+"?namespace="+env.ns, nil), http.StatusOK)
	if got := trString(t, doc, "kind"); got != "EventList" {
		t.Fatalf("kind = %q, want EventList", got)
	}
	aItems := trArray(t, doc, "items")
	if len(aItems) != 3 {
		t.Fatalf("ns A 事件流 = %d 条, want 3（剪枝行不进事件流）", len(aItems))
	}
	if got := trString(t, aItems[0].(map[string]any), "metadata", "uid"); got != aIDs[2] {
		t.Fatalf("事件流最新在前: items[0] = %q, want %q", got, aIDs[2])
	}

	// namespace=*：跨 ns 汇总（5 条），顺序仍是 created_at desc。
	all := trWant(t, env.do(http.MethodGet, consoleEventsPath+"?namespace=*", nil), http.StatusOK)
	allItems := trArray(t, all, "items")
	if len(allItems) != 5 {
		t.Fatalf("跨 ns 汇总 = %d 条, want 5", len(allItems))
	}
	if got := trString(t, allItems[0].(map[string]any), "metadata", "uid"); got != bIDs[1] {
		t.Fatalf("跨 ns 汇总最新在前: items[0] = %q, want %q", got, bIDs[1])
	}
	// metadata.namespace 必须是**每条事件自己**的命名空间 slug（不是 "*"）：
	// 跨 ns 汇总唯一多出来的信息就是归属，回 "*" 等于把这条信息丢了。
	slugB := nsSlugByID(t, env.db, env.ns2)
	seenNS := map[string]int{}
	for _, item := range allItems {
		obj, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("事件 item 不是对象：%T", item)
		}
		seenNS[trString(t, obj, "metadata", "namespace")]++
	}
	if seenNS[env.nsSlug] != 3 || seenNS[slugB] != 2 || len(seenNS) != 2 {
		t.Fatalf("namespace=* 的逐 item metadata.namespace = %v, want {%s:3, %s:2}", seenNS, env.nsSlug, slugB)
	}
	// 单 ns 视图里每条也回该 ns 的 slug（同一份判据，不是特例）。
	for _, item := range aItems {
		if got := trString(t, item.(map[string]any), "metadata", "namespace"); got != env.nsSlug {
			t.Fatalf("单 ns 视图 metadata.namespace = %q, want %q", got, env.nsSlug)
		}
	}

	// limit=2 翻页：三页分别是 2/2/1，且没有重复行。
	seen := map[string]bool{}
	path := consoleEventsPath + "?namespace=*&limit=2"
	pages := 0
	for path != "" && pages < 5 {
		page := trWant(t, env.do(http.MethodGet, path, nil), http.StatusOK)
		items := trArray(t, page, "items")
		for _, item := range items {
			uid := trString(t, item.(map[string]any), "metadata", "uid")
			if seen[uid] {
				t.Fatalf("游标翻页出现重复行 %q", uid)
			}
			seen[uid] = true
		}
		pages++
		cursor := ""
		if meta, ok := page["metadata"].(map[string]any); ok {
			cursor, _ = meta["continue"].(string)
		}
		if cursor == "" {
			break
		}
		path = consoleEventsPath + "?namespace=*&limit=2&continue=" + cursor
	}
	if len(seen) != 5 {
		t.Fatalf("翻页共取到 %d 条, want 5（判据见下）", len(seen))
	}

	// 坏游标 → 400。
	trReason(t, env.do(http.MethodGet, consoleEventsPath+"?namespace=*&continue=%21%21", nil),
		http.StatusBadRequest, reasonBadRequest)

	// 游标绑 ns：拿 A 的游标去读 B 必须 400（不能借它读越权记录）。
	pageA := trWant(t, env.do(http.MethodGet, consoleEventsPath+"?namespace="+env.ns+"&limit=1", nil), http.StatusOK)
	crossCursor := trString(t, pageA, "metadata", "continue")
	if crossCursor == "" {
		t.Fatal("ns A 有 3 条 + limit=1 时必须给 continue")
	}
	trReason(t, env.do(http.MethodGet,
		consoleEventsPath+"?namespace="+env.ns2+"&limit=1&continue="+crossCursor, nil),
		http.StatusBadRequest, reasonBadRequest)
}

// TestTaskResourceEventsListLimitClamps 钉住资源列表的 limit 口径：
// 超过上限**钳到 500**（不是静默折回默认 50 —— #236 的回归）。
func TestTaskResourceEventsListLimitClamps(t *testing.T) {
	env := newTaskResEnv(t)
	base := store.Now() - 500
	for i := 0; i < 60; i++ {
		env.seedEvent(env.ns, "trace_limit", "github", "push", `{}`, "", base+int64(i))
	}
	path := "/v1/namespaces/" + env.ns + "/events"

	count := func(q string) int {
		t.Helper()
		doc := trWant(t, env.do(http.MethodGet, path+q, nil), http.StatusOK)
		return len(trArray(t, doc, "items"))
	}
	// 上限内/超上限/远超上限都给同一个窗口（60 条全部在 500 以内）。
	for _, q := range []string{"?limit=500", "?limit=501", "?limit=1000"} {
		if got := count(q); got != 60 {
			t.Fatalf("%s 返回 %d 条, want 60（>500 必须钳到 500，不能折回 50）", q, got)
		}
	}
	// 缺省仍是 50：默认窗口不变。
	if got := count(""); got != 50 {
		t.Fatalf("缺省 limit 返回 %d 条, want 50", got)
	}
}

// TestTaskResourceEventsAndTrace 命名空间事件列表 + trace 全景（events / tasks / pruned）。
func TestTaskResourceEventsAndTrace(t *testing.T) {
	env := newTaskResEnv(t)
	traceID := "trace_full"
	base := store.Now() - 50
	rootID := env.seedEvent(env.ns, traceID, "github", "push", `{"n":1}`, "", base)
	pruneID := env.seedEvent(env.ns, traceID, store.EventPruneSource, "param_missing",
		`{"reason":"param_missing","detail":"缺少 file","capability":"fixer"}`, store.EventReasonPruned, base+1)
	taskID := env.insertTask(seededTask{trace: traceID, phase: store.TaskRunning, attempt: 1})

	// 事件流：不带 trace → 剪枝行被过滤。
	doc := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/events", nil), http.StatusOK)
	items := trArray(t, doc, "items")
	if len(items) != 1 {
		t.Fatalf("事件流 = %d 条, want 1（剪枝行不进事件流）", len(items))
	}
	ev := items[0].(map[string]any)
	for _, key := range []string{"apiVersion", "kind", "metadata", "spec", "status"} {
		if _, ok := ev[key]; !ok {
			t.Fatalf("Event 信封缺 %q 键: %v", key, ev)
		}
	}
	if got := trString(t, ev, "kind"); got != "Event" {
		t.Fatalf("kind = %q, want Event", got)
	}
	if got := trString(t, ev, "spec", "traceUID"); got != traceID {
		t.Fatalf("spec.traceUID = %q, want %q", got, traceID)
	}
	if got := trString(t, ev, "spec", "eventType"); got != "push" {
		t.Fatalf("spec.eventType = %q, want push", got)
	}
	if got := trString(t, ev, "spec", "involvedObject", "name"); got != "github" {
		t.Fatalf("spec.involvedObject.name = %q, want github", got)
	}
	if got := trString(t, ev, "metadata", "uid"); got != rootID {
		t.Fatalf("metadata.uid = %q, want %q", got, rootID)
	}

	// trace 视图：events 含剪枝行 + tasks + pruned（= source='route' 的行）。
	trace := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/"+traceID, nil), http.StatusOK)
	if got := trArray(t, trace, "events"); len(got) != 2 {
		t.Fatalf("trace.events = %d 条, want 2（按 trace 查含剪枝留痕）", len(got))
	}
	tasks := trArray(t, trace, "tasks")
	if len(tasks) != 1 {
		t.Fatalf("trace.tasks = %d 条, want 1", len(tasks))
	}
	if got := trString(t, tasks[0].(map[string]any), "metadata", "name"); got != taskID {
		t.Fatalf("trace.tasks[0].metadata.name = %q, want %q", got, taskID)
	}
	pruned := trArray(t, trace, "pruned")
	if len(pruned) != 1 {
		t.Fatalf("trace.pruned = %d 条, want 1", len(pruned))
	}
	pruneEnv := pruned[0].(map[string]any)
	if got := trString(t, pruneEnv, "metadata", "uid"); got != pruneID {
		t.Fatalf("trace.pruned[0].metadata.uid = %q, want %q", got, pruneID)
	}
	if got := trString(t, pruneEnv, "status", "pruned", "reason"); got != "param_missing" {
		t.Fatalf("trace.pruned[0].status.pruned.reason = %q", got)
	}
	if got := trString(t, pruneEnv, "status", "pruned", "detail"); got != "缺少 file" {
		t.Fatalf("trace.pruned[0].status.pruned.detail = %q", got)
	}

	// 未知 trace → 404（不区分「没事件」与「不存在」）。
	trReason(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/trace_missing", nil),
		http.StatusNotFound, reasonNotFound)
}

func TestTaskResourceTraceDeletedCapability(t *testing.T) {
	env := newTaskResEnv(t)
	const displayName = "评审 PR"
	if _, err := env.db.Exec(`UPDATE capability_versions SET display_name = ? WHERE id = ?`, displayName, env.cap); err != nil {
		t.Fatalf("seed display_name: %v", err)
	}
	traceID := "trace_gone_cap"
	env.seedEvent(env.ns, traceID, "github", "push", `{}`, "", store.Now())
	env.insertTask(seededTask{trace: traceID, phase: store.TaskFailed})
	tracePath := "/v1/namespaces/" + env.ns + "/traces/" + traceID

	trace := trWant(t, env.do(http.MethodGet, tracePath, nil), http.StatusOK)
	if got := trArray(t, trace, "deletedCapabilities"); len(got) != 0 {
		t.Fatalf("删除前 deletedCapabilities = %v, want []", got)
	}

	if _, err := env.db.Exec(`UPDATE capability_versions SET deleted_at = ? WHERE id = ?`, store.Now(), env.cap); err != nil {
		t.Fatalf("软删能力: %v", err)
	}

	trace = trWant(t, env.do(http.MethodGet, tracePath, nil), http.StatusOK)
	gone := trArray(t, trace, "deletedCapabilities")
	if len(gone) != 1 {
		t.Fatalf("deletedCapabilities = %v, want 1 条（tasks 钉住的那一行）", gone)
	}
	row := gone[0].(map[string]any)
	if got := trString(t, row, "name"); got != "review" {
		t.Fatalf("deletedCapabilities[0].name = %q, want review", got)
	}
	if got := trString(t, row, "displayName"); got != displayName {
		t.Fatalf("deletedCapabilities[0].displayName = %q, want %q", got, displayName)
	}
	if v, ok := row["version"].(float64); !ok || int(v) != 1 {
		t.Fatalf("deletedCapabilities[0].version = %v, want 1", row["version"])
	}
	tasks := trArray(t, trace, "tasks")
	if got := trString(t, tasks[0].(map[string]any), "spec", "capability", "name"); got != "review" {
		t.Fatalf("tasks[0].spec.capability.name = %q, want review", got)
	}

	if _, err := env.db.GetCapability(context.Background(), env.ns, "review", 1); err == nil {
		t.Fatal("软删后 GetCapability 仍能读到「review」：删除语义被这条读法带漏了")
	}

	ghostTrace := "trace_gone_row"
	finished := store.Now()
	env.seedEvent(env.ns, ghostTrace, "github", "push", `{}`, "", store.Now()+1)
	env.insertTask(seededTask{
		trace: ghostTrace, unresolved: true, capName: "ghost", version: 2,
		phase: store.TaskFailed, errText: "downstream_missing", finished: &finished,
	})
	ghost := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/"+ghostTrace, nil), http.StatusOK)
	if got := trArray(t, ghost, "deletedCapabilities"); len(got) != 0 {
		t.Fatalf("没有能力行时 deletedCapabilities = %v, want []（前端退回「能力已删除」）", got)
	}
}

func findEventRow(t *testing.T, list map[string]any, uid string) map[string]any {
	t.Helper()
	for _, item := range trArray(t, list, "items") {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if trString(t, obj, "metadata", "uid") == uid {
			return obj
		}
	}
	t.Fatalf("事件流里找不到 %s", uid)
	return nil
}

func TestTaskResourceEventOutcome(t *testing.T) {
	env := newTaskResEnv(t)
	base := store.Now() - 60

	prunedTrace := "trace_outcome_pruned"
	prunedUID := env.seedEvent(env.ns, prunedTrace, "github", "push", `{"zzz":1}`, "", base)
	paramUID := env.seedEvent(env.ns, prunedTrace, store.EventPruneSource, "param_missing",
		`{"reason":"param_missing","detail":"需要 n, tag","capability":"r3cap-req"}`, store.EventReasonPruned, base+1)
	noTargetUID := env.seedEvent(env.ns, prunedTrace, store.EventPruneSource, "no_target",
		`{"reason":"no_target","detail":"源没有 targets"}`, store.EventReasonPruned, base+2)

	okTrace := "trace_outcome_ok"
	okUID := env.seedEvent(env.ns, okTrace, "github", "push", `{"n":1}`, "", base+3)
	env.insertTask(seededTask{trace: okTrace})
	env.insertTask(seededTask{trace: okTrace})
	env.seedEvent(env.ns, okTrace, store.EventPruneSource, string(protocol.ReasonDownstreamMissing),
		`{"reason":"downstream_missing","detail":"下游解析不到"}`, store.EventReasonPruned, base+4)

	assertOutcome := func(list map[string]any, uid, wantTrace string, wantDispatched, wantCount float64, wantReason, wantDetail string) {
		t.Helper()
		row := findEventRow(t, list, uid)
		if got := trString(t, row, "spec", "traceUID"); got != wantTrace {
			t.Fatalf("%s spec.traceUID = %q, want %q", uid, got, wantTrace)
		}
		if got := trNumber(t, row, "status", "dispatched"); got != wantDispatched {
			t.Fatalf("%s status.dispatched = %v, want %v", uid, got, wantDispatched)
		}
		if got := trNumber(t, row, "status", "prunedCount"); got != wantCount {
			t.Fatalf("%s status.prunedCount = %v, want %v", uid, got, wantCount)
		}
		pruned, has := trObject(t, row, "status")["pruned"]
		if wantReason == "" {
			if !has || pruned != nil {
				t.Fatalf("%s status.pruned 必须是 null，得到 %v", uid, pruned)
			}
			return
		}
		fact, ok := pruned.(map[string]any)
		if !ok {
			t.Fatalf("%s status.pruned 必须是对象，得到 %T (%v)", uid, pruned, pruned)
		}
		if got := trString(t, fact, "reason"); got != wantReason {
			t.Fatalf("%s status.pruned.reason = %q, want %q", uid, got, wantReason)
		}
		if got := trString(t, fact, "detail"); got != wantDetail {
			t.Fatalf("%s status.pruned.detail = %q, want %q", uid, got, wantDetail)
		}
	}

	nsList := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/events", nil), http.StatusOK)
	assertOutcome(nsList, prunedUID, prunedTrace, 0, 2, "param_missing", "需要 n, tag")
	assertOutcome(nsList, okUID, okTrace, 2, 0, "", "")

	console := trWant(t, env.do(http.MethodGet, consoleEventsPath+"?namespace="+env.nsSlug, nil), http.StatusOK)
	assertOutcome(console, prunedUID, prunedTrace, 0, 2, "param_missing", "需要 n, tag")
	assertOutcome(console, okUID, okTrace, 2, 0, "", "")

	// 按 trace 查时观察行就在同一份响应里：投递行再借「代表」= 同一份剪枝事实投影两遍。
	traceList := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/events?trace="+prunedTrace, nil), http.StatusOK)
	if got := len(trArray(t, traceList, "items")); got != 3 {
		t.Fatalf("?trace= 的事件流 = %d 条, want 3（投递行 + 2 条剪枝观察）", got)
	}
	assertOutcome(traceList, prunedUID, prunedTrace, 0, 2, "", "")
	assertOutcome(traceList, paramUID, prunedTrace, 0, 2, "param_missing", "需要 n, tag")
	assertOutcome(traceList, noTargetUID, prunedTrace, 0, 2, "no_target", "源没有 targets")

	consoleTrace := trWant(t, env.do(http.MethodGet,
		consoleEventsPath+"?namespace="+env.nsSlug+"&traceId="+prunedTrace, nil), http.StatusOK)
	assertOutcome(consoleTrace, prunedUID, prunedTrace, 0, 2, "", "")
	assertOutcome(consoleTrace, noTargetUID, prunedTrace, 0, 2, "no_target", "源没有 targets")

	// 显式只取投递源的行（观察行被 source 过滤掉）→ 代表照给：这才是它要补的那个缺口。
	srcList := trWant(t, env.do(http.MethodGet,
		"/v1/namespaces/"+env.ns+"/events?trace="+prunedTrace+"&source=github", nil), http.StatusOK)
	assertOutcome(srcList, prunedUID, prunedTrace, 0, 2, "param_missing", "需要 n, tag")

	trace := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/"+prunedTrace, nil), http.StatusOK)
	traceEvents := trArray(t, trace, "events")
	if len(traceEvents) != 3 {
		t.Fatalf("trace.events = %d 条, want 3（投递 + 2 条剪枝）", len(traceEvents))
	}
	var noTargetRow map[string]any
	for _, item := range traceEvents {
		obj := item.(map[string]any)
		if got := trString(t, obj, "spec", "eventType"); got == "no_target" {
			noTargetRow = obj
		}
		if got := trNumber(t, obj, "status", "prunedCount"); got != 2 {
			t.Fatalf("trace.events 每行的 status.prunedCount = %v, want 2（trace 级聚合）", got)
		}
	}
	if noTargetRow == nil {
		t.Fatal("trace.events 里找不到 no_target 观察行")
	}
	if got := trString(t, noTargetRow, "status", "pruned", "reason"); got != "no_target" {
		t.Fatalf("观察行的 status.pruned.reason = %q, want 自己那条（no_target）", got)
	}
	for _, item := range traceEvents {
		obj := item.(map[string]any)
		if trString(t, obj, "metadata", "uid") != prunedUID {
			continue
		}
		if got, ok := trObject(t, obj, "status")["pruned"]; !ok || got != nil {
			t.Fatalf("trace 视图投递行的 status.pruned 必须是 null，得到 %v", got)
		}
	}
}

// TestTaskResourceListFilters 列表过滤走 store.TaskFilter（显式白名单，不引 selector）。
func TestTaskResourceListFilters(t *testing.T) {
	env := newTaskResEnv(t)
	// created_at 显式错开：同一秒的三行靠 id 破平局，顺序不可断言（store 的序是 created_at desc, id desc）。
	base := store.Now() - 10
	pendingA := env.insertTask(seededTask{trace: "trace_a", capName: "review", createdAt: base})
	runningB := env.insertTask(seededTask{trace: "trace_b", capName: "notify", phase: store.TaskRunning, attempt: 1, createdAt: base + 1})
	newest := env.insertTask(seededTask{trace: "trace_a", capName: "notify", createdAt: base + 2})

	ids := func(doc map[string]any) []string {
		out := []string{}
		for _, item := range trArray(t, doc, "items") {
			out = append(out, trString(t, item.(map[string]any), "metadata", "name"))
		}
		return out
	}

	// 过滤参数按契约命名（v3 console 同款）：status / traceId / nodeId / capability。
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?status="+store.TaskRunning, nil), http.StatusOK)); len(got) != 1 || got[0] != runningB {
		t.Fatalf("status=running 过滤得到 %v, want [%s]", got, runningB)
	}
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?traceId=trace_a", nil), http.StatusOK)); len(got) != 2 {
		t.Fatalf("traceId=trace_a 过滤得到 %v, want 2 条", got)
	}
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?capability=review", nil), http.StatusOK)); len(got) != 1 || got[0] != pendingA {
		t.Fatalf("capability=review 过滤得到 %v, want [%s]", got, pendingA)
	}
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?capability=notify", nil), http.StatusOK)); len(got) != 2 {
		t.Fatalf("capability=notify 过滤得到 %v, want 2 条", got)
	}
	// nodeId 需要真实 node_id 事实：给 runningB 钉一个执行节点。
	if _, err := env.db.Exec(`UPDATE tasks SET node_id = ? WHERE id = ?`, "nd_filter", runningB); err != nil {
		t.Fatalf("pin node_id: %v", err)
	}
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?nodeId=nd_filter", nil), http.StatusOK)); len(got) != 1 || got[0] != runningB {
		t.Fatalf("nodeId=nd_filter 过滤得到 %v, want [%s]", got, runningB)
	}
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?capability=notify&status=running", nil), http.StatusOK)); len(got) != 1 || got[0] != runningB {
		t.Fatalf("capability=notify&status=running 过滤得到 %v, want [%s]", got, runningB)
	}
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?capability=none", nil), http.StatusOK)); len(got) != 0 {
		t.Fatalf("capability=none 过滤得到 %v, want 空列表", got)
	}
	got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?limit=1", nil), http.StatusOK))
	if len(got) != 1 || got[0] != newest {
		t.Fatalf("limit=1 应回最新一条 %s，得到 %v", newest, got)
	}
	if pendingA == runningB || pendingA == newest || runningB == newest {
		t.Fatal("夹具 id 撞了")
	}
	// 非整数 limit 是调用方错误（不静默落回默认值）。
	trReason(t, env.do(http.MethodGet, env.tasksPath()+"?limit=abc", nil), http.StatusBadRequest, reasonBadRequest)
	// 契约未定义的过滤参数不得静默忽略返回全量（旧名 phase/trace/node 一律 400）。
	for _, q := range []string{"?phase=running", "?trace=trace_a", "?node=nd_filter"} {
		rr := env.do(http.MethodGet, env.tasksPath()+q, nil)
		trReason(t, rr, http.StatusBadRequest, reasonUnknownField)
	}
}

// TestTaskResourceCancelRunningRecordsIntent running 任务只记取消意图（终态等 cancel.ack），
// 且「下发失败」不把请求判成失败（意图已经落库）。
func TestTaskResourceCancelRunningRecordsIntent(t *testing.T) {
	env := newTaskResEnv(t)
	// attempt=1 但故意不建 task_attempts 行：中枢找不到执行绑定，只能落意图（帧发不出去）。
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: "anode-1"})

	doc := trWant(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/cancel"), nil), http.StatusOK)
	if got := trString(t, doc, "status", "phase"); got != store.TaskRunning {
		t.Fatalf("running 任务的取消不该直接终态（进程可能还在跑），status.phase = %q", got)
	}
	stored, err := env.db.GetTask(context.Background(), env.ns, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Phase != store.TaskRunning {
		t.Fatalf("库里的 phase = %q, want running（等 cancel.ack 才终态）", stored.Phase)
	}
	if stored.CancelRequestedAt == nil {
		t.Fatal("running 任务取消必须留下 cancel_requested_at 事实")
	}
	if stored.CancelReason != "cancelled_by_user" {
		t.Fatalf("cancel_reason = %q, want cancelled_by_user", stored.CancelReason)
	}
	if stored.StopIntent != store.StopIntentCancel {
		t.Fatalf("stop_intent = %q, want %q", stored.StopIntent, store.StopIntentCancel)
	}
}

// TestTaskResourceAbandonRunningRecordsAbandonIntent running 任务只记放弃意图（终态等 cancel.ack），
// 且落库的 stop_intent 是 abandon——ack 时按意图落 abandoned，与 reason 是不是人话无关（#349）。
func TestTaskResourceAbandonRunningRecordsAbandonIntent(t *testing.T) {
	env := newTaskResEnv(t)
	// attempt=1 但故意不建 task_attempts 行：中枢找不到执行绑定，只能落意图（帧发不出去）。
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: "anode-1"})

	doc := trWant(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/abandon"), map[string]any{"reason": "give up"}), http.StatusOK)
	if got := trString(t, doc, "status", "phase"); got != store.TaskRunning {
		t.Fatalf("running 任务的放弃不该直接终态（进程可能还在跑），status.phase = %q", got)
	}
	stored, err := env.db.GetTask(context.Background(), env.ns, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Phase != store.TaskRunning {
		t.Fatalf("库里的 phase = %q, want running（等 cancel.ack 才终态）", stored.Phase)
	}
	if stored.StopIntent != store.StopIntentAbandon {
		t.Fatalf("stop_intent = %q, want %q", stored.StopIntent, store.StopIntentAbandon)
	}
	if stored.CancelReason != "give up" {
		t.Fatalf("cancel_reason = %q, want 调用方给的 reason", stored.CancelReason)
	}
	if stored.CancelRequestedAt == nil {
		t.Fatal("running 任务放弃必须留下 cancel_requested_at 事实")
	}
}

// TestTaskResourceRoutesAreSessionWrapped 全部路由都过会话中间件（未登录 401，而不是裸跑）。
func TestTaskResourceRoutesAreSessionWrapped(t *testing.T) {
	env := newTaskResEnv(t)
	deps := &serverDeps{
		DB: env.db,
		Session: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeStatus(w, http.StatusUnauthorized, reasonUnauthorized, "login required", nil)
			})
		},
	}
	mux := http.NewServeMux()
	newTaskAPI(deps).register(mux)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, env.tasksPath()},
		{http.MethodGet, env.taskPath(env.ns, "tsk_x", "")},
		{http.MethodPost, env.taskPath(env.ns, "tsk_x", "/cancel")},
		{http.MethodPost, env.taskPath(env.ns, "tsk_x", "/abandon")},
		{http.MethodGet, env.taskPath(env.ns, "tsk_x", "/logs")},
		{http.MethodGet, env.taskPath(env.ns, "tsk_x", "/logs/stream")},
		{http.MethodGet, env.taskPath(env.ns, "tsk_x", "/emissions")},
		{http.MethodGet, "/v1/namespaces/" + env.ns + "/events"},
		{http.MethodGet, "/v1/namespaces/" + env.ns + "/traces/trace_x"},
		{http.MethodGet, consoleEventsPath + "?namespace=" + env.ns},
	} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s = %d, want 401（必须过 session 中间件）", tc.method, tc.path, rr.Code)
		}
	}
}

// taskResPtr 是取地址的小工具（构造可选幂等键用）。
func taskResPtr(s string) *string { return &s }

// TestTaskResourceDownstreamMissingEventIsNotPruned 钉住 m12：
// downstream_missing 是 failed Task + 观察事件（capability.md §6.2），**不是剪枝**。
// store 把失败观察行写成 source='route'/reason='Pruned'（与剪枝共用边写），投影层必须
// 按 type 把它从 Pruned 语义里摘出来，否则 wire 上会同时出现三处假剪枝信号：
// spec.reason=Pruned / status.pruned≠null / trace.pruned[] 收录。
func TestTaskResourceDownstreamMissingEventIsNotPruned(t *testing.T) {
	env := newTaskResEnv(t)
	traceID := "trace_downstream_missing"
	base := store.Now() - 20
	env.seedEvent(env.ns, traceID, "github", "push", `{"n":1}`, "", base)
	failID := env.seedEvent(env.ns, traceID, store.EventPruneSource,
		string(protocol.ReasonDownstreamMissing),
		`{"capability":"fixer@2","version":2,"reason":"downstream_missing","message":"下游解析不到","taskId":"tsk_missing"}`,
		store.EventReasonPruned, base+1)
	pruneID := env.seedEvent(env.ns, traceID, store.EventPruneSource, "param_missing",
		`{"reason":"param_missing","detail":"缺少 file","capability":"fixer"}`, store.EventReasonPruned, base+2)

	trace := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/traces/"+traceID, nil), http.StatusOK)
	// ① pruned[] 只收纯剪枝（param_missing），失败观察不进去。
	pruned := trArray(t, trace, "pruned")
	if len(pruned) != 1 {
		t.Fatalf("trace.pruned = %d 条, want 1（downstream_missing 不是剪枝）", len(pruned))
	}
	if got := trString(t, pruned[0].(map[string]any), "metadata", "uid"); got != pruneID {
		t.Fatalf("trace.pruned[0] = %q, want %q", got, pruneID)
	}

	// ② 失败观察事件本身仍在 events[] 里（事实不能丢），但 spec.reason 不得是 Pruned、
	//    status.pruned 必须是 null。
	var failure map[string]any
	for _, item := range trArray(t, trace, "events") {
		obj := item.(map[string]any)
		if trString(t, obj, "metadata", "uid") == failID {
			failure = obj
			break
		}
	}
	if failure == nil {
		t.Fatalf("trace.events 里找不到失败观察事件 %s", failID)
	}
	spec := trObject(t, failure, "spec")
	if got, ok := spec["reason"]; ok {
		t.Fatalf("失败观察事件的 spec.reason 必须省略，得到 %v（不得报告成 Pruned）", got)
	}
	if got := trString(t, spec, "eventType"); got != protocol.ReasonDownstreamMissing {
		t.Fatalf("spec.eventType = %q, want %q（失败原因码必须保留）", got, protocol.ReasonDownstreamMissing)
	}
	status := trObject(t, failure, "status")
	if got, ok := status["pruned"]; !ok || got != nil {
		t.Fatalf("失败观察事件的 status.pruned 必须是 null，得到 %v", status)
	}

	// ③ 按 trace 查事件列表同样不得出现 pruned 语义（同一份投影）。
	events := trWant(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns+"/events?trace="+traceID, nil), http.StatusOK)
	for _, item := range trArray(t, events, "items") {
		obj := item.(map[string]any)
		if trString(t, obj, "metadata", "uid") != failID {
			continue
		}
		if got, ok := trObject(t, obj, "spec")["reason"]; ok {
			t.Fatalf("事件列表里失败观察事件的 spec.reason 必须省略，得到 %v", got)
		}
		if got, ok := trObject(t, obj, "status")["pruned"]; !ok || got != nil {
			t.Fatalf("事件列表里失败观察事件的 status.pruned 必须是 null，得到 %v", got)
		}
	}
}

// ---------- fresh review 补测：logs 降级矩阵（G3-D3） ----------

// taskResIntPtr 是槽位指针小工具（hello.instances[].slot 是可选指针）。
func taskResIntPtr(v int) *int { return &v }

// insertAttempt 插一条真实的执行事实（task_attempts）：logs 的「这次跑在哪台机器」
// 只能来自这里，不能拿 tasks.node_name 冒充历史。
func (e *taskResEnv) insertAttempt(taskID string, attempt int, nodeID, nodeName string) {
	e.t.Helper()
	if _, err := e.db.Exec(
		`INSERT INTO task_attempts (task_id, attempt, node_id, node_name, phase, started_at)
		 VALUES (?,?,?,?,?,?)`,
		taskID, attempt, nodeID, nodeName, store.TaskRunning, store.Now()); err != nil {
		e.t.Fatalf("seed task attempt %s/%d: %v", taskID, attempt, err)
	}
}

// logsNodeEnv 是「节点在线」的 logs 夹具：真 store + 真 Hub + 真 WebSocket 会话。
type logsNodeEnv struct {
	*taskResEnv
	hub  *ws.Hub
	node *store.Node
	conn *websocket.Conn
}

// newNodeLogsEnv 起一条真节点会话（hello → welcome），并把 env 的 taskAPI 指向同一个 Hub。
func newNodeLogsEnv(t *testing.T, hubOpts ...ws.Option) *logsNodeEnv {
	t.Helper()
	env := newTaskResEnv(t)
	ctx := context.Background()

	node := &store.Node{
		Name: "node-logs", MaxInstances: 4, MaxConcurrency: 2,
		DeclaredNamespaces: []string{env.nsSlug},
	}
	token, err := env.db.CreateNode(ctx, node)
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	stored, err := env.db.GetNodeByName(ctx, node.Name)
	if err != nil {
		t.Fatalf("read node: %v", err)
	}

	hub := ws.NewHub(env.db, route.New(env.db), append([]ws.Option{
		ws.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		ws.WithHelloTimeout(2 * time.Second),
		ws.WithWriteTimeout(2 * time.Second),
	}, hubOpts...)...)
	// handler 在请求期读 a.d.Hub：换成「这条真会话所在」的 Hub。
	env.deps.Hub = hub

	// 收尾屏障在 fixture 里（hub_fixture_test.go）：一个 fixture 一个 server，cleanup
	// 晚于 db.Close 注册 ⇒ LIFO 下先 seal + 等 hub.ServeHTTP 返回（detach 的库写已完成），
	// 之后才轮到 db.Close —— srv.Close 对 hijack 连接不等 handler（#259 / #340 r2 M-2）。
	srv := newHubServer(t, hub)
	conn := srv.dial(t)

	taskResWriteFrame(t, conn, &protocol.HelloFrame{
		Type: protocol.FrameHello, Name: node.Name, Token: token,
		Namespaces: []string{env.nsSlug},
		Instances:  []protocol.HelloInstance{{Slot: taskResIntPtr(0)}},
	})
	if frame := taskResReadFrame(t, conn); frame == nil {
		t.Fatal("hello 之后没有收到任何帧")
	} else if _, ok := frame.(*protocol.WelcomeFrame); !ok {
		t.Fatalf("hello 之后应收到 welcome，得到 %T", frame)
	}
	// welcome 先于 attach 写出：等注册表可见，避免与 ServeHTTP 的注册步骤竞争。
	deadline := time.Now().Add(2 * time.Second)
	for !hub.Online(stored.ID) {
		if time.Now().After(deadline) {
			t.Fatalf("节点 %s 未注册到 hub", node.Name)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return &logsNodeEnv{taskResEnv: env, hub: hub, node: stored, conn: conn}
}

// taskResWriteFrame 编码一帧写给节点连接。
func taskResWriteFrame(t *testing.T, conn *websocket.Conn, frame any) {
	t.Helper()
	data, err := protocol.Encode(frame)
	if err != nil {
		t.Fatalf("encode %T: %v", frame, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write %T: %v", frame, err)
	}
}

// taskResReadFrame 读一帧节点连接上的帧（超时即失败）。
func taskResReadFrame(t *testing.T, conn *websocket.Conn) any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("读节点帧: %v", err)
	}
	frame, err := protocol.Decode(data)
	if err != nil {
		t.Fatalf("解码节点帧: %v（%s）", err, data)
	}
	return frame
}

// taskResReplyLogs 在节点侧读一帧 logs.request，再用 build 造出的 logs.response 回给中枢。
//
// 为什么放在 goroutine 里：HTTP 请求本身在等这一帧回包（真同步链路），所以读/回必须并发。
// 辅助 goroutine 里不能 t.Fatalf：错误一律经 channel 交回主 goroutine 断言。
func taskResReplyLogs(conn *websocket.Conn, build func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame) <-chan error {
	ch := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, data, err := conn.Read(ctx)
		if err != nil {
			ch <- fmt.Errorf("读节点帧: %w", err)
			return
		}
		frame, err := protocol.Decode(data)
		if err != nil {
			ch <- fmt.Errorf("解码节点帧: %w", err)
			return
		}
		req, ok := frame.(*protocol.LogsRequestFrame)
		if !ok {
			ch <- fmt.Errorf("节点应收到 logs.request，得到 %T", frame)
			return
		}
		out, err := protocol.Encode(build(req))
		if err != nil {
			ch <- fmt.Errorf("编码 logs.response: %w", err)
			return
		}
		wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer wcancel()
		ch <- conn.Write(wctx, websocket.MessageText, out)
	}()
	return ch
}

// TestTaskResourceLogsNodeOfflineIs503 钉降级矩阵的第一格：
// 执行过这次 attempt 的节点不在线 → 503 + reason node_offline（不是 200 空日志）。
func TestTaskResourceLogsNodeOfflineIs503(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: "node-gone"})
	env.insertAttempt(taskID, 1, "nd_offline_fresh_review", "node-gone")

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("节点离线时期望 503，得到 %d：%s", rr.Code, rr.Body.String())
	}
	body := trBody(t, rr)
	if kind := trString(t, body, "kind"); kind != kindStatus {
		t.Fatalf("离线降级必须是 Status 文档，kind = %q", kind)
	}
	if code := trNumber(t, body, "code"); code != http.StatusServiceUnavailable {
		t.Fatalf("Status.code = %v, want 503", code)
	}
	if reason := trString(t, body, "reason"); reason != "node_offline" {
		t.Fatalf("离线降级的 reason 期望 %q，得到 %q（body=%s）", "node_offline", reason, rr.Body.String())
	}
	// 降级不是「真空日志」：不许出现 lines 键（否则客户端会把「节点离线」读成「这次没输出」）。
	if _, ok := body["lines"]; ok {
		t.Fatalf("503 响应不该带 lines：%s", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), `"lines"`) {
		t.Fatalf("503 响应原文不该出现 lines：%s", rr.Body.String())
	}
}

// TestTaskResourceLogsNodeErrorIs502 钉降级矩阵的第二格：
// 节点在线但读不了档案（logs_unreadable）→ 502 + 节点给的封闭码（不伪造空成功）。
func TestTaskResourceLogsNodeErrorIs502(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	done := taskResReplyLogs(env.conn, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		// 错误响应不伪造 attempt、不带 lines（封闭码原样回传）。
		return &protocol.LogsResponseFrame{
			Type: protocol.FrameLogsResponse, TaskID: req.TaskID, RequestID: req.RequestID,
			Error: protocol.LogsErrUnreadable,
		}
	})
	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	if err := <-done; err != nil {
		t.Fatalf("节点侧回包失败: %v", err)
	}

	if rr.Code != http.StatusBadGateway {
		t.Fatalf("节点读不了档案时期望 502，得到 %d：%s", rr.Code, rr.Body.String())
	}
	body := trBody(t, rr)
	if code := trNumber(t, body, "code"); code != http.StatusBadGateway {
		t.Fatalf("Status.code = %v, want 502", code)
	}
	if reason := trString(t, body, "reason"); reason != protocol.LogsErrUnreadable {
		t.Fatalf("502 的 reason 应原样回传节点的封闭码 %q，得到 %q", protocol.LogsErrUnreadable, reason)
	}
	if _, ok := body["lines"]; ok {
		t.Fatalf("502 不该伪造 lines：%s", rr.Body.String())
	}
}

// TestTaskResourceLogsWaitTimeoutIs504 钉降级矩阵的第三格「超时 → 504」。
//
// 触发条件是真的：节点在线、真的收到了 logs.request，但**不回包**。中枢等回包的分支
// （taskLogsTimeout / 请求期限到 / 客户端放弃）统一映射 504 + reason timeout；这里用
// 可取消的请求上下文把「等不到回包」确定性地造出来（不必真等 10s 的 taskLogsTimeout，
// Hub 自己的 ErrLogsTimeout 由 internal/ws 的用例覆盖）。
func TestTaskResourceLogsWaitTimeoutIs504(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	req := httptest.NewRequest(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil).WithContext(reqCtx)
	rr := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		env.mux.ServeHTTP(rr, req)
		close(served)
	}()

	// 节点确实收到了 logs.request —— 证明中枢真的向在线节点发了请求（不是提前短路）。
	frame := taskResReadFrame(t, env.conn)
	reqFrame, ok := frame.(*protocol.LogsRequestFrame)
	if !ok {
		t.Fatalf("节点应收到 logs.request，得到 %T", frame)
	}
	if reqFrame.TaskID != taskID || reqFrame.Attempt != 1 {
		t.Fatalf("logs.request 关联字段不对: %+v", reqFrame)
	}
	// 节点故意不回答：等不到回包必须 504，不能伪造 200 空日志。
	cancelReq()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("节点不回包时 logs 请求没有结束（缺少有界等待）")
	}

	if rr.Code != http.StatusGatewayTimeout {
		t.Fatalf("等不到回包时期望 504，得到 %d：%s", rr.Code, rr.Body.String())
	}
	body := trBody(t, rr)
	if code := trNumber(t, body, "code"); code != http.StatusGatewayTimeout {
		t.Fatalf("Status.code = %v, want 504", code)
	}
	if reason := trString(t, body, "reason"); reason != protocol.ReasonTimeout {
		t.Fatalf("504 的 reason 期望封闭码 %q，得到 %q", protocol.ReasonTimeout, reason)
	}
	if strings.Contains(rr.Body.String(), `"lines"`) {
		t.Fatalf("504 不该伪造 lines：%s", rr.Body.String())
	}
}

// TestTaskResourceLogsNodeReturnsStructuredLines 钉「成功路径是逐条记录」：
// tailLines/sinceSeconds 原样转发给节点，节点给的真实记录（sequence/stream/text/at）
// 逐字段投影，attempt 是真实 attempt 的整数，lines 恒为数组。
func TestTaskResourceLogsNodeReturnsStructuredLines(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	var gotReq *protocol.LogsRequestFrame
	done := taskResReplyLogs(env.conn, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		gotReq = req
		frame := &protocol.LogsResponseFrame{
			Type: protocol.FrameLogsResponse, TaskID: req.TaskID, RequestID: req.RequestID,
			Attempt: 1, Truncated: true,
		}
		frame.SetLogLines([]protocol.LogLine{
			{Sequence: 1, Stream: "stdout", Text: "hello", At: "2024-01-02T03:04:05Z"},
			{Sequence: 2, Stream: "stderr", Text: "warn", At: "2024-01-02T03:04:06Z"},
		})
		return frame
	})
	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?tailLines=10&sinceSeconds=60", nil)
	if err := <-done; err != nil {
		t.Fatalf("节点侧回包失败: %v", err)
	}

	// 真实查询参数被原样转发（中枢不自己截断/重排序）。
	if gotReq.TailLines != 10 || gotReq.SinceSeconds != 60 {
		t.Fatalf("logs.request 应原样带 tailLines/sinceSeconds，得到 %+v", gotReq)
	}

	if rr.Code != http.StatusOK {
		t.Fatalf("节点正常回包期望 200，得到 %d：%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"lines":[`) {
		t.Fatalf("lines 必须是 JSON 数组，得到 %s", rr.Body.String())
	}
	body := trBody(t, rr)
	if got := trNumber(t, body, "attempt"); got != 1 {
		t.Fatalf("attempt 应是真实读到的 attempt=1，得到 %v", got)
	}
	if got := trString(t, body, "taskId"); got != taskID {
		t.Fatalf("taskId = %q, want %q", got, taskID)
	}
	if got := body["truncated"]; got != true {
		t.Fatalf("truncated 应原样回传 true，得到 %v", got)
	}
	lines := trArray(t, body, "lines")
	if len(lines) != 2 {
		t.Fatalf("lines 应有 2 条，得到 %d：%v", len(lines), lines)
	}
	first, ok := lines[0].(map[string]any)
	if !ok {
		t.Fatalf("lines[0] 不是对象：%T", lines[0])
	}
	if seq := trNumber(t, first, "sequence"); seq != 1 {
		t.Fatalf("lines[0].sequence = %v, want 1", seq)
	}
	if stream := trString(t, first, "stream"); stream != "stdout" {
		t.Fatalf("lines[0].stream = %q, want stdout", stream)
	}
	if text := trString(t, first, "text"); text != "hello" {
		t.Fatalf("lines[0].text = %q, want hello", text)
	}
	if at := trString(t, first, "at"); at != "2024-01-02T03:04:05Z" {
		t.Fatalf("lines[0].at = %q, want 节点给的原始时间", at)
	}
	second, ok := lines[1].(map[string]any)
	if !ok {
		t.Fatalf("lines[1] 不是对象：%T", lines[1])
	}
	if stream := trString(t, second, "stream"); stream != "stderr" {
		t.Fatalf("lines[1].stream = %q, want stderr", stream)
	}
}

// TestTaskResourceLogsNoLocalArchiveIs410 钉降级矩阵的「档案不在」格（G3-D3 noarchive410）：
// 节点在线、真实收到 logs.request，但回 `error=no_local_archive` → **410**（不是 200 空）。
//
// 与 TestTaskResourceLogsNoAttemptIs410 的区别：那条是中枢侧就没有 attempt 行；这条是
// 节点侧档案被 GC / 不是这台机器跑的——两者是同一档「没有档案」，但链路不同，
// 所以各有一条真实用例（review 指出原套件只测了前者）。
func TestTaskResourceLogsNoLocalArchiveIs410(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	done := taskResReplyLogs(env.conn, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		// 节点侧错误响应：不伪造 attempt / lines，只回封闭码。
		return &protocol.LogsResponseFrame{
			Type: protocol.FrameLogsResponse, TaskID: req.TaskID, RequestID: req.RequestID,
			Error: protocol.LogsErrNoLocalArchive,
		}
	})
	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	if err := <-done; err != nil {
		t.Fatalf("节点侧回包失败: %v", err)
	}

	if rr.Code != http.StatusGone {
		t.Fatalf("no_local_archive 期望 410，得到 %d：%s", rr.Code, rr.Body.String())
	}
	body := trBody(t, rr)
	if kind := trString(t, body, "kind"); kind != kindStatus {
		t.Fatalf("410 必须是 Status 文档，kind = %q", kind)
	}
	if code := trNumber(t, body, "code"); code != http.StatusGone {
		t.Fatalf("Status.code = %v, want 410", code)
	}
	if reason := trString(t, body, "reason"); reason != protocol.LogsErrNoLocalArchive {
		t.Fatalf("410 的 reason 期望封闭码 %q，得到 %q", protocol.LogsErrNoLocalArchive, reason)
	}
	if strings.Contains(rr.Body.String(), `"lines"`) {
		t.Fatalf("410 不该伪造 lines：%s", rr.Body.String())
	}
}

func TestTaskResourceLogsBusyIs503(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	for i := 0; i < ws.MaxPendingLogRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = env.hub.RequestLogs(ctx, env.ns, taskID, 0, false, 0, 0, 0, 5*time.Second)
		}()
		if _, ok := taskResReadFrame(t, env.conn).(*protocol.LogsRequestFrame); !ok {
			t.Fatalf("第 %d 条占位请求应真的发到节点", i)
		}
	}

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("在飞日志请求满时期望 503，得到 %d：%s", rr.Code, rr.Body.String())
	}
	body := trBody(t, rr)
	if reason := trString(t, body, "reason"); reason != "logs_busy" {
		t.Fatalf("503 的 reason 期望 logs_busy，得到 %q", reason)
	}
}

func TestTaskResourceAbandonLeavesTerminalFact(t *testing.T) {
	env := newTaskResEnv(t)
	// 共享夹具默认不装 Router；补上才走得到 requestStop 的终态后置分支。
	env.deps.Router = route.New(env.db)
	taskID := env.insertTask(seededTask{trace: "trace_abandon_fact"})
	trWant(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/abandon"), `{"reason":"give up"}`), http.StatusOK)
	countFacts := func() int {
		t.Helper()
		var n int
		if err := env.db.QueryRow(`SELECT COUNT(*) FROM events WHERE namespace_id = ? AND trace_id = ? AND type = ?`,
			env.ns, "trace_abandon_fact", protocol.ReasonTaskFailed).Scan(&n); err != nil {
			t.Fatalf("数终态事实行: %v", err)
		}
		return n
	}
	if got := countFacts(); got != 1 {
		t.Fatalf("主动放弃必须留一条终态事实，实际 %d 条", got)
	}
	trReason(t, env.do(http.MethodPost, env.taskPath(env.ns, taskID, "/abandon"), `{"reason":"give up"}`),
		http.StatusConflict, reasonConflict)
	if got := countFacts(); got != 1 {
		t.Fatalf("重复 abandon 不得落第二条终态事实，实际 %d 条", got)
	}
}

func TestTaskResourceStatusAttemptsAndStopFacts(t *testing.T) {
	env := newTaskResEnv(t)
	started := store.Now() - 30
	finished := started + 2
	reaped := finished + 1
	cancelAt := store.Now() - 1
	assignAt := store.Now() + 45
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 2})
	if _, err := env.db.Exec(
		`UPDATE tasks SET cancel_requested_at = ?, cancel_reason = ?, stop_intent = ?,
		    dispatch_stale_rejects = ?, assignment_expires_at = ? WHERE id = ?`,
		cancelAt, "e2e 运行中取消", store.StopIntentCancel, 3, assignAt, taskID); err != nil {
		t.Fatalf("seed stop facts: %v", err)
	}
	if _, err := env.db.Exec(
		`INSERT INTO task_attempts
		   (task_id, attempt, node_id, node_name, instance_id, slot, phase, error,
		    started_at, finished_at, reaped_at, reclaim_reason, result_json)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		taskID, 1, "nd_hist_a", "node-a", "nins_a", 0, store.AttemptPhaseRequeued, "lease_lost",
		started, finished, reaped, store.ReclaimReasonLeaseAbandon, `{"exitCode":7}`); err != nil {
		t.Fatalf("seed attempt 1: %v", err)
	}
	if _, err := env.db.Exec(
		`INSERT INTO task_attempts (task_id, attempt, node_id, node_name, slot, phase, started_at)
		 VALUES (?,?,?,?,?,?,?)`,
		taskID, 2, "nd_hist_b", "node-b", 1, store.AttemptPhaseRunning, started+10); err != nil {
		t.Fatalf("seed attempt 2: %v", err)
	}

	doc := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, ""), nil), http.StatusOK)
	status := trObject(t, doc, "status")
	if got := trString(t, status, "stopIntent"); got != store.StopIntentCancel {
		t.Fatalf("status.stopIntent = %q, want %q", got, store.StopIntentCancel)
	}
	if got := trString(t, status, "cancelReason"); got != "e2e 运行中取消" {
		t.Fatalf("status.cancelReason = %q（人话必须原样，不改写）", got)
	}
	if got := trString(t, status, "cancelRequestedAt"); got == "" {
		t.Fatal("有取消事实时 status.cancelRequestedAt 必须给时间")
	}
	if got := trNumber(t, status, "dispatchStaleRejects"); got != 3 {
		t.Fatalf("status.dispatchStaleRejects = %v, want 3", got)
	}
	if got := trString(t, status, "assignmentExpiresAt"); got == "" {
		t.Fatal("有派发窗口时 status.assignmentExpiresAt 必须给时间")
	}

	attempts := trArray(t, status, "attempts")
	if len(attempts) != 2 {
		t.Fatalf("status.attempts 应有 2 项（含已回收的历史），得到 %d：%v", len(attempts), attempts)
	}
	first, ok := attempts[0].(map[string]any)
	if !ok {
		t.Fatalf("attempts[0] 不是对象：%T", attempts[0])
	}
	if got := trNumber(t, first, "attempt"); got != 1 {
		t.Fatalf("attempts[0].attempt = %v（必须按 attempt 升序）", got)
	}
	if got := trString(t, first, "nodeName"); got != "node-a" {
		t.Fatalf("attempts[0].nodeName = %q", got)
	}
	if got := trNumber(t, first, "slot"); got != 0 {
		t.Fatalf("attempts[0].slot = %v", got)
	}
	if got := trString(t, first, "phase"); got != store.AttemptPhaseRequeued {
		t.Fatalf("attempts[0].phase = %q", got)
	}
	if got := trNumber(t, first, "exitCode"); got != 7 {
		t.Fatalf("attempts[0].exitCode = %v, want 7", got)
	}
	if got := trString(t, first, "error"); got != "lease_lost" {
		t.Fatalf("attempts[0].error = %q", got)
	}
	if got := trString(t, first, "reclaimReason"); got != store.ReclaimReasonLeaseAbandon {
		t.Fatalf("attempts[0].reclaimReason = %q", got)
	}
	if got := trString(t, first, "reapedAt"); got == "" {
		t.Fatal("已回收的 attempt 必须给 reapedAt")
	}
	if got := trNumber(t, first, "durationSec"); got != 2 {
		t.Fatalf("attempts[0].durationSec = %v, want 2（finished-started）", got)
	}
	if _, leaked := first["instanceId"]; leaked {
		t.Fatalf("attempt 的物理槽身份是内部事实，不该出现在 wire 上：%v", first)
	}
	if _, leaked := first["machineVars"]; leaked {
		t.Fatalf("attempt 的机器 vars 是内部执行输入，不该出现在 wire 上：%v", first)
	}
	second, ok := attempts[1].(map[string]any)
	if !ok {
		t.Fatalf("attempts[1] 不是对象：%T", attempts[1])
	}
	if got := second["finishedAt"]; got != nil {
		t.Fatalf("没结束的 attempt 的 finishedAt 必须是 null，得到 %v", got)
	}
	if got := second["durationSec"]; got != nil {
		t.Fatalf("没结束的 attempt 的 durationSec 必须是 null，得到 %v", got)
	}
	if got := second["exitCode"]; got != nil {
		t.Fatalf("没有结果事实时 exitCode 必须是 null，得到 %v", got)
	}

	list := trWant(t, env.do(http.MethodGet, env.tasksPath(), nil), http.StatusOK)
	items := trArray(t, list, "items")
	if len(items) != 1 {
		t.Fatalf("列表应只有 1 条任务，得到 %d", len(items))
	}
	item, ok := items[0].(map[string]any)
	if !ok {
		t.Fatalf("items[0] 不是对象：%T", items[0])
	}
	listStatus := trObject(t, item, "status")
	if _, present := listStatus["attempts"]; present {
		t.Fatalf("列表投影没查执行历史，不得发 attempts（省略 = 本次没查，不是「没有历史」）：%v", listStatus["attempts"])
	}
}

func TestTaskResourceStatusAttemptsEmptyIsArray(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskPending})
	doc := trWant(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, ""), nil), http.StatusOK)
	status := trObject(t, doc, "status")
	raw, present := status["attempts"]
	if !present {
		t.Fatal("单任务 GET 必须给 status.attempts 键（没有执行过 → []）")
	}
	if got := trArray(t, status, "attempts"); len(got) != 0 {
		t.Fatalf("没有执行事实时 status.attempts 必须是 []，得到 %v", got)
	}
	if _, isNil := raw.([]any); !isNil {
		t.Fatalf("status.attempts 必须序列化成数组（不是 null），得到 %T", raw)
	}
	if got := status["cancelRequestedAt"]; got != nil {
		t.Fatalf("没有停止事实时 cancelRequestedAt 必须是 null，得到 %v", got)
	}
	if got := status["stopIntent"]; got != nil {
		t.Fatalf("没有停止事实时 stopIntent 必须是 null，得到 %v", got)
	}
}

func TestTaskResourceLogsAttemptParamRejects(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?attempt=-1", nil),
		http.StatusBadRequest, reasonBadRequest)
	trReason(t, env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?attempt=1&previous=true", nil),
		http.StatusBadRequest, reasonBadRequest)
}

func TestTaskResourceLogsAttemptParamReadsThatAttempt(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 2, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, "nd_hist_offline", "node-gone")
	env.insertAttempt(taskID, 2, env.node.ID, env.node.Name)

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?attempt=1", nil)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("attempt=1 跑在离线节点上，期望 503，得到 %d：%s", rr.Code, rr.Body.String())
	}

	var gotReq *protocol.LogsRequestFrame
	done := taskResReplyLogs(env.conn, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		gotReq = req
		frame := &protocol.LogsResponseFrame{
			Type: protocol.FrameLogsResponse, TaskID: req.TaskID, RequestID: req.RequestID,
			Attempt: req.Attempt,
		}
		frame.SetLogLines([]protocol.LogLine{{Sequence: 1, Stream: "stdout", Text: "second", At: "2024-01-02T03:04:05Z"}})
		return frame
	})
	rr = env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?attempt=2", nil)
	if err := <-done; err != nil {
		t.Fatalf("节点侧回包失败: %v", err)
	}
	if gotReq == nil {
		t.Fatal("节点没收到 logs.request")
	}
	if gotReq.Attempt != 2 {
		t.Fatalf("logs.request.attempt = %d，want 2（必须回看指定 attempt，不是当前 attempt）", gotReq.Attempt)
	}
	body := trWant(t, rr, http.StatusOK)
	if got := trNumber(t, body, "attempt"); got != 2 {
		t.Fatalf("logs 文档 attempt = %v，want 2", got)
	}
}

func TestTaskResourceListTimeWindowAndKeysetCursor(t *testing.T) {
	env := newTaskResEnv(t)
	now := int64(1800000000)
	env.deps.Now = func() int64 { return now * 1000 }
	old := env.insertTask(seededTask{trace: "trace_old", phase: store.TaskFailed, createdAt: now - 7200})
	a := env.insertTask(seededTask{trace: "trace_a", phase: store.TaskSucceeded, createdAt: now - 600})
	b := env.insertTask(seededTask{trace: "trace_b", phase: store.TaskFailed, createdAt: now - 300})
	c := env.insertTask(seededTask{trace: "trace_b", phase: store.TaskFailed, createdAt: now - 300})
	d := env.insertTask(seededTask{trace: "trace_d", phase: store.TaskSucceeded, createdAt: now - 10})
	ids := func(doc map[string]any) []string {
		out := []string{}
		for _, item := range trArray(t, doc, "items") {
			out = append(out, trString(t, item.(map[string]any), "metadata", "name"))
		}
		return out
	}
	set := func(list []string) map[string]bool {
		out := map[string]bool{}
		for _, id := range list {
			out[id] = true
		}
		return out
	}
	full := trWant(t, env.do(http.MethodGet, env.tasksPath()+"?limit=50", nil), http.StatusOK)
	wantAll := ids(full)
	if len(wantAll) != 5 {
		t.Fatalf("default list = %v, want 5 tasks", wantAll)
	}
	if _, has := trObject(t, full, "metadata")["continue"]; has {
		t.Fatal("single page must not carry metadata.continue")
	}
	for _, q := range []string{"?limit=0", "?limit=501"} {
		doc := trWant(t, env.do(http.MethodGet, env.tasksPath()+q, nil), http.StatusOK)
		if got := ids(doc); len(got) != 5 {
			t.Fatalf("limit fold %s = %v, want 5 tasks", q, got)
		}
	}
	range1h := trWant(t, env.do(http.MethodGet, env.tasksPath()+"?range=1h", nil), http.StatusOK)
	if got := set(ids(range1h)); len(got) != 4 || got[old] {
		t.Fatalf("range=1h = %v, want 4 recent rows without old", ids(range1h))
	}
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?range=24h", nil), http.StatusOK)); len(got) != 5 {
		t.Fatalf("range=24h = %v, want 5 rows", got)
	}
	if got := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?range=all", nil), http.StatusOK)); len(got) != 5 {
		t.Fatalf("range=all = %v, want 5 rows", got)
	}
	window := set(ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+fmt.Sprintf("?since=%d&until=%d", now-600, now-300), nil), http.StatusOK)))
	if len(window) != 3 || !window[a] || !window[b] || !window[c] {
		t.Fatalf("since/until window = %v, want a/b/c", window)
	}
	alias := set(ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+fmt.Sprintf("?from=%d&to=%d", now-300, now-300), nil), http.StatusOK)))
	if len(alias) != 2 || !alias[b] || !alias[c] {
		t.Fatalf("from/to alias window = %v, want b/c", alias)
	}
	untilOnly := set(ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+fmt.Sprintf("?until=%d", now-300), nil), http.StatusOK)))
	if len(untilOnly) != 4 || !untilOnly[old] || !untilOnly[a] || !untilOnly[b] || !untilOnly[c] || untilOnly[d] {
		t.Fatalf("until only = %v, want old/a/b/c", untilOnly)
	}
	stricterRange := set(ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+fmt.Sprintf("?range=1h&since=%d", now-10), nil), http.StatusOK)))
	if len(stricterRange) != 1 || !stricterRange[d] {
		t.Fatalf("range+since stricter lower bound = %v, want only d", stricterRange)
	}
	for _, q := range []string{"?range=bogus", "?since=yesterday", "?until=yesterday", "?since=100&until=99"} {
		trReason(t, env.do(http.MethodGet, env.tasksPath()+q, nil), http.StatusBadRequest, reasonValueInvalid)
	}
	trReason(t, env.do(http.MethodGet, env.tasksPath()+"?bogus=1", nil), http.StatusBadRequest, reasonUnknownField)
	trReason(t, env.do(http.MethodGet, env.tasksPath()+"?continue=abc", nil), http.StatusBadRequest, reasonBadRequest)
	var paged []string
	var firstCursor string
	path := env.tasksPath() + "?limit=1"
	for page := 0; page < 10; page++ {
		doc := trWant(t, env.do(http.MethodGet, path, nil), http.StatusOK)
		pageIDs := ids(doc)
		if len(pageIDs) == 0 {
			t.Fatalf("keyset page %d is empty (spurious continue token)", page)
		}
		paged = append(paged, pageIDs...)
		meta := trObject(t, doc, "metadata")
		cur, _ := meta["continue"].(string)
		if cur == "" {
			break
		}
		if firstCursor == "" {
			firstCursor = cur
		}
		path = env.tasksPath() + "?limit=1&continue=" + cur
	}
	if fmt.Sprint(paged) != fmt.Sprint(wantAll) {
		t.Fatalf("keyset pages = %v, want %v", paged, wantAll)
	}
	if firstCursor == "" {
		t.Fatal("limit=1 must emit metadata.continue when more rows exist")
	}
	failedFull := ids(trWant(t, env.do(http.MethodGet, env.tasksPath()+"?status=failed&limit=50", nil), http.StatusOK))
	var failedPaged []string
	path = env.tasksPath() + "?status=failed&limit=1"
	for page := 0; page < 10; page++ {
		doc := trWant(t, env.do(http.MethodGet, path, nil), http.StatusOK)
		pageIDs := ids(doc)
		if len(pageIDs) == 0 {
			t.Fatalf("filtered keyset page %d is empty (spurious continue token)", page)
		}
		failedPaged = append(failedPaged, pageIDs...)
		meta := trObject(t, doc, "metadata")
		cur, _ := meta["continue"].(string)
		if cur == "" {
			break
		}
		path = env.tasksPath() + "?status=failed&limit=1&continue=" + cur
	}
	if fmt.Sprint(failedPaged) != fmt.Sprint(failedFull) {
		t.Fatalf("filtered keyset pages = %v, want %v", failedPaged, failedFull)
	}
	for _, extra := range []string{
		"&status=succeeded",
		"&traceId=trace_other",
		"&capability=other",
		"&nodeId=nd_other",
		"&range=1h",
		"&since=1799999999",
	} {
		trReason(t, env.do(http.MethodGet, env.tasksPath()+"?limit=1&continue="+firstCursor+extra, nil),
			http.StatusBadRequest, reasonBadRequest)
	}
	trReason(t, env.do(http.MethodGet, "/v1/namespaces/"+env.ns2+"/tasks?limit=1&continue="+firstCursor, nil),
		http.StatusBadRequest, reasonBadRequest)
	rangePath := env.tasksPath() + "?range=1h&limit=1"
	rangeFirst := trWant(t, env.do(http.MethodGet, rangePath, nil), http.StatusOK)
	rangeCursor, _ := trObject(t, rangeFirst, "metadata")["continue"].(string)
	if rangeCursor == "" {
		t.Fatal("range=1h limit=1 must emit continue")
	}
	now += 7200
	rangeSecond := trWant(t, env.do(http.MethodGet, rangePath+"&continue="+rangeCursor, nil), http.StatusOK)
	if got := ids(rangeSecond); len(got) != 1 {
		t.Fatalf("range cursor after clock advance = %v, want 1 row from original window", got)
	}
	trReason(t, env.do(http.MethodGet, env.tasksPath()+"?range=24h&limit=1&continue="+rangeCursor, nil),
		http.StatusBadRequest, reasonBadRequest)
}

func TestTaskResourceListRelativeWindowWithUntilContinuesAfterClockAdvance(t *testing.T) {
	env := newTaskResEnv(t)
	base := int64(1800000000)
	now := base
	env.deps.Now = func() int64 { return now * 1000 }
	env.insertTask(seededTask{trace: "trace_old", phase: store.TaskFailed, createdAt: base - 7200})
	a := env.insertTask(seededTask{trace: "trace_a", phase: store.TaskSucceeded, createdAt: base - 600})
	b := env.insertTask(seededTask{trace: "trace_b", phase: store.TaskFailed, createdAt: base - 300})
	c := env.insertTask(seededTask{trace: "trace_c", phase: store.TaskSucceeded, createdAt: base - 10})
	idsOf := func(doc map[string]any) []string {
		out := []string{}
		for _, item := range trArray(t, doc, "items") {
			out = append(out, trString(t, item.(map[string]any), "metadata", "name"))
		}
		return out
	}
	want := []string{c, b, a}
	for _, win := range []string{
		fmt.Sprintf("?range=1h&until=%d&limit=1", base),
		fmt.Sprintf("?since=1h&until=%d&limit=1", base),
	} {
		now = base
		path := env.tasksPath() + win
		first := trWant(t, env.do(http.MethodGet, path, nil), http.StatusOK)
		firstIDs := idsOf(first)
		if fmt.Sprint(firstIDs) != fmt.Sprint(want[:1]) {
			t.Fatalf("%s first page = %v, want %v", win, firstIDs, want[:1])
		}
		cur, _ := trObject(t, first, "metadata")["continue"].(string)
		if cur == "" {
			t.Fatalf("%s first page must emit continue", win)
		}
		now = base + 7200
		got := append([]string{}, firstIDs...)
		for page := 0; page < 5 && cur != ""; page++ {
			doc := trWant(t, env.do(http.MethodGet, path+"&continue="+cur, nil), http.StatusOK)
			pageIDs := idsOf(doc)
			if len(pageIDs) != 1 {
				t.Fatalf("%s page %d = %v, want 1 row after clock advance", win, page+1, pageIDs)
			}
			got = append(got, pageIDs...)
			cur, _ = trObject(t, doc, "metadata")["continue"].(string)
		}
		if cur != "" {
			t.Fatalf("%s emitted continue past the final row", win)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s paged rows = %v, want %v", win, got, want)
		}
	}
}

func TestTaskResourceListCursorBindingEscapesFields(t *testing.T) {
	env := newTaskResEnv(t)
	now := int64(1800000000)
	env.deps.Now = func() int64 { return now * 1000 }
	for i := 0; i < 2; i++ {
		created := now - int64(i)
		env.insertTask(seededTask{trace: "x|y", phase: store.TaskFailed, createdAt: created})
		env.insertTask(seededTask{trace: "y", phase: store.TaskFailed, createdAt: created})
		env.insertTask(seededTask{capName: "x|range=1h", createdAt: created})
	}
	first := trWant(t, env.do(http.MethodGet, env.tasksPath()+"?status=failed&traceId=x%7Cy&limit=1", nil), http.StatusOK)
	failedCursor, _ := trObject(t, first, "metadata")["continue"].(string)
	if failedCursor == "" {
		t.Fatal("filtered list must emit continue")
	}
	trReason(t, env.do(http.MethodGet, env.tasksPath()+"?status=failed%7Cx&traceId=y&limit=1&continue="+failedCursor, nil),
		http.StatusBadRequest, reasonBadRequest)
	capFirst := trWant(t, env.do(http.MethodGet, env.tasksPath()+"?capability=x%7Crange%3D1h&limit=1", nil), http.StatusOK)
	capCursor, _ := trObject(t, capFirst, "metadata")["continue"].(string)
	if capCursor == "" {
		t.Fatal("capability list must emit continue")
	}
	trReason(t, env.do(http.MethodGet, env.tasksPath()+"?capability=x&range=1h&limit=1&continue="+capCursor, nil),
		http.StatusBadRequest, reasonBadRequest)
}

func TestTaskResourceListLimitCapDoesNotEmitSpuriousContinue(t *testing.T) {
	env := newTaskResEnv(t)
	now := int64(1800000000)
	env.deps.Now = func() int64 { return now * 1000 }
	for i := 0; i < pageLimitCap; i++ {
		env.insertTask(seededTask{createdAt: now - int64(i)})
	}
	doc := trWant(t, env.do(http.MethodGet, env.tasksPath()+"?limit=500", nil), http.StatusOK)
	if got := len(trArray(t, doc, "items")); got != pageLimitCap {
		t.Fatalf("limit=500 items = %d, want %d", got, pageLimitCap)
	}
	if _, has := trObject(t, doc, "metadata")["continue"]; has {
		t.Fatal("limit=500 with exactly 500 rows must not emit metadata.continue")
	}
	oldest := env.insertTask(seededTask{createdAt: now - 1000})
	doc = trWant(t, env.do(http.MethodGet, env.tasksPath()+"?limit=500", nil), http.StatusOK)
	items := trArray(t, doc, "items")
	if len(items) != pageLimitCap {
		t.Fatalf("limit=500 items = %d, want %d", len(items), pageLimitCap)
	}
	cur, _ := trObject(t, doc, "metadata")["continue"].(string)
	if cur == "" {
		t.Fatal("limit=500 with 501 rows must emit metadata.continue")
	}
	next := trWant(t, env.do(http.MethodGet, env.tasksPath()+"?limit=500&continue="+cur, nil), http.StatusOK)
	nextItems := trArray(t, next, "items")
	if len(nextItems) != 1 {
		t.Fatalf("next page items = %d, want 1", len(nextItems))
	}
	if got := trString(t, nextItems[0].(map[string]any), "metadata", "name"); got != oldest {
		t.Fatalf("next page id = %s, want %s", got, oldest)
	}
	if _, has := trObject(t, next, "metadata")["continue"]; has {
		t.Fatal("final page must not emit metadata.continue")
	}
}
