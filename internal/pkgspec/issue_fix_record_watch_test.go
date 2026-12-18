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
    num=$3
    var="GH_ISSUE_STATE_$num"
    eval "st=\${$var:-}"
    [ -n "$st" ] || st=${GH_ISSUE_STATE:-OPEN}
    printf '%s\n' "$st"
    ;;
  'issue comment')
    exit 0
    ;;
  'issue close')
    exit "${GH_ISSUE_CLOSE_EXIT:-0}"
    ;;
  'pr comment')
    exit 0
    ;;
  'pr list')
    if [ "${GH_PR_LIST_EXIT:-0}" -ne 0 ]; then exit "${GH_PR_LIST_EXIT}"; fi
    num=$(printf '%s' "$*" | sed -n 's/.*Refs #\([0-9][0-9]*\) in:body.*/\1/p')
    var="GH_PR_LIST_$num"
    eval "v=\${$var:-}"
    [ -n "$v" ] || v=${GH_PR_LIST:-[]}
    printf '%s\n' "$v"
    ;;
  'pr merge')
    exit "${GH_MERGE_EXIT:-0}"
    ;;
  'pr checks')
    printf '%s\n' "${GH_PR_CHECKS-[]}"
    [ "${GH_CHECKS_EXIT:-0}" -eq 0 ] || exit "${GH_CHECKS_EXIT}"
    ;;
  'pr update-branch')
    exit "${GH_UPDATE_BRANCH_EXIT:-1}"
    ;;
  'pr view')
    case "$*" in
      *"headRefName,isCrossRepository"*) printf '%s\n' "${GH_HEAD:-feature-branch} ${GH_CROSS:-false}" ;;
      *"--json headRefName"*) printf '%s\n' "${GH_HEAD:-feature-branch}" ;;
      *"--json body"*) printf '%s\n' "${GH_PR_BODY:-}" ;;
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

func mergeParams(round string) map[string]string {
	return map[string]string{
		"repo": "acme/repo", "issue": "1228", "pr": "https://github.com/acme/repo/pull/1231",
		"round": round, "area": "playbook", "areas": "playbook",
		"scope": "record-approved-watch", "touchesShared": "false",
	}
}

func TestIssueFixMergeDeclaresLocksFixDownstreamAndParams(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	merge := findCap(res.Capabilities, "anotify-merge")
	record := findCap(res.Capabilities, "anotify-record")
	if merge == nil || record == nil {
		t.Fatalf("没找到 merge/record：merge=%v record=%v", merge != nil, record != nil)
	}
	nexts := map[string]bool{}
	for _, next := range merge.Spec.Next {
		nexts[next] = true
	}
	for _, want := range []string{"anotify-fix", "anotify-record"} {
		if !nexts[want] {
			t.Fatalf("merge.next = %v，缺 %s", merge.Spec.Next, want)
		}
	}
	if merge.Spec.Concurrency.MaxPerNode == nil || *merge.Spec.Concurrency.MaxPerNode != 1 {
		t.Fatalf("merge 的 maxPerNode=%v，期望 1（全局配额 1）", merge.Spec.Concurrency.MaxPerNode)
	}
	locks := merge.Spec.Concurrency.EffectiveLocks()
	if len(locks) != 1 {
		t.Fatalf("merge 需要 1 条资源锁做全局串行，实际 %+v", locks)
	}
	lock := locks[0]
	if lock.Name != "merge-$(params.repo)" || lock.Scope != "namespace" || lock.Mode != "exclusive" {
		t.Fatalf("merge 锁 = %+v，期望 namespace/exclusive 的 merge-$(params.repo)", lock)
	}
	if !merge.Spec.Lifecycle.Idempotent {
		t.Fatal("merge 必须 idempotent: true（重复任务幂等退出 0）")
	}
	fb := merge.Spec.Lifecycle.OnFailure
	if fb == nil || fb.To != "anotify-record" {
		t.Fatalf("merge.onFailure=%+v，期望落到 anotify-record（超时/掉线不脱链）", fb)
	}
	if outcome, _ := fb.Params["outcome"].(string); outcome != "interrupted" {
		t.Fatalf("merge.onFailure.params.outcome=%q，期望 interrupted", outcome)
	}
	reasons := map[string]bool{}
	for _, reason := range fb.Reasons {
		reasons[reason] = true
	}
	for _, want := range []string{"timeout", "no_progress", "max_attempts_exceeded", "script_failed"} {
		if !reasons[want] {
			t.Fatalf("merge.onFailure.reasons=%v 缺 %s", fb.Reasons, want)
		}
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(merge.Spec.Params, &schema); err != nil {
		t.Fatalf("merge.params 不是 JSON: %v", err)
	}
	for _, key := range []string{"repo", "issue", "pr", "round", "area", "areas", "scope"} {
		if _, ok := schema.Properties[key]; !ok {
			t.Fatalf("merge.params.properties 缺 %q", key)
		}
	}
	recordNext := false
	for _, next := range record.Spec.Next {
		if next == "anotify-merge" {
			recordNext = true
		}
	}
	if !recordNext {
		t.Fatalf("record.next = %v，缺 anotify-merge", record.Spec.Next)
	}
}

func TestIssueFixRecordApprovedEmitsMergeWithContext(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	params := recordWatchParams("feature-branch", "2")
	params["areas"] = "playbook,review"
	params["scope"] = "merge-scope"
	params["touchesShared"] = "true"
	run := f.run("anotify-record", params, map[string]string{
		"GH_PR_STATE": "MERGED",
		"GH_HEAD":     "feature-branch",
	})
	if run.exit != 0 {
		t.Fatalf("record(approved) 交接 merge 应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 {
		t.Fatalf("record(approved) 应 emit 1 条 merge，实际 %+v\n%s", run.emits, run.output)
	}
	emit := run.emits[0]
	if emit.target != "anotify-merge" || emit.id != "record-merge-2" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-merge（id=record-merge-2）", emit.target, emit.id)
	}
	if got, _ := emit.data["repo"].(string); got != "acme/repo" {
		t.Fatalf("emit repo=%q", got)
	}
	if got, _ := emit.data["issue"].(float64); got != 1228 {
		t.Fatalf("emit issue=%v", emit.data["issue"])
	}
	if got, _ := emit.data["pr"].(string); got != "https://github.com/acme/repo/pull/1231" {
		t.Fatalf("emit pr=%q", emit.data["pr"])
	}
	if got, _ := emit.data["round"].(float64); got != 2 {
		t.Fatalf("emit round=%v，期望 2", emit.data["round"])
	}
	if got, _ := emit.data["area"].(string); got != "playbook" {
		t.Fatalf("emit area=%q", got)
	}
	if got, _ := emit.data["areas"].(string); got != "playbook,review" {
		t.Fatalf("emit areas=%q", got)
	}
	if got, _ := emit.data["scope"].(string); got != "merge-scope" {
		t.Fatalf("emit scope=%q", got)
	}
	if got, _ := emit.data["touchesShared"].(bool); !got {
		t.Fatalf("emit touchesShared=%v，期望 true", emit.data["touchesShared"])
	}
	raw, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatalf("读 gh 日志: %v", err)
	}
	calls := string(raw)
	if !strings.Contains(calls, "issue comment 1228 --repo acme/repo") || !strings.Contains(calls, "修复完成，review 通过") {
		t.Fatalf("record 应在 issue 留 approved 评论：\n%s", calls)
	}
	if !strings.Contains(calls, "pr comment 1231 --repo acme/repo --body <!-- anotify:review-approved -->") {
		t.Fatalf("PR 上没留 review-approved 标记：\n%s", calls)
	}
	if strings.Contains(calls, "pr merge") || strings.Contains(calls, "pr checks") {
		t.Fatalf("record 不应再自己合并/等门禁（已搬到 merge）：\n%s", calls)
	}
}

func TestIssueFixRecordApprovedMergeEmitRetriesExit5(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	writeFlowStub(t, f, "anode", conflictAnodeStub)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	log := filepath.Join(f.root, "anode.log")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "2"), map[string]string{
		"GH_PR_STATE":      "OPEN",
		"GH_HEAD":          "feature-branch",
		"ANODE_LOG":        log,
		"ANODE_FAIL_FIRST": "1",
	})
	if run.exit != 0 {
		t.Fatalf("emit 首次 exit 5 后重试成功应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-merge" || run.emits[0].id != "record-merge-2" {
		t.Fatalf("重试后应只 emit 1 条 merge，实际 %+v\n%s", run.emits, run.output)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("读 anode 日志: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || lines[0] != "anotify-merge record-merge-2" || lines[1] != lines[0] {
		t.Fatalf("exit 5 重发必须带同一个 id，实际调用：\n%s", raw)
	}
	if !strings.Contains(run.output, "结果未知（第 1 次）") {
		t.Fatalf("输出没记录 exit 5 重试：\n%s", run.output)
	}
}

func TestIssueFixRecordApprovedMergeEmitFailureIsRed(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	writeFlowStub(t, f, "anode", conflictAnodeStub)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "1"), map[string]string{
		"GH_PR_STATE":  "OPEN",
		"GH_HEAD":      "feature-branch",
		"ANODE_PRUNED": `{"taskId":null,"eventId":"evt_1","to":"anotify-merge","pruned":{"reason":"max_hops"}}`,
	})
	if run.exit != 1 {
		t.Fatalf("派发 merge 被剪枝必须判失败并退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("被剪枝的 emit 不该算成功派发，实际 %+v\n%s", run.emits, run.output)
	}
	if !strings.Contains(run.output, "emit 被剪枝") {
		t.Fatalf("输出没说明 emit 被剪枝：\n%s", run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"issue comment 1228", "派发 merge 失败", "需要人接手"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("派发 merge 失败的交回评论缺 %q：\n%s", want, calls)
		}
	}
}

func TestIssueFixMergeIdempotentOnMergedAndClosed(t *testing.T) {
	for _, state := range []string{"MERGED", "CLOSED"} {
		t.Run(state, func(t *testing.T) {
			f := newRecordWatchFlow(t, "feature-branch")
			run := f.run("anotify-merge", mergeParams("1"), map[string]string{
				"GH_PR_STATE": state,
				"GH_HEAD":     "feature-branch",
			})
			if run.exit != 0 {
				t.Fatalf("PR 已是 %s 应幂等退出 0，实际 %d\n%s", state, run.exit, run.output)
			}
			if len(run.emits) != 0 {
				t.Fatalf("PR 已是 %s 不应派发下游，实际 %+v\n%s", state, run.emits, run.output)
			}
			raw, _ := os.ReadFile(f.ghLog)
			calls := string(raw)
			if strings.Contains(calls, "pr merge") || strings.Contains(calls, "pr comment") || strings.Contains(calls, "issue comment") {
				t.Fatalf("PR 已是 %s 时不应再合并/评论：\n%s", state, calls)
			}
		})
	}
}

func TestIssueFixMergeWaitsForGreenChecksThenSquashMerges(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-merge", mergeParams("2"), map[string]string{
		"GH_PR_STATE":     "OPEN",
		"GH_MERGE_STATE":  "CLEAN",
		"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_HEAD":         "feature-branch",
		"WATCH_POLL_SEC":  "0",
		"WATCH_MAX_POLLS": "1",
	})
	if run.exit != 0 {
		t.Fatalf("门禁绿后合并应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("门禁绿合并成功不应派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	raw, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatalf("读 gh 日志: %v", err)
	}
	calls := string(raw)
	checksAt := strings.Index(calls, "pr checks 1231 --repo acme/repo --json name,state")
	mergeAt := strings.Index(calls, "pr merge 1231 --repo acme/repo --squash --delete-branch")
	if checksAt < 0 || mergeAt < 0 || mergeAt < checksAt {
		t.Fatalf("merge 必须先等门禁再 squash 合并（checks=%d merge=%d）：\n%s", checksAt, mergeAt, calls)
	}
	if strings.Contains(calls, "pr update-branch") {
		t.Fatalf("分支已含基线时不该调 gh pr update-branch：\n%s", calls)
	}
}

func TestIssueFixMergeRedBouncesToFixWithFindings(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	checks := `[{"name":"pr-ready","state":"FAILURE"},{"name":"quick（make ci）","state":"FAILURE"},{"name":"e2e","state":"PENDING"}]`
	run := f.run("anotify-merge", mergeParams("2"), map[string]string{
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
	if emit.target != "anotify-fix" || emit.id != "merge-red-fix-2" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-fix（id=merge-red-fix-2）", emit.target, emit.id)
	}
	if got, _ := emit.data["round"].(float64); got != 2 {
		t.Fatalf("回 fix 的 round=%v，期望保持当前轮次 2", emit.data["round"])
	}
	if got, _ := emit.data["branch"].(string); got != "feature-branch" {
		t.Fatalf("回 fix 的 branch=%q，期望 feature-branch", emit.data["branch"])
	}
	if got, _ := emit.data["pr"].(string); got != "https://github.com/acme/repo/pull/1231" {
		t.Fatalf("回 fix 的 pr=%q", emit.data["pr"])
	}
	if got, _ := emit.data["area"].(string); got != "playbook" {
		t.Fatalf("回 fix 的 area=%q，期望 playbook", emit.data["area"])
	}
	if got, _ := emit.data["scope"].(string); got != "record-approved-watch" {
		t.Fatalf("回 fix 的 scope=%q", emit.data["scope"])
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"合并门禁红了", "pr-ready", "quick（make ci）"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings=%q 缺 %q", findings, want)
		}
	}
	raw, _ := os.ReadFile(f.ghLog)
	if !strings.Contains(string(raw), "带 findings 回 fix") {
		t.Fatalf("issue 上没留回 fix 的说明：\n%s", raw)
	}
}

func TestIssueFixMergeDirtyMergeStateBouncesToFix(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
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

func TestIssueFixMergeRedAtRoundLimitEscalatesToRecord(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-merge", mergeParams("3"), map[string]string{
		"GH_PR_STATE":     "OPEN",
		"GH_MERGE_STATE":  "BLOCKED",
		"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"FAILURE"}]`,
		"GH_HEAD":         "feature-branch",
		"ROUND_LIMIT":     "3",
		"WATCH_POLL_SEC":  "0",
		"WATCH_MAX_POLLS": "1",
	})
	if run.exit != 0 {
		t.Fatalf("轮数用尽应升级 record(merge_escalate) 并成功退出 merge，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 {
		t.Fatalf("轮数用尽应 emit 1 条 record(merge_escalate)，实际 %+v\n%s", run.emits, run.output)
	}
	emit := run.emits[0]
	if emit.target != "anotify-record" || emit.id != "merge-escalate-3" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-record（id=merge-escalate-3）", emit.target, emit.id)
	}
	if outcome, _ := emit.data["outcome"].(string); outcome != "merge_escalate" {
		t.Fatalf("outcome=%q，期望 merge_escalate", outcome)
	}
	if got, _ := emit.data["round"].(float64); got != 3 {
		t.Fatalf("escalate round=%v，期望 3", emit.data["round"])
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"pr-ready", "review 轮数已到上限", "重投 issue #1228"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings=%q 缺 %q", findings, want)
		}
	}
	recordRun := f.run("anotify-record", emitParams(emit), map[string]string{"GH_HEAD": "feature-branch"})
	if recordRun.exit != 1 {
		t.Fatalf("record(merge_escalate) 应退出 1，实际 %d\n%s", recordRun.exit, recordRun.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"issue comment 1228", "review 已通过", "合并未能完成", "需要人接手", "重投 issue #1228", "anotify:merge-blocked"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("merge_escalate 收尾缺 %q：\n%s", want, calls)
		}
	}
	for _, bad := range []string{"第 3 轮 review 仍未通过", "anotify:review-rejected"} {
		if strings.Contains(calls, bad) {
			t.Fatalf("review 已通过的 merge_escalate 不该写 %q：\n%s", bad, calls)
		}
	}
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("轮数用尽不应合并：\n%s", calls)
	}
}

func TestIssueFixMergePendingLeavesResubmitHint(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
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
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "merge-timeout-1" {
		t.Fatalf("门禁 pending 超时必须升级 record(merge_escalate)，实际 %+v\n%s", run.emits, run.output)
	}
	emit := run.emits[0]
	if outcome, _ := emit.data["outcome"].(string); outcome != "merge_escalate" {
		t.Fatalf("timeout outcome=%q，期望 merge_escalate", outcome)
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"等门禁超时", "MERGE_TIMEOUT_SEC=", "重投 issue #1228", "门禁检查仍 pending"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("timeout findings=%q 缺 %q", findings, want)
		}
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if strings.Contains(calls, "pr merge") {
		t.Fatalf("门禁 pending 时不该尝试合并：\n%s", calls)
	}
	if strings.Contains(calls, "pr comment") {
		t.Fatalf("timeout 交给 record(merge_escalate) 评论，merge 自己不该写 PR marker：\n%s", calls)
	}
	recordRun := f.run("anotify-record", emitParams(emit), map[string]string{"GH_HEAD": "feature-branch"})
	if recordRun.exit != 1 {
		t.Fatalf("record(merge_escalate) 应退出 1，实际 %d\n%s", recordRun.exit, recordRun.output)
	}
	raw, _ = os.ReadFile(f.ghLog)
	calls = string(raw)
	for _, want := range []string{"issue comment 1228", "review 已通过", "等门禁超时", "重投 issue #1228", "pr comment 1231", "anotify:merge-blocked"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("timeout 交回收尾缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("timeout 交回不该给已通过 review 的 PR 写 review-rejected：\n%s", calls)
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
		t.Fatalf("review→record 的 round=%v，期望 2（merge 要用它受 roundLimit 约束）", data["round"])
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
