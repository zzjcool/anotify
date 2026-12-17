package pkgspec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const recordWatchGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'issue view')
    printf '%s\n' "${GH_ISSUE_STATE:-OPEN}"
    ;;
  'issue comment')
    exit 0
    ;;
  'pr comment')
    exit 0
    ;;
  'pr edit')
    exit "${GH_PR_EDIT_EXIT:-0}"
    ;;
  'pr merge')
    exit "${GH_MERGE_EXIT:-0}"
    ;;
  'pr checks')
    printf '%s\n' "${GH_PR_CHECKS:-[]}"
    ;;
  'pr view')
    case "$*" in
      *"headRefName,isCrossRepository"*) printf '%s\n' "${GH_HEAD:-feature-branch} false" ;;
      *"--json headRefName"*) printf '%s\n' "${GH_HEAD:-feature-branch}" ;;
      *"--json state"*) printf '%s\n' "${GH_PR_STATE:-OPEN}" ;;
      *"--json mergeStateStatus"*) printf '%s\n' "${GH_MERGE_STATE:-CLEAN}" ;;
      *) printf '%s\n' "${GH_PR_STATE:-OPEN}" ;;
    esac
    ;;
esac
exit 0
`

func newRecordWatchFlow(t *testing.T, branch string) *issueFlow {
	t.Helper()
	f := newIssueFlow(t)
	runFlowGit(t, f.repoDir, "branch", branch)
	runFlowGit(t, f.repoDir, "push", "-q", "origin", branch)
	if err := os.WriteFile(filepath.Join(f.bin, "gh"), []byte(recordWatchGhStub), 0o755); err != nil {
		t.Fatalf("写 gh stub: %v", err)
	}
	return f
}

func recordWatchParams(branch, round string) map[string]string {
	return map[string]string{
		"repo": "acme/repo", "issue": "1228", "outcome": "approved",
		"pr": "https://github.com/acme/repo/pull/1231", "branch": branch,
		"round": round, "area": "playbook", "areas": "playbook",
		"scope": "record-approved-watch", "touchesShared": "false",
	}
}

func TestIssueFixRecordWatchDeclaresFixDownstreamAndParams(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	record := findCap(res.Capabilities, "anotify-record")
	if record == nil {
		t.Fatal("没找到 anotify-record")
	}
	foundNext := false
	for _, next := range record.Spec.Next {
		if next == "anotify-fix" {
			foundNext = true
		}
	}
	if !foundNext {
		t.Fatalf("record.next = %v，缺 anotify-fix：watch 红的时候 emit fix 会被判成不可达下游", record.Spec.Next)
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(record.Spec.Params, &schema); err != nil {
		t.Fatalf("record.params 不是 JSON: %v", err)
	}
	for _, key := range []string{"round", "area", "areas", "scope", "touchesShared"} {
		if _, ok := schema.Properties[key]; !ok {
			t.Fatalf("record.params.properties 缺 %q：review→record→watch→fix 透传的字段会被剪掉", key)
		}
	}
}

func TestIssueFixRecordApprovedMarksMergeReadyInsteadOfMerging(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "2"), map[string]string{
		"GH_PR_STATE":    "OPEN",
		"GH_MERGE_STATE": "BLOCKED",
		"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"FAILURE"}]`,
		"GH_HEAD":        "feature-branch",
	})
	if run.exit != 0 {
		t.Fatalf("record approved 标记 merge-ready 后应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("record approved 不再派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	raw, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatalf("读 gh 日志: %v", err)
	}
	calls := string(raw)
	for _, want := range []string{
		"label create merge-ready --repo acme/repo",
		"pr edit 1231 --repo acme/repo --add-label merge-ready",
		"修复完成，review 通过",
		"<!-- anotify:review-approved round=2 -->",
	} {
		if !strings.Contains(calls, want) {
			t.Fatalf("record approved 的 gh 调用缺 %q：\n%s", want, calls)
		}
	}
	for _, bad := range []string{"pr merge", "pr checks", "pr view"} {
		if strings.Contains(calls, bad) {
			t.Fatalf("record approved 不该再做合并/门禁轮询（%q），这些已搬到合并器：\n%s", bad, calls)
		}
	}
	recordRaw, err := os.ReadFile(filepath.Join(run.artDir, "record.json"))
	if err != nil {
		t.Fatalf("读 record.json: %v", err)
	}
	var record struct {
		Outcome string `json:"outcome"`
		Line    string `json:"line"`
	}
	if err := json.Unmarshal(recordRaw, &record); err != nil {
		t.Fatalf("解析 record.json: %v\n%s", err, recordRaw)
	}
	if record.Outcome != "approved" || !strings.Contains(record.Line, "merge-ready") {
		t.Fatalf("record.json=%+v，期望 outcome=approved 且说明已标记 merge-ready", record)
	}
}

func TestIssueFixRecordApprovedLabelFailureFailsClosed(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "1"), map[string]string{
		"GH_PR_EDIT_EXIT": "1",
		"GH_HEAD":         "feature-branch",
	})
	if run.exit != 1 {
		t.Fatalf("标记 merge-ready 失败应非零退出，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("标记 merge-ready 失败不该派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"标记 merge-ready 失败", "需要人接手", "anotify:review-rejected"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("标记 merge-ready 失败的评论/标记缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "pr merge") {
		t.Fatalf("标记失败时不该合并：\n%s", calls)
	}
}

func TestIssueFixReviewApprovedCarriesRoundAndContextToRecord(t *testing.T) {
	f := newIssueFlow(t)
	runFlowGit(t, f.repoDir, "branch", "feature-branch")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "feature-branch")
	run := f.run("anotify-review", map[string]string{
		"repo": "acme/repo", "issue": "1228", "round": "2",
		"pr": "https://github.com/acme/repo/pull/1231", "branch": "feature-branch",
		"area": "playbook", "areas": "playbook,review", "scope": "a", "touchesShared": "true",
	}, map[string]string{
		"PI_MODE":         "review",
		"PI_VERDICT_JSON": `{"approved":true,"findings":""}`,
	})
	if run.exit != 0 {
		t.Fatalf("review 通过退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" {
		t.Fatalf("review 通过应 emit record，实际 %+v\n%s", run.emits, run.output)
	}
	data := run.emits[0].data
	if got, _ := data["round"].(float64); got != 2 {
		t.Fatalf("review→record 的 round=%v，期望 2（合并器轮数上限要用它）", data["round"])
	}
	if got, _ := data["area"].(string); got != "playbook" {
		t.Fatalf("review→record 的 area=%q", data["area"])
	}
	if got, _ := data["areas"].(string); got != "playbook,review" {
		t.Fatalf("review→record 的 areas=%q", data["areas"])
	}
	if got, _ := data["scope"].(string); got != "a" {
		t.Fatalf("review→record 的 scope=%q", data["scope"])
	}
	if got, _ := data["touchesShared"].(bool); !got {
		t.Fatalf("review→record 的 touchesShared=%v，期望 true", data["touchesShared"])
	}
}
