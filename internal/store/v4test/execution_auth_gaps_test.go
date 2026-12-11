package v4test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func TestExecutionGapsGrantLeaseRejections(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "exec-gaps-grant")
	c := lifeCycleCap(t, db, ns, "gaps-grant", true, 3)
	node := newNode(t, db, "gaps-grant-node", 2)
	auth := nodeAuthByID(t, db, node.ID)
	now := store.Now()
	task := newTask(t, db, ns, c, "gaps-grant", "")
	slot := freeSlot(t, db, node.ID)

	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, "", "asg", 1, slot, now); err == nil || !strings.Contains(err.Error(), "taskID required") {
		t.Fatalf("empty taskID = %v, want taskID required text", err)
	}
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, store.NodeAuthorization{}, task.ID, "asg", 1, slot, now); !errors.Is(err, store.ErrNodeIdentityMismatch) {
		t.Fatalf("anonymous identity = %v, want ErrNodeIdentityMismatch", err)
	}
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, task.ID, "asg", 0, slot, now); !errors.Is(err, store.ErrNoAssignment) {
		t.Fatalf("proposedAttempt 0 = %v, want ErrNoAssignment", err)
	}
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, task.ID, "asg", -2, slot, now); !errors.Is(err, store.ErrNoAssignment) {
		t.Fatalf("negative proposedAttempt = %v, want ErrNoAssignment", err)
	}
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, task.ID, "asg", 1, -1, now); !errors.Is(err, store.ErrSlotUnavailable) {
		t.Fatalf("slot -1 = %v, want ErrSlotUnavailable", err)
	}
	if busySlots(t, db, node.ID) != 0 {
		t.Fatalf("pre-check rejections consumed slots: busy=%d", busySlots(t, db, node.ID))
	}

	if err := db.AssignTaskAt(ctx, task.ID, node.ID, "asg", 1, now); err != nil {
		t.Fatalf("assign: %v", err)
	}
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, task.ID, "other-asg", 1, slot, now); !errors.Is(err, store.ErrNoAssignment) {
		t.Fatalf("wrong assignment = %v, want ErrNoAssignment", err)
	}
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, task.ID, "asg", 2, slot, now); !errors.Is(err, store.ErrNoAssignment) {
		t.Fatalf("wrong proposedAttempt = %v, want ErrNoAssignment", err)
	}
	still := mustPhase(t, db, ns, task.ID, store.TaskPending)
	if still.AssignmentID != "asg" || still.ProposedAttempt != 1 || still.NodeID == nil || *still.NodeID != node.ID {
		t.Fatalf("stale grant cleared the live assignment: %+v", still)
	}
	if busySlots(t, db, node.ID) != 0 {
		t.Fatalf("stale grants consumed slots: busy=%d", busySlots(t, db, node.ID))
	}

	if _, err := db.Exec(`UPDATE tasks SET assignment_expires_at=? WHERE id=?`, now-1, task.ID); err != nil {
		t.Fatalf("expire assignment: %v", err)
	}
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, task.ID, "asg", 1, slot, now); !errors.Is(err, store.ErrNoAssignment) {
		t.Fatalf("expired assignment = %v, want ErrNoAssignment", err)
	}
	cleared := mustPhase(t, db, ns, task.ID, store.TaskPending)
	if cleared.AssignmentID != "" || cleared.ProposedAttempt != 0 || cleared.NodeID != nil || cleared.AssignmentExpiresAt != nil {
		t.Fatalf("expired assignment not cleared: %+v", cleared)
	}
	if busySlots(t, db, node.ID) != 0 {
		t.Fatalf("expired assignment consumed slots: busy=%d", busySlots(t, db, node.ID))
	}

	cancelling := newTask(t, db, ns, c, "gaps-grant-cancel", "")
	if err := db.AssignTaskAt(ctx, cancelling.ID, node.ID, "asg-cancel", 1, now); err != nil {
		t.Fatalf("assign cancelling: %v", err)
	}
	if _, err := db.Exec(`UPDATE tasks SET cancel_requested_at=?, cancel_reason=?, stop_intent=? WHERE id=?`,
		now, protocol.ReasonCancelledByUser, store.StopIntentCancel, cancelling.ID); err != nil {
		t.Fatalf("mark cancel requested: %v", err)
	}
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, cancelling.ID, "asg-cancel", 1, slot, now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("cancel requested pending task = %v, want ErrInvalidTransition", err)
	}
	pendingCancel := mustPhase(t, db, ns, cancelling.ID, store.TaskPending)
	if pendingCancel.AssignmentID != "asg-cancel" || pendingCancel.CancelRequestedAt == nil {
		t.Fatalf("cancel rejection rewrote pending facts: %+v", pendingCancel)
	}

	running := newTask(t, db, ns, c, "gaps-grant-running", "")
	lease, _, attempt := grant(t, db, running.ID, node.ID, "asg-running")
	if _, _, _, _, _, err := db.GrantLeaseAuthorized(ctx, auth, running.ID, "asg-again", 1, freeSlot(t, db, node.ID), now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("already running task = %v, want ErrInvalidTransition", err)
	}
	live := mustPhase(t, db, ns, running.ID, store.TaskRunning)
	if live.LeaseID != lease || live.Attempt != attempt {
		t.Fatalf("rejected grant rewrote live lease: %+v (want lease=%s attempt=%d)", live, lease, attempt)
	}
	if busySlots(t, db, node.ID) != 1 {
		t.Fatalf("rejected grant consumed an extra slot: busy=%d", busySlots(t, db, node.ID))
	}
}

func TestExecutionGapsRenewLeaseRejections(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "exec-gaps-renew")
	c := lifeCycleCap(t, db, ns, "gaps-renew", true, 5)
	node := newNode(t, db, "gaps-renew-node", 3)
	auth := nodeAuthByID(t, db, node.ID)
	task := newTask(t, db, ns, c, "gaps-renew", "")
	lease, _, attempt := grant(t, db, task.ID, node.ID, "asg-renew")

	leaseUntil := func(id string) int64 {
		t.Helper()
		got, err := db.GetTask(ctx, ns, id)
		if err != nil {
			t.Fatalf("read task %s: %v", id, err)
		}
		if got.LeaseUntil == nil {
			t.Fatalf("task %s has no lease_until", id)
		}
		return *got.LeaseUntil
	}
	expiry := leaseUntil(task.ID)

	if _, err := db.RenewLeaseAuthorized(ctx, auth, "", attempt, lease, expiry-1); err == nil || !strings.Contains(err.Error(), "taskID/leaseID required") {
		t.Fatalf("empty taskID = %v, want taskID/leaseID required text", err)
	}
	if _, err := db.RenewLeaseAuthorized(ctx, auth, task.ID, attempt, "", expiry-1); err == nil || !strings.Contains(err.Error(), "taskID/leaseID required") {
		t.Fatalf("empty leaseID = %v, want taskID/leaseID required text", err)
	}
	if _, err := db.RenewLeaseAuthorized(ctx, store.NodeAuthorization{}, task.ID, attempt, lease, expiry-1); !errors.Is(err, store.ErrNodeIdentityMismatch) {
		t.Fatalf("anonymous identity = %v, want ErrNodeIdentityMismatch", err)
	}
	if _, err := db.RenewLeaseAuthorized(ctx, auth, task.ID, attempt+1, lease, expiry-1); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("wrong attempt = %v, want ErrLeaseMismatch", err)
	}
	if _, err := db.RenewLeaseAuthorized(ctx, auth, task.ID, attempt, "lse_bogus", expiry-1); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("wrong lease = %v, want ErrLeaseMismatch", err)
	}
	if _, err := db.RenewLeaseAuthorized(ctx, auth, task.ID, attempt, lease, expiry); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("now==lease_until = %v, want ErrLeaseMismatch", err)
	}
	if got := leaseUntil(task.ID); got != expiry {
		t.Fatalf("rejected renews pushed lease_until to %d, want unchanged %d", got, expiry)
	}

	renewed, err := db.RenewLeaseAuthorized(ctx, auth, task.ID, attempt, lease, expiry-1)
	if err != nil {
		t.Fatalf("renew before expiry: %v", err)
	}
	want := expiry - 1 + int64(protocol.LeaseTTL.Seconds())
	if renewed != want {
		t.Fatalf("renewed until = %d, want %d", renewed, want)
	}
	if got := leaseUntil(task.ID); got != renewed || got <= expiry {
		t.Fatalf("lease_until = %d, want strictly greater than %d (and %d)", got, expiry, renewed)
	}

	cancelled := newTask(t, db, ns, c, "gaps-renew-cancel", "")
	cancelLease, _, cancelAttempt := grant(t, db, cancelled.ID, node.ID, "asg-renew-cancel")
	cancelExpiry := leaseUntil(cancelled.ID)
	if err := db.RequestCancel(ctx, cancelled.ID, protocol.ReasonCancelledByUser, store.Now()); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	if _, err := db.RenewLeaseAuthorized(ctx, auth, cancelled.ID, cancelAttempt, cancelLease, cancelExpiry-1); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("cancel in flight = %v, want ErrLeaseMismatch", err)
	}
	after := mustPhase(t, db, ns, cancelled.ID, store.TaskRunning)
	if after.LeaseUntil == nil || *after.LeaseUntil != cancelExpiry {
		t.Fatalf("cancelled renew pushed lease_until: %+v (want %d)", after.LeaseUntil, cancelExpiry)
	}
	if after.CancelRequestedAt == nil {
		t.Fatalf("cancel fact lost: %+v", after)
	}
}

func TestExecutionGapsCompleteResultRejections(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "exec-gaps-complete")
	c := capWithPinnedMaxPerNode(t, db, ns, "gaps-complete", 4, 5)
	node := newNode(t, db, "gaps-complete-node", 4)
	auth := nodeAuthByID(t, db, node.ID)
	task := newTask(t, db, ns, c, "gaps-complete", "")
	lease, _, attempt := grant(t, db, task.ID, node.ID, "asg-complete")

	for _, phase := range []string{store.TaskRunning, store.TaskPending, store.TaskCancelled, ""} {
		if _, err := db.CompleteTaskClassifiedAuthorized(ctx, auth, task.ID, attempt, lease, store.Now(),
			store.TaskResult{Phase: phase}); !errors.Is(err, store.ErrInvalidTransition) {
			t.Fatalf("result phase %q = %v, want ErrInvalidTransition", phase, err)
		}
	}
	if _, err := db.CompleteTaskClassifiedAuthorized(ctx, store.NodeAuthorization{}, task.ID, attempt, lease, store.Now(),
		store.TaskResult{Phase: store.TaskSucceeded}); !errors.Is(err, store.ErrNodeIdentityMismatch) {
		t.Fatalf("anonymous identity = %v, want ErrNodeIdentityMismatch", err)
	}
	if _, err := db.CompleteTaskClassifiedAuthorized(ctx, auth, task.ID, attempt+7, lease, store.Now(),
		store.TaskResult{Phase: store.TaskSucceeded}); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("attempt without history = %v, want ErrLeaseMismatch", err)
	}
	mustPhase(t, db, ns, task.ID, store.TaskRunning)

	other := newTask(t, db, ns, c, "gaps-complete-other", "")
	otherLease, _, otherAttempt := grant(t, db, other.ID, node.ID, "asg-complete-other")
	if _, err := db.CompleteTaskClassifiedAuthorized(ctx, auth, task.ID, attempt, otherLease, store.Now(),
		store.TaskResult{Phase: store.TaskSucceeded}); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("foreign lease = %v, want ErrLeaseMismatch", err)
	}
	if _, err := db.CompleteTaskClassifiedAuthorized(ctx, auth, other.ID, otherAttempt, lease, store.Now(),
		store.TaskResult{Phase: store.TaskSucceeded}); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("foreign lease on own attempt = %v, want ErrLeaseMismatch", err)
	}
	otherLive := mustPhase(t, db, ns, other.ID, store.TaskRunning)
	if otherLive.ResultAcceptedAt != nil || otherLive.Reported {
		t.Fatalf("rejected result was recorded: %+v", otherLive)
	}

	expired := newTask(t, db, ns, c, "gaps-complete-expired", "")
	expiredLease, _, expiredAttempt := grant(t, db, expired.ID, node.ID, "asg-complete-expired")
	leaseRow, err := db.GetTask(ctx, ns, expired.ID)
	if err != nil || leaseRow.LeaseUntil == nil {
		t.Fatalf("read lease: %+v err=%v", leaseRow, err)
	}
	expiredAt := *leaseRow.LeaseUntil - 1
	if _, err := db.Exec(`UPDATE tasks SET lease_until=? WHERE id=?`, expiredAt, expired.ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if _, err := db.CompleteTaskClassifiedAuthorized(ctx, auth, expired.ID, expiredAttempt, expiredLease, *leaseRow.LeaseUntil,
		store.TaskResult{Phase: store.TaskSucceeded}); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("expired lease result = %v, want ErrLeaseMismatch", err)
	}
	expiredLive := mustPhase(t, db, ns, expired.ID, store.TaskRunning)
	if expiredLive.Phase != store.TaskRunning || expiredLive.ResultAcceptedAt != nil || expiredLive.Reported {
		t.Fatalf("expired lease result wrote terminal facts: %+v", expiredLive)
	}
	expiredAttemptRow, err := db.GetTaskAttempt(ctx, expired.ID, expiredAttempt)
	if err != nil || expiredAttemptRow.ResultAcceptedAt != nil || expiredAttemptRow.ReapedAt != nil {
		t.Fatalf("expired lease result wrote attempt facts: %+v err=%v", expiredAttemptRow, err)
	}

	duplicate := newTask(t, db, ns, c, "gaps-complete-duplicate", "")
	duplicateLease, _, duplicateAttempt := grant(t, db, duplicate.ID, node.ID, "asg-complete-duplicate")
	result := store.TaskResult{Phase: store.TaskSucceeded, Summary: "same fact"}
	if disposition, err := db.CompleteTaskClassifiedAuthorized(ctx, auth, duplicate.ID, duplicateAttempt, duplicateLease, store.Now(), result); err != nil || disposition != store.TaskResultRecorded {
		t.Fatalf("first result: disposition=%s err=%v", disposition, err)
	}
	beforeTask, err := db.GetTask(ctx, ns, duplicate.ID)
	if err != nil || beforeTask.ResultAcceptedAt == nil {
		t.Fatalf("read accepted task: %+v err=%v", beforeTask, err)
	}
	beforeAttempt, err := db.GetTaskAttempt(ctx, duplicate.ID, duplicateAttempt)
	if err != nil || beforeAttempt.ResultAcceptedAt == nil {
		t.Fatalf("read accepted attempt: %+v err=%v", beforeAttempt, err)
	}
	beforeSlots := busySlots(t, db, node.ID)
	beforeFacts := registryFacts(t, db)

	disposition, err := db.CompleteTaskClassifiedAuthorized(ctx, auth, duplicate.ID, duplicateAttempt, duplicateLease, store.Now()+100, result)
	if err != nil || disposition != store.TaskResultDuplicate {
		t.Fatalf("same fact replay: disposition=%s err=%v", disposition, err)
	}
	afterTask, err := db.GetTask(ctx, ns, duplicate.ID)
	if err != nil {
		t.Fatalf("read task after replay: %v", err)
	}
	if afterTask.ResultAcceptedAt == nil || *afterTask.ResultAcceptedAt != *beforeTask.ResultAcceptedAt {
		t.Fatalf("task result_accepted_at = %v, want unchanged %d", afterTask.ResultAcceptedAt, *beforeTask.ResultAcceptedAt)
	}
	afterAttempt, err := db.GetTaskAttempt(ctx, duplicate.ID, duplicateAttempt)
	if err != nil {
		t.Fatalf("read attempt after replay: %v", err)
	}
	if afterAttempt.ResultAcceptedAt == nil || *afterAttempt.ResultAcceptedAt != *beforeAttempt.ResultAcceptedAt {
		t.Fatalf("attempt result_accepted_at = %v, want unchanged %d", afterAttempt.ResultAcceptedAt, *beforeAttempt.ResultAcceptedAt)
	}
	if busySlots(t, db, node.ID) != beforeSlots {
		t.Fatalf("replay released slots: busy=%d, want %d", busySlots(t, db, node.ID), beforeSlots)
	}
	if !reflect.DeepEqual(beforeFacts, registryFacts(t, db)) {
		t.Fatal("duplicate replay wrote facts")
	}

	different := result
	different.Summary = "different fact"
	if _, err := db.CompleteTaskClassifiedAuthorized(ctx, auth, duplicate.ID, duplicateAttempt, duplicateLease, store.Now()+200, different); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("different fact replay = %v, want ErrInvalidTransition", err)
	}
	if !reflect.DeepEqual(beforeFacts, registryFacts(t, db)) {
		t.Fatal("different fact replay wrote facts")
	}
}

func TestExecutionGapsAckCancelRejectionsAndIdempotence(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	ns := newNS(t, db, "exec-gaps-ack")
	c := lifeCycleCap(t, db, ns, "gaps-ack", true, 3)
	node := newNode(t, db, "gaps-ack-node", 2)
	auth := nodeAuthByID(t, db, node.ID)
	task := newTask(t, db, ns, c, "gaps-ack", "")
	_, _, attempt := grant(t, db, task.ID, node.ID, "asg-ack")
	if err := db.RequestCancel(ctx, task.ID, protocol.ReasonCancelledByUser, store.Now()); err != nil {
		t.Fatalf("request cancel: %v", err)
	}
	before, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil {
		t.Fatalf("read attempt: %v", err)
	}
	base := ackReapInput(t, db, node.ID, task.ID, attempt)
	base.Now = store.Now()

	badBindings := []struct {
		name string
		edit func(in *store.ReapedInputs)
	}{
		{"lease", func(in *store.ReapedInputs) { in.LeaseID = "lse_bogus" }},
		{"slot", func(in *store.ReapedInputs) { in.Slot = in.Slot + 1 }},
		{"instance", func(in *store.ReapedInputs) { in.InstanceID = "inst_bogus" }},
	}
	for _, tc := range badBindings {
		bad := base
		tc.edit(&bad)
		if err := db.AckCancelAuthorized(ctx, auth, bad, true); !errors.Is(err, store.ErrLeaseMismatch) {
			t.Fatalf("wrong %s ack = %v, want ErrLeaseMismatch", tc.name, err)
		}
	}
	badNode := base
	badNode.NodeID = "nd_bogus"
	if err := db.AckCancelAuthorized(ctx, auth, badNode, true); !errors.Is(err, store.ErrNodeIdentityMismatch) {
		t.Fatalf("wrong node ack = %v, want ErrNodeIdentityMismatch", err)
	}
	badToken := base
	badToken.NodeTokenHash = store.HashNodeToken("rotated")
	if err := db.AckCancelAuthorized(ctx, auth, badToken, true); !errors.Is(err, store.ErrNodeIdentityMismatch) {
		t.Fatalf("wrong token ack = %v, want ErrNodeIdentityMismatch", err)
	}
	if busySlots(t, db, node.ID) != 1 {
		t.Fatalf("rejected acks released slots: busy=%d", busySlots(t, db, node.ID))
	}
	if got, err := db.GetTaskAttempt(ctx, task.ID, attempt); err != nil || !reflect.DeepEqual(before, got) {
		t.Fatalf("rejected acks rewrote attempt: %+v err=%v", got, err)
	}

	if err := db.AckCancelAuthorized(ctx, auth, base, false); err != nil {
		t.Fatalf("reaped=false ack: %v", err)
	}
	unreaped := mustPhase(t, db, ns, task.ID, store.TaskRunning)
	if unreaped.CancelRequestedAt == nil || unreaped.Phase != store.TaskRunning {
		t.Fatalf("reaped=false changed phase: %+v", unreaped)
	}
	if got, err := db.GetTaskAttempt(ctx, task.ID, attempt); err != nil || !reflect.DeepEqual(before, got) || got.ReapedAt != nil {
		t.Fatalf("reaped=false wrote attempt facts: %+v err=%v", got, err)
	}
	if busySlots(t, db, node.ID) != 1 {
		t.Fatalf("reaped=false released the slot: busy=%d", busySlots(t, db, node.ID))
	}

	if err := db.AckCancelAuthorized(ctx, auth, base, true); err != nil {
		t.Fatalf("reaped=true ack: %v", err)
	}
	mustPhase(t, db, ns, task.ID, store.TaskCancelled)
	finalled, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil || finalled.ReapedAt == nil || *finalled.ReapedAt != base.Now {
		t.Fatalf("first reaped ack did not record reaped_at=%d: %+v err=%v", base.Now, finalled, err)
	}
	if busySlots(t, db, node.ID) != 0 {
		t.Fatalf("reaped=true kept the slot: busy=%d", busySlots(t, db, node.ID))
	}

	replay := base
	replay.Now = base.Now + 1000
	replay.Reason = "duplicate_ack"
	if err := db.AckCancelAuthorized(ctx, auth, replay, true); err != nil {
		t.Fatalf("repeated ack: %v", err)
	}
	replayed, err := db.GetTaskAttempt(ctx, task.ID, attempt)
	if err != nil || !reflect.DeepEqual(finalled, replayed) {
		t.Fatalf("repeated ack rewrote attempt:\n before %+v\n  after %+v err=%v", finalled, replayed, err)
	}
	if replayed.ReapedAt == nil || *replayed.ReapedAt != base.Now {
		t.Fatalf("repeated ack moved reaped_at to %v, want %d", replayed.ReapedAt, base.Now)
	}
	mustPhase(t, db, ns, task.ID, store.TaskCancelled)
}
