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
  'issue view') printf '%s\n' "${GH_ISSUE_STATE:-OPEN}" ;;
  'issue comment') exit 0 ;;
  'pr comment') exit 0 ;;
  'pr merge') exit "${GH_MERGE_EXIT:-0}" ;;
  'pr checks') printf '%s\n' "${GH_PR_CHECKS:-[]}" ;;
  'pr update-branch') exit "${GH_UPDATE_BRANCH_EXIT:-1}" ;;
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

func TestIssueFixRecordSyncConflictEmitsFixWithConflictDetails(t *testing.T) {
	f := setupConflictRecordFlow(t)
	run := f.run("anotify-record", recordWatchParams("feature-branch", "1"), map[string]string{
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
	if emit.target != "anotify-fix" || emit.id != "record-sync-fix-1" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-fix（id=record-sync-fix-1）", emit.target, emit.id)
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
		t.Fatalf("sync 失败时不该开自动合并：\n%s", calls)
	}
}

func TestIssueFixRecordStuckConflictEmitsFix(t *testing.T) {
	f := setupConflictRecordFlow(t)
	params := recordWatchParams("feature-branch", "1")
	params["outcome"] = "stuck"
	params["findings"] = "执行体没能完成：分支没包含最新 origin/main（合并冲突：conflict.txt）"
	run := f.run("anotify-record", params, map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
	})
	if run.exit != 0 {
		t.Fatalf("stuck+合并冲突同步失败应回 fix 并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "record-sync-fix-1" {
		t.Fatalf("stuck+合并冲突应 emit fix，实际 %+v\n%s", run.emits, run.output)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "冲突文件") || !strings.Contains(findings, "conflict.txt") || !strings.Contains(findings, "git status") {
		t.Fatalf("stuck+合并冲突的 findings=%q 缺冲突文件或 git status", findings)
	}
}

func TestIssueFixRecordSyncConflictAtRoundLimitEscalates(t *testing.T) {
	f := setupConflictRecordFlow(t)
	run := f.run("anotify-record", recordWatchParams("feature-branch", "3"), map[string]string{
		"PI_MODE":               "record-sync",
		"GH_UPDATE_BRANCH_EXIT": "1",
		"ROUND_LIMIT":           "3",
	})
	if run.exit != 1 {
		t.Fatalf("round 到上限的同步失败应判失败并退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("round 到上限不该再 emit fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"需要人接手", "没有开启自动合并", "anotify:review-rejected"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("交回人的评论缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("同步失败时不该开自动合并：\n%s", calls)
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
	if record.Outcome != "escalate" || !strings.Contains(record.Line, "需要人接手") {
		t.Fatalf("record.json=%+v，期望 outcome=escalate 且 line 写清需要人接手", record)
	}
}
