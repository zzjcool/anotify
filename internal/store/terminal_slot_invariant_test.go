package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

func terminalSlotLeaks(t *testing.T, db *DB) int {
	t.Helper()
	phases, args := terminalPhaseIn()
	q := `SELECT COUNT(*) FROM node_instances WHERE busy_task IN (SELECT id FROM tasks WHERE phase IN (` + phases + `))`
	var n int
	if err := db.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("读终态占槽行: %v", err)
	}
	return n
}

func TestTerminalCommitReleasesPhysicalSlot(t *testing.T) {
	cases := []struct {
		name  string
		drive func(t *testing.T, env *terminalEnv) string
		want  string
	}{
		{
			name: "normal_result",
			drive: func(t *testing.T, env *terminalEnv) string {
				exit := 0
				if err := env.db.CompleteTaskAuthorized(context.Background(), v4Auth(t, env.db, env.node.ID),
					env.taskID, env.attempt, env.leaseID, Now(), TaskResult{
						Phase: TaskSucceeded, Artifacts: []protocol.TaskArtifact{}, ExitCode: &exit}); err != nil {
					t.Fatalf("complete task: %v", err)
				}
				return TaskSucceeded
			},
			want: TaskSucceeded,
		},
		{
			name: "cancel_ack",
			drive: func(t *testing.T, env *terminalEnv) string {
				ctx := context.Background()
				if err := env.db.RequestCancel(ctx, env.taskID, "", Now()); err != nil {
					t.Fatalf("request cancel: %v", err)
				}
				in := v4ReapInput(t, env.db, env.node.ID, env.taskID, env.attempt)
				in.Now = Now()
				if err := env.db.AckCancelAuthorized(ctx, v4Auth(t, env.db, env.node.ID), in, true); err != nil {
					t.Fatalf("ack cancel: %v", err)
				}
				return TaskCancelled
			},
			want: TaskCancelled,
		},
		{
			name: "crash_recovery",
			drive: func(t *testing.T, env *terminalEnv) string {
				running := v4MustPhase(t, env.db, env.nsID, env.taskID, TaskRunning)
				if _, _, err := env.db.RecoverLostLeases(context.Background(), *running.LeaseUntil+1); err != nil {
					t.Fatalf("recover lost leases: %v", err)
				}
				return TaskAbandoned
			},
			want: TaskAbandoned,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTerminalEnv(t, tc.name, 1)
			if busy := v4BusySlots(t, env.db, env.node.ID); busy != 1 {
				t.Fatalf("grant 之后应恰好占 1 个槽，得到 %d", busy)
			}
			want := tc.drive(t, env)
			if want != tc.want {
				t.Fatalf("driven phase = %q, want %q", want, tc.want)
			}
			v4MustPhase(t, env.db, env.nsID, env.taskID, want)
			if leaks := terminalSlotLeaks(t, env.db); leaks != 0 {
				t.Fatalf("终态提交后仍有 %d 个物理槽钉在终态任务上（#926 不变式）", leaks)
			}
		})
	}
}

func TestAbandonPendingTaskLeavesNoSlot(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	c := v4Cap(t, db, nsID, "abandon-pending", 1)
	task := v4Task(t, db, nsID, c, "tr_abandon_pending", "")
	if err := db.RequestAbandon(ctx, task.ID, "", Now()); err != nil {
		t.Fatalf("request abandon: %v", err)
	}
	got := v4MustPhase(t, db, nsID, task.ID, TaskAbandoned)
	if got.Error == "" {
		t.Fatal("放弃必须把原因写进 error 列（终态原因可判别）")
	}
	if leaks := terminalSlotLeaks(t, db); leaks != 0 {
		t.Fatalf("放弃后仍有 %d 个物理槽钉在终态任务上", leaks)
	}
}

type terminalEnv struct {
	db      *DB
	nsID    string
	cap     *CapabilityVersion
	node    *Node
	taskID  string
	leaseID string
	attempt int
}

func newTerminalEnv(t *testing.T, name string, maxAttempts int) *terminalEnv {
	t.Helper()
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	c := capWithLimits(t, db, nsID, "terminal-"+name, maxAttempts, 1)
	node := v4Node(t, db, "terminal-"+name+"-node", 1)
	task := v4Task(t, db, nsID, c, "tr_terminal_"+name, "")
	leaseID, _, attempt := v4Grant(t, db, task.ID, node.ID, "asg-"+name)
	return &terminalEnv{db: db, nsID: nsID, cap: c, node: node, taskID: task.ID, leaseID: leaseID, attempt: attempt}
}

func reapAttemptForEnv(t *testing.T, env *terminalEnv) {
	t.Helper()
	in := v4ReapInput(t, env.db, env.node.ID, env.taskID, env.attempt)
	in.Now = Now()
	if _, err := env.db.ReapTaskAttempt(context.Background(), in); err != nil {
		t.Fatalf("reap task attempt: %v", err)
	}
	v4MustPhase(t, env.db, env.nsID, env.taskID, TaskRunning)
	if busy := v4BusySlots(t, env.db, env.node.ID); busy != 0 {
		t.Fatalf("回收之后物理槽应该已空，得到 %d", busy)
	}
}

func TestTerminalAfterReapKeepsAttemptFacts(t *testing.T) {
	cases := []struct {
		name      string
		drive     func(t *testing.T, env *terminalEnv) string
		wantPhase string
		wantErr   string
	}{
		{
			name: "result_after_reap",
			drive: func(t *testing.T, env *terminalEnv) string {
				reapAttemptForEnv(t, env)
				exit := 0
				if err := env.db.CompleteTaskAuthorized(context.Background(), v4Auth(t, env.db, env.node.ID),
					env.taskID, env.attempt, env.leaseID, Now(), TaskResult{
						Phase: TaskSucceeded, Artifacts: []protocol.TaskArtifact{}, ExitCode: &exit}); err != nil {
					t.Fatalf("complete task: %v", err)
				}
				return TaskSucceeded
			},
			wantPhase: TaskSucceeded,
		},
		{
			name: "lease_abandon_after_reap",
			drive: func(t *testing.T, env *terminalEnv) string {
				reapAttemptForEnv(t, env)
				running := v4MustPhase(t, env.db, env.nsID, env.taskID, TaskRunning)
				if _, _, err := env.db.RecoverLostLeases(context.Background(), *running.LeaseUntil+1); err != nil {
					t.Fatalf("recover lost leases: %v", err)
				}
				return TaskAbandoned
			},
			wantPhase: TaskAbandoned,
			wantErr:   protocol.ReasonMaxAttemptsExceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTerminalEnv(t, tc.name, 1)
			if got := tc.drive(t, env); got != tc.wantPhase {
				t.Fatalf("driven phase = %q, want %q", got, tc.wantPhase)
			}
			v4MustPhase(t, env.db, env.nsID, env.taskID, tc.wantPhase)
			att, err := env.db.GetTaskAttempt(context.Background(), env.taskID, env.attempt)
			if err != nil {
				t.Fatalf("get attempt: %v", err)
			}
			if att.Phase != tc.wantPhase {
				t.Fatalf("attempt phase = %q, want %q（先回收后终局也必须落 attempt 终态）", att.Phase, tc.wantPhase)
			}
			if att.Error != tc.wantErr {
				t.Fatalf("attempt error = %q, want %q", att.Error, tc.wantErr)
			}
			if att.ReapedAt == nil {
				t.Fatal("先回收再终局不该丢掉 reaped 事实")
			}
			if leaks := terminalSlotLeaks(t, env.db); leaks != 0 {
				t.Fatalf("终局后仍有 %d 个物理槽钉在终态任务上", leaks)
			}
		})
	}
}

func TestStopPendingTaskReleasesQueuedSuccessor(t *testing.T) {
	cases := []struct {
		name string
		stop func(t *testing.T, e *ingressEnv, taskID string)
	}{
		{
			name: "cancel",
			stop: func(t *testing.T, e *ingressEnv, taskID string) {
				if err := e.db.RequestCancel(context.Background(), taskID, "", Now()); err != nil {
					t.Fatalf("request cancel: %v", err)
				}
			},
		},
		{
			name: "abandon",
			stop: func(t *testing.T, e *ingressEnv, taskID string) {
				if err := e.db.AbandonPendingTask(context.Background(), e.nsID, taskID, ""); err != nil {
					t.Fatalf("abandon pending: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newIngressEnv(t)
			ctx := context.Background()
			accept := func(trace, key, policy string, now int64) string {
				task := e.normalTask()
				task.ConcurrencyKey = key
				task.ConcurrencyPolicy = policy
				in := e.inputs("deliver-"+trace, trace, "entry", now)
				in.Tasks = []*Task{task}
				in.Failures, in.Prunes = nil, nil
				raw, first, err := e.db.AcceptSourceEvent(ctx, in)
				if err != nil || !first {
					t.Fatalf("accept %s: first=%v err=%v", trace, first, err)
				}
				var receipt SourceEventReceipt
				if err := json.Unmarshal(raw, &receipt); err != nil {
					t.Fatalf("decode receipt: %v", err)
				}
				if len(receipt.Tasks) != 1 {
					t.Fatalf("%s 应建 1 个任务，得到 %+v", trace, receipt.Tasks)
				}
				return receipt.Tasks[0].TaskID
			}
			predecessor := accept("tr_pred_"+tc.name, "issue-926", "skip", 1000)
			successor := accept("tr_succ_"+tc.name, "issue-926", "queue", 1100)
			queued, err := e.db.GetTask(ctx, e.nsID, successor)
			if err != nil {
				t.Fatalf("读后继任务: %v", err)
			}
			if queued.WaitingReason != WaitingForPredecessor {
				t.Fatalf("后继应挂 waiting_for_predecessor：%+v", queued)
			}
			tc.stop(t, e, predecessor)
			got, err := e.db.GetTask(ctx, e.nsID, successor)
			if err != nil {
				t.Fatalf("读后继任务: %v", err)
			}
			if got.WaitingReason != "" || got.NextAttemptAt != nil {
				t.Fatalf("前驱终止后后继必须被放行：reason=%q next=%v", got.WaitingReason, got.NextAttemptAt)
			}
		})
	}
}
