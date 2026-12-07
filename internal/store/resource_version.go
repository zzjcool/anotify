package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ResourceVersion encodes an immutable resource UID and its internal revision.
// HTTP metadata must use this opaque token, never the row counter alone.
func ResourceVersion(uid string, revision int64) string {
	return "rv1:" + uid + ":" + strconv.FormatInt(revision, 10)
}

const CodeResourceVersionInvalid = "resource_version_invalid"

var ErrResourceVersionInvalid = errors.New("store: resource version invalid")

// ResourceVersionConflictError exposes the complete current token for Status.details.current.
type ResourceVersionConflictError struct {
	CurrentResourceVersion string
}

func (e *ResourceVersionConflictError) Error() string {
	return fmt.Sprintf("%s (current %s)", ErrResourceVersionConflict, e.CurrentResourceVersion)
}
func (e *ResourceVersionConflictError) Unwrap() error { return ErrResourceVersionConflict }
func (e *ResourceVersionConflictError) Code() string  { return CodeResourceVersionConflict }

func parseResourceVersion(token string) (string, int64, error) {
	if token == "" {
		return "", 0, ErrResourceVersionRequired
	}
	parts := strings.Split(token, ":")
	if len(parts) != 3 || parts[0] != "rv1" || parts[1] == "" || strings.ContainsAny(parts[1], " \t\r\n\x00") {
		return "", 0, ErrResourceVersionInvalid
	}
	rev, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || rev <= 0 || strconv.FormatInt(rev, 10) != parts[2] {
		return "", 0, ErrResourceVersionInvalid
	}
	return parts[1], rev, nil
}

func resourceVersionConflict(uid string, revision int64) error {
	return &ResourceVersionConflictError{CurrentResourceVersion: ResourceVersion(uid, revision)}
}

type rvExpect struct {
	token    string
	revision int64
}

// rvExpect.check 是唯一的乐观锁判据：期望修订必须等于当前行，带 CAS 结果时还要求恰好命中一行（res 为 nil 只比对、未写）。
func (e rvExpect) check(uid string, revision int64, res sql.Result) error {
	expectedUID, expectedRevision := uid, revision
	if e.token != "" {
		u, r, err := parseResourceVersion(e.token)
		if err != nil {
			return err
		}
		expectedUID, expectedRevision = u, r
	} else if res == nil {
		if e.revision <= 0 {
			return ErrResourceVersionRequired
		}
		expectedRevision = e.revision
	}
	if expectedUID != uid || expectedRevision != revision {
		return resourceVersionConflict(uid, revision)
	}
	if res == nil {
		return nil
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("resource CAS rows: %w", err)
	}
	if n != 1 {
		return resourceVersionConflict(uid, revision)
	}
	return nil
}

func checkResourceVersion(token, uid string, revision int64) error {
	return rvExpect{token: token}.check(uid, revision, nil)
}

func checkResourceRevision(expected int64, uid string, revision int64) error {
	return rvExpect{revision: expected}.check(uid, revision, nil)
}

func requireCASRow(res sql.Result, uid string, revision int64) error {
	return rvExpect{revision: revision}.check(uid, revision, res)
}
