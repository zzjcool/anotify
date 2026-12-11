package v4test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
)

func TestArtifactGapsValidateInputRejections(t *testing.T) {
	db, _, _, _, _, auth := uploadFixture(t)
	ctx := context.Background()

	noTask := artifactInput(auth, "a", 1)
	noTask.TaskID = ""
	if _, err := db.BeginArtifactUpload(ctx, auth, noTask); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("empty taskId = %v, want ErrLeaseMismatch", err)
	}
	noAttempt := artifactInput(auth, "a", 1)
	noAttempt.Attempt = 0
	if _, err := db.BeginArtifactUpload(ctx, auth, noAttempt); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("attempt 0 = %v, want ErrLeaseMismatch", err)
	}
	negativeAttempt := artifactInput(auth, "a", 1)
	negativeAttempt.Attempt = -1
	if _, err := db.BeginArtifactUpload(ctx, auth, negativeAttempt); !errors.Is(err, store.ErrLeaseMismatch) {
		t.Fatalf("attempt -1 = %v, want ErrLeaseMismatch", err)
	}
	badPath := artifactInput(auth, "a/../b", 1)
	if _, err := db.BeginArtifactUpload(ctx, auth, badPath); !errors.Is(err, store.ErrArtifactPathInvalid) {
		t.Fatalf("invalid path = %v, want ErrArtifactPathInvalid", err)
	}
	badHash := artifactInput(auth, "a", 1)
	badHash.SHA256 = strings.Repeat("A", 64)
	if _, err := db.BeginArtifactUpload(ctx, auth, badHash); !errors.Is(err, store.ErrArtifactHashMismatch) {
		t.Fatalf("uppercase sha = %v, want ErrArtifactHashMismatch", err)
	}
	negativeSize := artifactInput(auth, "a", -1)
	_, err := db.BeginArtifactUpload(ctx, auth, negativeSize)
	if err == nil || !strings.Contains(err.Error(), "nonnegative") {
		t.Fatalf("negative size = %v, want nonnegative error text", err)
	}
	oversize := artifactInput(auth, "a", protocol.MaxArtifactTransferBytes+1)
	if _, err := db.BeginArtifactUpload(ctx, auth, oversize); !errors.Is(err, store.ErrArtifactTooLarge) {
		t.Fatalf("oversize = %v, want ErrArtifactTooLarge", err)
	}

	if n := countUploadRows(t, db); n != 0 {
		t.Fatalf("rejected inputs left %d upload tickets", n)
	}
	if n := countManifestRows(t, db, auth.TaskID, auth.Attempt); n != 0 {
		t.Fatalf("rejected inputs left %d manifest rows", n)
	}
}

func countUploadRows(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM task_artifact_uploads`).Scan(&n); err != nil {
		t.Fatalf("count upload tickets: %v", err)
	}
	return n
}

func countManifestRows(t *testing.T, db *store.DB, taskID string, attempt int) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM task_artifact_manifests WHERE task_id=? AND attempt=?`, taskID, attempt).Scan(&n); err != nil {
		t.Fatalf("count manifest rows: %v", err)
	}
	return n
}

func countResultRefs(t *testing.T, db *store.DB, taskID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM task_artifact_manifests WHERE task_id=? AND result_ref=1`, taskID).Scan(&n); err != nil {
		t.Fatalf("count result refs: %v", err)
	}
	return n
}

func TestArtifactGapsCanonicalManifestRejections(t *testing.T) {
	db, ns, _, node, task, auth := uploadFixture(t)
	ctx := context.Background()
	nodeAuth := store.NodeAuthorization{NodeID: node.ID, NodeTokenHash: node.TokenHash}
	sha := strings.Repeat("a", 64)
	tooMany := make([]protocol.TaskArtifact, 0, protocol.MaxArtifactTransferItems+1)
	for i := 0; i <= protocol.MaxArtifactTransferItems; i++ {
		tooMany = append(tooMany, protocol.TaskArtifact{Path: fmt.Sprintf("many-%02d", i), SHA256: sha})
	}

	refs := []struct {
		name      string
		artifacts []protocol.TaskArtifact
		want      error
	}{
		{"invalid-path", []protocol.TaskArtifact{{Path: "a/../b", SHA256: sha}}, store.ErrArtifactPathInvalid},
		{"invalid-sha", []protocol.TaskArtifact{{Path: "a", SHA256: "not-a-sha"}}, store.ErrArtifactHashMismatch},
		{"duplicate-path", []protocol.TaskArtifact{{Path: "a", SHA256: sha}, {Path: "a", SHA256: sha}}, store.ErrArtifactConflict},
		{"too-many-items", tooMany, store.ErrArtifactTooLarge},
		{"unuploaded-ref", []protocol.TaskArtifact{{Path: "a", SHA256: sha}}, store.ErrArtifactReference},
	}
	for _, tc := range refs {
		err := db.CompleteTaskAuthorized(ctx, nodeAuth, task.ID, auth.Attempt, auth.LeaseID, auth.Now,
			store.TaskResult{Phase: store.TaskSucceeded, Artifacts: tc.artifacts})
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s = %v, want %v", tc.name, err, tc.want)
		}
		mustPhase(t, db, ns, task.ID, store.TaskRunning)
		if n := countResultRefs(t, db, task.ID); n != 0 {
			t.Fatalf("%s recorded %d result refs", tc.name, n)
		}
	}

	registerInput(t, db, auth, artifactInput(auth, "a", 4))
	if err := db.CompleteTaskAuthorized(ctx, nodeAuth, task.ID, auth.Attempt, auth.LeaseID, auth.Now,
		store.TaskResult{Phase: store.TaskSucceeded, Artifacts: []protocol.TaskArtifact{{Path: "a", SHA256: strings.Repeat("b", 64)}}}); !errors.Is(err, store.ErrArtifactReference) {
		t.Fatalf("sha mismatch = %v, want ErrArtifactReference", err)
	}
	if err := db.CompleteTaskAuthorized(ctx, nodeAuth, task.ID, auth.Attempt, auth.LeaseID, auth.Now,
		store.TaskResult{Phase: store.TaskFailed, Reason: protocol.ReasonArtifactUploadFailed, Artifacts: []protocol.TaskArtifact{}}); !errors.Is(err, store.ErrArtifactReference) {
		t.Fatalf("partial upload failure with dropped refs = %v, want ErrArtifactReference", err)
	}
	fresh := artifactInput(auth, "a", 5)
	if _, err := db.BeginArtifactUpload(ctx, auth, fresh); !errors.Is(err, store.ErrArtifactConflict) {
		t.Fatalf("same path different size = %v, want ErrArtifactConflict", err)
	}
	mustPhase(t, db, ns, task.ID, store.TaskRunning)
	if n := countResultRefs(t, db, task.ID); n != 0 {
		t.Fatalf("rejected results recorded %d refs", n)
	}
}

func TestArtifactGapsCanonicalManifestSortsPaths(t *testing.T) {
	db, ns, _, node, task, auth := uploadFixture(t)
	ctx := context.Background()
	zIn := artifactInput(auth, "z/out.txt", 3)
	registerInput(t, db, auth, zIn)
	aIn := artifactInput(auth, "a/out.txt", 7)
	registerInput(t, db, auth, aIn)
	reversed := []protocol.TaskArtifact{{Path: zIn.Path, SHA256: zIn.SHA256}, {Path: aIn.Path, SHA256: aIn.SHA256}}
	want := []protocol.TaskArtifact{{Path: aIn.Path, SHA256: aIn.SHA256}, {Path: zIn.Path, SHA256: zIn.SHA256}}
	if err := db.CompleteTaskAuthorized(ctx, store.NodeAuthorization{NodeID: node.ID, NodeTokenHash: node.TokenHash},
		task.ID, auth.Attempt, auth.LeaseID, auth.Now,
		store.TaskResult{Phase: store.TaskSucceeded, Artifacts: reversed}); err != nil {
		t.Fatalf("complete out-of-order refs: %v", err)
	}
	got, err := db.GetTask(ctx, ns, task.ID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if !reflect.DeepEqual(got.Artifacts, want) {
		t.Fatalf("task artifacts = %+v, want path ascending %+v", got.Artifacts, want)
	}
	attempt, err := db.GetTaskAttempt(ctx, task.ID, auth.Attempt)
	if err != nil {
		t.Fatalf("read attempt: %v", err)
	}
	if !reflect.DeepEqual(attempt.Artifacts, want) {
		t.Fatalf("attempt artifacts = %+v, want path ascending %+v", attempt.Artifacts, want)
	}
}

func TestArtifactGapsRegisterRejections(t *testing.T) {
	db, _, _, _, _, auth := uploadFixture(t)
	ctx := context.Background()

	if _, _, err := db.RegisterArtifactUpload(ctx, auth, nil, "", 0); !errors.Is(err, store.ErrArtifactUploadExpired) {
		t.Fatalf("nil ticket = %v, want ErrArtifactUploadExpired", err)
	}
	if _, _, err := db.RegisterArtifactUpload(ctx, auth, &store.ArtifactUpload{}, "", 0); !errors.Is(err, store.ErrArtifactUploadExpired) {
		t.Fatalf("zero ticket = %v, want ErrArtifactUploadExpired", err)
	}
	if err := db.AbortArtifactUpload(ctx, nil); !errors.Is(err, store.ErrArtifactUploadExpired) {
		t.Fatalf("abort nil ticket = %v, want ErrArtifactUploadExpired", err)
	}

	in := artifactInput(auth, "stream", 10)
	ticket, err := db.BeginArtifactUpload(ctx, auth, in)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, _, err := db.RegisterArtifactUpload(ctx, auth, ticket, strings.Repeat("b", 64), in.Size); !errors.Is(err, store.ErrArtifactHashMismatch) {
		t.Fatalf("actual sha mismatch = %v, want ErrArtifactHashMismatch", err)
	}
	if _, _, err := db.RegisterArtifactUpload(ctx, auth, ticket, in.SHA256, in.Size-1); !errors.Is(err, store.ErrArtifactHashMismatch) {
		t.Fatalf("actual size mismatch = %v, want ErrArtifactHashMismatch", err)
	}
	if _, _, err := db.RegisterArtifactUpload(ctx, auth, ticket, in.SHA256, protocol.MaxArtifactTransferBytes+1); !errors.Is(err, store.ErrArtifactTooLarge) {
		t.Fatalf("actual size over limit = %v, want ErrArtifactTooLarge", err)
	}
	if _, _, err := db.RegisterArtifactUpload(ctx, auth, ticket, in.SHA256, -1); !errors.Is(err, store.ErrArtifactTooLarge) {
		t.Fatalf("actual negative size = %v, want ErrArtifactTooLarge", err)
	}
	if n := countManifestRows(t, db, auth.TaskID, auth.Attempt); n != 0 {
		t.Fatalf("rejected streams wrote %d manifest rows", n)
	}

	expiring := artifactInput(auth, "late", 1)
	lateTicket, err := db.BeginArtifactUpload(ctx, auth, expiring)
	if err != nil {
		t.Fatalf("begin expiring: %v", err)
	}
	late := auth
	late.Now = auth.Now + 30
	if _, _, err := db.RegisterArtifactUpload(ctx, late, lateTicket, expiring.SHA256, expiring.Size); !errors.Is(err, store.ErrArtifactUploadExpired) {
		t.Fatalf("ticket at expires_at = %v, want ErrArtifactUploadExpired", err)
	}
	if n := countUploadRows(t, db); n != 2 {
		t.Fatalf("expired ticket consumed: %d live tickets, want 2", n)
	}
	late.Now = auth.Now + 29
	if _, status, err := db.RegisterArtifactUpload(ctx, late, lateTicket, expiring.SHA256, expiring.Size); err != nil || status != protocol.ArtifactUploadStatusCreated {
		t.Fatalf("ticket one second before expiry: status=%d err=%v", status, err)
	}
}

func TestArtifactGapsRegisterQuotaRejections(t *testing.T) {
	t.Run("items", func(t *testing.T) {
		db, _, _, _, _, auth := uploadFixture(t)
		ctx := context.Background()
		for i := 0; i < protocol.MaxArtifactTransferItems; i++ {
			registerInput(t, db, auth, artifactInput(auth, fmt.Sprintf("item-%02d", i), 0))
		}
		extra := artifactInput(auth, "overflow-item", 0)
		ticket, err := db.BeginArtifactUpload(ctx, auth, extra)
		if err != nil {
			t.Fatalf("begin overflow: %v", err)
		}
		before := registryFacts(t, db)
		if _, _, err := db.RegisterArtifactUpload(ctx, auth, ticket, extra.SHA256, extra.Size); !errors.Is(err, store.ErrArtifactTooLarge) {
			t.Fatalf("item %d = %v, want ErrArtifactTooLarge", protocol.MaxArtifactTransferItems+1, err)
		}
		if !reflect.DeepEqual(before, registryFacts(t, db)) {
			t.Fatal("item quota rejection wrote facts")
		}
	})
	t.Run("bytes", func(t *testing.T) {
		db, _, _, _, _, auth := uploadFixture(t)
		ctx := context.Background()
		for i := 0; i < 4; i++ {
			registerInput(t, db, auth, artifactInput(auth, fmt.Sprintf("byte-%d", i), 16<<20))
		}
		extra := artifactInput(auth, "overflow-byte", 1)
		ticket, err := db.BeginArtifactUpload(ctx, auth, extra)
		if err != nil {
			t.Fatalf("begin overflow: %v", err)
		}
		before := registryFacts(t, db)
		if _, _, err := db.RegisterArtifactUpload(ctx, auth, ticket, extra.SHA256, extra.Size); !errors.Is(err, store.ErrArtifactTooLarge) {
			t.Fatalf("bytes over %d = %v, want ErrArtifactTooLarge", protocol.MaxAttemptArtifactBytes, err)
		}
		if !reflect.DeepEqual(before, registryFacts(t, db)) {
			t.Fatal("byte quota rejection wrote facts")
		}
	})
}

func TestArtifactGapsRegisterIdempotenceKeepsOwner(t *testing.T) {
	db, _, _, _, _, auth := uploadFixture(t)
	ctx := context.Background()
	in := artifactInput(auth, "same", 12)
	first, err := db.BeginArtifactUpload(ctx, auth, in)
	if err != nil {
		t.Fatalf("begin first: %v", err)
	}
	reg, err := db.RegisterArtifactUploadClassified(ctx, auth, first, in.SHA256, in.Size)
	if err != nil || reg.Status != protocol.ArtifactUploadStatusCreated {
		t.Fatalf("first registration: status=%d err=%v", reg.Status, err)
	}
	if reg.PublishedObjectID.String() != first.ObjectID().String() {
		t.Fatalf("first owner = %q, want ticket object %q", reg.PublishedObjectID.String(), first.ObjectID().String())
	}
	second, err := db.BeginArtifactUpload(ctx, auth, in)
	if err != nil {
		t.Fatalf("begin duplicate ticket: %v", err)
	}
	reg, err = db.RegisterArtifactUploadClassified(ctx, auth, second, in.SHA256, in.Size)
	if err != nil || reg.Status != protocol.ArtifactUploadStatusOK {
		t.Fatalf("duplicate registration: status=%d err=%v", reg.Status, err)
	}
	if reg.PublishedObjectID.String() != first.ObjectID().String() {
		t.Fatalf("duplicate owner = %q, want already registered %q", reg.PublishedObjectID.String(), first.ObjectID().String())
	}
	if reg.PublishedObjectID.String() == second.ObjectID().String() {
		t.Fatal("duplicate registration published the loser ticket object")
	}
	if n := countUploadRows(t, db); n != 0 {
		t.Fatalf("duplicate ticket survived: %d rows", n)
	}
	if n := countManifestRows(t, db, auth.TaskID, auth.Attempt); n != 1 {
		t.Fatalf("duplicate charged quota: %d manifest rows", n)
	}
	var owner string
	if err := db.QueryRow(`SELECT object_id FROM task_artifact_manifests WHERE task_id=? AND attempt=? AND path=?`,
		auth.TaskID, auth.Attempt, in.Path).Scan(&owner); err != nil {
		t.Fatalf("read manifest owner: %v", err)
	}
	if owner != first.ObjectID().String() {
		t.Fatalf("manifest owner = %q, want %q", owner, first.ObjectID().String())
	}

	conflicting := artifactInput(auth, in.Path, in.Size)
	conflicting.SHA256 = strings.Repeat("c", 64)
	if _, err := db.BeginArtifactUpload(ctx, auth, conflicting); !errors.Is(err, store.ErrArtifactConflict) {
		t.Fatalf("same path new sha = %v, want ErrArtifactConflict", err)
	}
	smaller := artifactInput(auth, in.Path, in.Size-1)
	if _, err := db.BeginArtifactUpload(ctx, auth, smaller); !errors.Is(err, store.ErrArtifactConflict) {
		t.Fatalf("same path new size = %v, want ErrArtifactConflict", err)
	}
}

func TestArtifactGapsListManifestEmptyIsEmptySlice(t *testing.T) {
	db, ns, _, _, task, auth := uploadFixture(t)
	ctx := context.Background()
	entries, err := db.ListArtifactManifest(ctx, ns, task.ID, auth.Attempt)
	if err != nil {
		t.Fatalf("list empty manifest: %v", err)
	}
	if entries == nil {
		t.Fatal("empty manifest returned nil, want []")
	}
	if !reflect.DeepEqual(entries, []store.ArtifactManifestEntry{}) {
		t.Fatalf("empty manifest = %#v, want []", entries)
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal empty manifest: %v", err)
	}
	if string(raw) != "[]" {
		t.Fatalf("empty manifest JSON = %s, want []", raw)
	}
}

func TestArtifactGapsDownloadRejectsAndSkipsExpiredLeadingRow(t *testing.T) {
	f := newD4Fixture(t)
	ctx := context.Background()
	objects := f.registerSameSHA(t, "a-old", "b-live")
	if _, err := f.db.GetTaskArtifactDownload(ctx, f.ns, f.task.ID, f.sha, f.auth.Now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unreported task = %v, want ErrNotFound", err)
	}
	if _, err := f.db.GetTaskArtifactDownload(ctx, f.ns, f.task.ID, "not-a-sha", f.auth.Now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("malformed sha = %v, want ErrNotFound", err)
	}
	f.complete(t, "a-old", "b-live")
	now := f.auth.Now
	f.expire(t, "a-old", "expiresAt", now)

	got, err := f.db.GetTaskArtifactDownload(ctx, f.ns, f.task.ID, f.sha, now)
	if err != nil {
		t.Fatalf("live sibling behind expired leading path: %v", err)
	}
	if got.Path != "b-live" {
		t.Fatalf("selected path = %q, want b-live", got.Path)
	}
	if got.ObjectID.String() != objects["b-live"].String() {
		t.Fatalf("selected object = %q, want %q", got.ObjectID.String(), objects["b-live"].String())
	}
	if got.ExpiredAt != nil {
		t.Fatalf("live entry carries expired_at=%d", *got.ExpiredAt)
	}

	all := newD4Fixture(t)
	all.registerSameSHA(t, "a-one", "b-two")
	all.complete(t, "a-one", "b-two")
	all.expire(t, "a-one", "expiredAt", all.auth.Now)
	all.expire(t, "b-two", "expiresAt", all.auth.Now)
	if _, err := all.db.GetTaskArtifactDownload(ctx, all.ns, all.task.ID, all.sha, all.auth.Now); !errors.Is(err, store.ErrArtifactExpired) {
		t.Fatalf("all expired = %v, want ErrArtifactExpired", err)
	}
}
