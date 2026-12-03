package artifact

import (
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

// TestResumeRoundTrip 钉住 #862 的声明面：when/mode/maxRounds/preCheck 都要往返一致。
func TestResumeRoundTrip(t *testing.T) {
	a, err := parseWithLifecycle(t, `  lifecycle:
    resume:
      when: [script_failed, no_progress]
      mode: rerun
      maxRounds: 2
      preCheck:
        - name: pr-still-open
          run: gh pr view 12 --json state | grep -q OPEN
`)
	if err != nil {
		t.Fatalf("合法的 resume 应当被接受：%v", err)
	}
	resume := a.Spec.Lifecycle.Resume
	if resume == nil || len(resume.When) != 2 ||
		resume.When[0] != protocol.ReasonScriptFailed || resume.When[1] != protocol.ReasonNoProgress {
		t.Fatalf("when 没有往返：%+v", resume)
	}
	if resume.EffectiveMode() != ResumeModeRerun || resume.EffectiveMaxRounds() != 2 {
		t.Fatalf("mode/maxRounds 没有往返：%+v", resume)
	}
	if len(resume.PreCheck) != 1 || resume.PreCheck[0].Name != "pr-still-open" ||
		!strings.Contains(resume.PreCheck[0].Run, "grep -q OPEN") {
		t.Fatalf("preCheck 没有往返：%+v", resume.PreCheck)
	}
	if !resume.Allows(protocol.ReasonScriptFailed) || resume.Allows(protocol.ReasonTimeout) {
		t.Fatalf("Allows 必须只看 when：%+v", resume.When)
	}
}

func TestResumeDefaults(t *testing.T) {
	a, err := parseWithLifecycle(t, "  lifecycle:\n    resume: {when: [script_failed]}\n")
	if err != nil {
		t.Fatalf("省略 mode/maxRounds 应当合法：%v", err)
	}
	resume := a.Spec.Lifecycle.Resume
	if resume.EffectiveMode() != ResumeModeRerun {
		t.Fatalf("省略 mode = rerun，实际 %q", resume.EffectiveMode())
	}
	if resume.EffectiveMaxRounds() != DefaultResumeRounds {
		t.Fatalf("省略 maxRounds = %d，实际 %d", DefaultResumeRounds, resume.EffectiveMaxRounds())
	}
	var none *Resume
	if none.EffectiveMode() != ResumeModeRerun || none.EffectiveMaxRounds() != DefaultResumeRounds || none.Allows(protocol.ReasonScriptFailed) {
		t.Fatal("nil resume 必须按「不续跑 + 默认值」解释")
	}
	if a.Spec.Lifecycle.OnFailure != nil {
		t.Fatal("resume 不该连带写 onFailure")
	}
}

// TestResumeAbsentKeepsDigestIdentity 钉住「省略 resume 与引入字段前是同一份内容」：
// 字段必须 omitempty，否则存量产物的 digest 会集体变化（模块约定 §3.1）。
func TestResumeAbsentKeepsDigestIdentity(t *testing.T) {
	a, err := Parse([]byte(minimalYAML))
	if err != nil {
		t.Fatalf("最小产物应当合法：%v", err)
	}
	raw, err := CanonicalJSON(a)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "resume") {
		t.Fatalf("未声明 resume 时规范字节里不得出现该字段：%s", raw)
	}
}

func TestResumeRejectsUnsafeDeclarations(t *testing.T) {
	cases := map[string]string{
		"when 为空":         "  lifecycle:\n    resume: {when: []}\n",
		"when 缺省":         "  lifecycle:\n    resume: {mode: rerun}\n",
		"when 不是失败码":      "  lifecycle:\n    resume: {when: [not_a_reason]}\n",
		"when 重复":         "  lifecycle:\n    resume: {when: [script_failed, script_failed]}\n",
		"mode 不认识":        "  lifecycle:\n    resume: {when: [script_failed], mode: restart}\n",
		"预留模式未实现":         "  lifecycle:\n    resume: {when: [script_failed], mode: resume-from-artifact}\n",
		"maxRounds 为 0":   "  lifecycle:\n    resume: {when: [script_failed], maxRounds: 0}\n",
		"maxRounds 超过上限":  "  lifecycle:\n    resume: {when: [script_failed], maxRounds: 11}\n",
		"preCheck 缺 name": "  lifecycle:\n    resume: {when: [script_failed], preCheck: [{run: 'true'}]}\n",
		"preCheck 缺 run":  "  lifecycle:\n    resume: {when: [script_failed], preCheck: [{name: p}]}\n",
		"preCheck 名字重复":   "  lifecycle:\n    resume: {when: [script_failed], preCheck: [{name: p, run: 'true'}, {name: p, run: 'true'}]}\n",
		"preCheck 写模板":    "  lifecycle:\n    resume: {when: [script_failed], preCheck: [{name: p, run: 'test -n \"$(params.repo)\"'}]}\n",
		"resume 未知子键":     "  lifecycle:\n    resume: {when: [script_failed], retries: 3}\n",
		"preCheck 未知子键":   "  lifecycle:\n    resume: {when: [script_failed], preCheck: [{name: p, run: 'true', shell: bash}]}\n",
	}
	for name, doc := range cases {
		_, err := parseWithLifecycle(t, doc)
		if err == nil {
			t.Fatalf("%s 应当被拒：%s", name, doc)
		}
		if got := codeOf(t, err); got != CodeBadRequest {
			t.Fatalf("%s 期望 %q，实际 %q（%v）", name, CodeBadRequest, got, err)
		}
	}
}

// TestResumePreCheckCountLimit 钉住条数上限：每条 preCheck 是一次真实 exec。
func TestResumePreCheckCountLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString("  lifecycle:\n    resume:\n      when: [script_failed]\n      preCheck:\n")
	for i := 0; i <= MaxPreChecks; i++ {
		b.WriteString("        - {name: p")
		b.WriteString(string(rune('a' + i)))
		b.WriteString(", run: 'true'}\n")
	}
	if _, err := parseWithLifecycle(t, b.String()); err == nil {
		t.Fatalf("超过 %d 条 preCheck 应当被拒", MaxPreChecks)
	}
}
