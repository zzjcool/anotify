package server

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"

	"github.com/zzjcool/anotify/internal/store"
)

// maxLogTailQueue 是待落库快照的键数上限（超出时挤掉最旧的一条）。
const maxLogTailQueue = 256

// logTailWriter 是尾段日志快照的后台写者（#810 review）：读路径只入队，
// 库写与关停收尾（WaitBackground）都在这里（#259 / #340）。
type logTailWriter struct {
	db     *store.DB
	logger *slog.Logger

	mu    sync.Mutex
	queue map[string]store.TaskLogTail
	order []string
	wake  chan struct{}

	// saved 只在测试里非 nil：落库后回调一次，让断言等信号而不是轮询。
	saved func(store.TaskLogTail)
}

// newLogTailWriter 构造空队列；Run 之前 Submit 的条目会在第一次唤醒时落库。
func newLogTailWriter(db *store.DB, logger *slog.Logger) *logTailWriter {
	return &logTailWriter{
		db:     db,
		logger: logger,
		queue:  make(map[string]store.TaskLogTail),
		wake:   make(chan struct{}, 1),
	}
}

// Submit 非阻塞入队；nil 接收者（夹具未注入写者）是 no-op。
func (w *logTailWriter) Submit(tail store.TaskLogTail) {
	if w == nil || w.db == nil || tail.TaskID == "" || tail.Attempt <= 0 || len(tail.Lines) == 0 {
		return
	}
	key := logTailKey(tail.TaskID, tail.Attempt)
	w.mu.Lock()
	if _, queued := w.queue[key]; !queued {
		if len(w.order) >= maxLogTailQueue {
			oldest := w.order[0]
			w.order = w.order[1:]
			delete(w.queue, oldest)
		}
		w.order = append(w.order, key)
	}
	w.queue[key] = tail
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *logTailWriter) next() (store.TaskLogTail, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.order) == 0 {
		return store.TaskLogTail{}, false
	}
	key := w.order[0]
	w.order = w.order[1:]
	tail, ok := w.queue[key]
	delete(w.queue, key)
	return tail, ok
}

// Run 消费队列直到 ctx 结束（之后不再落库：关库顺序由 WaitBackground 保证）。
func (w *logTailWriter) Run(ctx context.Context) {
	if w == nil || w.db == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		}
		for {
			tail, ok := w.next()
			if !ok {
				break
			}
			if err := w.db.SaveTaskLogTail(ctx, tail); err != nil && !errors.Is(err, context.Canceled) {
				w.logger.Warn("save task log tail failed",
					"event", "task.logs.snapshot_failed",
					"task_id", tail.TaskID, "attempt", tail.Attempt, "error", err)
				continue
			}
			if w.saved != nil {
				w.saved(tail)
			}
		}
	}
}

func logTailKey(taskID string, attempt int) string {
	return taskID + "/" + strconv.Itoa(attempt)
}
