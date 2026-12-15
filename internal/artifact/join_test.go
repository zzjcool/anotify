package artifact

import (
	"strings"
	"testing"
)

func withJoin(t *testing.T, body string) (*Artifact, error) {
	t.Helper()
	doc := strings.Replace(validYAML, "  next: [fixer, notify@2]", "  next: [fixer, notify@2]\n"+body, 1)
	return Parse([]byte(doc))
}

func TestJoinParsesClosedSet(t *testing.T) {
	for _, policy := range []string{"all_settled", "all_succeeded", "first_succeeded"} {
		a, err := withJoin(t, "  join:\n    policy: "+policy+"\n    to: fixer\n")
		if err != nil {
			t.Fatalf("合法 join 被拒: %v", err)
		}
		if a.Spec.Join == nil || a.Spec.Join.Policy != policy || a.Spec.Join.To != "fixer" {
			t.Fatalf("join 往返不一致: %+v", a.Spec.Join)
		}
		if err := Validate(a); err != nil {
			t.Fatalf("合法 join 未过校验: %v", err)
		}
	}
}

func TestJoinScopeParsingAndValidation(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantScope string
	}{
		{"缺省", "  join:\n    policy: all_settled\n    to: fixer\n", ""},
		{"direct", "  join:\n    policy: all_settled\n    to: fixer\n    scope: direct\n", "direct"},
		{"subtree all_settled", "  join:\n    policy: all_settled\n    to: fixer\n    scope: subtree\n", "subtree"},
		{"subtree all_succeeded", "  join:\n    policy: all_succeeded\n    to: fixer\n    scope: subtree\n", "subtree"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, err := withJoin(t, tc.body)
			if err != nil {
				t.Fatalf("合法 join 被拒: %v", err)
			}
			if a.Spec.Join == nil || a.Spec.Join.Scope != tc.wantScope {
				t.Fatalf("scope 往返不一致: %+v", a.Spec.Join)
			}
			if err := Validate(a); err != nil {
				t.Fatalf("合法 join 未过校验: %v", err)
			}
		})
	}
}

func TestJoinRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		body string
		code string
	}{
		{"未知子键", "  join:\n    policy: all_settled\n    to: fixer\n    onAllDone: true\n", CodeJoinInvalid},
		{"未知策略", "  join:\n    policy: first_any\n    to: fixer\n", CodeJoinInvalid},
		{"空策略", "  join:\n    to: fixer\n", CodeJoinInvalid},
		{"空目标", "  join:\n    policy: all_settled\n    to: ''\n", CodeJoinInvalid},
		{"目标不在 next", "  join:\n    policy: all_settled\n    to: nobody\n", CodeJoinInvalid},
		{"不是对象", "  join: [all_settled]\n", CodeJoinInvalid},
		{"未知子键含 scope 形状", "  join:\n    policy: all_settled\n    to: fixer\n    scopeKind: x\n", CodeJoinInvalid},
		{"未知范围", "  join:\n    policy: all_settled\n    to: fixer\n    scope: tree\n", CodeJoinInvalid},
		{"非字符串范围", "  join:\n    policy: all_settled\n    to: fixer\n    scope: [subtree]\n", CodeJoinInvalid},
		{"null 范围", "  join:\n    policy: all_settled\n    to: fixer\n    scope: null\n", CodeJoinInvalid},
		{"空范围", "  join:\n    policy: all_settled\n    to: fixer\n    scope:\n", CodeJoinInvalid},
		{"null 策略", "  join:\n    policy: null\n    to: fixer\n", CodeJoinInvalid},
		{"null 目标", "  join:\n    policy: all_settled\n    to: null\n", CodeJoinInvalid},
		{"first_succeeded 不支持 subtree", "  join:\n    policy: first_succeeded\n    to: fixer\n    scope: subtree\n", CodeJoinInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := withJoin(t, tc.body); err == nil {
				t.Fatalf("非法 join 应被拒（%s）", tc.name)
			} else if !strings.Contains(err.Error(), tc.code) {
				t.Fatalf("错误码应为 %s: %v", tc.code, err)
			}
		})
	}
}

func TestJoinDoesNotChangeIdentity(t *testing.T) {
	plain, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("解析: %v", err)
	}
	withDecl, err := withJoin(t, "  join:\n    policy: all_settled\n    to: fixer\n")
	if err != nil {
		t.Fatalf("解析: %v", err)
	}
	pd, err := Digest(plain)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	jd, err := Digest(withDecl)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if pd != jd {
		t.Fatalf("join 不该参与 digest: %s != %s", pd, jd)
	}
	pf, err := FoldKey(plain)
	if err != nil {
		t.Fatalf("fold: %v", err)
	}
	jf, err := FoldKey(withDecl)
	if err != nil {
		t.Fatalf("fold: %v", err)
	}
	if pf != jf {
		t.Fatalf("join 不该参与 foldKey: %s != %s", pf, jf)
	}
	scoped, err := withJoin(t, "  join:\n    policy: all_settled\n    to: fixer\n    scope: subtree\n")
	if err != nil {
		t.Fatalf("解析 scope: %v", err)
	}
	sd, err := Digest(scoped)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	sjf, err := FoldKey(scoped)
	if err != nil {
		t.Fatalf("fold: %v", err)
	}
	if sd != pd || sjf != pf {
		t.Fatalf("join.scope 不该参与身份: digest %s/%s fold %s/%s", sd, pd, sjf, pf)
	}
}
