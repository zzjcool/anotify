package server

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func (e *taskResEnv) seedRerunTask(ns, capID, name string, version int, digest, params, phase string) string {
	e.t.Helper()
	if ns == "" {
		ns = e.ns
	}
	id := store.NewTaskID()
	now := store.Now()
	if _, err := e.db.Exec(
		`INSERT INTO tasks (id, namespace_id, trace_id, capability_id, capability, version, digest,
		                    params, phase, attempt, error, finished_at, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,1,?,?,?)`,
		id, ns, "trace_"+id, capID, name, version, digest, params, phase, "script_failed", now, now); err != nil {
		e.t.Fatalf("seed task: %v", err)
	}
	return id
}

func TestTaskRerunCreatesNewTaskAndKeepsOriginal(t *testing.T) {
	env := newTaskResEnv(t)
	params := `{"repo":"acme/api","number":99,"fail":"yes","nested":{"k":[1,2]}}`
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", params, store.TaskFailed)

	rr := env.do("POST", env.taskPath(env.ns, orig, "/rerun"), "{}")
	doc := trWant(t, rr, 200)
	if got := trString(t, doc, "kind"); got != "Task" {
		t.Fatalf("kind = %q, want Task", got)
	}
	created := trString(t, doc, "metadata", "name")
	if created == "" || created == orig {
		t.Fatalf("新任务 name = %q（必须是一条新任务）", created)
	}
	if got := trString(t, doc, "spec", "rerunOf"); got != orig {
		t.Fatalf("spec.rerunOf = %q, want %q", got, orig)
	}
	wantParams := json.RawMessage(params)
	var gotP, wantP any
	raw, err := json.Marshal(trValue(t, doc, "spec", "params"))
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	if err := json.Unmarshal(raw, &gotP); err != nil {
		t.Fatalf("decode params: %v", err)
	}
	if err := json.Unmarshal(wantParams, &wantP); err != nil {
		t.Fatalf("decode want params: %v", err)
	}
	if !reflect.DeepEqual(gotP, wantP) {
		t.Fatalf("重跑 params = %s, want %s", raw, params)
	}
	if v, ok := trObject(t, doc, "spec")["parentTaskId"]; !ok || v != nil {
		t.Fatalf("重跑任务的 parentTaskId = %v, want null", v)
	}
	// #880：重跑继承原任务的 trace（历史不散成 N 条），原行仍然一个字段都不动。
	if got := trString(t, doc, "spec", "traceUID"); got != "trace_"+orig {
		t.Fatalf("traceUID = %q, want %q（重跑继承原 trace）", got, "trace_"+orig)
	}
	if got := trNumber(t, doc, "status", "attemptIndex"); got != 2 {
		t.Fatalf("status.attemptIndex = %v, want 2（原始任务算第 1 次）", got)
	}

	origDoc := trWant(t, env.do("GET", env.taskPath(env.ns, orig, ""), nil), 200)
	if got := trString(t, origDoc, "status", "phase"); got != store.TaskFailed {
		t.Fatalf("原任务 phase = %q, want %q", got, store.TaskFailed)
	}
	if v, ok := trObject(t, origDoc, "spec")["rerunOf"]; !ok || v != nil {
		t.Fatalf("原任务 spec.rerunOf = %v, want null（重跑不改原任务）", v)
	}
	rawOrig, err := json.Marshal(trValue(t, origDoc, "spec", "params"))
	if err != nil {
		t.Fatalf("marshal orig params: %v", err)
	}
	var gotOrig any
	if err := json.Unmarshal(rawOrig, &gotOrig); err != nil {
		t.Fatalf("decode orig params: %v", err)
	}
	if !reflect.DeepEqual(gotOrig, wantP) {
		t.Fatalf("原任务 params 变了 = %s, want %s", rawOrig, params)
	}
}

func TestTaskRerunVersionSelection(t *testing.T) {
	env := newTaskResEnv(t)
	capV2 := env.seedCapability(env.ns, "review", 2, "sha256:taskres-v2")
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", `{"n":1}`, store.TaskFailed)

	doc := trWant(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), ""), 200)
	if got := trNumber(t, doc, "spec", "capability", "version"); got != 2 {
		t.Fatalf("默认重跑版本 = %v, want 2（live）", got)
	}
	if got := trString(t, doc, "spec", "capability", "digest"); got != "sha256:taskres-v2" {
		t.Fatalf("默认重跑 digest = %q, want sha256:taskres-v2", got)
	}

	doc = trWant(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{"version":1}`), 200)
	if got := trNumber(t, doc, "spec", "capability", "version"); got != 1 {
		t.Fatalf("显式重跑版本 = %v, want 1", got)
	}
	if got := trString(t, doc, "spec", "capability", "digest"); got != "sha256:taskres" {
		t.Fatalf("显式重跑 digest = %q, want sha256:taskres", got)
	}
	_ = capV2

	trReason(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{"version":7}`), 404, reasonNotFound)
}

func TestTaskRerunRejectsBadInput(t *testing.T) {
	env := newTaskResEnv(t)
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", `{}`, store.TaskFailed)

	trReason(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{"verison":2}`), 400, "unknown_field")
	// `params` 现在是合法字段，但它必须是对象：给了数组 = 取值不符，不是未知字段。
	trReason(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{"params":[1,2]}`), 400, reasonValueInvalid)
	trReason(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{"version":-1}`), 400, reasonBadRequest)
	// 截断的 JSON 是「不完整」，不是未知字段：报 invalid_json 才符合封闭码语义。
	trReason(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{`), 400, reasonInvalidJSON)
	trReason(t, env.do("POST", env.taskPath(env.ns2, orig, "/rerun"), "{}"), 404, reasonNotFound)
	trReason(t, env.do("POST", env.taskPath(env.ns, "tsk_missing", "/rerun"), "{}"), 404, reasonNotFound)
}

func TestTaskRerunAlignsParamsToTargetVersionContract(t *testing.T) {
	env := newTaskResEnv(t)
	env.seedCapabilitySpec(env.ns, "review", 2, "sha256:taskres-v2",
		`{"params":{"type":"object","required":["repo"],"properties":{"repo":{"type":"string"},"channel":{"type":"string","default":"slack"}}}}`)
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", `{"repo":"acme/api","number":99}`, store.TaskFailed)

	doc := trWant(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), "{}"), 200)
	if got := trNumber(t, doc, "spec", "capability", "version"); got != 2 {
		t.Fatalf("重跑版本 = %v, want 2（live）", got)
	}
	params, ok := trValue(t, doc, "spec", "params").(map[string]any)
	if !ok {
		t.Fatalf("spec.params 不是对象：%s", mustJSON(t, doc))
	}
	want := map[string]any{"repo": "acme/api", "channel": "slack"}
	if !reflect.DeepEqual(params, want) {
		t.Fatalf("重跑 params = %v, want %v（按 v2 契约归一：补 default、丢契约外字段）", params, want)
	}

	origDoc := trWant(t, env.do("GET", env.taskPath(env.ns, orig, ""), nil), 200)
	if got := trValue(t, origDoc, "spec", "params"); !reflect.DeepEqual(got, map[string]any{"repo": "acme/api", "number": float64(99)}) {
		t.Fatalf("原任务 params 被改写了：%v", got)
	}
}

func TestTaskRerunRejectsInputThatViolatesTargetContract(t *testing.T) {
	env := newTaskResEnv(t)
	env.seedCapabilitySpec(env.ns, "review", 2, "sha256:taskres-v2",
		`{"params":{"type":"object","required":["repo"],"properties":{"repo":{"type":"string"}}}}`)
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", `{"number":99}`, store.TaskFailed)

	body := trReason(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), "{}"), 400, protocol.ReasonParamMissing)
	causes := trArray(t, body, "details", "causes")
	if len(causes) != 1 {
		t.Fatalf("details.causes = %v, want 一条", causes)
	}
	cause, _ := causes[0].(map[string]any)
	if got, _ := cause["field"].(string); got != "params.repo" {
		t.Fatalf("details.causes[0].field = %q, want params.repo", got)
	}

	var created int
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM tasks WHERE namespace_id = ? AND rerun_of = ?`, env.ns, orig).Scan(&created); err != nil {
		t.Fatalf("count rerun rows: %v", err)
	}
	if created != 0 {
		t.Fatalf("被拒的重跑建出了 %d 行任务", created)
	}

	doc := trWant(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{"version":1}`), 200)
	if got := trNumber(t, doc, "spec", "capability", "version"); got != 1 {
		t.Fatalf("显式重跑版本 = %v, want 1", got)
	}
}

// TestTaskRerunChainStaysInOneTrace 是 #880 的验收：重跑两次后一条 trace 里能看到三次尝试，
// 原任务的任何字段都没变，事件侧不受影响（任务行是插入，不是改写）。
func TestTaskRerunChainStaysInOneTrace(t *testing.T) {
	env := newTaskResEnv(t)
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", `{"number":99}`, store.TaskFailed)
	traceID := "trace_" + orig
	origBefore := trWant(t, env.do("GET", env.taskPath(env.ns, orig, ""), nil), 200)

	first := trWant(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), "{}"), 200)
	firstID := trString(t, first, "metadata", "name")
	second := trWant(t, env.do("POST", env.taskPath(env.ns, firstID, "/rerun"), "{}"), 200)
	secondID := trString(t, second, "metadata", "name")

	wantIndex := map[string]int{orig: 1, firstID: 2, secondID: 3}
	wantRerunOf := map[string]string{firstID: orig, secondID: firstID}
	for id, want := range wantIndex {
		doc := trWant(t, env.do("GET", env.taskPath(env.ns, id, ""), nil), 200)
		if got := trString(t, doc, "spec", "traceUID"); got != traceID {
			t.Fatalf("任务 %s 的 traceUID = %q, want %q（整条重跑链同一条 trace）", id, got, traceID)
		}
		if got := trNumber(t, doc, "status", "attemptIndex"); got != float64(want) {
			t.Fatalf("任务 %s 的 attemptIndex = %v, want %d", id, got, want)
		}
		up, hasUp := trObject(t, doc, "spec")["rerunOf"]
		if wantUp, isRerun := wantRerunOf[id]; isRerun {
			if !hasUp || up != wantUp {
				t.Fatalf("任务 %s 的 rerunOf = %v, want %q", id, up, wantUp)
			}
		} else if up != nil {
			t.Fatalf("原任务 %s 的 rerunOf = %v, want null", id, up)
		}
	}

	view := trWant(t, env.do("GET", "/v1/namespaces/"+env.ns+"/traces/"+traceID, nil), 200)
	tasks := trArray(t, view, "tasks")
	if len(tasks) != 3 {
		t.Fatalf("trace.tasks = %d 条, want 3（三次尝试都在同一条 trace 里）", len(tasks))
	}
	indexes := make([]float64, 0, len(tasks))
	for _, raw := range tasks {
		row, _ := raw.(map[string]any)
		status, _ := row["status"].(map[string]any)
		index, _ := status["attemptIndex"].(float64)
		indexes = append(indexes, index)
	}
	// tasks[] 的序是 (created_at, id)：同一秒内建的行没有先后保证，按序号归位再比。
	sort.Float64s(indexes)
	if !reflect.DeepEqual(indexes, []float64{1, 2, 3}) {
		t.Fatalf("trace.tasks[].status.attemptIndex = %v, want [1 2 3]", indexes)
	}
	if related := trArray(t, view, "relatedTraces"); len(related) != 0 {
		t.Fatalf("trace.relatedTraces = %v, want []（新数据不散）", related)
	}

	origAfter := trWant(t, env.do("GET", env.taskPath(env.ns, orig, ""), nil), 200)
	if !reflect.DeepEqual(origBefore, origAfter) {
		t.Fatalf("原任务在两次重跑后变了：\n before = %s\n after  = %s",
			mustJSON(t, origBefore), mustJSON(t, origAfter))
	}
}

// TestTraceViewListsScatteredRerunTraces 守 #880 的旧数据兼容：#880 之前每次重跑都新开
// trace，历史行不迁移——trace 视图用 relatedTraces 把散了的老记录指出来。
func TestTraceViewListsScatteredRerunTraces(t *testing.T) {
	env := newTaskResEnv(t)
	first := env.insertTask(seededTask{trace: "trace_scattered_1", phase: store.TaskFailed, attempt: 1, errText: "script_failed"})
	second := env.insertTask(seededTask{trace: "trace_scattered_2", phase: store.TaskFailed, attempt: 1, errText: "script_failed"})
	third := env.insertTask(seededTask{trace: "trace_scattered_3", phase: store.TaskPending})
	for child, up := range map[string]string{second: first, third: second} {
		if _, err := env.db.Exec(`UPDATE tasks SET rerun_of = ? WHERE id = ?`, up, child); err != nil {
			t.Fatalf("seed rerun_of: %v", err)
		}
	}

	view := trWant(t, env.do("GET", "/v1/namespaces/"+env.ns+"/traces/trace_scattered_1", nil), 200)
	related := trArray(t, view, "relatedTraces")
	if !reflect.DeepEqual(related, []any{"trace_scattered_2", "trace_scattered_3"}) {
		t.Fatalf("relatedTraces = %v, want [trace_scattered_2 trace_scattered_3]", related)
	}
	if got := len(trArray(t, view, "tasks")); got != 1 {
		t.Fatalf("老 trace 的 tasks = %d, want 1（不迁移历史行，只给指针）", got)
	}
}

func TestTaskRerunMergesParamOverrides(t *testing.T) {
	env := newTaskResEnv(t)
	env.seedCapabilitySpec(env.ns, "review", 2, "sha256:taskres-v2",
		`{"params":{"type":"object","required":["repo"],"properties":{"repo":{"type":"string"},"round":{"type":"integer","default":1}}}}`)
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", `{"repo":"acme/api","number":99}`, store.TaskFailed)

	// #861：params 是**覆盖**——原任务的 repo 留下，只改 round；契约外的 number 照旧被丢掉。
	doc := trWant(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{"params":{"round":3}}`), 200)
	params, ok := trValue(t, doc, "spec", "params").(map[string]any)
	if !ok {
		t.Fatalf("spec.params 不是对象：%s", mustJSON(t, doc))
	}
	want := map[string]any{"repo": "acme/api", "round": float64(3)}
	if !reflect.DeepEqual(params, want) {
		t.Fatalf("覆盖后的 spec.params = %v, want %v（浅覆盖 + 按契约归一）", params, want)
	}
	if got := trString(t, doc, "spec", "rerunOf"); got != orig {
		t.Fatalf("spec.rerunOf = %q, want %q（覆盖不脱开原任务）", got, orig)
	}
	origDoc := trWant(t, env.do("GET", env.taskPath(env.ns, orig, ""), nil), 200)
	if got := trValue(t, origDoc, "spec", "params"); !reflect.DeepEqual(got, map[string]any{"repo": "acme/api", "number": float64(99)}) {
		t.Fatalf("原任务 params 被改写了：%v", got)
	}

	// 省略 / null / {} 三种写法都是「不覆盖」：与原行为逐字一致（round 拿 default）。
	for _, body := range []string{"", "{}", `{"params":null}`, `{"params":{}}`} {
		eq := trWant(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), body), 200)
		got, ok := trValue(t, eq, "spec", "params").(map[string]any)
		if !ok {
			t.Fatalf("body %q 的 spec.params 不是对象：%s", body, mustJSON(t, eq))
		}
		if !reflect.DeepEqual(got, map[string]any{"repo": "acme/api", "round": float64(1)}) {
			t.Fatalf("body %q 的 spec.params = %v, want 补 default 后的原参数", body, got)
		}
	}
}

func TestTaskRerunRejectsOverrideThatViolatesTargetContract(t *testing.T) {
	env := newTaskResEnv(t)
	env.seedCapabilitySpec(env.ns, "review", 2, "sha256:taskres-v2",
		`{"params":{"type":"object","required":["repo"],"properties":{"repo":{"type":"string"},"round":{"type":"integer"}}}}`)
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", `{"repo":"acme/api"}`, store.TaskFailed)
	countRows := func() int {
		t.Helper()
		var n int
		if err := env.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM tasks WHERE namespace_id = ? AND rerun_of = ?`, env.ns, orig).Scan(&n); err != nil {
			t.Fatalf("count rerun rows: %v", err)
		}
		return n
	}

	body := trReason(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), `{"params":{"round":"三"}}`), 400, protocol.ReasonParamType)
	causes := trArray(t, body, "details", "causes")
	if len(causes) != 1 {
		t.Fatalf("details.causes = %v, want 一条", causes)
	}
	cause, _ := causes[0].(map[string]any)
	if got, _ := cause["field"].(string); got != "params.round" {
		t.Fatalf("details.causes[0].field = %q, want params.round", got)
	}
	if n := countRows(); n != 0 {
		t.Fatalf("被拒的覆盖建出了 %d 行任务", n)
	}
}

func TestTaskStatusIdempotentIsExposed(t *testing.T) {
	env := newTaskResEnv(t)
	id := env.insertTask(seededTask{phase: store.TaskFailed, attempt: 1, errText: "script_failed", finished: taskResInt64(store.Now())})
	doc := trWant(t, env.do("GET", env.taskPath(env.ns, id, ""), nil), 200)
	if _, ok := trObject(t, doc, "status")["idempotent"]; !ok {
		t.Fatalf("status.idempotent 缺失：%s", mustJSON(t, doc))
	}
}

func taskResInt64(v int64) *int64 { return &v }

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		return "<marshal error>"
	}
	return string(b)
}

// list 端点走的是 taskAttemptIndexes 的**批量**路径（一次查库）；这条用例直接打
// `GET …/tasks?traceId=`，守住 #880 之前只有 get/trace 间接覆盖的分支。
func TestTaskListCarriesBatchAttemptIndexes(t *testing.T) {
	env := newTaskResEnv(t)
	orig := env.seedRerunTask(env.ns, env.cap, "review", 1, "sha256:taskres", `{"number":99}`, store.TaskFailed)
	first := trWant(t, env.do("POST", env.taskPath(env.ns, orig, "/rerun"), "{}"), 200)
	firstID := trString(t, first, "metadata", "name")
	second := trWant(t, env.do("POST", env.taskPath(env.ns, firstID, "/rerun"), "{}"), 200)
	secondID := trString(t, second, "metadata", "name")

	rr := env.do("GET", env.tasksPath()+"?traceId="+traceIDOf(orig)+"&limit=50", nil)
	doc := trWant(t, rr, 200)
	if got := trString(t, doc, "kind"); got != "TaskList" {
		t.Fatalf("kind = %q, want TaskList", got)
	}
	items := trArray(t, doc, "items")
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3（同一条 trace 的三次尝试）", len(items))
	}
	got := map[string]float64{}
	for _, raw := range items {
		row := trObject(t, raw.(map[string]any))
		id := trString(t, row, "metadata", "name")
		got[id] = trNumber(t, row, "status", "attemptIndex")
	}
	want := map[string]float64{orig: 1, firstID: 2, secondID: 3}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("list[].status.attemptIndex = %v, want %v", got, want)
	}
}

func traceIDOf(taskID string) string { return "trace_" + taskID }
