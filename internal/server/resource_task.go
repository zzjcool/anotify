package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/store"
	"github.com/zzjcool/anotify/internal/timefmt"
	"github.com/zzjcool/anotify/internal/ws"
)

// 本文件是 v4 资源面的「执行事实读取域」：Task / Event / Trace 三个只读资源，
// 以及它们的三条子资源/读模型端点（logs、emissions、console events）。
//
// 分工与纪律（api-conventions §7.6 / §7.7、W6、A1/G3-D3）：
//
//   - Task 是**系统对象**：只有 dispatcher / ingress 建行；唯一的写入口是
//     `POST …/tasks/{id}/rerun`（建**新**行，原行不变），没有 PATCH / DELETE / CAS 令牌
//     （`metadata.resourceVersion` 也刻意不下发：tasks 没有该列，假令牌会被当成 CAS 用）。
//   - status **从事实派生**（S2）：全部来自 tasks 行的投影，不落库、不需要 reconciler。
//     没事实的字段一律 null / 省略（S1/E1：未声明 version 不公开 0，不造 digest）。
//   - 日志的真相在**节点**上（A1/G3-D3）：中枢只转发一次 logs_request，不在读路径上做
//     长期存储。取不到不是「服务出错」，但**也绝不伪造空成功**：唯一允许的空结果是
//     `previous=true` 且没有上一次执行（200 / attempt 0 / `lines: []`）；
//     「没有档案」（任务还没 grant 或节点回 no_local_archive）→ 410；
//     节点离线 → 503；超时 → 504；其它 → 502。
//   - emissions 是**任务子资源**：一次 emit 调用一条事实（不是端口 / 自动业务 seq）。
//     默认最新在前，`limit` + 不透明 `continue`（绑 ns + taskId）。
//   - console events 是唯一的跨命名空间汇总读：`namespace=*` 的 id 列表来自
//     authorizedNamespaceIDs；合并后仍按 (created_at desc, id desc) 排；cursor 绑 "*" + 筛选条件。

// ---------- 路由 ----------

// taskAPI 是 Task / Event / Trace / logs / emissions / console events 的路由集合。
type taskAPI struct {
	d *serverDeps
	// streams 是在飞日志流的上限（#810 review）：没有它，N 个观看者就是 N 倍节点开销。
	streams *logStreamGate
}

func newTaskAPI(d *serverDeps) *taskAPI { return &taskAPI{d: d, streams: newLogStreamGate()} }

// logStreamGate 限制同一条任务 / 整个进程同时打开的日志流数（超限回 429，不排队）。
type logStreamGate struct {
	mu      sync.Mutex
	perTask map[string]int
	total   int
}

const (
	maxLogStreamsPerTask = 4  // 一条任务能同时被几条流跟随（4 = 几个标签页）
	maxLogStreamsPerApp  = 64 // 整个中枢进程的并发上限
)

func newLogStreamGate() *logStreamGate {
	return &logStreamGate{perTask: make(map[string]int)}
}

func (g *logStreamGate) acquire(taskID string) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.total >= maxLogStreamsPerApp || g.perTask[taskID] >= maxLogStreamsPerTask {
		return false
	}
	g.total++
	g.perTask[taskID]++
	return true
}

func (g *logStreamGate) release(taskID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if n := g.perTask[taskID]; n > 1 {
		g.perTask[taskID] = n - 1
	} else {
		delete(g.perTask, taskID)
	}
	if g.total > 0 {
		g.total--
	}
}

const (
	// tasksPath 是命名空间内的任务集合根（`{ns}` 由 ServeMux 通配捕获）。
	tasksPath = "/v1/namespaces/{ns}/tasks"
	// nsEventsPath 是命名空间内的事件流（资源列表，非投递入口）。
	nsEventsPath = "/v1/namespaces/{ns}/events"
	// nsTracePath 是一条 trace 的全景读模型（只读、不能 list）。
	nsTracePath = "/v1/namespaces/{ns}/traces/{traceId}"
	// consoleEventsPath 是控制台事件流（cluster 级读模型，`?namespace=` 唯一来源）。
	consoleEventsPath = "/v1/console/events"

	// taskLogsTimeout 是等一帧 logs_response 的上限（有界：节点可能永远不回）。
	taskLogsTimeout = 10 * time.Second
	// taskCancelGraceSeconds 是 task.cancel 帧里 TERM → KILL 的宽限（与节点侧同一常量口径）。
	taskCancelGraceSeconds = 5

	taskLogsStreamPollInterval = time.Second
	taskLogsStreamHeartbeat    = 20 * time.Second
	taskLogsStreamMaxDuration  = 30 * time.Minute
	taskLogsStreamCatchupLines = 200
	// taskLogTailBudgetBytes 是尾段快照的字节上限（#810）。
	taskLogTailBudgetBytes   = 32 << 10
	taskLogLineOverheadBytes = 128
	// logStreamReasonInternal 是流内兜底码：契约写小写 internal，不是信封的 InternalError。
	logStreamReasonInternal = "internal"
	// logStreamReasonAttemptReplaced 是 end 的第二种收尾原因：跟随的执行被新 attempt 取代。
	logStreamReasonAttemptReplaced = "attempt_replaced"
)

// 全部过会话中间件（未登录 401），并且 no-store：这些都是实时事实，缓存一帧就会
// 让「我刚取消的任务」在页面上继续显示 running。
func (a *taskAPI) register(mux *http.ServeMux) {
	if mux == nil || a == nil || a.d == nil {
		return
	}
	route := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, noStore(a.d.session(h)))
	}
	route("GET "+tasksPath, a.list)
	route("GET "+tasksPath+"/{taskId}", a.get)
	route("POST "+tasksPath+"/{taskId}/cancel", a.cancel)
	route("POST "+tasksPath+"/{taskId}/abandon", a.abandon)
	route("POST "+tasksPath+"/{taskId}/rerun", a.rerun)
	route("GET "+tasksPath+"/{taskId}/logs", a.logs)
	route("GET "+tasksPath+"/{taskId}/logs/stream", a.logsStream)
	route("GET "+tasksPath+"/{taskId}/emissions", a.emissions)
	route("GET "+tasksPath+"/{taskId}/outcome", a.taskOutcome)
	// 运行产物下载（#332 / A1 §4）：Task 子资源，仍走会话鉴权 + no-store；
	// 授权与引用判定在 handler 内（store.GetTaskArtifactDownload 只认当前
	// reported result 的 ResultRef），字节只从 deps.Spool 读，绝不 fallback 宿主文件。
	route("GET "+tasksPath+"/{taskId}/artifacts/{sha256}", newArtifactDownloadAPI(a.d).get)
	route("GET "+nsEventsPath, a.events)
	route("POST "+nsEventsPath+"/{eventId}/replay", a.replayEvent)
	route("GET "+nsTracePath, a.trace)
	route("GET "+nsTracePath+"/outcome", a.traceOutcome)
	route("GET "+consoleEventsPath, a.consoleEvents)
}

// ---------- GET …/tasks（List）----------

// list 列出命名空间内的任务（最新在前，keyset 游标分页 + 时间窗）。
//
// 过滤参数是显式白名单：`status` / `traceId` / `nodeId` / `capability`（v3 console 与 §3.3 的现有参数名）。
// 未知参数一律 400 `unknown_field`。
func (a *taskAPI) list(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q := r.URL.Query()
	if err := rejectUnknownQuery(r, "limit", "status", "traceId", "nodeId", "capability",
		"range", "since", "until", "from", "to", "continue"); err != nil {
		writeAPIError(w, err)
		return
	}
	limit, err := pageLimit(r, pageLimitFold)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	phase := strings.TrimSpace(q.Get("status"))
	traceID := strings.TrimSpace(q.Get("traceId"))
	nodeID := strings.TrimSpace(q.Get("nodeId"))
	capability := strings.TrimSpace(q.Get("capability"))
	window, err := parseTaskTimeWindow(r, taskNowSeconds(a.d))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	rawContinue := strings.TrimSpace(q.Get("continue"))
	if rawContinue == "" && window.Since > 0 && window.Until > 0 && window.Until < window.Since {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonValueInvalid, "until must not be earlier than since"))
		return
	}
	stable := taskListQueryBinding(taskListCursorBinding(ns, phase, traceID, nodeID, capability), window)
	binding, beforeID, beforeAt, since, until, err := decodeTaskListCursor(rawContinue, stable, window.Since, window.Until)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	fetch := limit
	if fetch < pageLimitCap {
		fetch++
	}
	filter := store.TaskFilter{
		Phase:           phase,
		TraceID:         traceID,
		NodeID:          nodeID,
		Capability:      capability,
		Since:           since,
		Until:           until,
		BeforeCreatedAt: beforeAt,
		BeforeID:        beforeID,
		Limit:           fetch,
	}
	rows, err := a.d.DB.ListTasks(r.Context(), ns, filter)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	more := len(rows) > limit
	if len(rows) > limit {
		rows = rows[:limit]
	}
	if !more && limit >= pageLimitCap && len(rows) == limit {
		last := rows[len(rows)-1]
		filter.BeforeCreatedAt = last.CreatedAt
		filter.BeforeID = last.ID
		filter.Limit = 1
		probe, perr := a.d.DB.ListTasks(r.Context(), ns, filter)
		if perr != nil {
			writeAPIError(w, perr)
			return
		}
		more = len(probe) > 0
	}
	meta := listMeta{}
	if more && len(rows) > 0 {
		last := rows[len(rows)-1]
		meta.Continue = encodeCursor(binding, last.ID, last.CreatedAt)
	}
	indexes, err := a.taskAttemptIndexes(r.Context(), ns, rows)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	items := make([]apiEnvelope, 0, len(rows))
	for _, t := range rows {
		items = append(items, taskEnvelope(t, a.d.namespaceDisplay(r.Context(), ns), nil,
			taskAttemptIndexOf(indexes, t.ID), taskNowSeconds(a.d)))
	}
	writeList(w, http.StatusOK, "TaskList", meta, items)
}

// ---------- GET …/tasks/{taskId} ----------

func (a *taskAPI) get(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	id, err := taskPathID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	task, err := a.d.DB.GetTask(r.Context(), ns, id)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	attempts, aerr := a.d.DB.ListTaskAttempts(r.Context(), id)
	if aerr != nil {
		writeAPIError(w, aerr)
		return
	}
	indexes, xerr := a.taskAttemptIndexes(r.Context(), ns, []*store.Task{task})
	if xerr != nil {
		writeAPIError(w, xerr)
		return
	}
	writeEnvelope(w, http.StatusOK, taskEnvelope(task, a.d.namespaceDisplay(r.Context(), ns), attempts,
		taskAttemptIndexOf(indexes, task.ID), taskNowSeconds(a.d)))
}

// ---------- POST …/tasks/{taskId}/cancel · /abandon ----------

// stopIntent 是 stop 动作的意图：cancel / abandon 共用同一套状态机，但终态相位不同。
//
// 意图必须由端点显式给，不能由 body 的 reason 反推：reason 是人话
// （TaskActionRequest.reason），`{"reason":"give up"}` 与
// `{"reason":"e2e 运行中取消"}` 在字面上没有任何区别（#336：人话被当封闭码 →
// 用户取消落成 abandoned）。
type stopIntent int

const (
	// stopIntentCancel 是取消（POST …/tasks/{taskId}/cancel）：终态 cancelled。
	stopIntentCancel stopIntent = iota
	// stopIntentAbandon 是放弃（POST …/tasks/{taskId}/abandon）：终态 abandoned。
	stopIntentAbandon
)

func (a *taskAPI) cancel(w http.ResponseWriter, r *http.Request) {
	a.requestStop(w, r, stopIntentCancel)
}

func (a *taskAPI) abandon(w http.ResponseWriter, r *http.Request) {
	a.requestStop(w, r, stopIntentAbandon)
}

// requestStop 是 cancel / abandon 的唯一实现。
//
// 顺序与「谁权威」是这里唯一的难点：
//
//  1. 先 GetTask(ns, id)：任务 id 全局唯一，但**可见性**必须在本次请求的命名空间里成立。
//     store 的 RequestCancel / RequestAbandon 只按 taskID 写，不带 ns —— 少了这一步就能拿
//     别的 ns 的 id 取消别人的任务。
//  2. 意图落库走 store.RequestCancel / RequestAbandon（唯一线性化点：pending 直接终态、
//     running 只记意图等 ack）。选哪个由**端点**决定（stopIntent），不看 reason 字面。
//  3. running 的任务才需要「下发」：把 task.cancel 推给执行它的节点。这是**尽力**动作——
//     意图已经落库，节点重连后会按 cancel_reason 补 ack；推送失败不改变已完成的事实，
//     所以只记一条 WARN，不把请求判成失败（那会让调用方以为取消没生效而重复点）。
//
// 不用 hub.CancelTask 作为主路径的原因：它内部已经包了一次 RequestCancel，先写一次再调它
// 会在 pending 上撞到 ErrInvalidTransition（第一步已把任务推到终态）。running 时它是幂等的
// （cancel_requested_at 已存在 → 直接返回 nil 并推帧），所以只有 running 才调它。
func (a *taskAPI) requestStop(w http.ResponseWriter, r *http.Request, intent stopIntent) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	id, err := taskPathID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	// 缺省原因按意图取封闭码；body 给了 reason 就原样当人话落库，不改写。
	defaultReason := ""
	if intent == stopIntentAbandon {
		defaultReason = protocol.ReasonAbandonedByUser
	}
	reason, err := taskActionReason(r, defaultReason)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	task, err := a.d.DB.GetTask(r.Context(), ns, id)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := a.stopStore(r.Context(), intent, id, reason); err != nil {
		if errors.Is(err, store.ErrInvalidTransition) {
			// 终态任务不能再停：这是调用方可理解的冲突，不是服务端错误。
			writeAPIError(w, errStatus(http.StatusConflict, reasonConflict,
				fmt.Sprintf("task %s is already %s", id, task.Phase)))
			return
		}
		writeAPIError(w, err)
		return
	}
	if task.Phase == store.TaskRunning && a.d.Hub != nil {
		if herr := a.d.Hub.CancelTask(r.Context(), ns, id, reason, taskCancelGraceSeconds); herr != nil {
			a.d.logger().Warn("task stop frame not delivered",
				"event", "task.stop.frame_failed",
				"namespace", ns, "task_id", id, "error", herr.Error())
		}
	}
	updated, gerr := a.d.DB.GetTask(r.Context(), ns, id)
	if gerr != nil {
		updated = task
	}
	if updated.Phase == store.TaskAbandoned && a.d.Router != nil {
		if derr := a.d.Router.DispatchTerminal(r.Context(), updated); derr != nil {
			a.d.logger().Warn("task abandon: failure backstop failed",
				"event", "task.abandon.fact_failed",
				"namespace", ns, "task_id", id, "error", derr.Error())
		}
	}
	writeEnvelope(w, http.StatusOK, taskEnvelope(updated, a.d.namespaceDisplay(r.Context(), ns), nil,
		a.attemptIndexAfterWrite(r.Context(), ns, updated), taskNowSeconds(a.d)))
}

type taskRerunRequest struct {
	Version int `json:"version,omitempty"`
	// Params 是**覆盖**原任务 params（浅合并），不是替换：webhook 派生的参数只能从原任务复制（#861）。
	Params map[string]any `json:"params,omitempty"`
}

func (a *taskAPI) rerun(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	id, err := taskPathID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var body taskRerunRequest
	if err := decodeActionBody(r, &body); err != nil {
		writeAPIError(w, err)
		return
	}
	if body.Version < 0 {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest,
			"version must be ≥ 0 (0 = live version)"))
		return
	}
	orig, err := a.d.DB.GetTask(r.Context(), ns, id)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	name := strings.TrimSpace(orig.Capability)
	if name == "" {
		writeAPIError(w, errStatus(http.StatusConflict, reasonConflict,
			fmt.Sprintf("%s: 任务 %s 没有能力名，无法确定要重跑什么", store.ErrTaskNotRerunnable, orig.ID)))
		return
	}
	target, err := a.rerunTargetVersion(r.Context(), ns, name, body.Version)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	input, err := rerunParamInput(orig)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	// 先复制原任务的 params，再用入参逐字段覆盖（浅覆盖，深合并是另一个话题）。
	for field, value := range body.Params {
		input[field] = value
	}
	// 合并结果只有一份，但要按**目标版本**的契约归一：不合契约 → 400 + causes。
	params, prune := route.PrepareParams(target.Spec.Params, input)
	if prune != nil {
		writeAPIError(w, capabilityParamError(prune))
		return
	}
	created, err := a.d.DB.CreateRerunTask(r.Context(), store.RerunInputs{
		NamespaceID:    ns,
		TaskID:         id,
		Version:        target.Version,
		PreparedParams: params,
		Now:            taskNowSeconds(a.d),
	})
	if err != nil {
		if errors.Is(err, store.ErrTaskNotRerunnable) {
			writeAPIError(w, errStatus(http.StatusConflict, reasonConflict, err.Error()))
			return
		}
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, taskEnvelope(created, a.d.namespaceDisplay(r.Context(), ns), nil,
		a.attemptIndexAfterWrite(r.Context(), ns, created), taskNowSeconds(a.d)))
}

func (a *taskAPI) rerunTargetVersion(ctx context.Context, ns, name string, version int) (*store.CapabilityVersion, error) {
	if version > 0 {
		return a.d.DB.GetCapability(ctx, ns, name, version)
	}
	return a.d.DB.ResolveRef(ctx, ns, name)
}

func rerunParamInput(orig *store.Task) (map[string]any, error) {
	input := map[string]any{}
	trimmed := strings.TrimSpace(string(orig.Params))
	if trimmed == "" || trimmed == "null" {
		return input, nil
	}
	if err := json.Unmarshal(orig.Params, &input); err != nil || input == nil {
		return nil, capabilityParamError(&route.Prune{
			Reason: protocol.ReasonParamType,
			Detail: "原任务的 params 不是 JSON 对象，无法对齐参数契约",
			Field:  "params",
		})
	}
	return input, nil
}

// stopStore 按意图把取消/放弃意图落库（两路共用同一个线性化点，只差终态相位）。
func (a *taskAPI) stopStore(ctx context.Context, intent stopIntent, id, reason string) error {
	now := taskNowSeconds(a.d)
	if intent == stopIntentAbandon {
		return a.d.DB.RequestAbandon(ctx, id, reason, now)
	}
	return a.d.DB.RequestCancel(ctx, id, reason, now)
}

// ---------- GET …/tasks/{taskId}/logs ----------

// logs 向执行过该 attempt 的节点取一次历史日志（A1/G3-D3）。
//
// 参数域是封闭的：tailLines ∈ [0, LogsTailLinesMax]、sinceSeconds >= 0、previous ∈ {true,false}。
// 越界一律 400 —— 把越界值归一成「0 = 不限」会让中枢发出的请求与它记录的成功无法一一对应。
func (a *taskAPI) logs(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	id, err := taskPathID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	tailLines, err := taskQueryInt(r, "tailLines", 0)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if tailLines < 0 || tailLines > protocol.LogsTailLinesMax {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest,
			fmt.Sprintf("tailLines must be within 0..%d", protocol.LogsTailLinesMax)))
		return
	}
	sinceSeconds, err := taskQueryInt(r, "sinceSeconds", 0)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if sinceSeconds < 0 {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "sinceSeconds must be >= 0"))
		return
	}
	attempt, err := taskQueryInt(r, "attempt", 0)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if attempt < 0 {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "attempt must be >= 0"))
		return
	}
	previous := taskQueryBool(r, "previous")
	if previous && attempt > 0 {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest,
			"attempt and previous are mutually exclusive"))
		return
	}

	if a.d.Hub == nil {
		// 装配缺失是部署错误：不能回 200 空 lines（那会把「没装配」伪装成「这次什么都没打印」）。
		writeAPIError(w, errStatus(http.StatusBadGateway, reasonInternal, "node logs channel is not wired"))
		return
	}

	task, terr := a.d.DB.GetTask(r.Context(), ns, id)
	if terr != nil {
		if errors.Is(terr, store.ErrNotFound) {
			writeAPIError(w, errStatus(http.StatusNotFound, reasonNotFound, "task not found"))
			return
		}
		writeAPIError(w, terr)
		return
	}

	// attempt=0 = 任务当前 attempt；previous=true 时由 hub 按 task_attempts 历史定位上一次执行
	// （没有上一次 → LogsResult.Empty 的真空结果，不是错误）。
	res, rerr := a.d.Hub.RequestLogs(r.Context(), ns, id, attempt, previous, tailLines, sinceSeconds, 0, taskLogsTimeout)
	if rerr != nil {
		switch {
		case errors.Is(rerr, store.ErrNotFound), errors.Is(rerr, store.ErrNamespaceNotFound):
			writeAPIError(w, errStatus(http.StatusNotFound, reasonNotFound, "task not found"))
		case errors.Is(rerr, ws.ErrNodeOffline):
			if a.serveLogTailSnapshot(w, r, task, attempt, previous) {
				return
			}
			writeAPIError(w, errStatus(http.StatusServiceUnavailable, "node_offline",
				"the node that ran this attempt is offline"))
		case errors.Is(rerr, ws.ErrLogsBusy):
			writeAPIError(w, errStatus(http.StatusServiceUnavailable, "logs_busy",
				"too many logs requests in flight; retry later"))
		case errors.Is(rerr, ws.ErrNoAttempt):
			// 任务还没 grant / 历史 attempt 行不存在：**没有档案**。
			// G3-D3 只允许「previous 指定了一次不存在的上一次」回 200 空；这里不是，
			// 所以 410 + 封闭 reason，绝不把「没有档案」伪装成「这次没输出」。
			writeLogsGone(w, id)
		case errors.Is(rerr, ws.ErrLogsTimeout),
			errors.Is(rerr, context.DeadlineExceeded), errors.Is(rerr, context.Canceled):
			writeAPIError(w, errStatus(http.StatusGatewayTimeout, protocol.ReasonTimeout,
				"the node did not answer the logs request in time"))
		default:
			writeAPIError(w, errStatus(http.StatusBadGateway, reasonInternal,
				fmt.Sprintf("logs request failed: %v", rerr)))
		}
		return
	}
	if res == nil {
		// 契约里没有 (nil, nil) 这个形状：按上游故障处理，不当成「取到了空日志」。
		writeAPIError(w, errStatus(http.StatusBadGateway, reasonInternal, "logs request returned no result"))
		return
	}
	if res.Empty || res.Frame == nil {
		// previous=true 但没有上一次执行：唯一允许「200 + attempt 0 + 空 lines」的无档案情形。
		writeLogsEmpty(w, id)
		return
	}
	if ferr := strings.TrimSpace(res.Frame.Error); ferr != "" {
		if ferr == protocol.LogsErrNoLocalArchive {
			// 节点在线、档案不在（被 GC / 不是这台机器跑的）：**没有档案**。
			// G3-D3 明确 noarchive410 —— 不能缺档案假空成功（那会让「日志丢了」
			// 与「脚本什么都没打印」在页面上长得一样）。
			if a.serveLogTailSnapshot(w, r, task, attempt, previous) {
				return
			}
			writeLogsGone(w, id)
			return
		}
		// 其它节点侧错误（logs_unreadable / illegal_log_request / 未知码）**不伪造空成功**：
		// 502 + 节点给的封闭码，调用方能据 reason 分支。
		writeAPIError(w, errStatus(http.StatusBadGateway, ferr,
			"the node could not read this attempt's log archive"))
		return
	}
	lines := res.Frame.LogLines()
	if lines == nil {
		lines = []protocol.LogLine{}
	}
	// 已结束的执行才落快照（终态 / previous / 历史 attempt）；当前 attempt 的档案还会长。
	if store.IsTerminalPhase(task.Phase) || previous || (attempt > 0 && attempt < task.Attempt) {
		// 带 tailLines / sinceSeconds 的请求只回一段窗口：落快照时如实标 truncated（#810 review）。
		a.rememberLogTail(r.Context(), task, res.Frame.Attempt, lines,
			res.Frame.Truncated || tailLines > 0 || sinceSeconds > 0)
	}
	writeJSON(w, http.StatusOK, taskLogsDoc{
		TaskID:    id,
		Attempt:   res.Frame.Attempt,
		Lines:     lines,
		Truncated: res.Frame.Truncated,
	})
}

// writeLogsEmpty 写 G3-D3 允许的**唯一**空结果：previous 指定了不存在的上一次执行
// （200 + attempt 0 + lines [] + truncated false）。
func writeLogsEmpty(w http.ResponseWriter, taskID string) {
	writeJSON(w, http.StatusOK, taskLogsDoc{TaskID: taskID, Lines: []protocol.LogLine{}})
}

// writeLogsGone 写「没有档案」的 410（G3-D3 的 noarchive410）：任务还没 grant、
// 历史 attempt 行不存在，或节点回 no_local_archive。reason 用节点侧的同一个封闭码，
// 调用方无需区分是中枢没档案还是节点没档案——两者对「这次日志取不到」是同一个结论。
func writeLogsGone(w http.ResponseWriter, taskID string) {
	writeAPIError(w, errStatus(http.StatusGone, protocol.LogsErrNoLocalArchive,
		fmt.Sprintf("no local log archive for task %s", taskID)))
}

type taskLogStreamEvent struct {
	TaskID     string             `json:"taskId"`
	Attempt    int                `json:"attempt"`
	Lines      []protocol.LogLine `json:"lines,omitempty"`
	Truncated  bool               `json:"truncated,omitempty"`
	Snapshot   bool               `json:"snapshot,omitempty"`
	SnapshotAt string             `json:"snapshotAt,omitempty"`
	Phase      string             `json:"phase,omitempty"`
	Reason     string             `json:"reason,omitempty"`
	Message    string             `json:"message,omitempty"`
}

func (a *taskAPI) logsStream(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	id, err := taskPathID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r, "attempt", "afterSequence", "tailLines"); err != nil {
		writeAPIError(w, err)
		return
	}
	attempt, err := taskQueryInt(r, "attempt", 0)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if attempt < 0 {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "attempt must be >= 0"))
		return
	}
	afterSequence, err := taskQueryInt(r, "afterSequence", 0)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if afterSequence < 0 {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "afterSequence must be >= 0"))
		return
	}
	tailLines, err := taskQueryInt(r, "tailLines", taskLogsStreamCatchupLines)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if tailLines < 0 || tailLines > protocol.LogsTailLinesMax {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest,
			fmt.Sprintf("tailLines must be within 0..%d", protocol.LogsTailLinesMax)))
		return
	}
	if a.d.Hub == nil {
		writeAPIError(w, errStatus(http.StatusBadGateway, reasonInternal, "node logs channel is not wired"))
		return
	}
	task, terr := a.d.DB.GetTask(r.Context(), ns, id)
	if terr != nil {
		if errors.Is(terr, store.ErrNotFound) {
			writeAPIError(w, errStatus(http.StatusNotFound, reasonNotFound, "task not found"))
			return
		}
		writeAPIError(w, terr)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAPIError(w, errStatus(http.StatusInternalServerError, reasonInternal,
			"streaming is not supported by this server path"))
		return
	}
	if !a.streams.acquire(task.ID) {
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, errStatus(http.StatusTooManyRequests, reasonTooManyRequests,
			fmt.Sprintf("at most %d concurrent log streams per task (and %d per server); close one and retry",
				maxLogStreamsPerTask, maxLogStreamsPerApp)))
		return
	}
	defer a.streams.release(task.ID)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	a.runLogStream(r.Context(), w, flusher, task, attempt, afterSequence, tailLines)
}

type logFrame struct {
	attempt   int
	lines     []protocol.LogLine
	truncated bool
}

func (a *taskAPI) runLogStream(ctx context.Context, w io.Writer, flusher http.Flusher,
	task *store.Task, attempt, afterSequence, tailLines int) {
	deadline := time.Now().Add(taskLogsStreamMaxDuration)
	lastSeq := afterSequence
	streamAttempt := attempt
	// 只有「跟随的正是连接时的当前 attempt、之后才被推进」才算被取代（#810 review 1）。
	connectAttempt := task.Attempt
	historical := streamAttempt > 0 && connectAttempt > streamAttempt
	emitted := 0
	first := true
	lastWrite := time.Now()
	// 增量帧只带新行，所以尾段要自己攒：终态那一帧常常一行都没有（#810 review）。
	var tail []protocol.LogLine
	// 续读点之后的行只是这次连接看到的增量，不是「这段执行的全部」：收尾写快照时如实标 truncated。
	tailTruncated := afterSequence > 0

	for {
		current, perr := a.d.DB.GetTask(ctx, task.NamespaceID, task.ID)
		if perr != nil {
			return // 客户端断开 / 库已关
		}
		phase := current.Phase
		// ws.RequestLogs 按显式 attempt 定位、永远回同一次执行，所以「被新 attempt 取代」
		// 只有任务事实能判定；序号在另一次执行里重新计数，混着推就是「跳号」（#810 review）。
		if !historical && streamAttempt > 0 && current.Attempt > streamAttempt {
			a.writeStreamEvent(w, flusher, "end", taskLogStreamEvent{
				TaskID: task.ID, Attempt: streamAttempt, Phase: phase,
				Reason: logStreamReasonAttemptReplaced,
			})
			return
		}
		catchup := 0
		if first {
			catchup = tailLines
		}
		frame, rerr := a.pullLogFrame(ctx, task.NamespaceID, task.ID, streamAttempt, lastSeq, catchup)
		first = false
		if rerr != nil {
			if emitted == 0 && a.writeLogSnapshotEvent(ctx, w, flusher, task, streamAttempt, phase, afterSequence, rerr) {
				return
			}
			a.writeStreamEvent(w, flusher, "error", taskLogStreamEvent{
				TaskID: task.ID, Attempt: streamAttempt,
				Reason: logStreamReason(rerr), Message: rerr.Error(),
			})
			return
		}
		if streamAttempt == 0 && frame.attempt > 0 {
			// attempt 省略时只有节点知道真实执行：帧/end/快照都必须带它（0 = 假事实）。
			streamAttempt = frame.attempt
		}
		fresh := make([]protocol.LogLine, 0, len(frame.lines))
		for _, line := range frame.lines {
			if line.Sequence > lastSeq {
				fresh = append(fresh, line)
			}
		}
		if len(fresh) > 0 {
			lastSeq = fresh[len(fresh)-1].Sequence
			emitted += len(fresh)
			before := len(tail)
			tail = append(tail, fresh...)
			tail, _ = trimLogTail(tail, taskLogTailBudgetBytes)
			tailTruncated = tailTruncated || frame.truncated || len(tail) < before
			if !a.writeStreamEvent(w, flusher, "logs", taskLogStreamEvent{
				TaskID: task.ID, Attempt: streamAttempt, Lines: fresh, Truncated: frame.truncated,
			}) {
				return
			}
			lastWrite = time.Now()
		}
		if store.IsTerminalPhase(phase) || historical {
			// 历史 attempt 的档案不会再长：推完即正常收尾（#810 review 1）。
			if len(tail) > 0 {
				a.rememberLogTail(ctx, task, streamAttempt, tail, tailTruncated)
			}
			a.writeStreamEvent(w, flusher, "end", taskLogStreamEvent{
				TaskID: task.ID, Attempt: streamAttempt,
				Phase: a.logEndPhase(ctx, task, streamAttempt, phase),
			})
			return
		}
		if time.Since(lastWrite) >= taskLogsStreamHeartbeat {
			// 注释帧是心跳，代理看到字节就不会掐连接。
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
			lastWrite = time.Now()
		}
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(taskLogsStreamPollInterval):
		}
	}
}

func (a *taskAPI) pullLogFrame(ctx context.Context, ns, taskID string, attempt, afterSequence, tailLines int) (*logFrame, error) {
	res, rerr := a.d.Hub.RequestLogs(ctx, ns, taskID, attempt, false, tailLines, 0, afterSequence, taskLogsTimeout)
	if rerr != nil {
		return nil, rerr
	}
	if res == nil || res.Empty || res.Frame == nil {
		return nil, ws.ErrNoAttempt
	}
	if ferr := strings.TrimSpace(res.Frame.Error); ferr != "" {
		return nil, &logStreamNodeError{Reason: ferr}
	}
	return &logFrame{
		attempt:   res.Frame.Attempt,
		lines:     res.Frame.LogLines(),
		truncated: res.Frame.Truncated,
	}, nil
}

type logStreamNodeError struct{ Reason string }

func (e *logStreamNodeError) Error() string {
	return "node could not read this attempt's log archive: " + e.Reason
}

func logStreamReason(err error) string {
	var node *logStreamNodeError
	switch {
	case errors.As(err, &node):
		return node.Reason
	case errors.Is(err, ws.ErrNodeOffline):
		return "node_offline"
	case errors.Is(err, ws.ErrNoAttempt):
		return protocol.LogsErrNoLocalArchive
	case errors.Is(err, ws.ErrLogsTimeout), errors.Is(err, context.DeadlineExceeded):
		return protocol.ReasonTimeout
	case errors.Is(err, ws.ErrLogsBusy):
		return "logs_busy"
	}
	return logStreamReasonInternal
}

func (a *taskAPI) writeStreamEvent(w io.Writer, flusher http.Flusher, event string, payload taskLogStreamEvent) bool {
	raw, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

func (a *taskAPI) serveLogTailSnapshot(w http.ResponseWriter, r *http.Request, task *store.Task, attempt int, previous bool) bool {
	tailAttempt := attempt
	if tailAttempt <= 0 {
		tailAttempt = a.logTailAttempt(r.Context(), task, previous)
	}
	if tailAttempt <= 0 {
		return false
	}
	tail, err := a.d.DB.GetTaskLogTail(r.Context(), task.ID, tailAttempt)
	if err != nil || tail == nil {
		return false
	}
	at := timefmt.Unix(tail.StoredAt)
	writeJSON(w, http.StatusOK, taskLogsDoc{
		TaskID: task.ID, Attempt: tailAttempt, Lines: tail.Lines,
		Truncated: tail.Truncated, Snapshot: true, SnapshotAt: at,
	})
	return true
}

// logTailAttempt 解析这次请求指的 attempt 键（0 = 无从得知）；previous 的键在 task_attempts 里。
func (a *taskAPI) logTailAttempt(ctx context.Context, task *store.Task, previous bool) int {
	if task == nil {
		return 0
	}
	if !previous {
		return task.Attempt
	}
	prev, err := a.d.DB.PreviousTaskAttempt(ctx, task.ID)
	if err != nil || prev == nil {
		return 0
	}
	return prev.Attempt
}

// writeLogSnapshotEvent 推 snapshot 帧再 end；快照也遵守 afterSequence（续传点）。
func (a *taskAPI) writeLogSnapshotEvent(ctx context.Context, w io.Writer, flusher http.Flusher,
	task *store.Task, attempt int, phase string, afterSequence int, cause error) bool {
	tailAttempt := attempt
	if tailAttempt <= 0 {
		tailAttempt = task.Attempt
	}
	if tailAttempt <= 0 {
		return false
	}
	tail, err := a.d.DB.GetTaskLogTail(ctx, task.ID, tailAttempt)
	if err != nil || tail == nil {
		return false
	}
	lines := make([]protocol.LogLine, 0, len(tail.Lines))
	for _, line := range tail.Lines {
		if line.Sequence > afterSequence {
			lines = append(lines, line)
		}
	}
	if !a.writeStreamEvent(w, flusher, "snapshot", taskLogStreamEvent{
		TaskID: task.ID, Attempt: tailAttempt, Lines: lines,
		Truncated: tail.Truncated || len(lines) < len(tail.Lines), Snapshot: true,
		SnapshotAt: timefmt.Unix(tail.StoredAt),
		Reason:     logStreamReason(cause),
	}) {
		return true
	}
	a.writeStreamEvent(w, flusher, "end", taskLogStreamEvent{
		TaskID: task.ID, Attempt: tailAttempt,
		Phase: a.logEndPhase(ctx, task, tailAttempt, phase),
	})
	return true
}

// rememberLogTail 把一次**真实读到**的尾段交给后台写者（读路径不写库，#810 review）。
func (a *taskAPI) rememberLogTail(ctx context.Context, task *store.Task, attempt int, lines []protocol.LogLine, truncated bool) {
	if task == nil || attempt <= 0 || len(lines) == 0 {
		return
	}
	tail, size := trimLogTail(lines, taskLogTailBudgetBytes)
	if len(tail) == 0 {
		return
	}
	// 快照回答「哪台机器跑过这次执行」：历史 attempt 可能换过机器（#810 review 5）。
	nodeID := ""
	attCtx, attStop := compensationContext(ctx)
	att, attErr := a.d.DB.GetTaskAttempt(attCtx, task.ID, attempt)
	attStop()
	if attErr == nil && att != nil {
		nodeID = att.NodeID
	}
	a.d.submitLogTail(store.TaskLogTail{
		TaskID: task.ID, Attempt: attempt, NodeID: nodeID,
		Lines: tail, Truncated: truncated || len(tail) < len(lines), ByteSize: size,
	})
}

// trimLogTail 取尾部一段；**至少保留最后一行**，哪怕它自己就超预算——单行可达
// protocol.LogLineTextMaxBytes（64 KiB），清空会让长行失败的任务没有任何证据（#810 review 4）。
func trimLogTail(lines []protocol.LogLine, budget int) ([]protocol.LogLine, int) {
	total := 0
	start := len(lines)
	for start > 0 {
		size := len(lines[start-1].Text) + taskLogLineOverheadBytes
		if total+size > budget && start < len(lines) {
			break
		}
		total += size
		start--
	}
	return lines[start:], total
}

// logEndPhase 是 end 帧要报的相位：跟随历史 attempt 时用它自己的相位（task_attempts.phase），
// 否则用调用方给的、任务收尾时的相位（当前 attempt 的终态 / 被取代时可能活跃）。#810 review 2。
func (a *taskAPI) logEndPhase(ctx context.Context, task *store.Task, attempt int, fallback string) string {
	if task == nil || attempt <= 0 || attempt >= task.Attempt {
		return fallback
	}
	att, err := a.d.DB.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil || att == nil || att.Phase == "" {
		return fallback
	}
	return att.Phase
}

// ---------- GET …/tasks/{taskId}/emissions ----------

// emissions 列出某任务的全部 emit 事实（默认最新在前，limit + 不透明 continue）。
//
// 形状是 §7.6 的例外文档（不是资源信封）：{metadata:{continue}, items:[…]}。
// 每条 item 的 eventId / to / version / taskId / pruned 全部**从落库回执**（rec.Result）
// 解析；解析不出就给 null / 省略，不编造（回执是首次派发那一刻的持久事实）。
func (a *taskAPI) emissions(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	id, err := taskPathID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r, "limit", "continue"); err != nil {
		writeAPIError(w, err)
		return
	}
	// 任务行必须先在本命名空间可见（子资源也是命名空间资源；跨 ns 一律 404）。
	task, err := a.d.DB.GetTask(r.Context(), ns, id)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	limit, err := pageLimit(r, pageLimitClamp)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	rows, err := a.d.DB.ListEmits(r.Context(), task.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	binding := emissionCursorBinding(ns, task.ID)
	afterID, afterAt, err := decodeCursor(r.URL.Query().Get("continue"), binding)
	if err != nil {
		// 坏令牌 / 别的任务（或别的 ns）的令牌：400，不做「尽力解释」（会读越权记录）。
		writeAPIError(w, err)
		return
	}

	// store 给的是 (created_at, id) 升序；翻成「最新在前」后按 same-key 语义跳过游标之前的行。
	page := make([]*store.EmitRecord, 0, limit+1)
	for i := len(rows) - 1; i >= 0 && len(page) < limit+1; i-- {
		rec := rows[i]
		if afterID != "" && !taskEmitOlderThan(rec, afterAt, afterID) {
			continue
		}
		page = append(page, rec)
	}
	more := len(page) > limit
	if more {
		page = page[:limit]
	}
	items := make([]taskEmissionItem, 0, len(page))
	for _, rec := range page {
		items = append(items, taskEmissionItemOf(rec))
	}
	meta := listMeta{}
	if more && len(page) > 0 {
		last := page[len(page)-1]
		meta.Continue = encodeCursor(binding, last.ID, last.CreatedAt)
	}
	writeJSON(w, http.StatusOK, taskEmissionsList{Metadata: meta, Items: items})
}

// taskEmitOlderThan 报告 rec 是否严格旧于游标位置（与 store 的 (created_at, id) 序一致）。
func taskEmitOlderThan(rec *store.EmitRecord, at int64, id string) bool {
	if rec.CreatedAt != at {
		return rec.CreatedAt < at
	}
	return rec.ID < id
}

// ---------- GET …/events ----------

// events 是命名空间内的事件流（资源列表，只读）。
//
// source / origin 过滤规则**不在 handler 里重写**（store.ListEventsWithOrigin 已经收口）：
// 按 trace 含剪枝留痕；事件流（无 trace、无 source）不含剪枝（source='route'）与试跑
// （origin='test'：人工动作不该冒充外部输入）；显式给 source/origin 只听调用方。
func (a *taskAPI) events(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r, "limit", "traceId", "trace", "source", "origin", "category", "kind", "range", "since", "until", "from", "to", "status"); err != nil {
		writeAPIError(w, err)
		return
	}
	limit, err := pageLimit(r, pageLimitClamp)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	ef, err := parseEventQueryFilter(r, taskNowSeconds(a.d), true)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	rows, err := a.d.DB.ListEventsFiltered(r.Context(), ns, ef.Filter, limit)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	items := make([]apiEnvelope, 0, len(rows))
	sums, err := a.d.DB.SummarizeTraces(r.Context(), ns, taskEventTraceIDs(rows))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	for _, e := range rows {
		// metadata.namespace 是**对象自身**的命名空间（§3.2）：逐条解析，不拿路径/查询的
		// ns 去覆盖它（`*` 汇总时那是唯一能归属每条事件的信息）。
		items = append(items, eventEnvelope(e, a.d.namespaceDisplay(r.Context(), e.NamespaceID),
			sums[e.TraceID], eventWantsRepresentativePrune(ef.Filter), nil))
	}
	writeList(w, http.StatusOK, "EventList", listMeta{}, items)
}

// ---------- GET …/traces/{traceId} ----------

// trace 返回一条 trace 的全景（§7.7：{events[], tasks[], pruned[], relatedTraces[], deletedCapabilities[]}）。
//
// 五份事实各自的真相来源：
//   - events：store.ListEvents（带 traceId 时**含**剪枝行，过滤规则在 store 层）；
//   - tasks：store.ListTasksByTrace（建行顺序，时间线按它走）；
//   - pruned：events 里 source='route' 的那些行（中枢自己的剪枝观察），原样给事件信封；
//   - relatedTraces：store.RelatedRerunTraces——#880 之前每次重跑都新开 trace，历史行不迁移，
//     这里只把散了的老 trace 指出来。
//   - deletedCapabilities：store.ListDeletedCapabilitiesByIDs——#845 之前这条读法丢名字。
//
// 两个信号都空 = 这条 trace 在本命名空间不存在 → 404（不区分「没事件」与「不存在」：
// trace_id 只由事件/任务产生，两者都没有就是没有）。
func (a *taskAPI) trace(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	traceID := strings.TrimSpace(r.PathValue("traceId"))
	if traceID == "" {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "traceId is required"))
		return
	}
	_, perr := a.d.DB.GetEventByTrace(r.Context(), ns, traceID)
	if perr != nil && !errors.Is(perr, store.ErrNotFound) {
		writeAPIError(w, perr)
		return
	}
	tasks, err := a.d.DB.ListTasksByTrace(r.Context(), ns, traceID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if errors.Is(perr, store.ErrNotFound) && len(tasks) == 0 {
		writeAPIError(w, errStatus(http.StatusNotFound, reasonNotFound, "trace not found"))
		return
	}
	rows, err := a.d.DB.ListEvents(r.Context(), ns, traceID, "", pageLimitCap)
	if err != nil {
		writeAPIError(w, err)
		return
	}

	related, rerr := a.d.DB.RelatedRerunTraces(r.Context(), ns, traceID)
	if rerr != nil {
		writeAPIError(w, rerr)
		return
	}
	view := taskTraceView{
		Events:              make([]apiEnvelope, 0, len(rows)),
		Tasks:               make([]apiEnvelope, 0, len(tasks)),
		Pruned:              make([]apiEnvelope, 0, len(rows)),
		RelatedTraces:       related,
		DeletedCapabilities: make([]deletedCapabilityDoc, 0, len(tasks)),
	}
	gone, err := a.traceDeletedCapabilities(r.Context(), ns, tasks)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	view.DeletedCapabilities = gone
	failedTasks := 0
	for _, t := range tasks {
		if t.Phase == store.TaskFailed {
			failedTasks++
		}
	}
	summary := store.TraceSummary{Tasks: len(tasks), Failed: failedTasks, RouteEvents: make([]*store.Event, 0, len(rows))}
	for _, e := range rows {
		if e.Source == store.EventPruneSource {
			summary.RouteEvents = append(summary.RouteEvents, e)
		}
	}
	indexes, xerr := a.taskAttemptIndexes(r.Context(), ns, tasks)
	if xerr != nil {
		writeAPIError(w, xerr)
		return
	}
	now := taskNowSeconds(a.d)
	traceOutcome := outcomeForTrace(tasks, rows, a.d.namespaceDisplay(r.Context(), ns), traceID, indexes, now)
	for _, e := range rows {
		var outcome *taskOutcomeDoc
		if strings.TrimSpace(e.TraceID) != "" {
			outcome = &traceOutcome
		}
		env := eventEnvelope(e, a.d.namespaceDisplay(r.Context(), e.NamespaceID), summary, false, outcome)
		view.Events = append(view.Events, env)
		// pruned[] 只收**纯剪枝**：失败事实行与 auto_resumed（真的建了任务）都不算。
		if eventIsPruneFact(e) {
			view.Pruned = append(view.Pruned, env)
		}
	}
	for _, t := range tasks {
		view.Tasks = append(view.Tasks, taskEnvelope(t, a.d.namespaceDisplay(r.Context(), ns), nil,
			taskAttemptIndexOf(indexes, t.ID), now))
	}
	writeJSON(w, http.StatusOK, view)
}

func (a *taskAPI) taskOutcome(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	id, err := taskPathID(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	task, err := a.d.DB.GetTask(r.Context(), ns, id)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	indexes, xerr := a.taskAttemptIndexes(r.Context(), ns, []*store.Task{task})
	if xerr != nil {
		writeAPIError(w, xerr)
		return
	}
	doc := outcomeForTask(task, a.d.namespaceDisplay(r.Context(), ns), taskAttemptIndexOf(indexes, task.ID), taskNowSeconds(a.d))
	writeJSON(w, http.StatusOK, doc)
}

func (a *taskAPI) traceOutcome(w http.ResponseWriter, r *http.Request) {
	ns, err := a.d.authorizePathNamespace(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	traceID := strings.TrimSpace(r.PathValue("traceId"))
	if traceID == "" {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonBadRequest, "traceId is required"))
		return
	}
	_, perr := a.d.DB.GetEventByTrace(r.Context(), ns, traceID)
	if perr != nil && !errors.Is(perr, store.ErrNotFound) {
		writeAPIError(w, perr)
		return
	}
	tasks, err := a.d.DB.ListTasksByTrace(r.Context(), ns, traceID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if errors.Is(perr, store.ErrNotFound) && len(tasks) == 0 {
		writeAPIError(w, errStatus(http.StatusNotFound, reasonNotFound, "trace not found"))
		return
	}
	rows, err := a.d.DB.ListEvents(r.Context(), ns, traceID, "", pageLimitCap)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	indexes, xerr := a.taskAttemptIndexes(r.Context(), ns, tasks)
	if xerr != nil {
		writeAPIError(w, xerr)
		return
	}
	doc := outcomeForTrace(tasks, rows, a.d.namespaceDisplay(r.Context(), ns), traceID, indexes, taskNowSeconds(a.d))
	writeJSON(w, http.StatusOK, doc)
}

func (a *taskAPI) traceDeletedCapabilities(ctx context.Context, namespaceID string, tasks []*store.Task) ([]deletedCapabilityDoc, error) {
	out := make([]deletedCapabilityDoc, 0, len(tasks))
	ids := make([]string, 0, len(tasks))
	seen := make(map[string]struct{}, len(tasks))
	for _, t := range tasks {
		if t == nil || t.CapabilityID == "" {
			continue
		}
		if _, ok := seen[t.CapabilityID]; ok {
			continue
		}
		seen[t.CapabilityID] = struct{}{}
		ids = append(ids, t.CapabilityID)
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := a.d.DB.ListDeletedCapabilitiesByIDs(ctx, namespaceID, ids)
	if err != nil {
		return nil, err
	}
	for _, c := range rows {
		out = append(out, deletedCapabilityDoc{Name: c.Name, Version: c.Version, DisplayName: c.DisplayName})
	}
	// 稳定序（name, version）：IN 查询的行序不承诺，前端与快照测试都不该依赖它。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Version < out[j].Version
	})
	return out, nil
}

// ---------- GET /v1/console/events ----------

// consoleEvents 是控制台事件流：`?namespace=NAME`（或 `*` 跨 ns 汇总）+ limit + 不透明 continue。
//
// 分页是 **keyset**（不是 OFFSET）：后续页走 store.ListEventsBefore，同一个
// (created_at, id) 游标下每页窗口互不重叠——事件同秒批量落库是常态，只按时间比较
// 会在页边界丢行或重复行。
//
// cursor 绑 ns + 筛选条件（source / traceId）：拿另一个 ns 的 cursor 读越权记录必须 400，
// 而不是被当成「第一页」静默回退（那会让翻页莫名跳回最新）。
func (a *taskAPI) consoleEvents(w http.ResponseWriter, r *http.Request) {
	nsIDs, allScopes, err := a.d.authorizedNamespaceIDs(r.Context(), r.URL.Query().Get("namespace"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := rejectUnknownQuery(r, "namespace", "source", "traceId", "origin", "limit", "continue", "category", "kind", "range", "since", "until", "from", "to", "status"); err != nil {
		writeAPIError(w, err)
		return
	}
	q := r.URL.Query()
	limit, err := pageLimit(r, pageLimitClamp)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	ef, err := parseEventQueryFilter(r, taskNowSeconds(a.d), false)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	ns := store.AllNamespaces
	if !allScopes {
		ns = nsIDs[0]
	}
	// 游标绑 ns + 筛选条件：**origin 也是条件**（只看试跑与看全部是两种窗口，
	// 拿另一组筛选的游标来翻页会直接跳过一半行且无从发现）。
	binding := eventCursorBinding(ns, ef.Filter.Source, ef.Filter.TraceID)
	binding = appendEventCursorBinding(binding, ef)
	binding, beforeID, beforeAt, err := decodeEventCursor(q.Get("continue"), binding, &ef)
	if err != nil {
		writeAPIError(w, err)
		return
	}

	// 「多看一行」：多取一行只用于**判定**还有没有更旧的行，不发给客户端。
	// 但它必须 <= 500（store 对 > 500 是折回 50，取不到多出来的那行），因此 500 时退化。
	fetch := limit
	if fetch < pageLimitCap {
		fetch++
	}

	var rows []*store.Event
	if beforeID != "" {
		rows, err = a.d.DB.ListEventsBeforeFilteredInNamespaces(r.Context(), nsIDs, ef.Filter, beforeAt, beforeID, fetch)
	} else {
		rows, err = a.d.DB.ListEventsFilteredInNamespaces(r.Context(), nsIDs, ef.Filter, fetch)
	}
	if err != nil {
		writeAPIError(w, err)
		return
	}
	merged := rows
	more := len(merged) > limit
	if !more && limit >= pageLimitCap {
		more = len(merged) >= limit
	}
	if len(merged) > limit {
		merged = merged[:limit]
	}
	meta := listMeta{}
	if more && len(merged) > 0 {
		last := merged[len(merged)-1]
		meta.Continue = encodeCursor(binding, last.ID, last.CreatedAt)
	}
	nsDisplay := a.d.namespaceDisplay(r.Context(), ns)
	summaries, err := a.d.DB.SummarizeTracesInNamespaces(r.Context(), nsIDs, taskEventTraceIDs(merged))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sums := make(map[eventTraceKey]store.TraceSummary, len(merged))
	for nsID, perTraces := range summaries {
		for traceID, sum := range perTraces {
			sums[eventTraceKey{namespaceID: nsID, traceID: traceID}] = sum
		}
	}
	items := make([]apiEnvelope, 0, len(merged))
	for _, e := range merged {
		// 逐条回显事件**自己**的命名空间（§3.2）：`*` 汇总下如果每行都写 "*"，
		// 客户端就无法把事件归属回命名空间——而这正是跨 ns 视图唯一多出来的信息。
		// 单 ns 视图下 namespaceDisplay(e.NamespaceID) == nsDisplay（已被 display 缓存）。
		display := nsDisplay
		if allScopes {
			display = a.d.namespaceDisplay(r.Context(), e.NamespaceID)
		}
		items = append(items, eventEnvelope(e, display,
			sums[eventTraceKey{namespaceID: e.NamespaceID, traceID: e.TraceID}],
			eventWantsRepresentativePrune(ef.Filter), nil))
	}
	writeList(w, http.StatusOK, "EventList", meta, items)
}

// eventWantsRepresentativePrune：只在响应里看不到观察行时才给投递行「代表剪枝」。
// 代表值是列表端点为「一条都没派发」的行补的原因（事件流会过滤掉 source=route）；
// 按 trace / category=all / category=route 查时观察行就在同一份响应里，再给代表 =
// 同一份事实投影两遍（按行计数会翻倍）。
func eventWantsRepresentativePrune(filter store.EventFilter) bool {
	if filter.Source != "" && filter.Source != store.EventPruneSource {
		return true
	}
	if filter.Origin == store.EventOriginTest {
		return true
	}
	if filter.Source == store.EventPruneSource {
		return filter.Category != "" && filter.Category != store.EventCategoryAll && filter.Category != store.EventCategoryRoute
	}
	switch filter.Category {
	case store.EventCategoryAll, store.EventCategoryRoute:
		return false
	case store.EventCategorySource, store.EventCategoryTest:
		return true
	default:
		return filter.TraceID == "" && filter.Origin == ""
	}
}

type eventTraceKey struct {
	namespaceID string
	traceID     string
}

func taskEventTraceIDs(rows []*store.Event) []string {
	ids := make([]string, 0, len(rows))
	for _, e := range rows {
		if e != nil {
			ids = append(ids, e.TraceID)
		}
	}
	return ids
}

// ---------- wire 形状：Task（§7.6）----------

// taskSpecDoc 是 Task.spec（系统写、不可变；客户端不能创建 / 修改）。
//
// sequence / sourceRef **不在**这里：tasks 表没有这两个事实（谁触发的在 events 上）。
// 拿不到就省略，不给 null 占位——null 会让人以为「这条任务确实没有来源」。
type taskSpecDoc struct {
	TraceUID     string             `json:"traceUID"`
	ParentRef    *taskRefDoc        `json:"parentRef"`
	ParentTaskID *string            `json:"parentTaskId"`
	RerunOf      *string            `json:"rerunOf"`
	Capability   *taskCapabilityRef `json:"capability"`
	Params       json.RawMessage    `json:"params"`
}

// taskRefDoc 是父子引用（只给真实存在的 name；kind 恒 Task）。
type taskRefDoc struct {
	Kind string `json:"kind,omitempty"`
	Name string `json:"name"`
}

// taskCapabilityRef 是任务钉住的能力身份。
//
// version / digest **只在有真实事实时出现**（S1/E1）：未解析派发失败的任务没有解析出
// 能力行，就不该公开 version 0，更不该造一个 digest。
type taskCapabilityRef struct {
	Name    string `json:"name"`
	Version *int   `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
}

// taskStatusDoc 是 Task.status（全部从 tasks 行派生，S2）。
//
// configRevision / namespaceVarsRevision 是**配置生效版本**（字符串，按 §7.6），
// 与 metadata.resourceVersion（写并发令牌）是两件事，不能混用——而 Task 没有后者。
type taskStatusDoc struct {
	Phase         string  `json:"phase"`
	WaitingReason *string `json:"waitingReason"`
	NextAttemptAt *string `json:"nextAttemptAt"`
	NodeName      *string `json:"nodeName"`
	Attempt       int     `json:"attempt"`
	AttemptIndex  int     `json:"attemptIndex"`
	MaxAttempts   int     `json:"maxAttempts"`

	Idempotent bool `json:"idempotent"`

	LeaseExpiresAt        *string             `json:"leaseExpiresAt"`
	AssignmentExpiresAt   *string             `json:"assignmentExpiresAt"`
	StartedAt             *string             `json:"startedAt"`
	FinishedAt            *string             `json:"finishedAt"`
	CancelRequestedAt     *string             `json:"cancelRequestedAt"`
	CancelReason          *string             `json:"cancelReason"`
	StopIntent            *string             `json:"stopIntent"`
	DispatchStaleRejects  int                 `json:"dispatchStaleRejects"`
	Attempts              *[]taskAttemptDoc   `json:"attempts,omitempty"`
	ConfigRevision        string              `json:"configRevision"`
	NamespaceVarsRevision string              `json:"namespaceVarsRevision"`
	Result                taskResultDoc       `json:"result"`
	EnvDiagnostics        []taskEnvDiagnostic `json:"envDiagnostics,omitempty"`
	Outcome               *taskOutcomeDoc     `json:"outcome,omitempty"`
}

type taskAttemptDoc struct {
	Attempt       int     `json:"attempt"`
	NodeName      string  `json:"nodeName"`
	Slot          int     `json:"slot"`
	Phase         string  `json:"phase"`
	ExitCode      *int    `json:"exitCode"`
	Error         *string `json:"error"`
	StartedAt     *string `json:"startedAt"`
	FinishedAt    *string `json:"finishedAt"`
	ReapedAt      *string `json:"reapedAt"`
	ReclaimReason *string `json:"reclaimReason"`
	DurationSec   *int    `json:"durationSec"`
}

// taskEnvDiagnostic 是 C11 的只诊断投影：只有名字 + 来源层，没有解析后的值。
type taskEnvDiagnostic struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// taskResultDoc 是 Task.status.result。artifacts 恒 `[]`（不是 null）。
type taskResultDoc struct {
	Summary   string                  `json:"summary"`
	Artifacts []protocol.TaskArtifact `json:"artifacts"`
	Error     *taskResultErrorDoc     `json:"error"`
}

// taskResultErrorDoc 是失败/放弃的机器码 + 人话（reason 来自封闭集合）。
type taskResultErrorDoc struct {
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

func (a *taskAPI) taskAttemptIndexes(ctx context.Context, ns string, tasks []*store.Task) (map[string]int, error) {
	ids := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if t != nil {
			ids = append(ids, t.ID)
		}
	}
	return a.d.DB.RerunAttemptIndexes(ctx, ns, ids)
}

// attemptIndexAfterWrite 取一条已写入库的任务的链上序号；查询失败只能降级成 1（记 WARN），
// 不能报 500——写已提交，rerun 没有幂等键也不判重，客户端重试就多一条重跑任务（#880 review）。
func (a *taskAPI) attemptIndexAfterWrite(ctx context.Context, ns string, t *store.Task) int {
	indexes, err := a.taskAttemptIndexes(ctx, ns, []*store.Task{t})
	if err != nil {
		a.d.logger().Warn("task attempt index unavailable after commit",
			"event", "task.attempt_index.failed",
			"namespace", ns, "task_id", t.ID, "error", err.Error())
		return 1
	}
	return taskAttemptIndexOf(indexes, t.ID)
}

func taskAttemptIndexOf(indexes map[string]int, id string) int {
	if n := indexes[id]; n > 0 {
		return n
	}
	return 1
}

// taskEnvelope 组装 Task 信封（attempts 为 nil = 本次没加载 → 省略 status.attempts；给了就是 []）。
func taskEnvelope(t *store.Task, nsDisplay string, attempts []*store.TaskAttempt, attemptIndex int, now int64) apiEnvelope {
	if t == nil {
		return newEnvelope("Task", objectMeta{}, nil, nil)
	}
	if nsDisplay == "" {
		nsDisplay = t.NamespaceID
	}
	meta := objectMeta{
		Name:      t.ID,
		Namespace: nsDisplay,
		UID:       t.ID,
		// 刻意不给 ResourceVersion：tasks 没有 resource_version 列、Task 无 CAS。
		CreationTimestamp: timefmt.UnixOrEmpty(t.CreatedAt),
	}
	status := taskStatusOf(t, attemptIndex)
	if attempts != nil {
		docs := taskAttemptsOf(attempts)
		status.Attempts = &docs
	}
	outcome := outcomeForTask(t, nsDisplay, attemptIndex, now)
	status.Outcome = &outcome
	return newEnvelope("Task", meta, taskSpecOf(t), status)
}

func taskAttemptsOf(rows []*store.TaskAttempt) []taskAttemptDoc {
	out := make([]taskAttemptDoc, 0, len(rows))
	for _, a := range rows {
		if a == nil {
			continue
		}
		var duration *int
		if a.StartedAt != nil && a.FinishedAt != nil && *a.FinishedAt >= *a.StartedAt {
			sec := int(*a.FinishedAt - *a.StartedAt)
			duration = &sec
		}
		out = append(out, taskAttemptDoc{
			Attempt:       a.Attempt,
			NodeName:      a.NodeName,
			Slot:          a.Slot,
			Phase:         a.Phase,
			ExitCode:      a.ExitCode,
			Error:         taskOptionalString(a.Error),
			StartedAt:     taskTimestampPtr(a.StartedAt),
			FinishedAt:    taskTimestampPtr(a.FinishedAt),
			ReapedAt:      taskTimestampPtr(a.ReapedAt),
			ReclaimReason: taskOptionalString(a.ReclaimReason),
			DurationSec:   duration,
		})
	}
	return out
}

func taskSpecOf(t *store.Task) taskSpecDoc {
	params := t.Params
	if len(bytes.TrimSpace(params)) == 0 {
		params = json.RawMessage("{}")
	}
	doc := taskSpecDoc{TraceUID: t.TraceID, Params: params}
	if t.RerunOf != "" {
		rerunOf := t.RerunOf
		doc.RerunOf = &rerunOf
	}
	if t.ParentTaskID != nil && *t.ParentTaskID != "" {
		parent := *t.ParentTaskID
		doc.ParentTaskID = &parent
		doc.ParentRef = &taskRefDoc{Kind: "Task", Name: parent}
	}
	// capability_id 为空 = 未解析派发失败（唯一允许没有能力行的形状）。
	//
	// 但 **name 必须保留**：S1/E1 要求失败 Task 保「真实请求 basename」，否则控制台与
	// CLI 只能看到一条「不知道想调什么」的失败任务。version / digest 才是没有事实的
	// 部分——未声明版本时省略（不公开哨兵 0），没有解析出 digest 时省略字符串。
	ref := &taskCapabilityRef{Name: t.Capability}
	if t.CapabilityID != "" {
		ref.Digest = t.Digest
		if t.Version > 0 {
			version := t.Version
			ref.Version = &version
		}
	} else if t.Version > 0 {
		// 请求显式声明了正版本（但未解析出能力行）：保留声明值，不造 digest。
		version := t.Version
		ref.Version = &version
	}
	if ref.Name != "" {
		doc.Capability = ref
	}
	return doc
}

func taskStatusOf(t *store.Task, attemptIndex int) taskStatusDoc {
	artifacts := t.Artifacts
	if artifacts == nil {
		artifacts = []protocol.TaskArtifact{}
	}
	status := taskStatusDoc{
		Phase:                 t.Phase,
		Idempotent:            t.Idempotent,
		WaitingReason:         taskOptionalString(t.WaitingReason),
		NextAttemptAt:         taskTimestampPtr(t.NextAttemptAt),
		NodeName:              taskOptionalString(t.NodeName),
		Attempt:               t.Attempt,
		AttemptIndex:          attemptIndex,
		MaxAttempts:           t.MaxAttempts,
		LeaseExpiresAt:        taskTimestampPtr(t.LeaseUntil),
		AssignmentExpiresAt:   taskTimestampPtr(t.AssignmentExpiresAt),
		StartedAt:             taskTimestampPtr(t.StartedAt),
		FinishedAt:            taskTimestampPtr(t.FinishedAt),
		CancelRequestedAt:     taskTimestampPtr(t.CancelRequestedAt),
		CancelReason:          taskOptionalString(t.CancelReason),
		StopIntent:            taskOptionalString(t.StopIntent),
		DispatchStaleRejects:  t.DispatchStaleRejects,
		ConfigRevision:        strconv.FormatInt(t.ConfigRevision, 10),
		NamespaceVarsRevision: strconv.FormatInt(t.NamespaceVarsRevision, 10),
		Result: taskResultDoc{
			Summary:   t.Summary,
			Artifacts: artifacts,
			Error:     taskResultErrorOf(t),
		},
	}
	return status
}

// taskResultErrorOf 投影 status.result.error（没有原因事实时给 null，不编造 code）。
//
// 取值顺序：
//  1. 有 result 事实（result_json）→ 它的 Reason（封闭码）与 Error/Summary（人话）；
//  2. 没有 result 事实、但 error 列本身就是封闭码（未解析派发失败的 error 列就是原因码）
//     → 用它当 reason；
//  3. 其它终态行：error 列是**人话**（例如脚本输出），只当 message，不冒充 reason。
func taskResultErrorOf(t *store.Task) *taskResultErrorDoc {
	reason, message := taskResultReasonMessage(t)
	if reason == "" && message == "" {
		return nil
	}
	if reason == message {
		// 同一份事实不要重复两遍（例如 error 列既是原因码又是唯一说明）。
		message = ""
	}
	return &taskResultErrorDoc{Reason: reason, Message: message}
}

// taskResultReasonMessage 从任务行取 (reason, message)。
func taskResultReasonMessage(t *store.Task) (string, string) {
	if len(bytes.TrimSpace(t.ResultJSON)) > 0 {
		var res store.TaskResult
		if err := json.Unmarshal(t.ResultJSON, &res); err == nil {
			reason := strings.TrimSpace(res.Reason)
			message := strings.TrimSpace(res.Error)
			if message == "" {
				message = strings.TrimSpace(res.Summary)
			}
			if reason != "" || message != "" {
				return reason, message
			}
		}
	}
	errText := strings.TrimSpace(t.Error)
	if taskResultReasonCode(errText) {
		return errText, ""
	}
	if errText != "" && store.IsTerminalPhase(t.Phase) && t.Phase != store.TaskSucceeded {
		return "", errText
	}
	return "", ""
}

// taskResultReasonCode 判断 error 列里的字面是不是机器码（闭集见 protocol.IsTaskFailureReason）。
func taskResultReasonCode(s string) bool {
	return protocol.IsTaskFailureReason(s)
}

// ---------- wire 形状：Event（§7.7）----------

// eventSpecDoc 是 Event.spec（只读、不可变）。
//
// `type`（Normal/Warning 严重度）与 `signature`（HMAC 验证结论）**刻意省略**：
// events 表没有这两列事实，编一个默认值等于把「没验证」说成「已验证」。
//
// 失败事实行的 reason 省略（见 eventIsFailureFact）：store 统一写 'Pruned'，照抄会报成「剪枝」。
type eventSpecDoc struct {
	Reason         string         `json:"reason,omitempty"`
	EventType      string         `json:"eventType"`
	InvolvedObject eventObjectRef `json:"involvedObject"`
	TraceUID       string         `json:"traceUID"`
	// Origin 是事件的来源类别（`source` 外部投递 / `test` 人工试跑）。它让前端把
	// 「手动试跑」标出来，而不是把一次人工动作当成外部输入——统计口径在 store 已经
	// 排除 origin='test'，但事件流里那一行仍然要能被认出来。
	Origin              string          `json:"origin"`
	DeliveryID          *string         `json:"deliveryId"`
	ReplayedFromEventID *string         `json:"replayedFromEventId"`
	Payload             json.RawMessage `json:"payload"`
}

// eventObjectRef 是 involvedObject（来源只存名字，没有 UID 就不给）。
type eventObjectRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// eventStatusDoc 是 Event.status：行级剪枝事实 + trace 级派发结果（#638）。
type eventStatusDoc struct {
	Dispatched  int             `json:"dispatched"`
	FailedCount int             `json:"failedCount"`
	Pruned      *pruneFactDoc   `json:"pruned"`
	PrunedCount int             `json:"prunedCount"`
	Outcome     *taskOutcomeDoc `json:"outcome,omitempty"`
}

// pruneFactDoc 是剪枝观察的形状（reason 来自封闭集合 + 人话 detail）。
type pruneFactDoc struct {
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// eventEnvelope 组装 Event 信封（sum = 该 trace 的派发聚合，零值 = 只看本行）。
func eventEnvelope(e *store.Event, nsDisplay string, sum store.TraceSummary, representative bool, outcome *taskOutcomeDoc) apiEnvelope {
	if e == nil {
		return newEnvelope("Event", objectMeta{}, nil, nil)
	}
	if nsDisplay == "" {
		nsDisplay = e.NamespaceID
	}
	meta := objectMeta{
		Name:              e.ID,
		Namespace:         nsDisplay,
		UID:               e.ID,
		CreationTimestamp: timefmt.UnixOrEmpty(e.CreatedAt),
	}
	payload := e.Payload
	if len(bytes.TrimSpace(payload)) == 0 {
		payload = json.RawMessage("{}")
	}
	reason := e.Reason
	if e.Source == store.EventPruneSource && !eventIsPruneFact(e) {
		// 非剪枝观察行的 reason 固定是 'Pruned'（insertPruneFactEventOn 同边写）：照抄会报成剪枝。
		reason = ""
	}
	var replayedFrom *string
	if e.ReplayedFrom != "" {
		id := e.ReplayedFrom
		replayedFrom = &id
	}
	return newEnvelope("Event", meta, eventSpecDoc{
		Reason:              reason,
		EventType:           e.Type,
		InvolvedObject:      eventObjectRef{Kind: "Source", Name: e.Source},
		TraceUID:            e.TraceID,
		Origin:              eventOriginOf(e),
		DeliveryID:          e.DeliveryID,
		ReplayedFromEventID: replayedFrom,
		Payload:             payload,
	}, eventStatusOf(e, sum, representative, outcome))
}

func eventStatusOf(e *store.Event, sum store.TraceSummary, representative bool, outcome *taskOutcomeDoc) eventStatusDoc {
	st := eventStatusDoc{Dispatched: sum.Tasks, FailedCount: sum.Failed, Outcome: outcome}
	for _, row := range sum.RouteEvents {
		if fact := eventPruneFactOf(row); fact != nil {
			st.PrunedCount++
			if representative && st.Pruned == nil {
				st.Pruned = fact
			}
		}
	}
	if e != nil && e.Source == store.EventPruneSource {
		st.Pruned = eventPruneFactOf(e)
		if st.Pruned != nil && st.PrunedCount == 0 {
			st.PrunedCount = 1
		}
	}
	return st
}

// eventOriginOf 取事件的来源类别（`source` 外部投递 / `test` 人工试跑）。
//
// 空值归一到 `source`：库里 `origin` 列有 `DEFAULT 'source'` + CHECK，空串只可能来自
// 写 SQL 的旧夹具；wire 上是封闭枚举，回一个空串等于让客户端多一条无效分支。
func eventOriginOf(e *store.Event) string {
	if e != nil && store.IsEventOrigin(e.Origin) {
		return e.Origin
	}
	return store.EventOriginSource
}

// router_failed 不在其中：#522 起它就在 pruned[] 里，本 PR 不改这条对外语义。
func eventIsFailureFact(e *store.Event) bool {
	if e == nil || e.Source != store.EventPruneSource {
		return false
	}
	switch e.Type {
	case protocol.ReasonDownstreamMissing, protocol.ReasonTaskFailed:
		return true
	}
	return false
}

// eventPruneFactOf 从剪枝留痕行取观察原因（非剪枝行 → nil）。
//
// 剪枝行的 type 就是原因码（store 保证是封闭集合），payload 里另有一份 reason + detail
// （+ capability/taskId 等诊断），这里只用 reason/detail：其它字段属于内部链路身份。
// 失败事实行与 auto_resumed 都不是剪枝 → status.pruned 必须是 null。
func eventPruneFactOf(e *store.Event) *pruneFactDoc {
	if !eventIsPruneFact(e) {
		return nil
	}
	var payload struct {
		Reason string `json:"reason"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		slog.Warn("event payload decode failed",
			"event", "server.event.payload_decode_failed",
			"event_id", e.ID,
			"type", e.Type,
			"error", err.Error())
	}
	reason := strings.TrimSpace(payload.Reason)
	if reason == "" {
		reason = e.Type
	}
	return &pruneFactDoc{Reason: reason, Detail: payload.Detail}
}

// eventIsPruneFact 报告 route 观察行是不是「收到了但没派发」的剪枝；auto_resumed 不是（#862）。
func eventIsPruneFact(e *store.Event) bool {
	if e == nil || e.Source != store.EventPruneSource || eventIsFailureFact(e) {
		return false
	}
	return e.Type != protocol.ReasonAutoResumed
}

// ---------- wire 形状：logs / emissions / trace（例外文档）----------

// taskLogsDoc 是 logs 子资源响应（§7.6）。lines 恒 `[]`，attempt 是**真实读到**的 attempt。
type taskLogsDoc struct {
	TaskID     string             `json:"taskId"`
	Attempt    int                `json:"attempt"`
	Lines      []protocol.LogLine `json:"lines"`
	Truncated  bool               `json:"truncated"`
	Snapshot   bool               `json:"snapshot,omitempty"`
	SnapshotAt string             `json:"snapshotAt,omitempty"`
}

// taskEmissionsList 是 emissions 子资源响应（§7.6 例外文档：没有 apiVersion/kind）。
type taskEmissionsList struct {
	Metadata listMeta           `json:"metadata"`
	Items    []taskEmissionItem `json:"items"`
}

// taskEmissionItem 是**一次 emit 调用**的事实（不是端口 / 自动业务序号）。
//
// eventId 区分独立调用；显式 id（调用方给的幂等键）可重复请求但只留一条事实。
// taskId / pruned 是**可空事实**：剪枝回执的 taskId 就是真的 null（已接收、没派发）。
type taskEmissionItem struct {
	EventID string        `json:"eventId"`
	To      string        `json:"to"`
	Version *int          `json:"version,omitempty"`
	TaskID  *string       `json:"taskId"`
	ID      string        `json:"id,omitempty"`
	Pruned  *pruneFactDoc `json:"pruned"`
}

// taskEmissionItemOf 把落库行翻成 item。
//
// 解析失败时的退化是**保守**的：只能回退到行上确定的事实（toRef / emitId），
// eventId / version / taskId / pruned 保持缺省（省略或 null），不猜。
func taskEmissionItemOf(rec *store.EmitRecord) taskEmissionItem {
	item := taskEmissionItem{To: rec.ToRef}
	if rec.EmitID != nil {
		item.ID = *rec.EmitID
	}
	if len(bytes.TrimSpace(rec.Result)) > 0 {
		var res protocol.EmitResponse
		if err := json.Unmarshal(rec.Result, &res); err == nil {
			item.EventID = res.EventID
			if res.To != "" {
				item.To = res.To
			}
			if res.Version > 0 {
				version := res.Version
				item.Version = &version
			}
			item.TaskID = res.TaskID
			if res.Pruned != nil {
				item.Pruned = &pruneFactDoc{Reason: res.Pruned.Reason, Detail: res.Pruned.Detail}
			}
		}
	}
	return item
}

// taskTraceView 是一条 trace 的全景读模型（§7.7）：每份事实各自成数组，恒 `[]` 不为 null。
type taskTraceView struct {
	Events              []apiEnvelope          `json:"events"`
	Tasks               []apiEnvelope          `json:"tasks"`
	Pruned              []apiEnvelope          `json:"pruned"`
	RelatedTraces       []string               `json:"relatedTraces"`
	DeletedCapabilities []deletedCapabilityDoc `json:"deletedCapabilities"`
}

type deletedCapabilityDoc struct {
	Name        string `json:"name"`
	Version     int    `json:"version"`
	DisplayName string `json:"displayName,omitempty"`
}

func taskPathID(r *http.Request) (string, error) {
	id := strings.TrimSpace(r.PathValue("taskId"))
	if id == "" {
		return "", errStatus(http.StatusBadRequest, reasonBadRequest, "taskId is required")
	}
	return id, nil
}

const taskActionBodyLimit = 8 << 10

// taskActionReason 解析 cancel / abandon 的可选 body `{reason?}`（空 body = 用默认原因）。
func taskActionReason(r *http.Request, def string) (string, error) {
	raw, err := readJSONBody(r, taskActionBodyLimit)
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return def, nil
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", errStatus(http.StatusBadRequest, reasonBadRequest, "body must be a JSON object with an optional reason")
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		return def, nil
	}
	return reason, nil
}

// taskQueryInt 取整数 query 参数；缺省用 def，非整数 → 400（不静默落回默认值）。
func taskQueryInt(r *http.Request, name string, def int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def, errStatus(http.StatusBadRequest, reasonBadRequest,
			fmt.Sprintf("%s must be an integer", name))
	}
	return n, nil
}

// eventQueryFilter 是事件查询筛选的解析结果（含游标绑定需要的原始参数）。
// 空 origin 交给 store 的自动口径；非法值 → 400，不静默降级成「看全部」。
type eventQueryFilter struct {
	Filter          store.EventFilter
	RangeRaw        string
	SinceRaw        string
	UntilRaw        string
	Status          string
	OriginForBind   string
	CategoryForBind string
}

func parseEventQueryFilter(r *http.Request, nowSec int64, allowTraceAlias bool) (eventQueryFilter, error) {
	q := r.URL.Query()
	var out eventQueryFilter
	traceID := strings.TrimSpace(q.Get("traceId"))
	if traceID == "" && allowTraceAlias {
		traceID = strings.TrimSpace(q.Get("trace"))
	}
	out.Filter.TraceID = traceID
	out.Filter.Source = strings.TrimSpace(q.Get("source"))

	catRaw := strings.ToLower(strings.TrimSpace(q.Get("category")))
	if catRaw == "" {
		catRaw = strings.ToLower(strings.TrimSpace(q.Get("kind")))
	}
	originRaw := strings.ToLower(strings.TrimSpace(q.Get("origin")))
	if originRaw != "" && !store.IsEventOrigin(originRaw) {
		switch originRaw {
		case "all", "any":
			if catRaw == "" {
				catRaw = "all"
			}
			originRaw = ""
		case "route", "observation", "observations", "prune", "pruned":
			if catRaw == "" {
				catRaw = "route"
			}
			originRaw = ""
		case "external", "delivery", "external_delivery":
			if catRaw == "" {
				catRaw = "source"
			}
			originRaw = ""
		}
	}
	if originRaw != "" {
		if !store.IsEventOrigin(originRaw) {
			return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
				fmt.Sprintf("origin must be one of %s / %s, got %q",
					store.EventOriginSource, store.EventOriginTest, originRaw))
		}
		out.Filter.Origin = originRaw
		out.OriginForBind = originRaw
	}
	if catRaw != "" {
		switch catRaw {
		case "all", "any":
			catRaw = store.EventCategoryAll
		case "source", "external", "delivery", "external_delivery":
			catRaw = store.EventCategorySource
		case "test", "trial", "test_run":
			catRaw = store.EventCategoryTest
		case "route", "observation", "observations", "prune", "pruned":
			catRaw = store.EventCategoryRoute
		default:
			if !store.IsEventCategory(catRaw) {
				return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
					fmt.Sprintf("category must be one of %s / %s / %s / %s, got %q",
						store.EventCategoryAll, store.EventCategorySource, store.EventCategoryTest,
						store.EventCategoryRoute, catRaw))
			}
		}
		out.Filter.Category = catRaw
		out.CategoryForBind = catRaw
	}

	statusRaw := strings.ToLower(strings.TrimSpace(q.Get("status")))
	switch statusRaw {
	case "", "all":
	case "failed", "failure":
		out.Filter.FailedOnly = true
		out.Status = "failed"
	default:
		return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
			fmt.Sprintf("status must be one of all / failed, got %q", statusRaw))
	}

	rangeRaw := strings.ToLower(strings.TrimSpace(q.Get("range")))
	if rangeRaw != "" && rangeRaw != "all" {
		dur, ok := parseEventRangeDuration(rangeRaw)
		if !ok {
			return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
				fmt.Sprintf("range must be a positive duration like 1h / 24h / 7d or all, got %q", rangeRaw))
		}
		out.Filter.Since = nowSec - dur
		out.RangeRaw = rangeRaw
	}

	rawSince := strings.TrimSpace(q.Get("since"))
	if rawSince == "" {
		rawSince = strings.TrimSpace(q.Get("from"))
	}
	if rawSince != "" {
		at, perr := parseEventTimePoint(rawSince, nowSec, true)
		if perr != nil {
			return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
				fmt.Sprintf("since must be Unix seconds or RFC3339, got %q", rawSince))
		}
		if out.Filter.Since == 0 || at > out.Filter.Since {
			out.Filter.Since = at
		}
		out.SinceRaw = strings.ToLower(rawSince)
	}
	rawUntil := strings.TrimSpace(q.Get("until"))
	if rawUntil == "" {
		rawUntil = strings.TrimSpace(q.Get("to"))
	}
	if rawUntil != "" {
		at, perr := parseEventTimePoint(rawUntil, nowSec, false)
		if perr != nil {
			return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
				fmt.Sprintf("until must be Unix seconds or RFC3339, got %q", rawUntil))
		}
		out.Filter.Until = at
		out.UntilRaw = strings.ToLower(rawUntil)
	}
	if out.Filter.Since > 0 && out.Filter.Until > 0 && out.Filter.Until < out.Filter.Since {
		return out, errStatus(http.StatusBadRequest, reasonValueInvalid, "until must not be earlier than since")
	}
	return out, nil
}

type taskTimeWindow struct {
	Since    int64
	Until    int64
	RangeRaw string
	SinceRaw string
	UntilRaw string
}

func parseTaskTimeWindow(r *http.Request, nowSec int64) (taskTimeWindow, error) {
	q := r.URL.Query()
	var out taskTimeWindow
	rangeRaw := strings.ToLower(strings.TrimSpace(q.Get("range")))
	if rangeRaw != "" && rangeRaw != "all" {
		dur, ok := parseEventRangeDuration(rangeRaw)
		if !ok {
			return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
				fmt.Sprintf("range must be a positive duration like 1h / 24h / 7d or all, got %q", rangeRaw))
		}
		out.Since = nowSec - dur
		out.RangeRaw = rangeRaw
	}
	rawSince := strings.TrimSpace(q.Get("since"))
	if rawSince == "" {
		rawSince = strings.TrimSpace(q.Get("from"))
	}
	if rawSince != "" {
		at, perr := parseEventTimePoint(rawSince, nowSec, true)
		if perr != nil {
			return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
				fmt.Sprintf("since must be Unix seconds or RFC3339, got %q", rawSince))
		}
		if out.Since == 0 || at > out.Since {
			out.Since = at
		}
		out.SinceRaw = strings.ToLower(rawSince)
	}
	rawUntil := strings.TrimSpace(q.Get("until"))
	if rawUntil == "" {
		rawUntil = strings.TrimSpace(q.Get("to"))
	}
	if rawUntil != "" {
		at, perr := parseEventTimePoint(rawUntil, nowSec, false)
		if perr != nil {
			return out, errStatus(http.StatusBadRequest, reasonValueInvalid,
				fmt.Sprintf("until must be Unix seconds or RFC3339, got %q", rawUntil))
		}
		out.Until = at
		out.UntilRaw = strings.ToLower(rawUntil)
	}
	return out, nil
}

func taskListCursorBinding(ns, phase, traceID, nodeID, capability string) string {
	parts := []string{"tasks"}
	for _, v := range []string{ns, phase, traceID, nodeID, capability} {
		parts = append(parts, strconv.Itoa(len(v))+":"+v)
	}
	return strings.Join(parts, "|")
}

func appendTaskBindingField(binding, name, value string) string {
	return binding + "|" + name + "=" + strconv.Itoa(len(value)) + ":" + value
}

func taskListQueryBinding(binding string, w taskTimeWindow) string {
	if w.RangeRaw != "" {
		binding = appendTaskBindingField(binding, "range", w.RangeRaw)
	}
	if w.SinceRaw != "" {
		binding = appendTaskBindingField(binding, "since", w.SinceRaw)
	}
	if w.UntilRaw != "" {
		binding = appendTaskBindingField(binding, "until", w.UntilRaw)
	}
	return binding
}

func taskListCursorAbsBinding(binding string, since, until int64) string {
	return binding + "|sinceAbs=" + strconv.FormatInt(since, 10) + "|untilAbs=" + strconv.FormatInt(until, 10)
}

func decodeTaskListCursor(raw, stable string, since, until int64) (string, string, int64, int64, int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return taskListCursorAbsBinding(stable, since, until), "", 0, since, until, nil
	}
	env, err := decodeCursorRaw(raw)
	if err != nil {
		return "", "", 0, 0, 0, err
	}
	prefix := stable + "|sinceAbs="
	if !strings.HasPrefix(env.B, prefix) {
		return "", "", 0, 0, 0, errStatus(http.StatusBadRequest, reasonBadRequest, "continue token does not belong to this query")
	}
	rest := env.B[len(prefix):]
	const sep = "|untilAbs="
	idx := strings.Index(rest, sep)
	if idx < 0 {
		return "", "", 0, 0, 0, errStatus(http.StatusBadRequest, reasonBadRequest, "continue token is malformed")
	}
	sinceAbs, serr := strconv.ParseInt(rest[:idx], 10, 64)
	untilAbs, uerr := strconv.ParseInt(rest[idx+len(sep):], 10, 64)
	if serr != nil || uerr != nil || sinceAbs < 0 || untilAbs < 0 || (sinceAbs > 0 && untilAbs > 0 && untilAbs < sinceAbs) {
		return "", "", 0, 0, 0, errStatus(http.StatusBadRequest, reasonBadRequest, "continue token is malformed")
	}
	if env.I == "" || env.T <= 0 {
		return "", "", 0, 0, 0, errStatus(http.StatusBadRequest, reasonBadRequest, "continue token is malformed")
	}
	return env.B, env.I, env.T, sinceAbs, untilAbs, nil
}

func parseEventRangeDuration(raw string) (int64, bool) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" || raw == "0" {
		return 0, false
	}
	if strings.HasSuffix(raw, "d") {
		n, err := strconv.ParseInt(strings.TrimSuffix(raw, "d"), 10, 64)
		if err != nil || n <= 0 {
			return 0, false
		}
		return n * 86400, true
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	if d < time.Second {
		return 0, false
	}
	return int64(d / time.Second), true
}

func parseEventTimePoint(raw string, nowSec int64, allowRelative bool) (int64, error) {
	raw = strings.TrimSpace(raw)
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n <= 0 {
			return 0, fmt.Errorf("timestamp must be positive")
		}
		if n > 1000000000000 {
			n /= 1000
		}
		return n, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		if t.Unix() <= 0 {
			return 0, fmt.Errorf("timestamp must be positive")
		}
		return t.Unix(), nil
	}
	if allowRelative {
		if dur, ok := parseEventRangeDuration(raw); ok {
			return nowSec - dur, nil
		}
	}
	return 0, fmt.Errorf("invalid timestamp")
}

func appendEventCursorBinding(binding string, ef eventQueryFilter) string {
	if ef.OriginForBind != "" {
		binding += "|origin=" + ef.OriginForBind
	}
	if ef.CategoryForBind != "" {
		binding += "|category=" + ef.CategoryForBind
	}
	if ef.RangeRaw != "" {
		binding += "|range=" + ef.RangeRaw
	}
	if ef.SinceRaw != "" {
		binding += "|since=" + ef.SinceRaw
	}
	if ef.UntilRaw != "" {
		binding += "|until=" + ef.UntilRaw
	}
	if ef.Status != "" {
		binding += "|status=" + ef.Status
	}
	return binding
}

func eventCursorAbsBinding(binding string, ef eventQueryFilter) string {
	return binding + "|sinceAbs=" + strconv.FormatInt(ef.Filter.Since, 10) +
		"|untilAbs=" + strconv.FormatInt(ef.Filter.Until, 10)
}

func decodeEventCursor(raw, stable string, ef *eventQueryFilter) (string, string, int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return eventCursorAbsBinding(stable, *ef), "", 0, nil
	}
	env, err := decodeCursorRaw(raw)
	if err != nil {
		return "", "", 0, err
	}
	prefix := stable + "|sinceAbs="
	if !strings.HasPrefix(env.B, prefix) {
		return "", "", 0, errStatus(http.StatusBadRequest, reasonBadRequest, "continue token does not belong to this query")
	}
	rest := env.B[len(prefix):]
	const sep = "|untilAbs="
	idx := strings.Index(rest, sep)
	if idx < 0 {
		return "", "", 0, errStatus(http.StatusBadRequest, reasonBadRequest, "continue token is malformed")
	}
	since, serr := strconv.ParseInt(rest[:idx], 10, 64)
	until, uerr := strconv.ParseInt(rest[idx+len(sep):], 10, 64)
	if serr != nil || uerr != nil || since < 0 || until < 0 || (since > 0 && until > 0 && until < since) {
		return "", "", 0, errStatus(http.StatusBadRequest, reasonBadRequest, "continue token is malformed")
	}
	if env.I == "" || env.T <= 0 {
		return "", "", 0, errStatus(http.StatusBadRequest, reasonBadRequest, "continue token is malformed")
	}
	ef.Filter.Since = since
	ef.Filter.Until = until
	return env.B, env.I, env.T, nil
}

func taskQueryBool(r *http.Request, name string) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get(name))) {
	case "true", "1":
		return true
	}
	return false
}

// taskNowSeconds 返回 server 的可信「秒」时间。
//
// serverDeps.Now 是毫秒（D1），而 store 的时钟（store.Now / RequestCancel 的 now 参数）
// 是秒：两者混用会让取消意图的时间落在 5 万年后。
func taskNowSeconds(d *serverDeps) int64 {
	if now := d.now() / 1000; now > 0 {
		return now
	}
	return store.Now()
}

// taskTimestampPtr 是可空时间的投影（nil / <=0 → null）。
func taskTimestampPtr(sec *int64) *string {
	if sec == nil || *sec <= 0 {
		return nil
	}
	out := timefmt.Unix(*sec)
	return &out
}

// taskOptionalString 把空串翻成 null（「没有事实」与「空值」在 wire 上要分得开）。
func taskOptionalString(v string) *string {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}
