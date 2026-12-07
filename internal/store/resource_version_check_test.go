package store

import (
	"database/sql"
	"errors"
	"testing"
)

type rvTestResult struct{ n int64 }

func (r rvTestResult) LastInsertId() (int64, error) { return 0, nil }
func (r rvTestResult) RowsAffected() (int64, error) { return r.n, nil }

func TestOptimisticLockPredicateIsShared(t *testing.T) {
	const uid = "cap_01"
	const rev = int64(3)
	token := ResourceVersion(uid, rev)
	conflict := func(err error) bool {
		var target *ResourceVersionConflictError
		return errors.As(err, &target) && errors.Is(err, ErrResourceVersionConflict)
	}
	cases := []struct {
		name string
		err  error
		want func(error) bool
	}{
		{"token 命中", checkResourceVersion(token, uid, rev), nil},
		{"token 期望的 UID 与当前行不同", checkResourceVersion(ResourceVersion("cap_02", rev), uid, rev), conflict},
		{"token 期望的修订与当前行不同", checkResourceVersion(ResourceVersion(uid, rev+1), uid, rev), conflict},
		{"token 形状非法", checkResourceVersion("rv1::3", uid, rev), func(err error) bool { return errors.Is(err, ErrResourceVersionInvalid) }},
		{"计数器命中", checkResourceRevision(rev, uid, rev), nil},
		{"计数器缺失", checkResourceRevision(0, uid, rev), func(err error) bool { return errors.Is(err, ErrResourceVersionRequired) }},
		{"计数器与当前行不同", checkResourceRevision(rev+1, uid, rev), conflict},
		{"CAS 命中一行", requireCASRow(rvTestResult{n: 1}, uid, rev), nil},
		{"CAS 命中 0 行", requireCASRow(rvTestResult{n: 0}, uid, rev), conflict},
		{"CAS 命中 2 行", requireCASRow(rvTestResult{n: 2}, uid, rev), conflict},
	}
	for _, tc := range cases {
		if tc.want == nil {
			if tc.err != nil {
				t.Fatalf("%s: 期望放行，实得 %v", tc.name, tc.err)
			}
			continue
		}
		if tc.err == nil || !tc.want(tc.err) {
			t.Fatalf("%s: 期望冲突判据命中，实得 %v", tc.name, tc.err)
		}
	}
	var _ sql.Result = rvTestResult{}
}

func TestConflictErrorCarriesCurrentToken(t *testing.T) {
	const uid = "cap_01"
	err := checkResourceVersion(ResourceVersion(uid, 1), uid, 5)
	var target *ResourceVersionConflictError
	if !errors.As(err, &target) {
		t.Fatalf("期望 *ResourceVersionConflictError，实得 %v", err)
	}
	if want := ResourceVersion(uid, 5); target.CurrentResourceVersion != want {
		t.Fatalf("current = %q, want %q", target.CurrentResourceVersion, want)
	}
	if got := ResourceVersion(uid, 5); parseUID(got) != uid {
		t.Fatalf("token 里的 UID 被改坏了: %q", got)
	}
}

func parseUID(token string) string {
	u, _, err := parseResourceVersion(token)
	if err != nil {
		return ""
	}
	return u
}
