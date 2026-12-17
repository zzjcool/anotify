package pkgspec

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/sourcespec"
)

const mergeGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
cmd="$1"; sub="$2"; shift 2
case "$cmd $sub" in
  'issue comment') exit 0 ;;
  'pr comment') exit 0 ;;
  'label create') exit 0 ;;
  'pr edit') exit "${GH_PR_EDIT_EXIT:-0}" ;;
  'pr list')
    printf '%s\n' "${GH_PR_LIST:-[]}"
    ;;
  'pr merge')
    num="$1"
    if [ -n "${GH_MERGE_FAIL:-}" ]; then exit "$GH_MERGE_FAIL"; fi
    if [ -n "${GH_STATE_DIR:-}" ]; then printf 'MERGED\n' > "$GH_STATE_DIR/$num.state"; fi
    exit "${GH_MERGE_EXIT:-0}"
    ;;
  'pr update-branch') exit "${GH_UPDATE_BRANCH_EXIT:-1}" ;;
  'pr checks')
    num="$1"
    if [ -n "${GH_CHECKS_DIR:-}" ] && [ -f "$GH_CHECKS_DIR/$num.checks" ]; then
      cat "$GH_CHECKS_DIR/$num.checks"
    else
      printf '%s\n' "${GH_PR_CHECKS:-[]}"
    fi
    ;;
  'pr view')
    num="$1"
    shift
    fields=""
    for a in "$@"; do fields="$fields $a"; done
    case "$fields" in
      *"headRefName,isCrossRepository"*)
        head=${GH_HEAD-feature-branch}
        cross=${GH_CROSS:-false}
        if [ -n "${GH_META_DIR:-}" ]; then
          if [ -f "$GH_META_DIR/$num.head" ]; then head=$(cat "$GH_META_DIR/$num.head"); fi
          if [ -f "$GH_META_DIR/$num.cross" ]; then cross=$(cat "$GH_META_DIR/$num.cross"); fi
        fi
        printf '%s\n' "$head $cross"
        ;;
      *"--json headRefName"*)
        head=${GH_HEAD-feature-branch}
        if [ -n "${GH_META_DIR:-}" ] && [ -f "$GH_META_DIR/$num.head" ]; then head=$(cat "$GH_META_DIR/$num.head"); fi
        printf '%s\n' "$head"
        ;;
      *"--json state"*)
        state=${GH_PR_STATE:-OPEN}
        if [ -n "${GH_STATE_DIR:-}" ] && [ -f "$GH_STATE_DIR/$num.state" ]; then state=$(cat "$GH_STATE_DIR/$num.state"); fi
        printf '%s\n' "$state"
        ;;
      *"--json mergeStateStatus"*)
        ms=${GH_MERGE_STATE:-CLEAN}
        if [ -n "${GH_META_DIR:-}" ] && [ -f "$GH_META_DIR/$num.merge_state" ]; then ms=$(cat "$GH_META_DIR/$num.merge_state"); fi
        printf '%s\n' "$ms"
        ;;
      *"--json comments"*)
        if [ -n "${GH_META_DIR:-}" ] && [ -f "$GH_META_DIR/$num.comments" ]; then
          cat "$GH_META_DIR/$num.comments"
        else
          printf '%s\n' "${GH_PR_COMMENTS:-}"
        fi
        ;;
      *"--json body"*)
        if [ -n "${GH_META_DIR:-}" ] && [ -f "$GH_META_DIR/$num.body" ]; then
          cat "$GH_META_DIR/$num.body"
        else
          printf '%s\n' "${GH_PR_BODY:-}"
        fi
        ;;
      *) printf '%s\n' "${GH_PR_STATE:-OPEN}" ;;
    esac
    ;;
esac
exit 0
`

func newMergeFlow(t *testing.T) *issueFlow {
	t.Helper()
	f := newIssueFlow(t)
	writeFlowStub(t, f, "gh", mergeGhStub)
	return f
}

func mergeParams() map[string]string {
	return map[string]string{"repo": "acme/repo"}
}

func mergeExtras(branch string) map[string]string {
	return map[string]string{
		"GH_HEAD":               branch,
		"GH_PR_LIST":            `[{"number":1231,"headRefName":"` + branch + `","createdAt":"2026-12-17T10:10:00Z","mergeStateStatus":"CLEAN"}]`,
		"GH_UPDATE_BRANCH_EXIT": "0",
		"GH_PR_STATE":           "OPEN",
		"GH_MERGE_STATE":        "CLEAN",
		"GH_PR_CHECKS":          `[]`,
		"WATCH_POLL_SEC":        "0",
		"WATCH_MAX_POLLS":       "2",
		"ROUND_LIMIT":           "3",
	}
}

func seedMergeBranch(t *testing.T, f *issueFlow, branch string) {
	t.Helper()
	runFlowGit(t, f.repoDir, "branch", branch)
	runFlowGit(t, f.repoDir, "push", "-q", "origin", branch)
}

func setupConflictMergeFlow(t *testing.T, branch string) *issueFlow {
	t.Helper()
	f := newMergeFlow(t)
	runFlowGit(t, f.repoDir, "branch", branch)
	runFlowGit(t, f.repoDir, "push", "-q", "origin", branch)
	runFlowGit(t, f.repoDir, "checkout", "-q", branch)
	if err := os.WriteFile(filepath.Join(f.repoDir, "conflict.txt"), []byte("from branch\n"), 0o644); err != nil {
		t.Fatalf("写 conflict.txt: %v", err)
	}
	runFlowGit(t, f.repoDir, "add", "conflict.txt")
	runFlowGit(t, f.repoDir, "commit", "-q", "-m", "branch change")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", branch)
	runFlowGit(t, f.repoDir, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(f.repoDir, "conflict.txt"), []byte("from main\n"), 0o644); err != nil {
		t.Fatalf("写 conflict.txt: %v", err)
	}
	runFlowGit(t, f.repoDir, "add", "conflict.txt")
	runFlowGit(t, f.repoDir, "commit", "-q", "-m", "main change")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "main")
	return f
}

func TestIssueFixMergeMergesFifoQueueAndIsIdempotentAcrossCycles(t *testing.T) {
	f := newMergeFlow(t)
	seedMergeBranch(t, f, "pi-subagent/issue-1228-playbook-r1")
	stateDir := filepath.Join(f.root, "states")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("建 stateDir: %v", err)
	}
	extras := mergeExtras("pi-subagent/issue-1228-playbook-r1")
	extras["GH_PR_LIST"] = `[{"number":1232,"headRefName":"pi-subagent/issue-1229-playbook-r1","createdAt":"2026-12-17T10:20:00Z","mergeStateStatus":"CLEAN"},{"number":1231,"headRefName":"pi-subagent/issue-1228-playbook-r1","createdAt":"2026-12-17T10:10:00Z","mergeStateStatus":"CLEAN"}]`
	extras["GH_STATE_DIR"] = stateDir
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 0 {
		t.Fatalf("合并队列应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("正常合并不该 emit，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	first := strings.Index(calls, "pr merge 1231 --repo acme/repo --squash --delete-branch")
	second := strings.Index(calls, "pr merge 1232 --repo acme/repo --squash --delete-branch")
	if first < 0 || second < 0 || !(first < second) {
		t.Fatalf("合并器必须按 createdAt 最早一条先合（1231=%d 1232=%d）：\n%s", first, second, calls)
	}
	if !strings.Contains(calls, "pr update-branch 1231 --repo acme/repo") {
		t.Fatalf("合并前没有同步基线（gh pr update-branch）：\n%s", calls)
	}
	run2 := f.run("anotify-merge", mergeParams(), extras)
	if run2.exit != 0 {
		t.Fatalf("第二轮合并应退出 0，实际 %d\n%s", run2.exit, run2.output)
	}
	raw2, _ := os.ReadFile(f.ghLog)
	if got := strings.Count(string(raw2), "pr merge 1231 --repo acme/repo"); got != 1 {
		t.Fatalf("同一 PR 跨两个周期只能合并一次（幂等），实际 merge 调用 %d 次：\n%s", got, raw2)
	}
	if got := strings.Count(string(raw2), "pr merge 1232 --repo acme/repo"); got != 1 {
		t.Fatalf("同一 PR 跨两个周期只能合并一次（幂等），实际 merge 调用 %d 次：\n%s", got, raw2)
	}
}

func TestIssueFixMergeResolvesConflictWithAgentAndMerges(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-r1"
	f := setupConflictMergeFlow(t, branch)
	writeFlowStub(t, f, "pi", `#!/bin/sh
printf 'resolved\n' > conflict.txt
git add conflict.txt
git commit -q --no-edit
printf '{"ok":true,"reason":"保留双方语义"}\n' > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
exit 0
`)
	extras := mergeExtras(branch)
	extras["GH_UPDATE_BRANCH_EXIT"] = "1"
	extras["PI_MODE"] = "merge"
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 0 {
		t.Fatalf("解冲突后合并应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("解冲突成功不该 emit fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "pr merge 1231 --repo acme/repo --squash --delete-branch") {
		t.Fatalf("解冲突后没有合并 PR：\n%s", calls)
	}
	out, err := runFlowGitAllowErr(t, f.originDir, "merge-base", "--is-ancestor", "main", branch)
	if err != nil {
		t.Fatalf("推回 origin 的分支仍不含 main（合并没落地）：%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(run.artDir, "agent.log")); err != nil {
		t.Fatalf("解冲突 agent 输出没有落 artifacts/agent.log: %v", err)
	}
}

func runFlowGitAllowErr(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestIssueFixMergeConflictUnresolvableBouncesToFix(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-scope-a-r1"
	f := setupConflictMergeFlow(t, branch)
	extras := mergeExtras(branch)
	extras["GH_UPDATE_BRANCH_EXIT"] = "1"
	extras["PI_MODE"] = "merge"
	extras["GH_PR_COMMENTS"] = "<!-- anotify:review-approved round=2 --> 链上 review 通过"
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 0 {
		t.Fatalf("解不了冲突应带 findings 回 fix 并退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 {
		t.Fatalf("应 emit 1 条 fix，实际 %+v\n%s", run.emits, run.output)
	}
	emit := run.emits[0]
	if emit.target != "anotify-fix" || emit.id != "merge-sync-fix-2" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-fix（id=merge-sync-fix-2）", emit.target, emit.id)
	}
	if got, _ := emit.data["issue"].(float64); got != 1228 {
		t.Fatalf("回 fix 的 issue=%v，期望从分支解析出 1228", emit.data["issue"])
	}
	if got, _ := emit.data["round"].(float64); got != 2 {
		t.Fatalf("回 fix 的 round=%v，期望用 PR 评论里最新 review-approved round=2", emit.data["round"])
	}
	if got, _ := emit.data["branch"].(string); got != branch {
		t.Fatalf("回 fix 的 branch=%q，期望 %q", got, branch)
	}
	if got, _ := emit.data["pr"].(string); got != "https://github.com/acme/repo/pull/1231" {
		t.Fatalf("回 fix 的 pr=%q", emit.data["pr"])
	}
	if got, _ := emit.data["area"].(string); got != "playbook" {
		t.Fatalf("回 fix 的 area=%q，期望 playbook", got)
	}
	if got, _ := emit.data["scope"].(string); got != "scope-a" {
		t.Fatalf("回 fix 的 scope=%q，期望 scope-a", got)
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"冲突文件", "conflict.txt", "git status", "AA conflict.txt", "解冲突"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings=%q 缺 %q", findings, want)
		}
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"issue comment 1228", "带 findings 回 fix", "pr edit 1231 --repo acme/repo --remove-label merge-ready"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("回 fix 的 gh 调用缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("已回 fix 时不该留 review-rejected marker：\n%s", calls)
	}
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("冲突没解开时不该合并：\n%s", calls)
	}
}

func TestIssueFixMergeConflictAtRoundLimitEscalates(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-r3"
	f := setupConflictMergeFlow(t, branch)
	extras := mergeExtras(branch)
	extras["GH_UPDATE_BRANCH_EXIT"] = "1"
	extras["PI_MODE"] = "merge"
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 1 {
		t.Fatalf("round 到上限的冲突应判失败并退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("round 到上限不该再 emit fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"需要人接手", "review 轮数已到上限", "anotify:review-rejected", "pr edit 1231 --repo acme/repo --remove-label merge-ready"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("交回人的评论/标记缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("冲突没解开时不该合并：\n%s", calls)
	}
}

func TestIssueFixMergeGateRedBouncesToFixAndRemovesLabel(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-scope-a-r1"
	f := newMergeFlow(t)
	seedMergeBranch(t, f, branch)
	extras := mergeExtras(branch)
	extras["GH_MERGE_STATE"] = "BLOCKED"
	extras["GH_PR_CHECKS"] = `[{"name":"pr-ready","state":"FAILURE"},{"name":"quick（make ci）","state":"FAILURE"},{"name":"e2e","state":"PENDING"}]`
	extras["GH_PR_COMMENTS"] = "<!-- anotify:review-approved round=2 --> 链上 review 通过"
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 0 {
		t.Fatalf("门禁红回 fix 应成功退出，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 {
		t.Fatalf("门禁红应派发 1 条 fix，实际 %d 条：%+v\n%s", len(run.emits), run.emits, run.output)
	}
	emit := run.emits[0]
	if emit.target != "anotify-fix" || emit.id != "merge-red-fix-2" {
		t.Fatalf("emit = %q（id=%q），期望 anotify-fix（id=merge-red-fix-2）", emit.target, emit.id)
	}
	if got, _ := emit.data["round"].(float64); got != 2 {
		t.Fatalf("回 fix 的 round=%v，期望 2", emit.data["round"])
	}
	if got, _ := emit.data["issue"].(float64); got != 1228 {
		t.Fatalf("回 fix 的 issue=%v，期望 1228", emit.data["issue"])
	}
	findings, _ := emit.data["findings"].(string)
	for _, want := range []string{"auto-merge 后门禁红了", "pr-ready", "quick（make ci）"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings=%q 缺 %q", findings, want)
		}
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"带 findings 回 fix", "pr edit 1231 --repo acme/repo --remove-label merge-ready"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("门禁红回 fix 的 gh 调用缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("门禁红时不该合并：\n%s", calls)
	}
}

func TestIssueFixMergeGateDirtyBouncesToFix(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-r1"
	f := newMergeFlow(t)
	seedMergeBranch(t, f, branch)
	extras := mergeExtras(branch)
	extras["GH_MERGE_STATE"] = "DIRTY"
	run := f.run("anotify-merge", mergeParams(), extras)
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

func TestIssueFixMergeGateRedAtRoundLimitEscalates(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-r3"
	f := newMergeFlow(t)
	seedMergeBranch(t, f, branch)
	extras := mergeExtras(branch)
	extras["GH_MERGE_STATE"] = "BLOCKED"
	extras["GH_PR_CHECKS"] = `[{"name":"pr-ready","state":"FAILURE"}]`
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 1 {
		t.Fatalf("门禁红且 round 已到上限应退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("round 到上限不应再回 fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"review 轮数已到上限", "重投 issue #1228", "anotify:review-rejected", "pr edit 1231 --repo acme/repo --remove-label merge-ready"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("到上限的提示缺 %q：\n%s", want, calls)
		}
	}
}

func TestIssueFixMergeGatePendingTimeoutLeavesResubmitHint(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-r1"
	f := newMergeFlow(t)
	seedMergeBranch(t, f, branch)
	extras := mergeExtras(branch)
	extras["GH_MERGE_STATE"] = "BLOCKED"
	extras["GH_PR_CHECKS"] = `[{"name":"pr-ready","state":"PENDING"}]`
	extras["WATCH_MAX_POLLS"] = "1"
	run := f.run("anotify-merge", mergeParams(), extras)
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
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("pending 时不该合并：\n%s", calls)
	}
}

func TestIssueFixMergeClosedPRIsFailed(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-r1"
	f := newMergeFlow(t)
	seedMergeBranch(t, f, branch)
	extras := mergeExtras(branch)
	extras["GH_PR_STATE"] = "CLOSED"
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 1 {
		t.Fatalf("PR 已关闭且未合并应判失败并退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("PR 已关闭不应派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "已关闭且未合并") {
		t.Fatalf("PR 关闭未合并没留说明：\n%s", calls)
	}
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("PR 已关闭时不该合并：\n%s", calls)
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
			branch := "pi-subagent/issue-1228-playbook-r1"
			f := newMergeFlow(t)
			if tc.name != "missing-repo-dir" {
				seedMergeBranch(t, f, branch)
			}
			extras := mergeExtras(branch)
			extras["GH_UPDATE_BRANCH_EXIT"] = "1"
			for k, v := range tc.extras {
				extras[k] = v
			}
			if tc.setup != nil {
				for k, v := range tc.setup(t, f) {
					extras[k] = v
				}
			}
			run := f.run("anotify-merge", mergeParams(), extras)
			if run.exit != 1 {
				t.Fatalf("非冲突同步失败应判失败并退出 1，实际 %d\n%s", run.exit, run.output)
			}
			if len(run.emits) != 0 {
				t.Fatalf("非冲突同步失败不该 emit fix，实际 %+v\n%s", run.emits, run.output)
			}
			raw, _ := os.ReadFile(f.ghLog)
			calls := string(raw)
			for _, want := range []string{"issue comment 1228", "pr comment 1231", "anotify:review-rejected", tc.want, "不是合并冲突"} {
				if !strings.Contains(calls, want) {
					t.Fatalf("交回人的评论/标记缺 %q：\n%s", want, calls)
				}
			}
			if strings.Contains(calls, "review 轮数已到上限") {
				t.Fatalf("非冲突失败不该写轮数上限文案：\n%s", calls)
			}
			if strings.Contains(calls, "pr merge 1231") {
				t.Fatalf("同步失败不该合并：\n%s", calls)
			}
		})
	}
}

func TestIssueFixMergeSyncConflictRoundLimitInvalidEscalates(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-r1"
	f := setupConflictMergeFlow(t, branch)
	extras := mergeExtras(branch)
	extras["GH_UPDATE_BRANCH_EXIT"] = "1"
	extras["PI_MODE"] = "merge"
	extras["ROUND_LIMIT"] = "0"
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 1 {
		t.Fatalf("ROUND_LIMIT 无效的冲突应退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("ROUND_LIMIT 无效不该 emit fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"ROUND_LIMIT=0", "配置无效", "anotify:review-rejected", "需要人接手"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("ROUND_LIMIT 无效的评论/标记缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "review 轮数已到上限") {
		t.Fatalf("ROUND_LIMIT 无效不该误报轮数已到上限：\n%s", calls)
	}
}

func TestIssueFixMergeSyncConflictMissingBranchEscalates(t *testing.T) {
	f := newMergeFlow(t)
	extras := mergeExtras("")
	extras["GH_PR_LIST"] = `[{"number":1231,"headRefName":"","createdAt":"2026-12-17T10:10:00Z","mergeStateStatus":"BLOCKED"}]`
	extras["GH_UPDATE_BRANCH_EXIT"] = "1"
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 1 {
		t.Fatalf("读不到源分支的同步失败应退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("读不到源分支不该 emit fix，实际 %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"读不到 PR", "源分支", "anotify:review-rejected", "需要人接手"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("读不到源分支的评论/标记缺 %q：\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "review 轮数已到上限") {
		t.Fatalf("读不到源分支不该误报轮数已到上限：\n%s", calls)
	}
}

func TestIssueFixMergeSyncFixEmitRetriesExit5(t *testing.T) {
	branch := "pi-subagent/issue-1228-playbook-r1"
	f := setupConflictMergeFlow(t, branch)
	writeFlowStub(t, f, "anode", conflictAnodeStub)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	log := filepath.Join(f.root, "anode.log")
	extras := mergeExtras(branch)
	extras["GH_UPDATE_BRANCH_EXIT"] = "1"
	extras["PI_MODE"] = "merge"
	extras["ANODE_LOG"] = log
	extras["ANODE_FAIL_FIRST"] = "1"
	run := f.run("anotify-merge", mergeParams(), extras)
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
	branch := "pi-subagent/issue-1228-playbook-r1"
	f := setupConflictMergeFlow(t, branch)
	writeFlowStub(t, f, "anode", conflictAnodeStub)
	log := filepath.Join(f.root, "anode.log")
	extras := mergeExtras(branch)
	extras["GH_UPDATE_BRANCH_EXIT"] = "1"
	extras["PI_MODE"] = "merge"
	extras["ANODE_LOG"] = log
	extras["ANODE_PRUNED"] = `{"taskId":null,"eventId":"evt_1","to":"anotify-fix","pruned":{"reason":"max_hops"}}`
	run := f.run("anotify-merge", mergeParams(), extras)
	if run.exit != 1 {
		t.Fatalf("emit fix 被剪枝应改为交回人并退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("被剪枝的 emit 不该算成功派发，实际 %+v\n%s", run.emits, run.output)
	}
	if !strings.Contains(run.output, "emit 被剪枝（fix）") || !strings.Contains(run.output, "emit fix 失败：改为交回人") {
		t.Fatalf("输出没说明 emit 被剪枝并改交回人：\n%s", run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"issue comment 1228", "pr comment 1231", "anotify:review-rejected", "回 fix 派发失败"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("emit 失败交回人缺 %q：\n%s", want, calls)
		}
	}
}

func TestIssueFixRecordStuckConflictDoesNotBounce(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	params := recordWatchParams("feature-branch", "1")
	params["outcome"] = "stuck"
	params["findings"] = "执行体没能完成：分支没包含最新 origin/main（合并冲突：conflict.txt）"
	run := f.run("anotify-record", params, map[string]string{"GH_HEAD": "feature-branch"})
	if run.exit != 1 {
		t.Fatalf("stuck 收尾应非零退出，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("record(stuck) 不再做同步/回 fix（已搬到合并器），实际 emit %+v\n%s", run.emits, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "anotify:review-rejected") {
		t.Fatalf("stuck 收尾应在 PR 留 review-rejected：\n%s", calls)
	}
	if strings.Contains(calls, "pr merge") || strings.Contains(calls, "pr update-branch") {
		t.Fatalf("record(stuck) 不该合并或同步：\n%s", calls)
	}
}

func TestIssueFixMergeCronSourceAndValues(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix", map[string]any{
		"mergeCronExpr":   "*/10 * * * *",
		"mergeTimeoutSec": 5400,
	})
	var src *Source
	for i := range res.Sources {
		if res.Sources[i].Name == "anotify-merge-cron" {
			src = &res.Sources[i]
		}
	}
	if src == nil {
		t.Fatal("渲染后找不到 anotify-merge-cron 源")
	}
	if src.Spec.Kind != "cron" {
		t.Fatalf("merge 源 kind=%q，期望 cron", src.Spec.Kind)
	}
	if got := sourcespec.ParseConfig(src.Spec.Kind, src.Spec.Config).Expr; got != "*/10 * * * *" {
		t.Fatalf("merge 源 expr=%q，期望合并 values.mergeCronExpr", got)
	}
	if len(src.Spec.Targets) != 1 || src.Spec.Targets[0].Capability != "anotify-merge" {
		t.Fatalf("merge 源 target=%+v，期望 anotify-merge", src.Spec.Targets)
	}
	target := src.Spec.Targets[0]
	if got, _ := target.Params["repo"].(string); got != "$(payload.repo)" {
		t.Fatalf("merge 源 params.repo=%v，期望 $(payload.repo)", target.Params["repo"])
	}
	if target.Concurrency == nil || target.Concurrency.Key != "merge-$(payload.repo)" || target.Concurrency.EffectivePolicy() != sourcespec.PolicySkip {
		t.Fatalf("merge 源 concurrency=%+v，期望 merge-$(payload.repo)/skip（串行单飞）", target.Concurrency)
	}
	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	pkg := loadExamplePackage(t, "../../examples/playbooks/issue-fix")
	if err := json.Unmarshal(pkg.Values, &schema); err != nil {
		t.Fatalf("解析 values schema: %v", err)
	}
	for key, want := range map[string]any{
		"mergeCronExpr":   "*/5 * * * *",
		"mergeCronTz":     "Asia/Shanghai",
		"mergeTimeoutSec": float64(7200),
	} {
		prop, ok := schema.Properties[key]
		if !ok {
			t.Fatalf("playbook values 缺 %q", key)
		}
		if prop["default"] != want {
			t.Fatalf("values.%s 默认值=%v，期望 %v", key, prop["default"], want)
		}
	}
}
