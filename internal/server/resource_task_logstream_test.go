package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

type sseFrame struct {
	Event string
	Data  map[string]any
}

func readSSE(t *testing.T, resp *http.Response, stop ...string) []sseFrame {
	t.Helper()
	want := map[string]bool{}
	for _, name := range stop {
		want[name] = true
	}
	frames := []sseFrame{}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	event := ""
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			event = ""
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		case strings.HasPrefix(line, "data: "):
			raw := strings.TrimPrefix(line, "data: ")
			frame := sseFrame{Event: event}
			if err := json.Unmarshal([]byte(raw), &frame.Data); err != nil {
				t.Fatalf("SSE data 不是 JSON: %v（%s）", err, raw)
			}
			frames = append(frames, frame)
			if want[event] {
				return frames
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("读 SSE 流: %v（已收到 %d 帧）", err, len(frames))
	}
	return frames
}

func sseLines(t *testing.T, frame sseFrame) []map[string]any {
	t.Helper()
	raw, ok := frame.Data["lines"].([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		line, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("lines 元素不是对象: %v", item)
		}
		out = append(out, line)
	}
	return out
}

func sseServer(t *testing.T, env *taskResEnv, path string) (*http.Response, func()) {
	t.Helper()
	srv := httptest.NewServer(env.mux)
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		srv.Close()
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp, func() {
		_ = resp.Body.Close()
		srv.Close()
	}
}

func replyLogsLoop(t *testing.T, env *logsNodeEnv, first, then func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame,
	after func()) <-chan error {
	return replyLogsLoopRecording(t, env, nil, first, then, after)
}

// replyLogsLoopRecording 是 replyLogsLoop 加上「把收到的 logs_request 留下来」：
// 协议级增量（Attempt/AfterSequence）只能靠它钉住（#810 review 6）。
func replyLogsLoopRecording(t *testing.T, env *logsNodeEnv, seen chan<- *protocol.LogsRequestFrame,
	first, then func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame,
	after func()) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		ctx := t.Context()
		build := first
		for {
			_, data, err := env.conn.Read(ctx)
			if err != nil {
				done <- nil
				return
			}
			frame, derr := protocol.Decode(data)
			if derr != nil {
				done <- derr
				return
			}
			req, ok := frame.(*protocol.LogsRequestFrame)
			if !ok {
				done <- nil
				return
			}
			if seen != nil {
				seen <- req
			}
			out, eerr := protocol.Encode(build(req))
			if eerr != nil {
				done <- eerr
				return
			}
			if werr := env.conn.Write(ctx, websocket.MessageText, out); werr != nil {
				done <- werr
				return
			}
			if after != nil {
				after()
			}
			build = then
		}
	}()
	return done
}

// drainLogRequests 取出已到达的 logs_request（至多 n 条，超时即当作没有更多）。
func drainLogRequests(t *testing.T, seen chan *protocol.LogsRequestFrame, n int) []*protocol.LogsRequestFrame {
	t.Helper()
	out := make([]*protocol.LogsRequestFrame, 0, n)
	deadline := time.After(2 * time.Second)
	for len(out) < n {
		select {
		case req := <-seen:
			out = append(out, req)
		case <-deadline:
			t.Fatalf("只收到 %d 次 logs_request，需要 %d 次", len(out), n)
		}
	}
	return out
}

func logLine(seq int, text string) protocol.LogLine {
	return protocol.LogLine{
		Sequence: seq, Stream: protocol.LogStreamStdout, Text: text,
		At: time.Unix(1795721842, 0).UTC().Format(time.RFC3339Nano),
	}
}

// TestTaskLogStreamPushesIncrementsThenEnds 钉增量按序号推、终态收尾并关流。
func TestTaskLogStreamPushesIncrementsThenEnds(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	lines := []protocol.LogLine{logLine(1, "make build"), logLine(2, "make test")}
	seen := make(chan *protocol.LogsRequestFrame, 8)
	_ = replyLogsLoopRecording(t, env, seen,
		func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
			frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
			frame.SetLogLines(lines)
			return frame
		},
		func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
			frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
			frame.SetLogLines(lines)
			return frame
		},
		func() {
			if _, err := env.db.Exec(`UPDATE tasks SET phase = ? WHERE id = ?`, store.TaskSucceeded, taskID); err != nil {
				t.Errorf("推进任务相位: %v", err)
			}
		})

	resp, stop := sseServer(t, env.taskResEnv, env.taskPath(env.ns, taskID, "/logs/stream"))
	defer stop()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q，需要 text/event-stream", ct)
	}
	frames := readSSE(t, resp, "end", "error")
	if len(frames) < 2 {
		t.Fatalf("至少要有一帧 logs 和一帧 end，得到 %+v", frames)
	}
	if frames[0].Event != "logs" {
		t.Fatalf("首帧应是 logs，得到 %q", frames[0].Event)
	}
	got := sseLines(t, frames[0])
	if len(got) != 2 || got[0]["text"] != "make build" || got[1]["sequence"] != float64(2) {
		t.Fatalf("首帧增量不对：%+v", got)
	}
	logEvents := 0
	for _, frame := range frames {
		if frame.Event == "logs" {
			logEvents++
		}
	}
	if logEvents != 1 {
		t.Fatalf("已推过的序号不能重发（logs 帧数 = %d）", logEvents)
	}
	last := frames[len(frames)-1]
	if last.Event != "end" || last.Data["phase"] != store.TaskSucceeded {
		t.Fatalf("末帧应是 end + 终态相位，得到 %+v", last)
	}
	// 增量是**协议级**的（#810 review 6）：首帧要整段上下文，之后只按已推过的最后序号要。
	reqs := drainLogRequests(t, seen, 2)
	if reqs[0].Attempt != 1 || reqs[0].AfterSequence != 0 {
		t.Fatalf("首帧请求应是 attempt=1/afterSequence=0，得到 attempt=%d/afterSequence=%d",
			reqs[0].Attempt, reqs[0].AfterSequence)
	}
	if reqs[1].Attempt != 1 || reqs[1].AfterSequence != 2 {
		t.Fatalf("第二次请求的续读点应是已推的最后序号 2，得到 attempt=%d/afterSequence=%d",
			reqs[1].Attempt, reqs[1].AfterSequence)
	}
}

// TestTaskLogStreamResumesAfterSequence 钉续传：afterSequence 之前的行不再重推。
func TestTaskLogStreamResumesAfterSequence(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)
	if _, err := env.db.Exec(`UPDATE tasks SET phase = ? WHERE id = ?`, store.TaskSucceeded, taskID); err != nil {
		t.Fatalf("推进任务相位: %v", err)
	}

	_ = replyLogsLoop(t, env, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
		frame.SetLogLines([]protocol.LogLine{logLine(1, "a"), logLine(2, "b"), logLine(3, "c")})
		return frame
	}, nil, nil)

	resp, stop := sseServer(t, env.taskResEnv, env.taskPath(env.ns, taskID, "/logs/stream")+"?afterSequence=2")
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	if len(frames) == 0 || frames[0].Event != "logs" {
		t.Fatalf("应有一帧 logs，得到 %+v", frames)
	}
	got := sseLines(t, frames[0])
	if len(got) != 1 || got[0]["sequence"] != float64(3) {
		t.Fatalf("afterSequence=2 只该推第 3 行，得到 %+v", got)
	}
}

// TestTaskLogStreamNodeOfflineFallsBackToSnapshot 节点离线但有快照：推 snapshot 再 end。
func TestTaskLogStreamNodeOfflineFallsBackToSnapshot(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskFailed, attempt: 1, nodeName: "node-gone"})
	env.insertAttempt(taskID, 1, "nd_logstream_gone", "node-gone")
	if err := env.db.SaveTaskLogTail(context.Background(), store.TaskLogTail{
		TaskID: taskID, Attempt: 1, NodeID: "nd_logstream_gone",
		Lines: []protocol.LogLine{logLine(7, "boom")}, ByteSize: 400, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("seed log tail: %v", err)
	}

	resp, stop := sseServer(t, env, env.taskPath(env.ns, taskID, "/logs/stream"))
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	if len(frames) == 0 || frames[0].Event != "snapshot" {
		t.Fatalf("节点离线且有快照时应首帧 snapshot，得到 %+v", frames)
	}
	if frames[0].Data["snapshot"] != true || frames[0].Data["reason"] != "node_offline" {
		t.Fatalf("snapshot 帧必须明示来源与原因：%+v", frames[0].Data)
	}
	got := sseLines(t, frames[0])
	if len(got) != 1 || got[0]["text"] != "boom" {
		t.Fatalf("快照行不对：%+v", got)
	}
	if last := frames[len(frames)-1]; last.Event != "end" {
		t.Fatalf("快照之后必须 end，得到 %+v", last)
	}
}

// TestTaskLogStreamErrorEventWhenNodeOfflineAndNoSnapshot 节点离线且**没有**快照：只推一帧 error，
// 不推假的空 logs（与读侧 503 同一结论）。
func TestTaskLogStreamErrorEventWhenNodeOfflineAndNoSnapshot(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskFailed, attempt: 1, nodeName: "node-gone"})
	env.insertAttempt(taskID, 1, "nd_logstream_nosnap", "node-gone")

	resp, stop := sseServer(t, env, env.taskPath(env.ns, taskID, "/logs/stream"))
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	if len(frames) != 1 || frames[0].Event != "error" {
		t.Fatalf("无快照时只该有一帧 error，得到 %+v", frames)
	}
	if frames[0].Data["reason"] != "node_offline" {
		t.Fatalf("error 帧必须带封闭码 node_offline：%+v", frames[0].Data)
	}
}

// TestTaskLogsSnapshotFill 节点离线且**没有**快照：仍是 503，不回 200 空。
func TestTaskLogsSnapshotFill(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskFailed, attempt: 1, nodeName: "node-gone"})
	env.insertAttempt(taskID, 1, "nd_logsnap_gone", "node-gone")

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	trReason(t, rr, http.StatusServiceUnavailable, "node_offline")
}

// TestTaskLogsTerminalWritesTailSnapshot 钉终态任务读到日志后落快照。
func TestTaskLogsTerminalWritesTailSnapshot(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskSucceeded, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	_ = replyLogsLoop(t, env, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
		frame.SetLogLines([]protocol.LogLine{logLine(1, "first"), logLine(2, "last words")})
		return frame
	}, nil, nil)

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	doc := trWant(t, rr, http.StatusOK)
	if doc["snapshot"] != nil {
		t.Fatalf("实时读到的响应不该带 snapshot：%v", doc["snapshot"])
	}
	tail := env.waitLogTail(taskID, 1)
	if len(tail.Lines) != 2 || tail.Lines[1].Text != "last words" {
		t.Fatalf("快照行不对：%+v", tail.Lines)
	}
}

// TestTaskLogsServesSnapshotWhenNodeOffline 是上一条的读侧：快照兜底并明示来源。
func TestTaskLogsServesSnapshotWhenNodeOffline(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskFailed, attempt: 1, nodeName: "node-gone"})
	env.insertAttempt(taskID, 1, "nd_lognode_gone", "node-gone")
	if err := env.db.SaveTaskLogTail(context.Background(), store.TaskLogTail{
		TaskID: taskID, Attempt: 1, NodeID: "nd_lognode_gone",
		Lines: []protocol.LogLine{logLine(9, "last words")}, ByteSize: 400, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("seed log tail: %v", err)
	}

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	body := trWant(t, rr, http.StatusOK)
	if body["snapshot"] != true {
		t.Fatalf("快照兜底必须带 snapshot:true：%v", body)
	}
	if body["snapshotAt"] == nil || body["snapshotAt"] == "" {
		t.Fatalf("快照兜底必须带 snapshotAt：%v", body)
	}
	lines, _ := body["lines"].([]any)
	if len(lines) != 1 {
		t.Fatalf("快照应给出一行，得到 %v", body["lines"])
	}
}

// TestGzipJSONPassesServerSentEventsThrough 钉 SSE 不进小包缓冲、也不被 gzip。
func TestGzipJSONPassesServerSentEventsThrough(t *testing.T) {
	handler := gzipJSON(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("event: logs\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write([]byte("data: {}\n\n"))
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/namespaces/default/tasks/t1/logs/stream", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if enc := rr.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("SSE 不该被压缩（Content-Encoding=%q）：gzip 会引入自己的缓冲", enc)
	}
	if got := rr.Body.String(); got != "event: logs\ndata: {}\n\n" {
		t.Fatalf("SSE 字节被改写了：%q", got)
	}
	if !rr.Flushed {
		t.Fatal("SSE 必须真的冲出去（handler 的 Flush 没到连接上）")
	}
}

// TestTaskLogStreamFramesCarryActualAttempt 钉 attempt 省略时帧/快照都带**节点真实读到**的执行。
func TestTaskLogStreamFramesCarryActualAttempt(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 3, nodeName: env.node.Name})
	env.insertAttempt(taskID, 3, env.node.ID, env.node.Name)

	lines := []protocol.LogLine{logLine(1, "only line")}
	_ = replyLogsLoop(t, env,
		func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
			frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 3}
			frame.SetLogLines(lines)
			return frame
		},
		func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
			frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 3}
			frame.SetLogLines(lines)
			return frame
		},
		func() {
			if _, err := env.db.Exec(`UPDATE tasks SET phase = ? WHERE id = ?`, store.TaskSucceeded, taskID); err != nil {
				t.Errorf("推进任务相位: %v", err)
			}
		})

	resp, stop := sseServer(t, env.taskResEnv, env.taskPath(env.ns, taskID, "/logs/stream"))
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	if len(frames) < 2 {
		t.Fatalf("至少要有一帧 logs 和一帧 end，得到 %+v", frames)
	}
	for _, frame := range frames {
		if got := frame.Data["attempt"]; got != float64(3) {
			t.Fatalf("%s 帧的 attempt = %v，want 3（必须是真实读到的执行，不是请求参数）", frame.Event, got)
		}
	}
	if frames[0].Event != "logs" {
		t.Fatalf("首帧应是 logs，得到 %+v", frames[0])
	}
	tail := env.waitLogTail(taskID, 3)
	if len(tail.Lines) != 1 || tail.Lines[0].Text != "only line" {
		t.Fatalf("按真实 attempt 落库的尾段快照不对：%+v", tail)
	}
}

// TestTaskLogStreamSnapshotRespectsAfterSequence 钉 #810 review 2：快照兜底也遵守 afterSequence。
func TestTaskLogStreamSnapshotRespectsAfterSequence(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskFailed, attempt: 1, nodeName: "node-gone"})
	env.insertAttempt(taskID, 1, "nd_logstream_seq", "node-gone")
	if err := env.db.SaveTaskLogTail(context.Background(), store.TaskLogTail{
		TaskID: taskID, Attempt: 1, NodeID: "nd_logstream_seq",
		Lines: []protocol.LogLine{logLine(1, "a"), logLine(2, "b"), logLine(3, "c")}, ByteSize: 400, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("seed log tail: %v", err)
	}

	resp, stop := sseServer(t, env, env.taskPath(env.ns, taskID, "/logs/stream")+"?attempt=1&afterSequence=2")
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	if len(frames) == 0 || frames[0].Event != "snapshot" {
		t.Fatalf("应首帧 snapshot，得到 %+v", frames)
	}
	got := sseLines(t, frames[0])
	if len(got) != 1 || got[0]["sequence"] != float64(3) {
		t.Fatalf("afterSequence=2 的快照只该带第 3 行，得到 %+v", got)
	}
	if frames[0].Data["truncated"] != true {
		t.Fatalf("滤掉已发过的行必须标 truncated：%+v", frames[0].Data)
	}
}

// TestTaskLogStreamSnapshotEndCarriesPhase 钉 #810 review 9：快照兜底的 end 也要带 phase。
func TestTaskLogStreamSnapshotEndCarriesPhase(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskFailed, attempt: 1, nodeName: "node-gone"})
	env.insertAttempt(taskID, 1, "nd_logstream_phase", "node-gone")
	if err := env.db.SaveTaskLogTail(context.Background(), store.TaskLogTail{
		TaskID: taskID, Attempt: 1, NodeID: "nd_logstream_phase",
		Lines: []protocol.LogLine{logLine(1, "boom")}, ByteSize: 300, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("seed log tail: %v", err)
	}

	resp, stop := sseServer(t, env, env.taskPath(env.ns, taskID, "/logs/stream"))
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	last := frames[len(frames)-1]
	if last.Event != "end" {
		t.Fatalf("末帧应是 end，得到 %+v", last)
	}
	if last.Data["phase"] != store.TaskFailed {
		t.Fatalf("快照兜底的 end 必须带任务的真实相位，得到 %+v", last.Data)
	}
}

// TestLogStreamReasonFallbackIsLowerInternal 钉 #810 review 9：流内兜底码是小写 internal。
func TestLogStreamReasonFallbackIsLowerInternal(t *testing.T) {
	if got := logStreamReason(errors.New("db is closed")); got != "internal" {
		t.Fatalf("兜底 reason = %q，want internal", got)
	}
}

// TestLogStreamGateCapsConcurrency 钉 #810 review 7 的并发上限（每条流一份指针开销）。
func TestLogStreamGateCapsConcurrency(t *testing.T) {
	gate := newLogStreamGate()
	for i := 0; i < maxLogStreamsPerTask; i++ {
		if !gate.acquire("tsk_cap") {
			t.Fatalf("第 %d 条流不该被拒", i+1)
		}
	}
	if gate.acquire("tsk_cap") {
		t.Fatal("同一条任务超过 maxLogStreamsPerTask 必须被拒")
	}
	if !gate.acquire("tsk_other") {
		t.Fatal("别的任务不该被同一条任务的流数拖住")
	}
	for i := 0; i < maxLogStreamsPerTask; i++ {
		gate.release("tsk_cap")
	}
	if !gate.acquire("tsk_cap") {
		t.Fatal("释放之后必须重新可建流")
	}
}

// TestTaskLogStreamReturns429WhenTaskIsSaturated 钉超限时的 HTTP 形状：429 + Retry-After。
func TestTaskLogStreamReturns429WhenTaskIsSaturated(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: "node-away"})
	for i := 0; i < maxLogStreamsPerTask; i++ {
		if !env.api.streams.acquire(taskID) {
			t.Fatalf("预占第 %d 条流失败", i+1)
		}
	}
	defer func() {
		for i := 0; i < maxLogStreamsPerTask; i++ {
			env.api.streams.release(taskID)
		}
	}()

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs/stream"), nil)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("超限必须回 429，得到 %d（%s）", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Retry-After") == "" {
		t.Fatal("429 必须带 Retry-After")
	}
}

// TestTaskLogsReadPathDoesNotEnqueueWithoutWriter 钉读路径不写库（#810 review 8）。
func TestTaskLogsReadPathDoesNotEnqueueWithoutWriter(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskSucceeded, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	_ = replyLogsLoop(t, env, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
		frame.SetLogLines([]protocol.LogLine{logLine(1, "hi")})
		return frame
	}, nil, nil)

	bare := &serverDeps{
		DB: env.deps.DB, Hub: env.deps.Hub, Log: env.deps.Log,
		Now: env.deps.Now, Session: env.deps.Session,
	}
	mux := http.NewServeMux()
	newTaskAPI(bare).register(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET logs = %d（%s）", rr.Code, rr.Body.String())
	}
	if _, err := env.db.GetTaskLogTail(context.Background(), taskID, 1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("没有写者时读路径不得写快照，实际 err=%v", err)
	}
}

// TestTaskLogStreamTailSnapshotSurvivesEmptyTerminalPoll 钉终态那一帧没有新行时尾段仍落库。
func TestTaskLogStreamTailSnapshotSurvivesEmptyTerminalPoll(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	lines := []protocol.LogLine{logLine(1, "first"), logLine(2, "last words")}
	// 节点遵守 afterSequence：第二批请求一行都不回（模拟「终态前已经推完」）。
	_ = replyLogsLoop(t, env,
		func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
			frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
			frame.SetLogLines(lines)
			return frame
		},
		func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
			frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
			if req.AfterSequence == 0 {
				frame.SetLogLines(lines)
			} else {
				frame.SetLogLines(nil)
			}
			return frame
		},
		func() {
			if _, err := env.db.Exec(`UPDATE tasks SET phase = ? WHERE id = ?`, store.TaskSucceeded, taskID); err != nil {
				t.Errorf("推进任务相位: %v", err)
			}
		})

	resp, stop := sseServer(t, env.taskResEnv, env.taskPath(env.ns, taskID, "/logs/stream"))
	defer stop()
	readSSE(t, resp, "end", "error")

	tail := env.waitLogTail(taskID, 1)
	if len(tail.Lines) != 2 || tail.Lines[1].Text != "last words" {
		t.Fatalf("终态没有新行时也必须落下已推过的尾段，得到 %+v", tail.Lines)
	}
}

// TestTaskLogStreamEndsWhenFollowedAttemptIsReplaced 钉被新 attempt 取代时以 end 收尾（#810 低 6），
// 而不是把旧 attempt 轮询到 30 分钟上限。
func TestTaskLogStreamEndsWhenFollowedAttemptIsReplaced(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	lines := []protocol.LogLine{logLine(1, "first attempt")}
	reply := func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
		frame.SetLogLines(lines)
		return frame
	}
	_ = replyLogsLoop(t, env, reply, reply, func() {
		if _, err := env.db.Exec(`UPDATE tasks SET attempt = 2 WHERE id = ?`, taskID); err != nil {
			t.Errorf("推进任务 attempt: %v", err)
		}
	})

	resp, stop := sseServer(t, env.taskResEnv, env.taskPath(env.ns, taskID, "/logs/stream"))
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	last := frames[len(frames)-1]
	if last.Event != "end" {
		t.Fatalf("被新 attempt 取代必须以 end 收尾，得到 %+v", frames)
	}
	if last.Data["reason"] != logStreamReasonAttemptReplaced {
		t.Fatalf("end.reason = %v，want %s", last.Data["reason"], logStreamReasonAttemptReplaced)
	}
	if last.Data["attempt"] != float64(1) {
		t.Fatalf("end 说的是被取代的那次执行（attempt 1），得到 %v", last.Data["attempt"])
	}
	if last.Data["phase"] != store.TaskRunning {
		t.Fatalf("end 带的是任务收尾时的真实相位，得到 %v", last.Data["phase"])
	}
}

// TestTaskLogsNarrowReadMarksTailTruncated 钉窗口读落快照时如实标 truncated（#810 中 3）。
func TestTaskLogsNarrowReadMarksTailTruncated(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskSucceeded, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)

	window := []protocol.LogLine{logLine(9, "window only")}
	_ = replyLogsLoop(t, env, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
		frame.SetLogLines(window)
		return frame
	}, nil, nil)

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?sinceSeconds=60", nil)
	trWant(t, rr, http.StatusOK)
	tail := env.waitLogTail(taskID, 1)
	if !tail.Truncated {
		t.Fatalf("带 sinceSeconds 的读只回时间窗内的行，快照必须标 truncated：%+v", tail)
	}
}

// TestTaskLogStreamFollowsHistoricalAttemptArchive 钉 #810 review 1：连接前就被新 attempt
// 取代的历史执行是**可读档案**，要推完再正常收尾，不能立刻 end(attempt_replaced) 交白卷。
func TestTaskLogStreamFollowsHistoricalAttemptArchive(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 2, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)
	env.insertAttempt(taskID, 2, env.node.ID, env.node.Name)
	// 那次执行已经失败，任务重跑后又在 running：历史收尾的 phase 必须说 attempt 1 的结论（#810 review 2）。
	if _, err := env.db.Exec(`UPDATE task_attempts SET phase = ? WHERE task_id = ? AND attempt = 1`,
		store.TaskFailed, taskID); err != nil {
		t.Fatalf("seed attempt 1 phase: %v", err)
	}

	lines := []protocol.LogLine{logLine(1, "attempt-1-failure-line")}
	seen := make(chan *protocol.LogsRequestFrame, 8)
	reply := func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
		frame.SetLogLines(lines)
		return frame
	}
	_ = replyLogsLoopRecording(t, env, seen, reply, reply, nil)

	resp, stop := sseServer(t, env.taskResEnv, env.taskPath(env.ns, taskID, "/logs/stream")+"?attempt=1")
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	if len(frames) < 2 || frames[0].Event != "logs" {
		t.Fatalf("历史 attempt 必须先推档案，得到 %+v", frames)
	}
	got := sseLines(t, frames[0])
	if len(got) != 1 || got[0]["text"] != "attempt-1-failure-line" {
		t.Fatalf("历史 attempt 的档案行不对：%+v", got)
	}
	last := frames[len(frames)-1]
	if last.Event != "end" {
		t.Fatalf("推完档案必须正常 end，得到 %+v", last)
	}
	if _, ok := last.Data["reason"]; ok {
		t.Fatalf("连接前就被取代不是「跟随期间被取代」：end 不带 reason，得到 %+v", last.Data)
	}
	if last.Data["attempt"] != float64(1) {
		t.Fatalf("end 必须说被跟随的那次执行（attempt 1），得到 %v", last.Data["attempt"])
	}
	if last.Data["phase"] != store.TaskFailed {
		t.Fatalf("end.phase 必须是那次执行的相位（failed），不是任务此刻的 running：%+v", last.Data)
	}
	req := drainLogRequests(t, seen, 1)[0]
	if req.Attempt != 1 {
		t.Fatalf("logs_request.attempt = %d，want 1（显式跟随历史执行）", req.Attempt)
	}
	tail := env.waitLogTail(taskID, 1)
	if len(tail.Lines) != 1 || tail.Lines[0].Text != "attempt-1-failure-line" {
		t.Fatalf("历史 attempt 的尾段快照应按它自己的键落库，得到 %+v", tail.Lines)
	}
}

// TestTaskLogStreamHistoricalSnapshotEndCarriesAttemptPhase 钉 #810 review 2 的另一半：
// 历史 attempt 走快照兜底时，end 的 phase 也只能是那次执行的相位。
func TestTaskLogStreamHistoricalSnapshotEndCarriesAttemptPhase(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 2, nodeName: "node-next"})
	env.insertAttempt(taskID, 1, "nd_hist_snap_gone", "node-gone")
	env.insertAttempt(taskID, 2, "nd_hist_snap_next", "node-next")
	if _, err := env.db.Exec(`UPDATE task_attempts SET phase = ? WHERE task_id = ? AND attempt = 1`,
		store.TaskFailed, taskID); err != nil {
		t.Fatalf("seed attempt 1 phase: %v", err)
	}
	if err := env.db.SaveTaskLogTail(context.Background(), store.TaskLogTail{
		TaskID: taskID, Attempt: 1, NodeID: "nd_hist_snap_gone",
		Lines: []protocol.LogLine{logLine(1, "boom")}, ByteSize: 300, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("seed log tail: %v", err)
	}

	resp, stop := sseServer(t, env, env.taskPath(env.ns, taskID, "/logs/stream")+"?attempt=1")
	defer stop()
	frames := readSSE(t, resp, "end", "error")
	last := frames[len(frames)-1]
	if last.Event != "end" || last.Data["phase"] != store.TaskFailed {
		t.Fatalf("历史 attempt 的快照收尾必须带它自己的相位（failed），得到 %+v", last)
	}
}

// TestTrimLogTailKeepsOversizedLastLine 钉 #810 review 4：末行自己就超预算时也要留下它，
// 否则「打了一条长行然后失败」的任务连唯一那行证据都落不了快照。
func TestTrimLogTailKeepsOversizedLastLine(t *testing.T) {
	long := strings.Repeat("x", 40<<10)
	lines := []protocol.LogLine{logLine(1, "before"), logLine(2, long)}
	tail, size := trimLogTail(lines, taskLogTailBudgetBytes)
	if len(tail) != 1 || tail[0].Text != long {
		t.Fatalf("超预算的末行必须保留（得到 %d 行）", len(tail))
	}
	if want := len(long) + taskLogLineOverheadBytes; size != want || size <= taskLogTailBudgetBytes {
		t.Fatalf("ByteSize = %d，want %d（实际留下的字节，哪怕超过预算）", size, want)
	}
	if got, n := trimLogTail(nil, taskLogTailBudgetBytes); len(got) != 0 || n != 0 {
		t.Fatalf("没有行时不能凭空造一行：%+v / %d", got, n)
	}
}

// TestTaskLogsOversizedLineStillSnapshots 是上一条的读侧：单行超预算也必须落进尾段快照。
func TestTaskLogsOversizedLineStillSnapshots(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskSucceeded, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)
	long := strings.Repeat("y", 40<<10)
	_ = replyLogsLoop(t, env, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
		frame.SetLogLines([]protocol.LogLine{logLine(1, long)})
		return frame
	}, nil, nil)

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	trWant(t, rr, http.StatusOK)
	tail := env.waitLogTail(taskID, 1)
	if len(tail.Lines) != 1 || tail.Lines[0].Text != long {
		t.Fatalf("单行超预算也必须落快照（得到 %d 行，首行长度 %d）", len(tail.Lines), len(tail.Lines[0].Text))
	}
}

// TestTaskLogsPreviousServesSnapshotWhenNodeOffline 钉 #810 review 2：previous 的 attempt
// 键在 task_attempts 里，节点离线时同样要回快照（200 + snapshot:true），不是 503。
func TestTaskLogsPreviousServesSnapshotWhenNodeOffline(t *testing.T) {
	env := newTaskResEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 2, nodeName: "node-next"})
	env.insertAttempt(taskID, 1, "nd_prev_gone", "node-gone")
	env.insertAttempt(taskID, 2, "nd_prev_next", "node-next")
	if err := env.db.SaveTaskLogTail(context.Background(), store.TaskLogTail{
		TaskID: taskID, Attempt: 1, NodeID: "nd_prev_gone",
		Lines: []protocol.LogLine{logLine(9, "previous-attempt-boom")}, ByteSize: 400, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("seed log tail: %v", err)
	}

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?previous=true", nil)
	body := trWant(t, rr, http.StatusOK)
	if body["snapshot"] != true || body["attempt"] != float64(1) {
		t.Fatalf("previous 的快照兜底必须带 snapshot:true 与真实 attempt：%v", body)
	}
	lines, _ := body["lines"].([]any)
	if len(lines) != 1 {
		t.Fatalf("快照应给出一行，得到 %v", body["lines"])
	}
}

// TestTaskLogsNoLocalArchiveFallsBackToSnapshot 钉 410 的同一条兜底：节点在线但档案不在时，
// 已落库的快照仍是 200 + snapshot:true（#810 review 6）。
func TestTaskLogsNoLocalArchiveFallsBackToSnapshot(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskFailed, attempt: 1, nodeName: env.node.Name})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)
	if err := env.db.SaveTaskLogTail(context.Background(), store.TaskLogTail{
		TaskID: taskID, Attempt: 1, NodeID: env.node.ID,
		Lines: []protocol.LogLine{logLine(4, "archived line")}, ByteSize: 300, StoredAt: 1795721900,
	}); err != nil {
		t.Fatalf("seed log tail: %v", err)
	}

	_ = replyLogsLoop(t, env, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		return &protocol.LogsResponseFrame{
			Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID,
			Attempt: 1, Error: protocol.LogsErrNoLocalArchive,
		}
	}, nil, nil)

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs"), nil)
	body := trWant(t, rr, http.StatusOK)
	if body["snapshot"] != true {
		t.Fatalf("档案不在但有快照时应回 snapshot:true，得到 %v", body)
	}
	lines, _ := body["lines"].([]any)
	if len(lines) != 1 {
		t.Fatalf("快照应给出一行，得到 %v", body["lines"])
	}
}

// TestTaskLogsSnapshotRecordsAttemptNode 钉 #810 review 5：快照的 node_id 是**跑过这次执行**
// 的机器（task_attempts），不是任务此刻的节点。
func TestTaskLogsSnapshotRecordsAttemptNode(t *testing.T) {
	env := newNodeLogsEnv(t)
	taskID := env.insertTask(seededTask{phase: store.TaskRunning, attempt: 2, nodeName: "node-next"})
	env.insertAttempt(taskID, 1, env.node.ID, env.node.Name)
	env.insertAttempt(taskID, 2, "nd_snapshot_next", "node-next")

	_ = replyLogsLoop(t, env, func(req *protocol.LogsRequestFrame) *protocol.LogsResponseFrame {
		frame := &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID, RequestID: req.RequestID, Attempt: 1}
		frame.SetLogLines([]protocol.LogLine{logLine(1, "old attempt line")})
		return frame
	}, nil, nil)

	rr := env.do(http.MethodGet, env.taskPath(env.ns, taskID, "/logs")+"?attempt=1", nil)
	trWant(t, rr, http.StatusOK)
	tail := env.waitLogTail(taskID, 1)
	if tail.NodeID != env.node.ID {
		t.Fatalf("快照 node_id = %q，want %q（跑过 attempt 1 的机器）", tail.NodeID, env.node.ID)
	}
}
