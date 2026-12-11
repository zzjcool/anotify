package server

import (
	"context"
	"errors"
	"log/slog"
	"strconv"

	"github.com/zzjcool/anotify/internal/inflight"
	"github.com/zzjcool/anotify/internal/store"
)

// maxLogTailQueue 是待落库快照的键数上限（超出时挤掉最旧的一条，并计数 + WARN，见 #952）。
const maxLogTailQueue = 256

// logTailWriter 是尾段日志快照的后台写者：读路径只入队，库写与关停收尾都在这里（#259 / #340）。
type logTailWriter struct {
	db     *store.DB
	logger *slog.Logger
	tails  *inflight.Table[string, store.TaskLogTail]
	wake   chan struct{}

	// published 是**私有测试 seam**（生产恒为 nil）：快照提交进库、即对读侧可见时调用一次，
	// 让回归用例等发布信号而不是轮询库；不是 wire 契约、不是构造参数、不参与生产行为。
	published func(store.TaskLogTail)
}

func newLogTailWriter(db *store.DB, logger *slog.Logger) *logTailWriter {
	if logger == nil {
		logger = slog.Default()
	}
	return &logTailWriter{
		db:     db,
		logger: logger,
		tails: inflight.New[string, store.TaskLogTail](
			inflight.WithName("server.log_tail"),
			inflight.WithMax(maxLogTailQueue),
			inflight.WithEvictOldest(),
			inflight.WithLogger(logger),
		),
		wake: make(chan struct{}, 1),
	}
}

// Submit 非阻塞入队；nil 接收者（夹具未注入写者）是 no-op。
func (w *logTailWriter) Submit(tail store.TaskLogTail) {
	if w == nil || w.db == nil || tail.TaskID == "" || tail.Attempt <= 0 || len(tail.Lines) == 0 {
		return
	}
	w.tails.Put(logTailKey(tail.TaskID, tail.Attempt), tail)
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *logTailWriter) Stats() inflight.Stats {
	if w == nil || w.tails == nil {
		return inflight.Stats{}
	}
	return w.tails.Stats()
}

func (w *logTailWriter) next() (store.TaskLogTail, bool) {
	_, tail, ok := w.tails.TakeOldest()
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
			if w.published != nil {
				w.published(tail)
			}
		}
	}
}

func logTailKey(taskID string, attempt int) string {
	return taskID + "/" + strconv.Itoa(attempt)
}
