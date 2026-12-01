package artifact

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func lockDoc(concurrency string) string {
	if concurrency == "" {
		return ""
	}
	return "  concurrency:\n" + concurrency
}

func lockNames(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString("      - name: lock-")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("\n")
	}
	return b.String()
}

func lockArtifact(requires, concurrency string) string {
	req := ""
	if requires != "" {
		req = "  requires:\n" + requires
	}
	return `apiVersion: anotify/v1
kind: Capability
metadata:
  name: issue-fix
spec:
` + req + `  run:
    entrypoint: run.sh
    files:
      run.sh: |
        #!/bin/sh
        exit 0
` + lockDoc(concurrency)
}

// TestParseConcurrencyLocksDefaults pins 省略 mode = exclusive、按名字排序。
func TestParseConcurrencyLocksDefaults(t *testing.T) {
	doc := lockArtifact("    values: [vars.REPO_DIR, vars.ISSUE]\n", `    locks:
      - name: 'repo:$(vars.REPO_DIR)'
      - name: 'issue:$(vars.ISSUE)'
        mode: shared
`)
	a, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := a.Spec.Concurrency.EffectiveLocks()
	if len(got) != 2 {
		t.Fatalf("两条声名必须原样保留，实际 %+v", got)
	}
	if got[0].Name != "issue:$(vars.ISSUE)" || got[0].Mode != LockShared {
		t.Fatalf("shared 锁应保留读模式并排在前面（按名排序）：%+v", got[0])
	}
	if got[1].Name != "repo:$(vars.REPO_DIR)" || got[1].Mode != LockExclusive {
		t.Fatalf("省略 mode 必须补成 exclusive：%+v", got[1])
	}
}

// TestEffectiveLocksMergesProgrammaticDuplicates pins 同名合并在声明列表上仍然成立（exclusive 胜）：
// 写入面已在解码时拒绝重复名，但 EffectiveLocks 是导出函数，程序内构造的列表不能因此降级成 shared。
func TestEffectiveLocksMergesProgrammaticDuplicates(t *testing.T) {
	got := Concurrency{Locks: []Lock{
		{Name: "repo:/srv/a", Mode: LockShared},
		{Name: "repo:/srv/a"},
	}}.EffectiveLocks()
	if len(got) != 1 || got[0].Mode != LockExclusive {
		t.Fatalf("同名里有省略/exclusive 时合并结果必须是 exclusive：%+v", got)
	}
}

// TestParseConcurrencyLocksRejects covers 闭集错误码：形状/值/引用声明都在写入期拦住。
func TestParseConcurrencyLocksRejects(t *testing.T) {
	cases := []struct {
		name     string
		requires string
		locks    string
		code     string
	}{
		{"未知子键", "", "    locks:\n      - name: a\n        mode: shared\n        ttl: 10\n", CodeConcurrencyInvalid},
		{"非法模式", "", "    locks:\n      - name: a\n        mode: write\n", CodeConcurrencyInvalid},
		{"非法 scope", "", "    locks:\n      - name: a\n        scope: cluster\n", CodeConcurrencyInvalid},
		{"空名字", "", "    locks:\n      - name: ''\n", CodeConcurrencyInvalid},
		{"不是数组", "", "    locks:\n      name: a\n", CodeConcurrencyInvalid},
		{"不支持其它引用", "", "    locks:\n      - name: 'repo:$(env.REPO)'\n", CodeConcurrencyInvalid},
		{"未声明 params 引用", "", "    locks:\n      - name: 'repo:$(params.REPO)'\n", CodeUndefinedParamRef},
		{"引用必须声明", "", "    locks:\n      - name: 'repo:$(vars.REPO_DIR)'\n", CodeUndeclaredNeed},
		{"超过上限", "", "    locks:\n" + lockNames(MaxLocks+1), CodeConcurrencyInvalid},
		{"同名重复", "", "    locks:\n      - name: a\n      - name: a\n        mode: shared\n", CodeConcurrencyInvalid},
		{"重复名超过上限", "", "    locks:\n" + strings.Repeat("      - name: same\n", MaxLocks+1), CodeConcurrencyInvalid},
		{"名字超长", "", "    locks:\n      - name: " + strings.Repeat("a", MaxLockNameLen+1) + "\n", CodeConcurrencyInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(lockArtifact(tc.requires, tc.locks)))
			if err == nil {
				t.Fatalf("应拒绝：%s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.code) {
				t.Fatalf("错误码应为 %s，实际 %v", tc.code, err)
			}
		})
	}
}

// TestConcurrencyLocksEnterIdentity pins locks 参与 foldKey/digest：改锁声明必须产生新版本。
func TestConcurrencyLocksEnterIdentity(t *testing.T) {
	build := func(mode string) *Artifact {
		a, err := Parse([]byte(lockArtifact("    values: [vars.REPO_DIR]\n", `    locks:
      - name: 'repo:$(vars.REPO_DIR)'
        mode: `+mode+`
`)))
		if err != nil {
			t.Fatalf("parse %s: %v", mode, err)
		}
		return a
	}
	exclusive, shared := build("exclusive"), build("shared")
	same, err := SameFold(exclusive, build("exclusive"))
	if err != nil || !same {
		t.Fatalf("同一份锁声明必须折叠到同一行（same=%v err=%v）", same, err)
	}
	diff, err := SameFold(exclusive, shared)
	if err != nil || diff {
		t.Fatalf("改锁模式必须换内容身份（same=%v err=%v）", diff, err)
	}
	omittedScope, err := Parse([]byte(lockArtifact("    values: [vars.REPO_DIR]\n", "    locks:\n      - name: 'repo:$(vars.REPO_DIR)'\n")))
	if err != nil {
		t.Fatalf("parse omitted scope: %v", err)
	}
	explicitNode, err := Parse([]byte(lockArtifact("    values: [vars.REPO_DIR]\n", "    locks:\n      - name: 'repo:$(vars.REPO_DIR)'\n        scope: node\n")))
	if err != nil {
		t.Fatalf("parse node scope: %v", err)
	}
	nsScope, err := Parse([]byte(lockArtifact("    values: [vars.REPO_DIR]\n", "    locks:\n      - name: 'repo:$(vars.REPO_DIR)'\n        scope: namespace\n")))
	if err != nil {
		t.Fatalf("parse namespace scope: %v", err)
	}
	if same, err := SameFold(omittedScope, explicitNode); err != nil || !same {
		t.Fatalf("scope=node 必须与省略同内容身份（same=%v err=%v）", same, err)
	}
	if same, err := SameFold(omittedScope, nsScope); err != nil || same {
		t.Fatalf("scope=namespace 必须换内容身份（same=%v err=%v）", same, err)
	}
}

func TestParseConcurrencyLocksWithParamsAndScope(t *testing.T) {
	doc := `apiVersion: anotify/v1
kind: Capability
metadata:
  name: issue-implement
spec:
  params:
    type: object
    properties:
      area: {type: string}
  concurrency:
    locks:
      - name: 'area:$(params.area)'
        mode: exclusive
        scope: namespace
  run:
    entrypoint: run.sh
    files:
      run.sh: |
        #!/bin/sh
        exit 0
`
	a, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	locks := a.Spec.Concurrency.EffectiveLocks()
	if len(locks) != 1 || locks[0].Name != "area:$(params.area)" || locks[0].Scope != LockScopeNamespace {
		t.Fatalf("locks = %+v", locks)
	}
	got := ResolveLocksForTask(locks, nil, nil, json.RawMessage(`{"area":"web"}`))
	if len(got) != 1 || got[0].Name != "area:web" || got[0].Scope != LockScopeNamespace || got[0].Mode != LockExclusive {
		t.Fatalf("resolved = %+v", got)
	}
	missing := ResolveLocksForTask(locks, nil, nil, json.RawMessage(`{}`))
	if missing[0].Name != "area:$(params.area)" {
		t.Fatalf("缺 params 时应保留原文，实际 %q", missing[0].Name)
	}
	numGot := ExpandLockNameWithParams("issue:$(params.issue):$(params.ok)", nil, nil, json.RawMessage(`{"issue":807,"ok":true}`))
	if numGot != "issue:807:true" {
		t.Fatalf("标量参数展开不对：%q", numGot)
	}
}

func TestExpandLockNamePrefersMachineVars(t *testing.T) {
	machine := map[string]string{"REPO_DIR": "/srv/repo"}
	ns := map[string]string{"REPO_DIR": "/srv/ns", "ISSUE": "808"}
	if got := ExpandLockName("repo:$(vars.REPO_DIR)", machine, ns); got != "repo:/srv/repo" {
		t.Fatalf("机器级生效值应压住 ns 默认值，实际 %q", got)
	}
	if got := ExpandLockName("issue:$(vars.ISSUE)", machine, ns); got != "issue:808" {
		t.Fatalf("机器值缺失时用 ns 默认值，实际 %q", got)
	}
	if got := ExpandLockName("repo:$(vars.MISSING)", machine, ns); got != "repo:$(vars.MISSING)" {
		t.Fatalf("缺失时必须保留引用原文（保守互斥），实际 %q", got)
	}
	if got := ExpandLockName("repo:$(vars.EMPTY)", map[string]string{"EMPTY": ""}, nil); got != "repo:$(vars.EMPTY)" {
		t.Fatalf("空值同样保留引用原文，实际 %q", got)
	}
}

func TestLocksConflictSemantics(t *testing.T) {
	ex := Lock{Name: "repo:/srv/a", Mode: LockExclusive}
	sh := Lock{Name: "repo:/srv/a", Mode: LockShared}
	other := Lock{Name: "repo:/srv/b", Mode: LockExclusive}
	cases := []struct {
		name string
		a, b []Lock
		want string
	}{
		{"写-写互斥", []Lock{ex}, []Lock{ex}, "repo:/srv/a"},
		{"写-读互斥", []Lock{ex}, []Lock{sh}, "repo:/srv/a"},
		{"读-写互斥（对称）", []Lock{sh}, []Lock{ex}, "repo:/srv/a"},
		{"读-读并发", []Lock{sh}, []Lock{sh}, ""},
		{"不同资源不互斥", []Lock{ex}, []Lock{other}, ""},
		{"空集合不互斥", nil, []Lock{ex}, ""},
		{"省略 mode 视作 exclusive", []Lock{{Name: "repo:/srv/a"}}, []Lock{sh}, "repo:/srv/a"},
		{"node 与 namespace 同名不互斥", []Lock{ex}, []Lock{{Name: "repo:/srv/a", Mode: LockExclusive, Scope: LockScopeNamespace}}, ""},
		{"namespace 同名写-写互斥", []Lock{{Name: "area:web", Scope: LockScopeNamespace}}, []Lock{{Name: "area:web", Mode: LockShared, Scope: LockScopeNamespace}}, "area:web"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LocksConflict(tc.a, tc.b); got != tc.want {
				t.Fatalf("冲突锁名应为 %q，实际 %q", tc.want, got)
			}
		})
	}
}

func TestLocksConflictKeepsStrongestModeForRepeatedNames(t *testing.T) {
	ex := Lock{Name: "repo:/srv/a", Mode: LockExclusive}
	sh := Lock{Name: "repo:/srv/a", Mode: LockShared}
	key := lockKey{scope: LockScopeNode, name: "repo:/srv/a"}
	if got := lockModes([]Lock{ex, sh})[key]; got != LockExclusive {
		t.Fatalf("同名重复声明必须合并成最强模式（exclusive），实际 %q", got)
	}
	if got := lockModes([]Lock{sh, ex})[key]; got != LockExclusive {
		t.Fatalf("合并结果不许依赖书写顺序，实际 %q", got)
	}
	cases := []struct {
		name string
		a, b []Lock
	}{
		{"写锁在前", []Lock{ex, sh}, []Lock{sh}},
		{"写锁在后", []Lock{sh, ex}, []Lock{sh}},
		{"对方也重复声明", []Lock{ex, sh}, []Lock{sh, sh}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LocksConflict(tc.a, tc.b); got != "repo:/srv/a" {
				t.Fatalf("同一条声明里既写又读时仍是写锁，冲突锁名应为 %q，实际 %q", "repo:/srv/a", got)
			}
		})
	}
}

func TestResolveLocksConflictAfterExpandCollision(t *testing.T) {
	vars := map[string]string{"A": "/srv/r", "B": "/srv/r"}
	held := ResolveLocks([]Lock{
		{Name: "repo:$(vars.A)", Mode: LockExclusive},
		{Name: "repo:$(vars.B)", Mode: LockShared},
	}, vars, nil)
	if got := LocksConflict(held, []Lock{{Name: "repo:/srv/r", Mode: LockShared}}); got != "repo:/srv/r" {
		t.Fatalf("两个模板展开成同一名字时写锁必须仍然互斥，冲突锁名应为 %q，实际 %q", "repo:/srv/r", got)
	}
}

func TestEffectiveLocksIgnoresEmptyDeclarations(t *testing.T) {
	var c Concurrency
	if got := c.EffectiveLocks(); got != nil {
		t.Fatalf("没有 locks 时必须是 nil，实际 %+v", got)
	}
	var fe *Error
	if err := Validate(&Artifact{}); err == nil || !errors.As(err, &fe) {
		t.Fatalf("空产物仍应是 *Error：%v", err)
	}
}
