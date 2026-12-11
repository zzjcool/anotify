package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sort"

	"github.com/zzjcool/anotify/internal/protocol"
)

// These errors belong to the existing artifact action, not a new resource kind.
var (
	ErrArtifactPathInvalid   = errors.New(protocol.ArtifactErrPathInvalid)
	ErrArtifactHashMismatch  = errors.New(protocol.ArtifactErrHashMismatch)
	ErrArtifactTooLarge      = errors.New(protocol.ArtifactErrTooLarge)
	ErrArtifactConflict      = errors.New(protocol.ArtifactErrConflict)
	ErrArtifactReference     = errors.New("artifact_reference_not_registered")
	ErrArtifactExpired       = errors.New("artifact_expired")
	ErrArtifactUploadExpired = errors.New("artifact_upload_expired")
)

// ArtifactObjectID is minted by the store, never from a caller path/hash; there is no string-to-ID constructor, and G3 uses String ONLY beneath its private system root.
type ArtifactObjectID struct{ id string }

func (id ArtifactObjectID) String() string { return id.id }

// ArtifactUpload is a bounded in-progress publication: the opaque ticket and object identity survive network
// I/O, no DB transaction does. G3 verifies the stream, publishes this object, then RegisterArtifactUpload; on
// rejection it aborts the ticket and GCs only revoked IDs. Store does no I/O.
type ArtifactUpload struct {
	id       string
	object   ArtifactObjectID
	response protocol.ArtifactUploadResponse
}

func (u *ArtifactUpload) ObjectID() ArtifactObjectID                { return u.object }
func (u *ArtifactUpload) Response() protocol.ArtifactUploadResponse { return u.response }

// ArtifactManifestEntry is persisted metadata, including expiry after bytes GC. ObjectID is internal system identity; never expose it in task JSON.
type ArtifactManifestEntry struct {
	TaskID       string           `json:"taskId"`
	Attempt      int              `json:"attempt"`
	NamespaceID  string           `json:"-"`
	CapabilityID string           `json:"-"`
	Path         string           `json:"path"`
	SHA256       string           `json:"sha256"`
	Size         int64            `json:"size"`
	ObjectID     ArtifactObjectID `json:"-"`
	PublishedAt  int64            `json:"publishedAt"`
	ExpiresAt    int64            `json:"expiresAt"`
	ExpiredAt    *int64           `json:"expiredAt"`
	ResultRef    bool             `json:"-"`
}

func validateArtifactInput(in protocol.ArtifactUploadResponse) error {
	if in.TaskID == "" || in.Attempt <= 0 {
		return ErrLeaseMismatch
	}
	if !protocol.ValidArtifactLogicalPath(in.Path) {
		return ErrArtifactPathInvalid
	}
	if !protocol.ValidArtifactSHA256(in.SHA256) {
		return ErrArtifactHashMismatch
	}
	if in.Size < 0 {
		return fmt.Errorf("artifact size must be nonnegative")
	}
	if in.Size > protocol.MaxArtifactTransferBytes {
		return ErrArtifactTooLarge
	}
	return nil
}

func uploadAuthOn(ctx context.Context, ex queryExec, auth EmitAuth, in protocol.ArtifactUploadResponse) error {
	if auth.TaskID != in.TaskID || auth.Attempt != in.Attempt || auth.AttemptToken == "" || auth.LeaseID == "" {
		return ErrAttemptTokenInvalid
	}
	return authorizeEmitOn(ctx, ex, auth)
}

// BeginArtifactUpload prechecks current credential, namespace, lease and token, then records a 30s active ticket protecting staging/metadata from GC; final registration repeats ALL authorization in its own writer transaction.
func (d *DB) BeginArtifactUpload(ctx context.Context, auth EmitAuth, in protocol.ArtifactUploadResponse) (*ArtifactUpload, error) {
	if err := validateArtifactInput(in); err != nil {
		return nil, err
	}
	if auth.Now == 0 {
		auth.Now = d.now()
	}
	var retv0 *ArtifactUpload
	if err := d.writeTx(ctx, "artifact upload", func(ex txExec) error {
		if err := uploadAuthOn(ctx, ex, auth, in); err != nil {
			return err
		}
		if _, _, err := registeredArtifactOn(ctx, ex, in); err != nil {
			return err
		}
		u := &ArtifactUpload{id: newID("upl"), object: ArtifactObjectID{id: newID("obj")}, response: in}
		if _, err := ex.execContext(ctx, `INSERT INTO task_artifact_objects(id,created_at) VALUES (?,?)`, u.object.id, auth.Now); err != nil {
			return fmt.Errorf("artifact object: %w", err)
		}
		if _, err := ex.execContext(ctx, `INSERT INTO task_artifact_uploads(id,task_id,attempt,path,sha256,size,object_id,expires_at) VALUES (?,?,?,?,?,?,?,?)`, u.id, in.TaskID, in.Attempt, in.Path, in.SHA256, in.Size, u.object.id, auth.Now+30); err != nil {
			return fmt.Errorf("artifact ticket: %w", err)
		}
		retv0 = u
		return nil
	}); err != nil {
		return nil, err
	}
	return retv0, nil
}

// registeredArtifactOn checks an exact logical key; identical bytes/size are idempotent, all other reuse conflicts. Authorization MUST run before this.
func registeredArtifactOn(ctx context.Context, ex queryExec, in protocol.ArtifactUploadResponse) (ArtifactObjectID, bool, error) {
	var hash, id string
	var size int64
	err := ex.queryRowContext(ctx, `SELECT sha256,size,object_id FROM task_artifact_manifests WHERE task_id=? AND attempt=? AND path=?`, in.TaskID, in.Attempt, in.Path).Scan(&hash, &size, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return ArtifactObjectID{}, false, nil
	}
	if err != nil {
		return ArtifactObjectID{}, false, fmt.Errorf("read registered artifact: %w", err)
	}
	if hash != in.SHA256 || size != in.Size {
		return ArtifactObjectID{}, false, ErrArtifactConflict
	}
	return ArtifactObjectID{id: id}, true, nil
}

// ArtifactUploadRegistration gives G3 the actual owner identity from the SAME registration transaction: a duplicate spool is not necessarily the winner, so never blindly remove u.ObjectID on 200 or on a late authorization failure.
type ArtifactUploadRegistration struct {
	Response          protocol.ArtifactUploadResponse
	Status            int
	PublishedObjectID ArtifactObjectID
}

// RegisterArtifactUploadClassified exposes atomic registration ownership for G3.
func (d *DB) RegisterArtifactUploadClassified(ctx context.Context, auth EmitAuth, u *ArtifactUpload, actualSHA256 string, actualSize int64) (ArtifactUploadRegistration, error) {
	var out ArtifactUploadRegistration
	var err error
	out.Response, out.Status, err = d.registerArtifactUpload(ctx, auth, u, actualSHA256, actualSize, &out.PublishedObjectID)
	return out, err
}

// RegisterArtifactUpload accepts ONLY a ticket minted by Begin, actual verified size/hash, and CURRENT session+token authorization. First acceptance is 201; the exact same task/attempt/path/hash/size is 200 without charging quota twice. Quota counts all registered logical items inside the same writer transaction.
func (d *DB) RegisterArtifactUpload(ctx context.Context, auth EmitAuth, u *ArtifactUpload, actualSHA256 string, actualSize int64) (protocol.ArtifactUploadResponse, int, error) {
	out, err := d.RegisterArtifactUploadClassified(ctx, auth, u, actualSHA256, actualSize)
	return out.Response, out.Status, err
}

func (d *DB) registerArtifactUpload(ctx context.Context, auth EmitAuth, u *ArtifactUpload, actualSHA256 string, actualSize int64, publishedObject *ArtifactObjectID) (protocol.ArtifactUploadResponse, int, error) {
	var empty protocol.ArtifactUploadResponse
	if u == nil || u.id == "" || u.object.id == "" {
		return empty, 0, ErrArtifactUploadExpired
	}
	in := u.response
	if err := validateArtifactInput(in); err != nil {
		return empty, 0, err
	}
	if actualSize < 0 || actualSize > protocol.MaxArtifactTransferBytes {
		return empty, 0, ErrArtifactTooLarge
	}
	if actualSHA256 != in.SHA256 || actualSize != in.Size {
		return empty, 0, ErrArtifactHashMismatch
	}
	if auth.Now == 0 {
		auth.Now = d.now()
	}
	var retv0 protocol.ArtifactUploadResponse
	var retv1 int
	if err := d.writeTx(ctx, "register artifact", func(ex txExec) error {
		var err error
		if err := uploadAuthOn(ctx, ex, auth, in); err != nil {
			return err
		}
		registeredObject, exists, err := registeredArtifactOn(ctx, ex, in)
		if err != nil {
			return err
		}
		if exists {
			// The new spool is not a manifest owner. Its object stays GC-visible.
			if _, err := ex.execContext(ctx, `DELETE FROM task_artifact_uploads WHERE id=?`, u.id); err != nil {
				return fmt.Errorf("finish duplicate upload: %w", err)
			}
			if err := ex.commit(); err != nil {
				return err
			}
			*publishedObject = registeredObject
			retv0 = in
			retv1 = protocol.ArtifactUploadStatusOK
			return nil
		}
		var expiry int64
		err = ex.queryRowContext(ctx, `SELECT expires_at FROM task_artifact_uploads WHERE id=? AND task_id=? AND attempt=? AND path=? AND sha256=? AND size=? AND object_id=?`, u.id, in.TaskID, in.Attempt, in.Path, in.SHA256, in.Size, u.object.id).Scan(&expiry)
		if errors.Is(err, sql.ErrNoRows) || err == nil && expiry <= auth.Now {
			return ErrArtifactUploadExpired
		}
		if err != nil {
			return fmt.Errorf("read upload ticket: %w", err)
		}
		var items int
		var total int64
		if err := ex.queryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(size),0) FROM task_artifact_manifests WHERE task_id=? AND attempt=?`, in.TaskID, in.Attempt).Scan(&items, &total); err != nil {
			return fmt.Errorf("artifact quota: %w", err)
		}
		if items >= protocol.MaxArtifactTransferItems || total+in.Size > protocol.MaxAttemptArtifactBytes {
			return ErrArtifactTooLarge
		}
		var ns, cap string
		if err := ex.queryRowContext(ctx, `SELECT namespace_id,capability_id FROM tasks WHERE id=?`, in.TaskID).Scan(&ns, &cap); err != nil {
			return err
		}
		ttl := DefaultRetentionResultTTLSec
		if err := ex.queryRowContext(ctx, `SELECT retention_result_ttl_sec FROM system_config WHERE id=1`).Scan(&ttl); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("artifact TTL: %w", err)
		}
		expires := int64(0)
		if ttl > 0 {
			expires = auth.Now + ttl
		}
		if _, err := ex.execContext(ctx, `INSERT INTO task_artifact_manifests(task_id,attempt,namespace_id,capability_id,path,sha256,size,object_id,published_at,expires_at) VALUES (?,?,?,?,?,?,?,?,?,?)`, in.TaskID, in.Attempt, ns, cap, in.Path, in.SHA256, in.Size, u.object.id, auth.Now, expires); err != nil {
			return fmt.Errorf("register artifact: %w", err)
		}
		if _, err := ex.execContext(ctx, `DELETE FROM task_artifact_uploads WHERE id=?`, u.id); err != nil {
			return err
		}
		if err := ex.commit(); err != nil {
			return err
		}
		*publishedObject = u.object
		retv0 = in
		retv1 = protocol.ArtifactUploadStatusCreated
		return nil
	}); err != nil {
		return empty, 0, err
	}
	return retv0, retv1, nil
}

// AbortArtifactUpload relinquishes this ticket only; any registered manifest remains untouched, and its orphan system object is returned by the bounded GC.
func (d *DB) AbortArtifactUpload(ctx context.Context, u *ArtifactUpload) error {
	if u == nil || u.id == "" {
		return ErrArtifactUploadExpired
	}
	_, err := d.ExecContext(ctx, `DELETE FROM task_artifact_uploads WHERE id=? AND object_id=?`, u.id, u.object.id)
	if err != nil {
		return fmt.Errorf("abort artifact upload: %w", err)
	}
	return nil
}

func canonicalManifest(in []protocol.TaskArtifact) ([]protocol.TaskArtifact, error) {
	out := append([]protocol.TaskArtifact{}, in...)
	if len(out) > protocol.MaxArtifactTransferItems {
		return nil, ErrArtifactTooLarge
	}
	seen := map[string]bool{}
	for _, a := range out {
		if !protocol.ValidArtifactLogicalPath(a.Path) {
			return nil, ErrArtifactPathInvalid
		}
		if !protocol.ValidArtifactSHA256(a.SHA256) {
			return nil, ErrArtifactHashMismatch
		}
		if seen[a.Path] {
			return nil, ErrArtifactConflict
		}
		seen[a.Path] = true
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func uploadedManifestOn(ctx context.Context, ex queryExec, taskID string, attempt int) ([]protocol.TaskArtifact, error) {
	if attempt == 0 {
		if err := ex.queryRowContext(ctx, `SELECT attempt FROM tasks WHERE id=?`, taskID).Scan(&attempt); err != nil {
			return nil, fmt.Errorf("artifact current attempt: %w", err)
		}
	}
	rows, err := ex.queryContext(ctx, `SELECT path,sha256 FROM task_artifact_manifests WHERE task_id=? AND attempt=? ORDER BY path`, taskID, attempt)
	if err != nil {
		return nil, fmt.Errorf("uploaded manifest: %w", err)
	}
	defer rows.Close()
	out := []protocol.TaskArtifact{}
	for rows.Next() {
		var a protocol.TaskArtifact
		if err := rows.Scan(&a.Path, &a.SHA256); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func validateResultManifestOn(ctx context.Context, ex queryExec, taskID string, attempt int, result TaskResult) (TaskResult, error) {
	refs, err := canonicalManifest(result.Artifacts)
	if err != nil {
		return result, err
	}
	uploaded, err := uploadedManifestOn(ctx, ex, taskID, attempt)
	if err != nil {
		return result, err
	}
	byPath := map[string]string{}
	for _, a := range uploaded {
		byPath[a.Path] = a.SHA256
	}
	for _, a := range refs {
		if byPath[a.Path] != a.SHA256 {
			return result, ErrArtifactReference
		}
	}
	// Export/transfer failures must retain every successfully uploaded partial ref.
	if result.Reason == protocol.ReasonArtifactUploadFailed && !reflect.DeepEqual(refs, uploaded) {
		return result, ErrArtifactReference
	}
	result.Artifacts = refs
	return result, nil
}

// ListArtifactManifest reads exact retained attempt metadata including expired copies. Empty lists are real [], not a fabricated success from missing bytes.
func (d *DB) ListArtifactManifest(ctx context.Context, namespaceID, taskID string, attempt int) ([]ArtifactManifestEntry, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	rows, err := d.QueryContext(ctx, `SELECT task_id,attempt,namespace_id,capability_id,path,sha256,size,object_id,published_at,expires_at,expired_at,result_ref FROM task_artifact_manifests WHERE namespace_id=? AND task_id=? AND attempt=? ORDER BY path`, namespaceID, taskID, attempt)
	if err != nil {
		return nil, fmt.Errorf("list artifact manifest: %w", err)
	}
	defer rows.Close()
	out := []ArtifactManifestEntry{}
	for rows.Next() {
		var a ArtifactManifestEntry
		var id string
		var ref int
		if err := rows.Scan(&a.TaskID, &a.Attempt, &a.NamespaceID, &a.CapabilityID, &a.Path, &a.SHA256, &a.Size, &id, &a.PublishedAt, &a.ExpiresAt, &a.ExpiredAt, &ref); err != nil {
			return nil, err
		}
		a.ObjectID = ArtifactObjectID{id: id}
		a.ResultRef = ref != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetTaskArtifactDownload checks the TASK RESULT reference, not a global digest: 404 means no result ref, ErrArtifactExpired means retained metadata with no system copy. G3 must open only the returned opaque system object (never node fallback).
//
// Selection (G3-D4): the SAME sha256 may be referenced by several logical paths of the current reported
// result; any still-live copy wins — the first live entry in canonical path order is returned, so the
// download hands out a deterministic safe basename and a leading expired row never masks a later live one.
// Borrowed bytes are impossible: the scan is restricted to this taskId + its current reported attempt.
func (d *DB) GetTaskArtifactDownload(ctx context.Context, namespaceID, taskID, sha256 string, now int64) (*ArtifactManifestEntry, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	if !protocol.ValidArtifactSHA256(sha256) {
		return nil, ErrNotFound
	}
	if now == 0 {
		now = d.now()
	}
	var attempt int
	if err := d.QueryRowContext(ctx, `SELECT attempt FROM tasks WHERE id=? AND namespace_id=? AND reported=1`, taskID, namespaceID).Scan(&attempt); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	entries, err := d.ListArtifactManifest(ctx, namespaceID, taskID, attempt)
	if err != nil {
		return nil, err
	}
	expired := false
	for i := range entries {
		a := &entries[i]
		if a.SHA256 != sha256 || !a.ResultRef {
			continue
		}
		if a.ExpiredAt == nil && (a.ExpiresAt == 0 || a.ExpiresAt > now) {
			return a, nil
		}
		expired = true
	}
	if expired {
		return nil, ErrArtifactExpired
	}
	return nil, ErrNotFound
}

// artifactObjectsExpireSQL 是「到期候选集」：只列还没回执清理（purged_at IS NULL）、没有活动 ticket、
// 也没有仍在保护期内的 manifest/任务/attempt 引用的对象。已 expired 但还没 ack 的行**仍在**候选集里
// （字节可能还在盘上，每轮都要重试）；谓词与 ORDER BY 与部分索引 idx_task_artifact_objects_live 逐字对应（schema.sql 块 13）。
const artifactObjectsExpireSQL = `SELECT o.id FROM task_artifact_objects o WHERE o.purged_at IS NULL AND
 NOT EXISTS(SELECT 1 FROM task_artifact_uploads u WHERE u.object_id=o.id) AND
 NOT EXISTS(SELECT 1 FROM task_artifact_manifests m JOIN tasks t ON t.id=m.task_id WHERE m.object_id=o.id AND (m.expires_at=0 OR m.expires_at>? OR t.phase IN ('pending','running') OR EXISTS(SELECT 1 FROM task_artifact_uploads u WHERE u.task_id=t.id) OR EXISTS(SELECT 1 FROM task_attempts a WHERE a.task_id=t.id AND a.reaped_at IS NULL)))
 ORDER BY o.created_at,o.id LIMIT ?`

// artifactObjectsReclaimSQL 物理删除「字节已删（purged_at 非空）且再无 manifest/upload 引用」的对象行：
// manifest 随保留期被级联删除后它只剩「这个 id 曾经存在过」，留着就让每轮 GC 在写锁里扫过的历史行随
// **历史上传总数**单调增长（违背 V4-D6）。删除安全：object id 永不复用、两处引用列都是 ON DELETE
// RESTRICT，两个 NOT EXISTS 在同一写事务快照内复核，并发插引用者被写锁排在后面；删除量走 purged 索引前缀。
const artifactObjectsReclaimSQL = `DELETE FROM task_artifact_objects WHERE id IN (
 SELECT o.id FROM task_artifact_objects o
  WHERE o.purged_at IS NOT NULL
    AND NOT EXISTS(SELECT 1 FROM task_artifact_manifests m WHERE m.object_id=o.id)
    AND NOT EXISTS(SELECT 1 FROM task_artifact_uploads u WHERE u.object_id=o.id)
  ORDER BY o.purged_at,o.id LIMIT ?)`

// ExpireArtifactObjects atomically revokes system byte identities and retains manifest metadata for 410; no
// active ticket or unreaped/running attempt may be collected, and only a live ticket minted for a new object
// can publish. Returned IDs are retryable purge work (G3 deletes those files outside the transaction, then
// acks), so an expired-but-unacked row returns every round. Same pass reclaims purged, unreferenced rows.
func (d *DB) ExpireArtifactObjects(ctx context.Context, now int64, limit int) ([]ArtifactObjectID, error) {
	out := []ArtifactObjectID{}
	if limit <= 0 {
		return out, nil
	}
	if now == 0 {
		now = d.now()
	}
	var retv0 []ArtifactObjectID
	if err := d.writeTx(ctx, "expire artifact objects", func(ex txExec) error {
		var err error
		if _, err := ex.execContext(ctx, `DELETE FROM task_artifact_uploads WHERE id IN (`+deleteExpiredArtifactUploadsCandidateSQL()+`)`, now, limit); err != nil {
			return err
		}
		// 回收放在清 ticket 之后：「最后一份引用刚过期」的对象行同一轮就能删掉（见 artifactObjectsReclaimSQL）。
		if _, err := ex.execContext(ctx, artifactObjectsReclaimSQL, limit); err != nil {
			return fmt.Errorf("reclaim artifact objects: %w", err)
		}
		rows, err := ex.queryContext(ctx, artifactObjectsExpireSQL, now, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			out = append(out, ArtifactObjectID{id: id})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, id := range out {
			if _, err := ex.execContext(ctx, `UPDATE task_artifact_objects SET expired_at=COALESCE(expired_at,?) WHERE id=?`, now, id.id); err != nil {
				return err
			}
			if _, err := ex.execContext(ctx, `UPDATE task_artifact_manifests SET expired_at=COALESCE(expired_at,?) WHERE object_id=?`, now, id.id); err != nil {
				return err
			}
		}
		retv0 = out
		return nil
	}); err != nil {
		return nil, err
	}
	return retv0, nil
}

func (d *DB) DeleteExpiredArtifactUploads(ctx context.Context, now int64, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	res, err := d.ExecContext(ctx,
		`DELETE FROM task_artifact_uploads WHERE id IN (`+deleteExpiredArtifactUploadsCandidateSQL()+`)`, now, limit)
	if err != nil {
		return 0, fmt.Errorf("delete expired artifact uploads: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired artifact uploads rows affected: %w", err)
	}
	return n, nil
}

func deleteExpiredArtifactUploadsCandidateSQL() string {
	return `SELECT id FROM task_artifact_uploads WHERE expires_at <= ? ORDER BY expires_at, id LIMIT ?`
}

// AckArtifactObjectPurged records completion only for already-revoked IDs. purged_at is not the end of the row's life: artifactObjectsReclaimSQL deletes it once nothing references it; while the row exists a retried ack is an idempotent no-op (COALESCE keeps the first purged_at), and ErrInvalidTransition appears only after reclaim removed it.
func (d *DB) AckArtifactObjectPurged(ctx context.Context, id ArtifactObjectID, now int64) error {
	if id.id == "" {
		return ErrNotFound
	}
	if now == 0 {
		now = d.now()
	}
	res, err := d.ExecContext(ctx, `UPDATE task_artifact_objects SET purged_at=COALESCE(purged_at,?) WHERE id=? AND expired_at IS NOT NULL AND NOT EXISTS(SELECT 1 FROM task_artifact_uploads u WHERE u.object_id=task_artifact_objects.id)`, now, id.id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrInvalidTransition
	}
	return nil
}
