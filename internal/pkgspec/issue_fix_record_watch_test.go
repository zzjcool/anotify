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

func TestIssueFixRecordApprovedWatchesUntilMerged(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "2"), map[string]string{
		"GH_PR_STATE": "MERGED",
		"GH_HEAD":     "feature-branch",
	})
	if run.exit != 0 {
		t.Fatalf("记录合并成功应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("PR 已合并后不应再派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	raw, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatalf("读 gh 日志: %v", err)
	}
	calls := string(raw)
	mergeAt := strings.Index(calls, "pr merge 1231 --repo acme/repo --auto --squash")
	pollAt := strings.Index(calls, "pr view 1231 --repo acme/repo --json state")
	if mergeAt < 0 || pollAt < 0 || pollAt < mergeAt {
		t.Fatalf("record 开启自动合并后必须轮询 PR 状态（merge=%d poll=%d）：\n%s", mergeAt, pollAt, calls)
	}
	if !strings.Contains(calls, "pr comment 1231 --repo acme/repo --body <!-- anotify:review-approved -->") {
		t.Fatalf("PR 上没留 review-approved 标记：\n%s", calls)
	}
}

func TestIssueFixRecordApprovedRedBouncesToFixWithFindings(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	checks := `[{"name":"pr-ready","state":"FAILURE"},{"name":"quick（make ci）","state":"FAILURE"},{"name":"e2e","state":"PENDING"}]`
	run := f.run("anotify-record", recordWatchParams("feature-branch", "2"), map[string]string{
		"GH_PR_STATE":     "OPEN",
		"GH_MERGE_STATE":  "BLOCKED",
		"GH_PR_CHECKS":    checks,
		"GH_HEAD":         "feature-branch",
		"ROUND_LIMIT":     "3",
		"WATCH_POLL_SEC":  "0",
		"WATCH_MAX_POLLS": "2",
	})
	if run.exit != 0 {
		t.Fatalf("门禁红了回 fix 应成功退出，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 {
		t.Fatalf("门禁红了应派发 1 条 fix，实际 %d 条：%+v\n%s", len(run.emits), run.emits, run.output)
	}
	emit := run.emits[0]
	if emit.target != "anotify-fix" || emit.id != "watch-red-fix-2" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-fix（id=watch-red-fix-2）", emit.target, emit.id)
	}
	if got, _ := emit.data["round"].(float64); got != 2 {
		t.Fatalf("回 fix 的 round=%v，期望保持当前轮次 2", emit.data["round"])
	}
	if got, _ := emit.data["branch"].(string); got != "feature-branch" {
		t.Fatalf("回 fix 的 branch=%q，期望 feature-branch", got)
	}
	if got, _ := emit.data["pr"].(string); got != "https://github.com/acme/repo/pull/1231" {
		t.Fatalf("回 fix 的 pr=%q", emit.data["pr"])
	}
	if got, _ := emit.data["area"].(string); got != "playbook" {
		t.Fatalf("回 fix 的 area=%q，期望 playbook", got)
	}
	if got, _ := emit.data["scope"].(string); got != "record-approved-watch" {
		t.Fatalf("回 fix 的 scope=%q", got)
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"auto-merge 后门禁红了", "pr-ready", "quick（make ci）"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings=%q 缺 %q", findings, want)
		}
	}
	raw, _ := os.ReadFile(f.ghLog)
	if !strings.Contains(string(raw), "带 findings 回 fix") {
		t.Fatalf("issue 上没留回 fix 的说明：\n%s", raw)
	}
}

func TestIssueFixRecordApprovedDirtyMergeStateBouncesToFix(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "1"), map[string]string{
		"GH_PR_STATE":     "OPEN",
		"GH_MERGE_STATE":  "DIRTY",
		"GH_PR_CHECKS":    `[]`,
		"GH_HEAD":         "feature-branch",
		"ROUND_LIMIT":     "3",
		"WATCH_POLL_SEC":  "0",
		"WATCH_MAX_POLLS": "1",
	})
	if run.exit != 0 {
		t.Fatalf("mergeStateStatus=DIRTY 应回 fix 并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" {
		t.Fatalf("mergeStateStatus=DIRTY 应派发 fix，实际 %+v\n%s", run.emits, run.output)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "DIRTY") {
		t.Fatalf("findings=%q 没带上 mergeStateStatus=DIRTY", findings)
	}
}

func TestIssueFixRecordApprovedRedAtRoundLimitEscalates(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "3"), map[string]string{
		"GH_PR_STATE":     "OPEN",
		"GH_MERGE_STATE":  "BLOCKED",
		"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"FAILURE"}]`,
		"GH_HEAD":         "feature-branch",
		"ROUND_LIMIT":     "3",
		"WATCH_POLL_SEC":  "0",
		"WATCH_MAX_POLLS": "1",
	})
	if run.exit != 1 {
		t.Fatalf("门禁红且 round 已到上限应非零退出（交回人），实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("round 已到上限不应再回 fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"review 轮数已到上限", "重投 issue #1228"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("到上限的提示缺 %q：\n%s", want, calls)
		}
	}
}

func TestIssueFixRecordApprovedPendingLeavesResubmitHint(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "1"), map[string]string{
		"GH_PR_STATE":     "OPEN",
		"GH_MERGE_STATE":  "BLOCKED",
		"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"PENDING"}]`,
		"GH_HEAD":         "feature-branch",
		"ROUND_LIMIT":     "3",
		"WATCH_POLL_SEC":  "0",
		"WATCH_MAX_POLLS": "1",
	})
	if run.exit != 0 {
		t.Fatalf("门禁仍 pending 超时应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("pending 不该回 fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "pr comment 1231") || !strings.Contains(calls, "重投 issue #1228") {
		t.Fatalf("轮询超时必须在 PR 留重投提示：\n%s", calls)
	}
	if !strings.Contains(run.output, "已在 PR 留重投提示") {
		t.Fatalf("任务日志没说明留了重投提示：\n%s", run.output)
	}
}

func TestIssueFixRecordApprovedClosedPRIsFailed(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "1"), map[string]string{
		"GH_PR_STATE": "CLOSED",
		"GH_HEAD":     "feature-branch",
	})
	if run.exit != 1 {
		t.Fatalf("PR 已关闭且未合并应判失败并退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("PR 已关闭不应派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	if !strings.Contains(string(raw), "已关闭且未合并") {
		t.Fatalf("PR 关闭未合并没留说明：\n%s", raw)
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
		t.Fatalf("review→record 的 round=%v，期望 2（watch 要用它受 roundLimit 约束）", data["round"])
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
