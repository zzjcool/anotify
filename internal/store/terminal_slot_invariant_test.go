package store

import (
	"context"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

// terminalSlotLeaks 数「终态任务仍钉着物理槽」的行（#926 的不变式）。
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
