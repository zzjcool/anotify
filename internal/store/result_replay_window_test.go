package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

func replayableResult(now int64) TaskResult {
	return TaskResult{
		Phase:      TaskSucceeded,
		Summary:    "echo v1 执行成功（退出码 0）",
		Artifacts:  []protocol.TaskArtifact{},
		StartedAt:  timeAtUnixNano(now * 1e9),
		FinishedAt: timeAtUnixNano(now*1e9 + 3*int64(time.Second)),
	}
}

// TestResultReplayWindowIsBoundByHubLease 钉住「重启后补发」真正被谁界定（租约与 attempt 绑定，
// 不是节点的 ResultAckWait）：租约内重放 = duplicate；租约过期 / 已重排 attempt = ErrLeaseMismatch。
// 节点侧只有 fake sender，这条才把补发落到中枢的真实判据上。重排那一段给了 2 个槽：旧 attempt
// 的槽位在重排后仍被它占着（进程可能还在跑）。
func TestResultReplayWindowIsBoundByHubLease(t *testing.T) {
	ctx := context.Background()

	t.Run("lease 内重放是 duplicate", func(t *testing.T) {
		db := newTestDB(t)
		nsID, _ := newTestNS(t, db)
		c := v4Cap(t, db, nsID, "replay", 1)
		node := v4Node(t, db, "node-replay", 1)
		task := v4Task(t, db, nsID, c, "tr_replay", "")
		leaseID, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-replay")

		result := replayableResult(Now())
		if disp := v4Complete(t, db, node.ID, task.ID, leaseID, attempt, result); disp != TaskResultRecorded {
			t.Fatalf("首次结果应 recorded，得到 %q", disp)
		}
		if disp := v4Complete(t, db, node.ID, task.ID, leaseID, attempt, result); disp != TaskResultDuplicate {
			t.Fatalf("租约内的原样重放应 duplicate，得到 %q", disp)
		}
	})

	t.Run("租约过期后拒收", func(t *testing.T) {
		db := newTestDB(t)
		nsID, _ := newTestNS(t, db)
		c := v4Cap(t, db, nsID, "lapsed", 1)
		node := v4Node(t, db, "node-lapsed", 1)
		task := v4Task(t, db, nsID, c, "tr_lapsed", "")
		leaseID, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-lapsed")
		running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
		if running.LeaseUntil == nil {
			t.Fatal("grant 后应有 leaseUntil")
		}

		_, err := db.CompleteTaskClassifiedAuthorized(ctx, v4Auth(t, db, node.ID),
			task.ID, attempt, leaseID, *running.LeaseUntil+1, replayableResult(Now()))
		if !errors.Is(err, ErrLeaseMismatch) {
			t.Fatalf("租约过期后的补发应报 ErrLeaseMismatch，得到 %v", err)
		}
		if !strings.Contains(err.Error(), "租约已过期") {
			t.Fatalf("拒绝原因要能读出来是租约窗口：%v", err)
		}
	})

	t.Run("中枢重排 attempt 后拒收旧 attempt", func(t *testing.T) {
		db := newTestDB(t)
		nsID, _ := newTestNS(t, db)
		two := 2
		c := v4CapWith(t, db, &CapabilityVersion{
			NamespaceID: nsID, Name: "reassigned", Version: 1,
			Spec: artifact.Spec{
				Params:      json.RawMessage(`{}`),
				Run:         artifact.Run{Entrypoint: "run.sh", Files: map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"}},
				Lifecycle:   artifact.Lifecycle{Idempotent: true},
				Concurrency: artifact.Concurrency{MaxPerNode: &two},
			},
		})
		node := v4Node(t, db, "node-reassigned", 2)
		task := v4Task(t, db, nsID, c, "tr_reassigned", "")
		lease1, _, attempt1 := v4Grant(t, db, task.ID, node.ID, "asg-reassigned-1")
		running := v4MustPhase(t, db, nsID, task.ID, TaskRunning)
		if running.LeaseUntil == nil {
			t.Fatal("grant 后应有 leaseUntil")
		}
		if _, _, err := db.RecoverLostLeases(ctx, *running.LeaseUntil+1); err != nil {
			t.Fatalf("recover lost leases: %v", err)
		}
		v4MustPhase(t, db, nsID, task.ID, TaskPending)
		if err := db.AssignTask(ctx, task.ID, node.ID, "asg-reassigned-2", 2); err != nil {
			t.Fatalf("assign second attempt: %v", err)
		}
		slot2 := v4FreeSlot(t, db, node.ID)
		_, _, _, attempt2, _, err := db.GrantLeaseAuthorized(ctx, v4Auth(t, db, node.ID),
			task.ID, "asg-reassigned-2", 2, slot2, Now())
		if err != nil {
			t.Fatalf("grant second attempt: %v", err)
		}
		if attempt2 <= attempt1 {
			t.Fatalf("第二代 attempt = %d，应大于 %d", attempt2, attempt1)
		}

		_, err = db.CompleteTaskClassifiedAuthorized(ctx, v4Auth(t, db, node.ID),
			task.ID, attempt1, lease1, Now(), replayableResult(Now()))
		if !errors.Is(err, ErrLeaseMismatch) {
			t.Fatalf("重排之后旧 attempt 的补发应报 ErrLeaseMismatch，得到 %v", err)
		}
	})
}
