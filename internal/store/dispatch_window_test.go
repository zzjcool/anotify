package store

import (
	"context"
	"testing"
)

func TestListDispatchableTasksAfterPagesThroughWindow(t *testing.T) {
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	capability := v4Cap(t, db, nsID, "window-cap", 1)
	ctx := context.Background()
	var ids []string
	for i := 0; i < 5; i++ {
		task := v4Task(t, db, nsID, capability, "trace-window", "{}")
		if _, err := db.Exec(`UPDATE tasks SET created_at = ? WHERE id = ?`, int64(1000+i), task.ID); err != nil {
			t.Fatalf("钉住 created_at: %v", err)
		}
		ids = append(ids, task.ID)
	}

	var seen []string
	afterCreated, afterID := int64(0), ""
	for page := 1; page <= 5; page++ {
		batch, err := db.ListDispatchableTasksAfter(ctx, 2000, 2, afterCreated, afterID)
		if err != nil {
			t.Fatalf("第 %d 页: %v", page, err)
		}
		if len(batch) == 0 {
			break
		}
		for _, task := range batch {
			seen = append(seen, task.ID)
		}
		last := batch[len(batch)-1]
		afterCreated, afterID = last.CreatedAt, last.ID
	}
	if len(seen) != len(ids) {
		t.Fatalf("游标翻页必须覆盖全部待派任务：got %d want %d（%v）", len(seen), len(ids), seen)
	}
	for i, id := range seen {
		if id != ids[i] {
			t.Fatalf("第 %d 条应按 (created_at, id) 老→新：want %s got %s", i+1, ids[i], id)
		}
	}
	tail, err := db.ListDispatchableTasksAfter(ctx, 2000, 2, 1004, ids[4])
	if err != nil {
		t.Fatalf("到底后翻页: %v", err)
	}
	if len(tail) != 0 {
		t.Fatalf("到底后不该再有下一页，得到 %d 条", len(tail))
	}
}
