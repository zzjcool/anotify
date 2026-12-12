package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/zzjcool/anotify/internal/jsonutil"
)

const (
	emitReplaySame     = "same"
	emitReplayDataDiff = "data"
	emitReplayToDiff   = "to"
)

func emitReplayRecord(taskID, emitID, kind string) *EmitRecord {
	data := json.RawMessage(`{"k":"v"}`)
	to := "fix"
	switch kind {
	case emitReplayDataDiff:
		data = json.RawMessage(`{"k":"other"}`)
	case emitReplayToDiff:
		to = "notify"
	}
	return &EmitRecord{TaskID: taskID, EmitID: &emitID, ToRef: to, Data: data}
}

func emitReplaySequences(length int) [][]string {
	alphabet := []string{emitReplaySame, emitReplayDataDiff, emitReplayToDiff}
	out := [][]string{{}}
	frontier := [][]string{{}}
	for i := 0; i < length; i++ {
		var next [][]string
		for _, prefix := range frontier {
			for _, a := range alphabet {
				seq := append(append([]string(nil), prefix...), a)
				next = append(next, seq)
			}
		}
		out = append(out, next...)
		frontier = next
	}
	return out
}

func TestEmitAuthorizedReplayOrderProperty(t *testing.T) {
	for _, seq := range emitReplaySequences(3) {
		seq := seq
		name := "replay"
		for _, s := range seq {
			name += "-" + s
		}
		t.Run(name, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			nsID, _ := newTestNS(t, db)
			_, _, task, auth, _ := emitFixture(t, db, nsID, "review", "emit-replay", "tr_emit_replay")
			const emitID = "emit-replay-1"

			firstResult := json.RawMessage(nil)
			canonical := ""
			for step, kind := range seq {
				result, first, err := db.EmitAuthorized(ctx, auth, emitReplayRecord(task.ID, emitID, kind), nil)
				if canonical == "" {
					if err != nil || !first {
						t.Fatalf("step %d(%s)：首次 emit 必须成功且 first=true，得到 first=%v err=%v", step, kind, first, err)
					}
					if len(result) == 0 || !json.Valid(result) {
						t.Fatalf("step %d：首次提交的回执非法: %s", step, result)
					}
					firstResult = result
					canonical = kind
					continue
				}
				if kind != canonical {
					if !errors.Is(err, ErrEmitIDConflict) {
						t.Fatalf("step %d(%s)：与首次(%s)异载荷的重放必须报 ErrEmitIDConflict，得到 first=%v err=%v",
							step, kind, canonical, first, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("step %d(%s)：同载荷重放必须成功，得到 %v", step, kind, err)
				}
				if first {
					t.Fatalf("step %d：同载荷重放应 first=false", step)
				}
				if string(result) != string(firstResult) {
					t.Fatalf("step %d：重放回执 %s 与首次 %s 不一致", step, result, firstResult)
				}
			}

			rows, err := db.ListEmits(ctx, task.ID)
			if err != nil {
				t.Fatalf("list emits: %v", err)
			}
			if canonical == "" {
				if len(rows) != 0 {
					t.Fatalf("空序列留下了 %d 行 emit，want 0", len(rows))
				}
				if _, err := db.LookupEmit(ctx, task.ID, emitID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("空序列应查不到幂等记录，得到 %v", err)
				}
				return
			}
			if len(rows) != 1 {
				t.Fatalf("重放序列留下了 %d 行 emit，want 1", len(rows))
			}
			want := emitReplayRecord(task.ID, emitID, canonical)
			if rows[0].ToRef != want.ToRef || !jsonutil.Same(rows[0].Data, want.Data) {
				t.Fatalf("落库的幂等记录被异载荷改写: to=%q data=%s, want to=%q data=%s",
					rows[0].ToRef, rows[0].Data, want.ToRef, want.Data)
			}
			if string(rows[0].Result) != string(firstResult) {
				t.Fatalf("落库回执 %s 与首次返回 %s 不一致", rows[0].Result, firstResult)
			}
		})
	}
}

func TestEmitAuthorizedFailedWriteLeavesNoReplayRecord(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	_, _, task, auth, _ := emitFixture(t, db, nsID, "review", "emit-rollback", "tr_emit_rollback")
	const emitID = "emit-rollback-1"

	bad := emitReplayRecord(task.ID, emitID, emitReplaySame)
	bad.PlannedPrunes = []EmitPruneFact{{Capability: "review", Reason: "definitely-not-a-prune-reason"}}
	if _, _, err := db.EmitAuthorized(ctx, auth, bad, nil); err == nil {
		t.Fatal("非法剪枝码必须被拒")
	}
	if _, err := db.LookupEmit(ctx, task.ID, emitID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("失败的 emit 不得留下幂等记录，得到 %v", err)
	}
	result, first, err := db.EmitAuthorized(ctx, auth, emitReplayRecord(task.ID, emitID, emitReplaySame), nil)
	if err != nil || !first {
		t.Fatalf("回滚后用同一 emitId 重放：first=%v err=%v，want first=true", first, err)
	}
	again, first, err := db.EmitAuthorized(ctx, auth, emitReplayRecord(task.ID, emitID, emitReplaySame), nil)
	if err != nil || first || string(again) != string(result) {
		t.Fatalf("重放：first=%v err=%v result 一致=%v", first, err, string(again) == string(result))
	}
}

func TestEmitAuthorizedDedupeKeyIncludesTask(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	_, _, taskA, authA, _ := emitFixture(t, db, nsID, "review", "emit-key-a", "tr_emit_key_a")
	_, _, taskB, authB, _ := emitFixture(t, db, nsID, "review", "emit-key-b", "tr_emit_key_b")
	if taskA.ID == taskB.ID {
		t.Fatalf("两个 fixture 拿到同一个 task id: %s", taskA.ID)
	}
	const emitID = "shared-emit-id"
	if _, first, err := db.EmitAuthorized(ctx, authA, emitReplayRecord(taskA.ID, emitID, emitReplaySame), nil); err != nil || !first {
		t.Fatalf("task A: first=%v err=%v", first, err)
	}
	if _, first, err := db.EmitAuthorized(ctx, authB, emitReplayRecord(taskB.ID, emitID, emitReplaySame), nil); err != nil || !first {
		t.Fatalf("同一 emitId 在另一个 task 上必须独立（first=true），得到 first=%v err=%v", first, err)
	}
	for _, taskID := range []string{taskA.ID, taskB.ID} {
		rows, err := db.ListEmits(ctx, taskID)
		if err != nil {
			t.Fatalf("list emits %s: %v", taskID, err)
		}
		if len(rows) != 1 {
			t.Fatalf("task %s 的 emit 行 = %d, want 1", taskID, len(rows))
		}
	}
}

func TestEmitAuthorizedReplayAfterLeaseLossIsRejected(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	_, _, task, auth, _ := emitFixture(t, db, nsID, "review", "emit-stale", "tr_emit_stale")
	const emitID = "emit-stale-1"
	if _, first, err := db.EmitAuthorized(ctx, auth, emitReplayRecord(task.ID, emitID, emitReplaySame), nil); err != nil || !first {
		t.Fatalf("首次 emit: first=%v err=%v", first, err)
	}
	stale := auth
	stale.Now = auth.Now + 86400*365
	if _, _, err := db.EmitAuthorized(ctx, stale, emitReplayRecord(task.ID, emitID, emitReplaySame), nil); err == nil {
		t.Fatal("授权已失效时的重放必须被拒（幂等不能绕过授权）")
	}
	rows, err := db.ListEmits(ctx, task.ID)
	if err != nil {
		t.Fatalf("list emits: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("被拒的重放改了 emit 行数：%d, want 1", len(rows))
	}
}

func TestEmitReplaySequencesCoverAllShapes(t *testing.T) {
	seqs := emitReplaySequences(3)
	if len(seqs) != 1+3+9+27 {
		t.Fatalf("枚举长度 = %d, want 40（含空序列）", len(seqs))
	}
	seen := make(map[string]bool, len(seqs))
	for _, s := range seqs {
		seen[fmt.Sprint(s)] = true
	}
	if len(seen) != len(seqs) {
		t.Fatalf("枚举里有重复序列：%d 唯一 / %d 总数", len(seen), len(seqs))
	}
}
