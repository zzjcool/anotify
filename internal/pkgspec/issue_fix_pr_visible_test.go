package pkgspec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const prVisibleGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'pr view')
    case "$*" in
      *"--json state"*)
        n=0
        if [ -f "$PR_VIEW_SEQ" ]; then n=$(cat "$PR_VIEW_SEQ"); fi
        n=$((n + 1))
        printf '%s\n' "$n" > "$PR_VIEW_SEQ"
        if [ "$n" -lt "${PR_VIEW_OK_AT:-2}" ]; then
          printf '%s\n' "${PR_VIEW_ERR:-HTTP 502: Bad Gateway}" >&2
          exit 1
        fi
        printf '{"state":"OPEN"}\n'
        exit 0
        ;;
    esac
    ;;
esac
exit 0
`

func TestIssueFixImplementPRVisibilityRetriesAllImplementCapabilities(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	checked := 0
	for _, c := range res.Capabilities {
		if !strings.Contains(c.Metadata.Name, "-implement-") {
			continue
		}
		checked++
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		for _, want := range []string{
			"pr_visible() {",
			`elif ! pr_visible "$pr"; then`,
			"n=$((n + 1))",
			`[ "$n" -ge 3 ]`,
			"sleep $((n * 2))",
			"2>&1 >/dev/null",
			"连续 $n 次失败：$err",
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s 的 PR 可见性检查缺少 %q", c.Metadata.Name, want)
			}
		}
		if strings.Contains(body, `! gh pr view "$pr" --repo "$repo" --json state > /dev/null 2>&1`) {
			t.Fatalf("%s 仍在用一次 gh pr view 定生死", c.Metadata.Name)
		}
	}
	if checked < 11 {
		t.Fatalf("只检查了 %d 个 implement-* 能力，守卫会空转", checked)
	}
}

func TestIssueFixImplementPRVisibilityTransientFailureContinuesToReview(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "gh", prVisibleGhStub)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	prURL := "https://github.com/acme/repo/pull/1407"
	run := f.run("anotify-implement-web", map[string]string{
		"repo": "acme/repo", "issue": "1390", "round": "1", "areas": "web", "touchesShared": "false",
	}, map[string]string{
		"PI_MODE":       "implement",
		"PI_PR_URL":     prURL,
		"PR_VIEW_SEQ":   filepath.Join(f.root, "pr-view-seq"),
		"PR_VIEW_OK_AT": "2",
		"PR_VIEW_ERR":   "HTTP 502: Bad Gateway",
	})
	if run.exit != 0 {
		t.Fatalf("PR 可见性首次失败第二次成功应继续，退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-review" || run.emits[0].id != "implement-review" {
		t.Fatalf("首次 gh pr view 失败后应正常 emit review，实际 %+v\n%s", run.emits, run.output)
	}
	if got, _ := run.emits[0].data["pr"].(string); got != prURL {
		t.Fatalf("emit review 的 pr=%q，期望 %q", got, prURL)
	}
	if strings.Contains(run.output, "implement-stuck") || len(run.emits) != 1 {
		t.Fatalf("不应写 stuck 裁决：\n%s", run.output)
	}
	for _, want := range []string{"gh pr view", "第 1 次失败", "HTTP 502: Bad Gateway"} {
		if !strings.Contains(run.output, want) {
			t.Fatalf("重试日志缺 %q：\n%s", want, run.output)
		}
	}
	raw, err := os.ReadFile(filepath.Join(f.root, "gh.log"))
	if err != nil {
		t.Fatalf("读 gh 日志: %v", err)
	}
	if n := strings.Count(string(raw), "pr view "+prURL+" --repo acme/repo --json state"); n != 2 {
		t.Fatalf("gh pr view 调用 %d 次，期望 2 次：\n%s", n, raw)
	}
}

func TestIssueFixImplementPRVisibilityPersistentFailureStuckWithStderr(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "gh", prVisibleGhStub)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	prURL := "https://github.com/acme/repo/pull/1411"
	const errText = "HTTP 403: API rate limit exceeded"
	run := f.run("anotify-implement-cross", map[string]string{
		"repo": "acme/repo", "issue": "1392", "round": "1", "areas": "web,playbook", "touchesShared": "false",
	}, map[string]string{
		"PI_MODE":       "implement",
		"PI_PR_URL":     prURL,
		"PR_VIEW_SEQ":   filepath.Join(f.root, "pr-view-seq"),
		"PR_VIEW_OK_AT": "99",
		"PR_VIEW_ERR":   errText,
	})
	if run.exit != 0 {
		t.Fatalf("连续失败判 stuck 的收尾退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "implement-stuck" {
		t.Fatalf("连续失败应 emit implement-stuck，实际 %+v\n%s", run.emits, run.output)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	for _, want := range []string{"PR 不存在或不可见", prURL, errText} {
		if !strings.Contains(findings, want) {
			t.Fatalf("stuck findings 缺 %q：%q", want, findings)
		}
	}
	for _, want := range []string{"连续 3 次失败", errText} {
		if !strings.Contains(run.output, want) {
			t.Fatalf("连续失败日志缺 %q：\n%s", want, run.output)
		}
	}
	raw, err := os.ReadFile(filepath.Join(f.root, "gh.log"))
	if err != nil {
		t.Fatalf("读 gh 日志: %v", err)
	}
	if n := strings.Count(string(raw), "pr view "+prURL+" --repo acme/repo --json state"); n != 3 {
		t.Fatalf("gh pr view 调用 %d 次，期望 3 次：\n%s", n, raw)
	}
}
