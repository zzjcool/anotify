package ws

import (
	"context"

	"github.com/zzjcool/anotify/internal/store"
)

type dispatchCursor struct {
	createdAt int64
	id        string
}

func (h *Hub) dispatchBatch(ctx context.Context, now int64, limit int) ([]*store.Task, error) {
	if limit <= 0 {
		limit = 100
	}
	h.cursorMu.Lock()
	cur := h.cursor
	h.cursorMu.Unlock()
	tasks, err := h.db.ListDispatchableTasksAfter(ctx, now, limit, cur.createdAt, cur.id)
	if err != nil {
		return nil, err
	}
	next := dispatchCursor{}
	if len(tasks) == limit {
		last := tasks[len(tasks)-1]
		next = dispatchCursor{createdAt: last.CreatedAt, id: last.ID}
	}
	h.cursorMu.Lock()
	h.cursor = next
	h.cursorMu.Unlock()
	return tasks, nil
}
