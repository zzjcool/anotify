package artifact

import (
	"errors"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

func TestLifecycleResumeRoundTrip(t *testing.T) {
	a, err := parseWithLifecycle(t, `  lifecycle:
    resume:
      when: [script_failed, no_progress]
      mode: rerun
      maxRounds: 2
      preCheck:
        - {name: pr-still-open, run: 'gh pr view "$(jq -r .pr artifacts/emit.json)" --json state -q .state | grep -q OPEN'}
`)
	if err != nil {
		t.Fatalf("声明 resume 应当合法：%v", err)
	}
	r := a.Spec.Lifecycle.Resume
	if r == nil || r.Mode != ResumeModeRerun {
		t.Fatalf("resume 没被解析出来：%+v", r)
	}
	if len(r.When) != 2 || r.When[0] != protocol.ReasonScriptFailed || r.When[1] != protocol.ReasonNoProgress {
		t.Fatalf("when 没有往返：%v", r.When)
	}
	if got := r.EffectiveMaxRounds(); got != 2 {
		t.Fatalf("maxRounds 没有往返：%d", got)
	}
	if len(r.PreCheck) != 1 || r.PreCheck[0].Name != "pr-still-open" {
		t.Fatalf("preCheck 没有往返：%+v", r.PreCheck)
	}
	if !r.AllowsReason(protocol.ReasonScriptFailed) || r.AllowsReason(protocol.ReasonTimeout) {
		t.Fatalf("AllowsReason 判据不对：when=%v", r.When)
	}
	if a.Spec.Lifecycle.Resume != r {
		t.Fatal("Parse 没把 resume 挂回 lifecycle")
	}
}

// TestResumeOmittedKeepsIdentity 钉住 #862 的内容身份：省略 resume 的产物 digest 与
// 加这个字段之前一致（新字段是 omitempty 的可选项），且省略 maxRounds 与显式 1 同 digest。
func TestResumeOmittedKeepsIdentity(t *testing.T) {
	plain, err := parseWithLifecycle(t, "")
	if err != nil {
		t.Fatal(err)
	}
	plain.Metadata.Version = 1
	if _, err := Normalize(plain); err != nil {
		t.Fatal(err)
	}
	if plain.Spec.Lifecycle.Resume != nil {
		t.Fatal("省略 resume 不该被补出默认策略")
	}

	implicit, err := parseWithLifecycle(t, "  lifecycle:\n    resume: {when: [script_failed], mode: rerun}\n")
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := parseWithLifecycle(t, "  lifecycle:\n    resume: {when: [script_failed], mode: rerun, maxRounds: 1}\n")
	if err != nil {
		t.Fatal(err)
	}
	implicit.Metadata.Version, explicit.Metadata.Version = 1, 1
	implicitDigest, err := Digest(implicit)
	if err != nil {
		t.Fatal(err)
	}
	explicitDigest, err := Digest(explicit)
	if err != nil {
		t.Fatal(err)
	}
	if implicitDigest != explicitDigest {
		t.Fatalf("省略 maxRounds 与显式 1 必须同 digest：%s != %s", implicitDigest, explicitDigest)
	}
	plainDigest, err := Digest(plain)
	if err != nil {
		t.Fatal(err)
	}
	if plainDigest == implicitDigest {
		t.Fatal("声明了 resume 与没声明必须是不同内容（策略参与 digest）")
	}
}

func TestLifecycleResumeRejectedShapes(t *testing.T) {
	cases := map[string]string{
		"未知子键":              "  lifecycle:\n    resume: {when: [script_failed], mode: rerun, retries: 2}\n",
		"省略 mode":           "  lifecycle:\n    resume: {when: [script_failed]}\n",
		"未知 mode":           "  lifecycle:\n    resume: {when: [script_failed], mode: retry}\n",
		"预留的 from-artifact": "  lifecycle:\n    resume: {when: [script_failed], mode: resume-from-artifact}\n",
		"when 为空":           "  lifecycle:\n    resume: {when: [], mode: rerun}\n",
		"省略 when":           "  lifecycle:\n    resume: {mode: rerun}\n",
		"when 里有未知失败码":      "  lifecycle:\n    resume: {when: [not_a_reason], mode: rerun}\n",
		"when 续前置条件码":       "  lifecycle:\n    resume: {when: [resume_precheck_failed], mode: rerun}\n",
		"when 续用户取消":        "  lifecycle:\n    resume: {when: [cancelled_by_user], mode: rerun}\n",
		"when 续用户放弃":        "  lifecycle:\n    resume: {when: [abandoned_by_user], mode: rerun}\n",
		"when 重复":           "  lifecycle:\n    resume: {when: [timeout, timeout], mode: rerun}\n",
		"maxRounds 负数":      "  lifecycle:\n    resume: {when: [timeout], mode: rerun, maxRounds: -1}\n",
		"maxRounds 过大":      "  lifecycle:\n    resume: {when: [timeout], mode: rerun, maxRounds: 11}\n",
		"preCheck 不是数组":     "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: {name: a, run: b}}\n",
		"preCheck 名字为空":     "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: [{name: \"\", run: 'true'}]}\n",
		"preCheck 名字重复":     "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: [{name: a, run: 'true'}, {name: a, run: 'true'}]}\n",
		"preCheck run 为空":   "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: [{name: a, run: \"  \"}]}\n",
		"preCheck run 多行":   "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: [{name: a, run: \"echo a\\necho b\"}]}\n",
		"preCheck 未知子键":     "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: [{name: a, run: 'true', retries: 2}]}\n",
		"preCheck 超过上限":     "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: [c1, c2, c3, c4, c5, c6, c7, c8, c9]}\n",
	}
	for name, field := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseWithLifecycle(t, field)
			if err == nil {
				t.Fatal("应当被拒")
			}
			if got := codeOf(t, err); got != CodeResumeInvalid {
				t.Fatalf("期望 %q，实际 %q（%v）", CodeResumeInvalid, got, err)
			}
		})
	}
}

func TestResumeEffectiveMaxRounds(t *testing.T) {
	if got := (*Resume)(nil).EffectiveMaxRounds(); got != DefaultResumeMaxRounds {
		t.Fatalf("nil resume → 默认 %d，实际 %d", DefaultResumeMaxRounds, got)
	}
	zero := 0
	r := &Resume{When: []string{protocol.ReasonTimeout}, Mode: ResumeModeRerun, MaxRounds: &zero}
	if got := r.EffectiveMaxRounds(); got != 0 {
		t.Fatalf("显式 0 = 关掉自动续跑，实际 %d", got)
	}
}

// TestResumeProblemsCarryLocatedFields 钉住 #862 review 2：resume 的语义错误也带字段路径，
// 与 api/resource.yaml「causes[0].field 指到出错的子键」一致（写入期 400 不再没有 causes[]）。
func TestResumeProblemsCarryLocatedFields(t *testing.T) {
	cases := map[string]string{
		"spec.lifecycle.resume.mode":            "  lifecycle:\n    resume: {when: [script_failed], mode: retry}\n",
		"spec.lifecycle.resume.when":            "  lifecycle:\n    resume: {when: [not_a_reason], mode: rerun}\n",
		"spec.lifecycle.resume.maxRounds":       "  lifecycle:\n    resume: {when: [timeout], mode: rerun, maxRounds: 11}\n",
		"spec.lifecycle.resume.preCheck":        "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: [{name: a, run: 'true'}, {name: b, run: 'true'}, {name: c, run: 'true'}, {name: d, run: 'true'}, {name: e, run: 'true'}, {name: f, run: 'true'}, {name: g, run: 'true'}, {name: h, run: 'true'}, {name: i, run: 'true'}]}\n",
		"spec.lifecycle.resume.preCheck[0].run": "  lifecycle:\n    resume: {when: [timeout], mode: rerun, preCheck: [{name: a, run: \"  \"}]}\n",
	}
	for wantField, lifecycle := range cases {
		t.Run(wantField, func(t *testing.T) {
			_, err := parseWithLifecycle(t, lifecycle)
			var artifactErr *Error
			if !errors.As(err, &artifactErr) {
				t.Fatalf("期望 *Error，实际 %v", err)
			}
			if len(artifactErr.Fields) != len(artifactErr.Problems) {
				t.Fatalf("Fields 与 Problems 必须平行，实际 %v vs %v", artifactErr.Fields, artifactErr.Problems)
			}
			found := false
			for _, field := range artifactErr.Fields {
				if field == wantField {
					found = true
				}
			}
			if !found {
				t.Fatalf("Fields = %v，want 含 %q（%v）", artifactErr.Fields, wantField, artifactErr.Problems)
			}
		})
	}
}
