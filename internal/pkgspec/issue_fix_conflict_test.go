package pkgspec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const recordConflictGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'issue view')
    case "$*" in
      *"--json comments"*) printf '%s\n' '{"comments":[]}' ;;
      *) printf '%s\n' "${GH_ISSUE_STATE:-OPEN}" ;;
    esac
    ;;
  'issue comment') exit 0 ;;
  'pr comment') exit 0 ;;
  'pr merge') exit "${GH_MERGE_EXIT:-0}" ;;
  'pr checks')
    printf '%s\n' "${GH_PR_CHECKS-[]}"
    [ "${GH_CHECKS_EXIT:-0}" -eq 0 ] || exit "${GH_CHECKS_EXIT}"
    ;;
  'pr update-branch') exit "${GH_UPDATE_BRANCH_EXIT:-1}" ;;
  'pr view')
    case "$*" in
      *"headRefName,isCrossRepository"*) printf '%s\n' "${GH_HEAD-feature-branch} ${GH_CROSS:-false}" ;;
      *"--json headRefName"*) printf '%s\n' "${GH_HEAD-feature-branch}" ;;
      *"--json state"*) printf '%s\n' "${GH_PR_STATE:-OPEN}" ;;
      *"--json mergeStateStatus"*) printf '%s\n' "${GH_MERGE_STATE:-CLEAN}" ;;
      *) printf '%s\n' "${GH_PR_STATE:-OPEN}" ;;
    esac
    ;;
esac
exit 0
`

func TestIssueFixReviewConflictRejectsToFixWithoutRunningAgent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		merge string
	}{
		{"conflicting", `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`},
		{"dirty", `{"mergeable":"MERGEABLE","mergeStateStatus":"DIRTY"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssueFlow(t)
			runFlowGit(t, f.repoDir, "branch", "feature-branch")
			runFlowGit(t, f.repoDir, "push", "-q", "origin", "feature-branch")
			run := f.run("anotify-review", map[string]string{
				"repo": "acme/repo", "issue": "1243", "round": "1",
				"pr": "https://github.com/acme/repo/pull/1300", "branch": "feature-branch",
				"area": "playbook", "areas": "playbook", "scope": "conflict", "touchesShared": "false",
			}, map[string]string{"GH_PR_MERGE_JSON": tc.merge})
			if run.exit != 0 {
				t.Fatalf("review 发现冲突应退回 fix 并退出 0，实际 %d\n%s", run.exit, run.output)
			}
			if len(run.emits) != 1 {
				t.Fatalf("review 发现冲突应 emit 1 条 fix，实际 %+v\n%s", run.emits, run.output)
			}
			emit := run.emits[0]
			if emit.target != "anotify-fix" || emit.id != "review-fix" {
				t.Fatalf("emit = %q（id=%q），期望 anotify-fix（id=review-fix）", emit.target, emit.id)
			}
			if got, _ := emit.data["round"].(float64); got != 1 {
				t.Fatalf("review→fix 的 round=%v，期望保持 1", emit.data["round"])
			}
			if got, _ := emit.data["branch"].(string); got != "feature-branch" {
				t.Fatalf("review→fix 的 branch=%q", emit.data["branch"])
			}
			if got, _ := emit.data["scope"].(string); got != "conflict" {
				t.Fatalf("review→fix 的 scope=%q", emit.data["scope"])
			}
			findings, _ := emit.data["findings"].(string)
			for _, want := range []string{"与 origin/main 冲突", "需要 rebase/merge 解冲突"} {
				if !strings.Contains(findings, want) {
					t.Fatalf("findings=%q 缺 %q", findings, want)
				}
			}
			raw, _ := os.ReadFile(f.ghLog)
			calls := string(raw)
			if !strings.Contains(calls, "--json mergeable,mergeStateStatus") {
				t.Fatalf("review 没有查询 mergeable/mergeStateStatus：\n%s", calls)
			}
			if !strings.Contains(calls, "issue comment 1243") {
				t.Fatalf("review 发现冲突应在 issue 留评论：\n%s", calls)
			}
			if _, err := os.Stat(f.promptLog); err == nil {
				t.Fatalf("review 发现冲突不应再跑 agent（prompt 已写）")
			}
		})
	}
}

func TestIssueFixReviewConflictAtRoundLimitEscalates(t *testing.T) {
	f := newIssueFlow(t)
	runFlowGit(t, f.repoDir, "branch", "feature-branch")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "feature-branch")
	run := f.run("anotify-review", map[string]string{
		"repo": "acme/repo", "issue": "1243", "round": "3",
		"pr": "https://github.com/acme/repo/pull/1300", "branch": "feature-branch",
		"area": "playbook", "areas": "playbook", "scope": "conflict", "touchesShared": "false",
	}, map[string]string{
		"GH_PR_MERGE_JSON": `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`,
		"ROUND_LIMIT":      "3",
	})
	if run.exit != 0 {
		t.Fatalf("round 到上限的 review 冲突应 emit record(escalate) 并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "review-escalate" {
		t.Fatalf("round 到上限应 emit record(escalate)，实际 %+v\n%s", run.emits, run.output)
	}
	if got, _ := run.emits[0].data["outcome"].(string); got != "escalate" {
		t.Fatalf("escalate emit 的 outcome=%q，期望 escalate", got)
	}
	if got, _ := run.emits[0].data["round"].(float64); got != 3 {
		t.Fatalf("escalate emit 的 round=%v，期望 3", run.emits[0].data["round"])
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "与 origin/main 冲突") {
		t.Fatalf("escalate emit 的 findings=%q 缺冲突说明", findings)
	}
}

func TestIssueFixReviewConflictEscalationCommentsNeedHuman(t *testing.T) {
	exit, output, ghCalls := runIssueFixRecordScript(t, map[string]string{
		"repo": "acme/repo", "issue": "1243", "round": "3", "outcome": "escalate",
		"pr": "https://github.com/acme/repo/pull/1300", "findings": "与 origin/main 冲突，需要 rebase/merge 解冲突",
	})
	if exit != 1 {
		t.Fatalf("escalate 应非零退出，实际 %d\n%s", exit, output)
	}
	for _, want := range []string{"需要人接手", "与 origin/main 冲突", "anotify:review-rejected"} {
		if !strings.Contains(ghCalls, want) {
			t.Fatalf("escalate 评论缺 %q：\n%s", want, ghCalls)
		}
	}
}

func TestIssueFixFixPromptCoversConflictFindings(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	fix := findCap(res.Capabilities, "anotify-fix")
	if fix == nil {
		t.Fatal("找不到 anotify-fix")
	}
	body := fix.Spec.Run.Files[fix.Spec.Run.Entrypoint]
	for _, want := range []string{"若 findings 是冲突", "git fetch origin $BASE_BRANCH", "git merge origin/$BASE_BRANCH", "解冲突"} {
		if !strings.Contains(body, want) {
			t.Fatalf("fix 脚本缺冲突处理指引 %q", want)
		}
	}
	f := newIssueFlow(t)
	run := f.run("anotify-fix", map[string]string{
		"repo": "acme/repo", "issue": "1243", "round": "1", "branch": "main",
		"findings": "与 origin/main 冲突，需要 rebase/merge 解冲突",
		"area":     "playbook", "areas": "playbook", "touchesShared": "false",
	}, map[string]string{"PI_MODE": "fix", "FIX_BRANCH": "main"})
	if run.exit != 0 {
		t.Fatalf("fix 退出 %d\n%s", run.exit, run.output)
	}
	for _, want := range []string{"若 findings 是冲突", "git fetch origin main", "git merge origin/main", "解冲突"} {
		if !strings.Contains(run.prompt, want) {
			t.Fatalf("fix 的 prompt 缺 %q：\n%s", want, run.prompt)
		}
	}
}

func setupConflictRecordFlow(t *testing.T) *issueFlow {
	t.Helper()
	f := newRecordWatchFlow(t, "feature-branch")
	if err := os.WriteFile(filepath.Join(f.bin, "gh"), []byte(recordConflictGhStub), 0o755); err != nil {
		t.Fatalf("写 gh stub: %v", err)
	}
	runFlowGit(t, f.repoDir, "checkout", "-q", "feature-branch")
	if err := os.WriteFile(filepath.Join(f.repoDir, "conflict.txt"), []byte("from branch\n"), 0o644); err != nil {
		t.Fatalf("写 conflict.txt: %v", err)
	}
	runFlowGit(t, f.repoDir, "add", "conflict.txt")
	runFlowGit(t, f.repoDir, "commit", "-q", "-m", "branch change")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "feature-branch")
	runFlowGit(t, f.repoDir, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(f.repoDir, "conflict.txt"), []byte("from main\n"), 0o644); err != nil {
		t.Fatalf("写 conflict.txt: %v", err)
	}
	runFlowGit(t, f.repoDir, "add", "conflict.txt")
	runFlowGit(t, f.repoDir, "commit", "-q", "-m", "main change")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "main")
	return f
}

func TestIssueFixMergeSyncConflictEmitsFixWithConflictDetails(t *testing.T) {
	f := setupConflictRecordFlow(t)
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
	})
	if run.exit != 0 {
		t.Fatalf("sync_pr_branch 失败应回 fix 并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 {
		t.Fatalf("应 emit 1 条 fix，实际 %+v\n%s", run.emits, run.output)
	}
	emit := run.emits[0]
	if emit.target != "anotify-fix" || emit.id != "merge-sync-fix-1" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-fix（id=merge-sync-fix-1）", emit.target, emit.id)
	}
	if got, _ := emit.data["round"].(float64); got != 1 {
		t.Fatalf("回 fix 的 round=%v，期望保持当前轮次 1", emit.data["round"])
	}
	if got, _ := emit.data["branch"].(string); got != "feature-branch" {
		t.Fatalf("回 fix 的 branch=%q", emit.data["branch"])
	}
	if got, _ := emit.data["pr"].(string); got != "https://github.com/acme/repo/pull/1231" {
		t.Fatalf("回 fix 的 pr=%q", emit.data["pr"])
	}
	if got, _ := emit.data["area"].(string); got != "playbook" {
		t.Fatalf("回 fix 的 area=%q", emit.data["area"])
	}
	if got, _ := emit.data["scope"].(string); got != "record-approved-watch" {
		t.Fatalf("回 fix 的 scope=%q", emit.data["scope"])
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"冲突文件", "conflict.txt", "git status", "AA conflict.txt", "解冲突"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings=%q 缺 %q", findings, want)
		}
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "issue comment 1228") || !strings.Contains(calls, "回 fix") {
		t.Fatalf("issue 上没留回 fix 的说明：\n%s", calls)
	}
	if strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("已回 fix 时不该留 review-rejected marker：\n%s", calls)
	}
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("sync 失败时不该合并：\n%s", calls)
	}
}

func TestIssueFixRecordStuckConflictNoLongerSyncs(t *testing.T) {
	f := setupConflictRecordFlow(t)
	params := recordWatchParams("feature-branch", "1")
	params["outcome"] = "stuck"
	params["findings"] = "执行体没能完成：分支没包含最新 origin/main（合并冲突：conflict.txt）"
	run := f.run("anotify-record", params, map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
	})
	if run.exit != 1 {
		t.Fatalf("record(stuck) 应记作分支未成功并退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("record 不再做合并段同步，stuck 不应 emit fix/merge，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "issue comment 1228") || !strings.Contains(calls, "执行体没能完成") {
		t.Fatalf("record(stuck) 应在 issue 留评论：\n%s", calls)
	}
	if !strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("record(stuck) 应在 PR 留 review-rejected marker：\n%s", calls)
	}
	if strings.Contains(calls, "pr merge") {
		t.Fatalf("record 不应再合并：\n%s", calls)
	}
}

func TestIssueFixMergeSyncConflictAtRoundLimitEscalates(t *testing.T) {
	f := setupConflictRecordFlow(t)
	run := f.run("anotify-merge", mergeParams("3"), map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
	})
	if run.exit != 0 {
		t.Fatalf("轮数用尽的同步冲突应升级 record(escalate) 并成功退出 merge，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 {
		t.Fatalf("应 emit 1 条 record(escalate)，实际 %+v\n%s", run.emits, run.output)
	}
	emit := run.emits[0]
	if emit.target != "anotify-record" || emit.id != "merge-sync-escalate-3" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-record（id=merge-sync-escalate-3）", emit.target, emit.id)
	}
	if outcome, _ := emit.data["outcome"].(string); outcome != "merge_escalate" {
		t.Fatalf("outcome=%q，期望 merge_escalate", outcome)
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"没有开启合并", "review 轮数已到上限", "需要人接手", "conflict.txt"} {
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
	for _, want := range []string{"需要人接手", "没有开启合并", "review 已通过", "anotify:merge-blocked"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("交回人的评论缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "anotify:review-rejected") || strings.Contains(calls, "第 3 轮 review 仍未通过") {
		t.Fatalf("review 已通过的合并升级不该写 review-rejected 或误报 review 未通过：\n%s", calls)
	}
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("同步失败时不该合并：\n%s", calls)
	}
	recordRaw, err := os.ReadFile(filepath.Join(recordRun.artDir, "record.json"))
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
	if record.Outcome != "merge_escalate" || !strings.Contains(record.Line, "需要人接手") || !strings.Contains(record.Line, "review 已通过") {
		t.Fatalf("record.json=%+v，期望 outcome=merge_escalate 且 line 写清 review 已通过但合并未完成", record)
	}
}

const conflictAnodeStub = `#!/bin/sh
cmd=$1
target=$2
shift 2
[ "$cmd" = emit ] || exit 2
datafile=
id=
while [ $# -gt 0 ]; do
  case "$1" in
    --data-file) datafile=$2; shift 2 ;;
    --id) id=$2; shift 2 ;;
    *) shift ;;
  esac
done
n=0
if [ -f "${ANODE_LOG:-}" ]; then n=$(wc -l < "$ANODE_LOG"); fi
printf '%s %s\n' "$target" "$id" >> "${ANODE_LOG:-/dev/null}"
if [ "${ANODE_FAIL_FIRST:-0}" = 1 ] && [ "$n" = 0 ]; then
  printf '%s\n' '{"error":"unknown"}'
  exit 5
fi
if [ -n "${ANODE_PRUNED:-}" ]; then
  printf '%s\n' "$ANODE_PRUNED"
  exit 0
fi
mkdir -p "$EMIT_DIR"
i=0
while [ -e "$EMIT_DIR/$i.target" ]; do i=$((i + 1)); done
printf '%s\n' "$target" > "$EMIT_DIR/$i.target"
printf '%s\n' "$id" > "$EMIT_DIR/$i.id"
if [ -n "$datafile" ]; then cp "$datafile" "$EMIT_DIR/$i.json"; fi
exit 0
`

func writeFlowStub(t *testing.T, f *issueFlow, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.bin, name), []byte(body), 0o755); err != nil {
		t.Fatalf("写 %s stub: %v", name, err)
	}
}

func TestIssueFixMergeSyncNonConflictFailureEscalates(t *testing.T) {
	cases := []struct {
		name   string
		extras map[string]string
		setup  func(t *testing.T, f *issueFlow) map[string]string
		want   string
	}{
		{
			name:   "fork",
			extras: map[string]string{"GH_CROSS": "true"},
			want:   "isCrossRepository",
		},
		{
			name:   "missing-repo-dir",
			extras: map[string]string{"REPO_DIR": ""},
			want:   "REPO_DIR",
		},
		{
			name: "worktree-add-fail",
			setup: func(t *testing.T, f *issueFlow) map[string]string {
				installGitWrapper(t, f, `case " $* " in
  *" worktree add "*) echo "simulated worktree add failure" >&2; exit 128 ;;
esac`)
				return map[string]string{"GIT_LOG": filepath.Join(f.root, "git.log")}
			},
			want: "worktree",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupConflictRecordFlow(t)
			writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
			extras := map[string]string{
				"PI_MODE":               "record-sync",
				"GH_UPDATE_BRANCH_EXIT": "1",
				"ROUND_LIMIT":           "3",
			}
			for k, v := range tc.extras {
				extras[k] = v
			}
			if tc.setup != nil {
				for k, v := range tc.setup(t, f) {
					extras[k] = v
				}
			}
			run := f.run("anotify-merge", mergeParams("1"), extras)
			if run.exit != 0 {
				t.Fatalf("非冲突同步失败应升级 record(escalate) 并退出 0，实际 %d\n%s", run.exit, run.output)
			}
			if len(run.emits) != 1 {
				t.Fatalf("非冲突同步失败应 emit 1 条 record(escalate)，实际 %+v\n%s", run.emits, run.output)
			}
			emit := run.emits[0]
			if emit.target != "anotify-record" || emit.id != "merge-sync-escalate-1" {
				t.Fatalf("emit = %q（id=%q），期望 anotify-record（id=merge-sync-escalate-1）", emit.target, emit.id)
			}
			if outcome, _ := emit.data["outcome"].(string); outcome != "merge_escalate" {
				t.Fatalf("outcome=%q，期望 merge_escalate", outcome)
			}
			findings, _ := emit.data["findings"].(string)
			for _, want := range []string{tc.want, "不是合并冲突", "需要人接手"} {
				if !strings.Contains(findings, want) {
					t.Fatalf("findings=%q 缺 %q", findings, want)
				}
			}
			if strings.Contains(findings, "review 轮数已到上限") {
				t.Fatalf("非冲突失败不该写轮数上限文案：%q", findings)
			}
			recordRun := f.run("anotify-record", emitParams(emit), map[string]string{"GH_HEAD": "feature-branch"})
			if recordRun.exit != 1 {
				t.Fatalf("record(merge_escalate) 应退出 1，实际 %d\n%s", recordRun.exit, recordRun.output)
			}
			raw, _ := os.ReadFile(f.ghLog)
			calls := string(raw)
			for _, want := range []string{"issue comment 1228", "pr comment 1231", "review 已通过", "anotify:merge-blocked", tc.want, "不是合并冲突"} {
				if !strings.Contains(calls, want) {
					t.Fatalf("交回人的评论/标记缺 %q：\n%s", want, calls)
				}
			}
			if strings.Contains(calls, "anotify:review-rejected") || strings.Contains(calls, "第 3 轮 review 仍未通过") {
				t.Fatalf("review 已通过的合并升级不该写 review-rejected 或误报 review 未通过：\n%s", calls)
			}
			if strings.Contains(calls, "review 轮数已到上限") {
				t.Fatalf("非冲突失败不该写轮数上限文案：\n%s", calls)
			}
			if strings.Contains(calls, "pr merge 1231") {
				t.Fatalf("同步失败不该合并：\n%s", calls)
			}
			recordRaw, err := os.ReadFile(filepath.Join(recordRun.artDir, "record.json"))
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
			if record.Outcome != "merge_escalate" || !strings.Contains(record.Line, "不是合并冲突") || !strings.Contains(record.Line, "需要人接手") {
				t.Fatalf("record.json=%+v，期望 outcome=merge_escalate 且说明不是合并冲突", record)
			}
		})
	}
}

func TestIssueFixMergeSyncConflictRoundLimitInvalidEscalates(t *testing.T) {
	f := setupConflictRecordFlow(t)
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "0",
	})
	if run.exit != 0 {
		t.Fatalf("ROUND_LIMIT 无效的冲突应升级 record(merge_escalate) 并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" {
		t.Fatalf("ROUND_LIMIT 无效应 emit record(merge_escalate)，实际 %+v\n%s", run.emits, run.output)
	}
	emit := run.emits[0]
	if outcome, _ := emit.data["outcome"].(string); outcome != "merge_escalate" {
		t.Fatalf("outcome=%q，期望 merge_escalate", outcome)
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"ROUND_LIMIT=0", "配置无效", "需要人接手"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings=%q 缺 %q", findings, want)
		}
	}
	if strings.Contains(findings, "review 轮数已到上限") {
		t.Fatalf("ROUND_LIMIT 无效不该误报轮数已到上限：%q", findings)
	}
	recordRun := f.run("anotify-record", emitParams(emit), map[string]string{"GH_HEAD": "feature-branch", "ROUND_LIMIT": "0"})
	if recordRun.exit != 1 {
		t.Fatalf("record(merge_escalate) 应退出 1，实际 %d\n%s", recordRun.exit, recordRun.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"ROUND_LIMIT=0", "配置无效", "anotify:merge-blocked", "需要人接手", "review 已通过"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("ROUND_LIMIT 无效的评论/标记缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("review 已通过的合并升级不该写 review-rejected：\n%s", calls)
	}
	if strings.Contains(calls, "review 轮数已到上限") {
		t.Fatalf("ROUND_LIMIT 无效不该误报轮数已到上限：\n%s", calls)
	}
	recordRaw, err := os.ReadFile(filepath.Join(recordRun.artDir, "record.json"))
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
	if record.Outcome != "merge_escalate" || !strings.Contains(record.Line, "配置无效") {
		t.Fatalf("record.json=%+v，期望 outcome=merge_escalate 且说明配置无效", record)
	}
}

func TestIssueFixMergeSyncConflictMissingBranchEscalates(t *testing.T) {
	f := setupConflictRecordFlow(t)
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
		"GH_HEAD":               "",
	})
	if run.exit != 0 {
		t.Fatalf("读不到源分支应升级 record(merge_escalate) 并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" {
		t.Fatalf("读不到源分支应 emit record(merge_escalate)，实际 %+v\n%s", run.emits, run.output)
	}
	emit := run.emits[0]
	if outcome, _ := emit.data["outcome"].(string); outcome != "merge_escalate" {
		t.Fatalf("outcome=%q，期望 merge_escalate", outcome)
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"读不到 PR 源分支", "需要人接手"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings=%q 缺 %q", findings, want)
		}
	}
	if strings.Contains(findings, "review 轮数已到上限") {
		t.Fatalf("读不到源分支不该误报轮数已到上限：%q", findings)
	}
	recordRun := f.run("anotify-record", emitParams(emit), map[string]string{"GH_HEAD": ""})
	if recordRun.exit != 1 {
		t.Fatalf("record(merge_escalate) 应退出 1，实际 %d\n%s", recordRun.exit, recordRun.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"读不到 PR 源分支", "anotify:merge-blocked", "需要人接手", "review 已通过"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("读不到源分支的评论/标记缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("review 已通过的合并升级不该写 review-rejected：\n%s", calls)
	}
	if strings.Contains(calls, "review 轮数已到上限") {
		t.Fatalf("读不到源分支不该误报轮数已到上限：\n%s", calls)
	}
}

func TestIssueFixMergeSyncUsesUpdateBranchWhenSucceeded(t *testing.T) {
	f := setupConflictRecordFlow(t)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
		"GH_UPDATE_BRANCH_EXIT": "0",
		"GH_PR_STATE":           "OPEN",
		"GH_PR_CHECKS":          `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_MERGE_STATE":        "CLEAN",
		"WATCH_POLL_SEC":        "0",
		"WATCH_MAX_POLLS":       "1",
	})
	if run.exit != 0 {
		t.Fatalf("gh pr update-branch 成功应继续合并并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("同步并合并成功不应派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	if _, err := os.Stat(f.promptLog); err == nil {
		t.Fatal("gh pr update-branch 成功时不该走本地 worktree+agent 解冲突")
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{
		"pr update-branch 1231 --repo acme/repo",
		"pr checks 1231 --repo acme/repo --json name,state",
		"pr merge 1231 --repo acme/repo --squash --delete-branch",
	} {
		if !strings.Contains(calls, want) {
			t.Fatalf("update-branch 成功路径的 gh 调用缺 %q：\n%s", want, calls)
		}
	}
}

func TestIssueFixMergeSyncFixEmitRetriesExit5(t *testing.T) {
	f := setupConflictRecordFlow(t)
	writeFlowStub(t, f, "anode", conflictAnodeStub)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	log := filepath.Join(f.root, "anode.log")
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
		"ANODE_LOG":             log,
		"ANODE_FAIL_FIRST":      "1",
	})
	if run.exit != 0 {
		t.Fatalf("emit 首次 exit 5 后重试成功应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "merge-sync-fix-1" {
		t.Fatalf("重试后应只 emit 1 条 fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("读 anode 日志: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || lines[0] != "anotify-fix merge-sync-fix-1" || lines[1] != lines[0] {
		t.Fatalf("exit 5 重发必须带同一个 id 且只成功一次，实际调用：\n%s", raw)
	}
	if !strings.Contains(run.output, "结果未知（第 1 次）") {
		t.Fatalf("输出没记录 exit 5 重试：\n%s", run.output)
	}
}

func TestIssueFixMergeSyncFixEmitPrunedEscalates(t *testing.T) {
	f := setupConflictRecordFlow(t)
	writeFlowStub(t, f, "anode", conflictAnodeStub)
	log := filepath.Join(f.root, "anode.log")
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
		"ANODE_LOG":             log,
		"ANODE_PRUNED":          `{"taskId":null,"eventId":"evt_1","to":"anotify-fix","pruned":{"reason":"max_hops"}}`,
	})
	if run.exit != 1 {
		t.Fatalf("回 fix 与升级 record 都被剪枝时应退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("被剪枝的 emit 不该算成功派发，实际 %+v\n%s", run.emits, run.output)
	}
	for _, want := range []string{"emit 被剪枝", "升级 record 派发失败"} {
		if !strings.Contains(run.output, want) {
			t.Fatalf("输出缺 %q：\n%s", want, run.output)
		}
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"issue comment 1228", "pr comment 1231", "anotify:merge-blocked", "review 已通过", "回 fix 派发失败"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("emit 失败交回人缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("review 已通过的合并升级不该写 review-rejected：\n%s", calls)
	}
}

func TestIssueFixMergeSyncConflictHonorsRoundLimit(t *testing.T) {
	f := setupConflictRecordFlow(t)
	extras := map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
	}
	for _, round := range []string{"1", "2"} {
		run := f.run("anotify-merge", mergeParams(round), extras)
		if run.exit != 0 {
			t.Fatalf("第 %s 轮冲突回 fix 应退出 0，实际 %d\n%s", round, run.exit, run.output)
		}
		if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "merge-sync-fix-"+round {
			t.Fatalf("第 %s 轮冲突应 emit fix（id=merge-sync-fix-%s），实际 %+v\n%s", round, round, run.emits, run.output)
		}
		if got, _ := run.emits[0].data["round"].(float64); got != float64(round[0]-'0') {
			t.Fatalf("第 %s 轮回 fix 的 round=%v", round, run.emits[0].data["round"])
		}
	}
	run3 := f.run("anotify-merge", mergeParams("3"), extras)
	if run3.exit != 0 {
		t.Fatalf("第 3 轮冲突应升级 record(merge_escalate) 并退出 0，实际 %d\n%s", run3.exit, run3.output)
	}
	if len(run3.emits) != 1 || run3.emits[0].target != "anotify-record" || run3.emits[0].id != "merge-sync-escalate-3" {
		t.Fatalf("第 3 轮冲突应 emit record(merge_escalate)，实际 %+v\n%s", run3.emits, run3.output)
	}
	if outcome, _ := run3.emits[0].data["outcome"].(string); outcome != "merge_escalate" {
		t.Fatalf("第 3 轮 outcome=%q，期望 merge_escalate", outcome)
	}
	recordRun := f.run("anotify-record", emitParams(run3.emits[0]), map[string]string{"GH_HEAD": "feature-branch"})
	if recordRun.exit != 1 {
		t.Fatalf("record(merge_escalate) 应退出 1，实际 %d\n%s", recordRun.exit, recordRun.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"review 轮数已到上限", "需要人接手", "review 已通过", "anotify:merge-blocked"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("终止时交回人的评论/标记缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("review 已通过的合并升级不该写 review-rejected：\n%s", calls)
	}
	recordRaw, err := os.ReadFile(filepath.Join(recordRun.artDir, "record.json"))
	if err != nil {
		t.Fatalf("读 record.json: %v", err)
	}
	var record struct {
		Outcome string `json:"outcome"`
	}
	if err := json.Unmarshal(recordRaw, &record); err != nil {
		t.Fatalf("解析 record.json: %v\n%s", err, recordRaw)
	}
	if record.Outcome != "merge_escalate" {
		t.Fatalf("终止 record outcome=%q，期望 merge_escalate", record.Outcome)
	}
}

func TestIssueFixImplementStuckCarriesRoundAndContextToRecord(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", `#!/bin/sh
printf '{"ok":true,"pr":"https://github.com/acme/repo/pull/1245","branch":"pi-subagent/issue-1245-web-part-a-r2","reason":"no commit"}\n' > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
exit 0
`)
	run := f.run("anotify-implement", map[string]string{
		"repo": "acme/repo", "issue": "1245", "round": "2", "area": "web",
		"areas": "web,playbook", "touchesShared": "true", "scope": "part-a",
	}, nil)
	if run.exit != 0 {
		t.Fatalf("implement 无提交 stuck 应正常 emit record，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "implement-stuck" {
		t.Fatalf("应 emit record(implement-stuck)，实际 %+v\n%s", run.emits, run.output)
	}
	data := run.emits[0].data
	if got, _ := data["round"].(float64); got != 2 {
		t.Fatalf("implement-stuck round=%v，期望 2", data["round"])
	}
	if got, _ := data["pr"].(string); got != "https://github.com/acme/repo/pull/1245" {
		t.Fatalf("implement-stuck pr=%q", data["pr"])
	}
	if got, _ := data["area"].(string); got != "web" {
		t.Fatalf("implement-stuck area=%q，期望 web", data["area"])
	}
	if got, _ := data["areas"].(string); got != "web,playbook" {
		t.Fatalf("implement-stuck areas=%q，期望 web,playbook", data["areas"])
	}
	if got, _ := data["scope"].(string); got != "part-a" {
		t.Fatalf("implement-stuck scope=%q，期望 part-a", data["scope"])
	}
	if got, _ := data["touchesShared"].(bool); !got {
		t.Fatalf("implement-stuck touchesShared=%v，期望 true", data["touchesShared"])
	}
	if outcome, _ := data["outcome"].(string); outcome != "stuck" {
		t.Fatalf("implement-stuck outcome=%q，期望 stuck", outcome)
	}
	if findings, _ := data["findings"].(string); !strings.Contains(findings, "没有超前") {
		t.Fatalf("implement-stuck findings=%q 缺无提交原因", findings)
	}
}

func TestIssueFixReviewConflictBackfillsBranchFromPR(t *testing.T) {
	f := newIssueFlow(t)
	run := f.run("anotify-review", map[string]string{
		"repo": "acme/repo", "issue": "1243", "round": "1",
		"pr":   "https://github.com/acme/repo/pull/1300",
		"area": "playbook", "areas": "playbook", "scope": "conflict", "touchesShared": "false",
	}, map[string]string{
		"GH_PR_MERGE_JSON": `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`,
		"GH_PR_HEAD":       "feature-branch",
	})
	if run.exit != 0 {
		t.Fatalf("review 冲突回退退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" {
		t.Fatalf("应 emit fix，实际 %+v\n%s", run.emits, run.output)
	}
	if got, _ := run.emits[0].data["branch"].(string); got != "feature-branch" {
		t.Fatalf("空 branch 应回查 gh pr view headRefName 补成 feature-branch，实际 %q", got)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "pr view https://github.com/acme/repo/pull/1300 --repo acme/repo --json headRefName") {
		t.Fatalf("review 没回查 PR 源分支：\n%s", calls)
	}
	if _, err := os.Stat(f.promptLog); err == nil {
		t.Fatalf("review 冲突路径不该跑 agent")
	}
}

func TestIssueFixReviewConflictMissingBranchEscalates(t *testing.T) {
	f := newIssueFlow(t)
	run := f.run("anotify-review", map[string]string{
		"repo": "acme/repo", "issue": "1243", "round": "1",
		"pr":   "https://github.com/acme/repo/pull/1300",
		"area": "playbook", "areas": "playbook", "scope": "conflict", "touchesShared": "false",
	}, map[string]string{
		"GH_PR_MERGE_JSON": `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`,
		"GH_PR_HEAD":       "",
	})
	if run.exit != 0 {
		t.Fatalf("读不到源分支应 emit record(escalate) 并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "review-escalate" {
		t.Fatalf("读不到源分支不该 emit 空 branch 的 fix，实际 %+v\n%s", run.emits, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "escalate" {
		t.Fatalf("outcome=%q，期望 escalate", outcome)
	}
	if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "读不到 PR") || !strings.Contains(findings, "源分支") {
		t.Fatalf("findings=%q 缺读不到源分支说明", findings)
	}
	if _, err := os.Stat(f.promptLog); err == nil {
		t.Fatalf("读不到源分支不该跑 agent")
	}
}

func TestIssueFixReviewRejectEmitUsesRetryAndDetectsPruned(t *testing.T) {
	t.Run("retry-exit5", func(t *testing.T) {
		f := newIssueFlow(t)
		writeFlowStub(t, f, "anode", conflictAnodeStub)
		writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
		log := filepath.Join(f.root, "anode.log")
		run := f.run("anotify-review", map[string]string{
			"repo": "acme/repo", "issue": "1243", "round": "1",
			"pr": "https://github.com/acme/repo/pull/1300", "branch": "feature-branch",
			"area": "playbook", "areas": "playbook", "scope": "conflict", "touchesShared": "false",
		}, map[string]string{
			"GH_PR_MERGE_JSON": `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`,
			"ANODE_LOG":        log,
			"ANODE_FAIL_FIRST": "1",
		})
		if run.exit != 0 {
			t.Fatalf("emit exit 5 重试成功应退出 0，实际 %d\n%s", run.exit, run.output)
		}
		if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "review-fix" {
			t.Fatalf("重试后应只 emit 1 条 fix，实际 %+v\n%s", run.emits, run.output)
		}
		raw, err := os.ReadFile(log)
		if err != nil {
			t.Fatalf("读 anode 日志: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 2 || lines[0] != "anotify-fix review-fix" || lines[1] != lines[0] {
			t.Fatalf("exit 5 重发必须带同一个 id，实际调用：\n%s", raw)
		}
		if !strings.Contains(run.output, "结果未知（第 1 次）") {
			t.Fatalf("输出没记录 exit 5 重试：\n%s", run.output)
		}
	})
	for _, tc := range []struct {
		name   string
		round  string
		target string
	}{
		{"fix-pruned", "1", "anotify-fix"},
		{"escalate-pruned", "3", "anotify-record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssueFlow(t)
			writeFlowStub(t, f, "anode", conflictAnodeStub)
			log := filepath.Join(f.root, "anode.log")
			run := f.run("anotify-review", map[string]string{
				"repo": "acme/repo", "issue": "1243", "round": tc.round,
				"pr": "https://github.com/acme/repo/pull/1300", "branch": "feature-branch",
				"area": "playbook", "areas": "playbook", "scope": "conflict", "touchesShared": "false",
			}, map[string]string{
				"GH_PR_MERGE_JSON": `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`,
				"ROUND_LIMIT":      "3",
				"ANODE_LOG":        log,
				"ANODE_PRUNED":     `{"taskId":null,"eventId":"evt_1","to":"` + tc.target + `","pruned":{"reason":"max_hops"}}`,
			})
			if run.exit != 1 {
				t.Fatalf("emit 被剪枝不能静默退出 0，实际 %d\n%s", run.exit, run.output)
			}
			if len(run.emits) != 0 {
				t.Fatalf("被剪枝的 emit 不该记成成功，实际 %+v\n%s", run.emits, run.output)
			}
			if !strings.Contains(run.output, "emit 被剪枝") || !strings.Contains(run.output, tc.target) {
				t.Fatalf("输出没说明 emit 被剪枝（%s）：\n%s", tc.target, run.output)
			}
		})
	}
}

func TestIssueFixReviewConflictDetectionFailsClosed(t *testing.T) {
	cases := []struct {
		name  string
		merge string
		exit  string
		want  string
	}{
		{"gh-failed", "", "1", "无法确认"},
		{"unknown", `{"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN"}`, "0", "UNKNOWN"},
		{"missing-state", `{"mergeable":"MERGEABLE"}`, "0", "无法确认"},
		{"malformed", `not-json`, "0", "无法确认"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssueFlow(t)
			writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
			run := f.run("anotify-review", map[string]string{
				"repo": "acme/repo", "issue": "1243", "round": "1",
				"pr": "https://github.com/acme/repo/pull/1300", "branch": "feature-branch",
				"area": "playbook", "areas": "playbook", "scope": "conflict", "touchesShared": "false",
			}, map[string]string{
				"GH_PR_MERGE_JSON": tc.merge,
				"GH_PR_MERGE_EXIT": tc.exit,
			})
			if run.exit != 0 {
				t.Fatalf("无法确认合并状态应走退回路径并退出 0，实际 %d\n%s", run.exit, run.output)
			}
			if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "review-fix" {
				t.Fatalf("无法确认合并状态应退回 fix，实际 %+v\n%s", run.emits, run.output)
			}
			if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "无法确认") || !strings.Contains(findings, tc.want) {
				t.Fatalf("findings=%q 缺 %q", findings, tc.want)
			}
			if _, err := os.Stat(f.promptLog); err == nil {
				t.Fatalf("合并状态不可确认时不能直接跑 review agent")
			}
			raw, _ := os.ReadFile(f.ghLog)
			if n := strings.Count(string(raw), "pr view https://github.com/acme/repo/pull/1300 --repo acme/repo --json mergeable,mergeStateStatus"); n != 3 {
				t.Fatalf("合并状态不可确认应重试 3 次，实际 %d 次：\n%s", n, raw)
			}
		})
	}
}
