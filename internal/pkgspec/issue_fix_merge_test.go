package pkgspec

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitExit(t *testing.T, dir string, args ...string) error {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	_, err := cmd.CombinedOutput()
	return err
}

func TestIssueFixMergeTimeoutDefaultTracksValue(t *testing.T) {
	for _, tc := range []struct {
		name string
		vals map[string]any
		want string
	}{
		{"default", nil, "7200"},
		{"custom", map[string]any{"mergeTimeoutSec": 7800}, "7800"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := loadExample(t, "../../examples/playbooks/issue-fix", tc.vals)
			merge := findCap(res.Capabilities, "anotify-merge")
			if merge == nil {
				t.Fatal("找不到 anotify-merge")
			}
			body := merge.Spec.Run.Files[merge.Spec.Run.Entrypoint]
			if !strings.Contains(body, "MERGE_TIMEOUT_SEC:-"+tc.want+"}") {
				t.Fatalf("merge 脚本默认超时不是 %q：\n%s", tc.want, body)
			}
		})
	}
}

func TestIssueFixMergePollBudgetAlignsWithMergeTimeoutSec(t *testing.T) {
	for _, tc := range []struct {
		name      string
		env       map[string]string
		timeout   string
		wantPolls int
	}{
		{
			name:      "default-timeout",
			env:       nil,
			timeout:   "7200",
			wantPolls: 9,
		},
		{
			name:      "custom-timeout",
			env:       map[string]string{"MERGE_TIMEOUT_SEC": "1800"},
			timeout:   "1800",
			wantPolls: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecordWatchFlow(t, "feature-branch")
			writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
			extras := map[string]string{
				"GH_PR_STATE":    "OPEN",
				"GH_MERGE_STATE": "CLEAN",
				"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"PENDING"}]`,
				"WATCH_POLL_SEC": "720",
			}
			for k, v := range tc.env {
				extras[k] = v
			}
			run := f.run("anotify-merge", mergeParams("1"), extras)
			if run.exit != 0 {
				t.Fatalf("超时升级 record 应退出 0，实际 %d\n%s", run.exit, run.output)
			}
			if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "merge-timeout-1" {
				t.Fatalf("超时应 emit 1 条 record(merge_escalate)，实际 %+v\n%s", run.emits, run.output)
			}
			findings, _ := run.emits[0].data["findings"].(string)
			for _, want := range []string{"MERGE_TIMEOUT_SEC=" + tc.timeout, "重投 issue #1228"} {
				if !strings.Contains(findings, want) {
					t.Fatalf("timeout findings=%q 缺 %q", findings, want)
				}
			}
			raw, err := os.ReadFile(f.ghLog)
			if err != nil {
				t.Fatalf("读 gh 日志: %v", err)
			}
			calls := string(raw)
			if strings.Contains(calls, "pr merge 1231") {
				t.Fatalf("门禁未绿不该合并：\n%s", calls)
			}
			if got := strings.Count(calls, "pr checks 1231 --repo acme/repo --json name,state"); got != tc.wantPolls {
				t.Fatalf("轮询次数=%d，期望 %d（预算跟随 MERGE_TIMEOUT_SEC，而不是写死 40）：\n%s", got, tc.wantPolls, calls)
			}
		})
	}
}

func TestIssueFixMergeGateFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name        string
		checks      string
		checksExit  string
		mergeState  string
		wantOutput  string
		wantFinding string
	}{
		{
			name:        "checks-query-failed",
			checks:      "",
			checksExit:  "1",
			mergeState:  "CLEAN",
			wantOutput:  "门禁状态查询失败",
			wantFinding: "门禁状态查询失败",
		},
		{
			name:        "checks-empty-array",
			checks:      `[]`,
			checksExit:  "0",
			mergeState:  "CLEAN",
			wantOutput:  "门禁检查尚未注册",
			wantFinding: "返回空列表",
		},
		{
			name:        "checks-non-array",
			checks:      `{"message":"transient"}`,
			checksExit:  "0",
			mergeState:  "CLEAN",
			wantOutput:  "门禁状态查询失败",
			wantFinding: "门禁状态查询失败",
		},
		{
			name:        "checks-malformed",
			checks:      "error: HTTP 502",
			checksExit:  "1",
			mergeState:  "CLEAN",
			wantOutput:  "门禁状态查询失败",
			wantFinding: "门禁状态查询失败",
		},
		{
			name:        "merge-state-not-clean",
			checks:      `[{"name":"pr-ready","state":"SUCCESS"}]`,
			checksExit:  "0",
			mergeState:  "BLOCKED",
			wantOutput:  "不是 CLEAN",
			wantFinding: "mergeStateStatus=BLOCKED",
		},
		{
			name:        "check-state-not-green",
			checks:      `[{"name":"pr-ready","state":"WAITING"}]`,
			checksExit:  "0",
			mergeState:  "CLEAN",
			wantOutput:  "门禁检查状态未全部通过",
			wantFinding: "green=0 total=1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecordWatchFlow(t, "feature-branch")
			run := f.run("anotify-merge", mergeParams("1"), map[string]string{
				"GH_PR_STATE":     "OPEN",
				"GH_MERGE_STATE":  tc.mergeState,
				"GH_PR_CHECKS":    tc.checks,
				"GH_CHECKS_EXIT":  tc.checksExit,
				"GH_HEAD":         "feature-branch",
				"ROUND_LIMIT":     "3",
				"WATCH_POLL_SEC":  "0",
				"WATCH_MAX_POLLS": "1",
			})
			if run.exit != 0 {
				t.Fatalf("查询失败/未就绪应继续等到超时再升级，实际退出 %d\n%s", run.exit, run.output)
			}
			if !strings.Contains(run.output, tc.wantOutput) {
				t.Fatalf("日志缺 %q：\n%s", tc.wantOutput, run.output)
			}
			if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "merge-timeout-1" {
				t.Fatalf("应按超时升级 record(merge_escalate)，实际 %+v\n%s", run.emits, run.output)
			}
			if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "merge_escalate" {
				t.Fatalf("outcome=%q，期望 merge_escalate", outcome)
			}
			findings, _ := run.emits[0].data["findings"].(string)
			for _, want := range []string{tc.wantFinding, "重投 issue #1228"} {
				if !strings.Contains(findings, want) {
					t.Fatalf("findings=%q 缺 %q", findings, want)
				}
			}
			raw, _ := os.ReadFile(f.ghLog)
			calls := string(raw)
			if strings.Contains(calls, "pr merge 1231") {
				t.Fatalf("门禁未确认全绿不该调用 gh pr merge：\n%s", calls)
			}
			if strings.Contains(calls, "pr comment") {
				t.Fatalf("超时交回 record 自己评论，merge 不该写 PR marker：\n%s", calls)
			}
		})
	}
}

func TestIssueFixMergeLocalNoConflictPushesAndMerges(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	runFlowGit(t, f.repoDir, "checkout", "-q", "feature-branch")
	if err := os.WriteFile(filepath.Join(f.repoDir, "branch.txt"), []byte("branch\n"), 0o644); err != nil {
		t.Fatalf("写 branch.txt: %v", err)
	}
	runFlowGit(t, f.repoDir, "add", "branch.txt")
	runFlowGit(t, f.repoDir, "commit", "-q", "-m", "branch change")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "feature-branch")
	runFlowGit(t, f.repoDir, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(f.repoDir, "main.txt"), []byte("main\n"), 0o644); err != nil {
		t.Fatalf("写 main.txt: %v", err)
	}
	runFlowGit(t, f.repoDir, "add", "main.txt")
	runFlowGit(t, f.repoDir, "commit", "-q", "-m", "main change")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "main")
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
		"GH_UPDATE_BRANCH_EXIT": "1",
		"GH_PR_STATE":           "OPEN",
		"GH_MERGE_STATE":        "CLEAN",
		"GH_PR_CHECKS":          `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_HEAD":               "feature-branch",
		"ROUND_LIMIT":           "3",
		"WATCH_POLL_SEC":        "0",
		"WATCH_MAX_POLLS":       "1",
	})
	if run.exit != 0 {
		t.Fatalf("本地无冲突合并并推回应成功退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("合并成功不应派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	if !strings.Contains(run.output, "本地把 origin/main 合入 feature-branch") || !strings.Contains(run.output, "已把 origin/main 合入 feature-branch 并推回 PR 分支") {
		t.Fatalf("日志没说明本地合并/推回成功：\n%s", run.output)
	}
	if _, err := os.Stat(f.promptLog); err == nil {
		t.Fatal("无冲突时不该跑解冲突 agent")
	}
	if got := runFlowGit(t, f.originDir, "show", "feature-branch:main.txt"); got != "main\n" {
		t.Fatalf("推回的 feature-branch 没带上 main 的改动：%q", got)
	}
	if got := runFlowGit(t, f.originDir, "show", "feature-branch:branch.txt"); got != "branch\n" {
		t.Fatalf("推回的 feature-branch 丢了原有改动：%q", got)
	}
	if err := gitExit(t, f.originDir, "merge-base", "--is-ancestor", "main", "feature-branch"); err != nil {
		t.Fatalf("推回后的 feature-branch 不是 origin/main 的后代：%v", err)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"pr update-branch 1231 --repo acme/repo", "pr merge 1231 --repo acme/repo --squash --delete-branch"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("gh 调用缺 %q：\n%s", want, calls)
		}
	}
}

func TestIssueFixMergeResolveWithAgentOkPushesAndMerges(t *testing.T) {
	f := setupConflictRecordFlow(t)
	writeFlowStub(t, f, "pi", `#!/bin/sh
last=
for a in "$@"; do last=$a; done
printf '%s' "$last" > "$PI_PROMPT_LOG"
printf 'resolved\n' > conflict.txt
git add conflict.txt
git commit -q --no-edit
printf '{"ok":true,"reason":"merged"}\n' > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
exit 0
`)
	run := f.run("anotify-merge", mergeParams("1"), map[string]string{
		"GH_UPDATE_BRANCH_EXIT": "1",
		"GH_PR_STATE":           "OPEN",
		"GH_MERGE_STATE":        "CLEAN",
		"GH_PR_CHECKS":          `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_HEAD":               "feature-branch",
		"ROUND_LIMIT":           "3",
		"WATCH_POLL_SEC":        "0",
		"WATCH_MAX_POLLS":       "1",
	})
	if run.exit != 0 {
		t.Fatalf("agent 解冲突 ok=true 并推回后应合并成功退出 0，实际 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("解冲突成功不应派发下游，实际 %+v\n%s", run.emits, run.output)
	}
	for _, want := range []string{"冲突文件", "conflict.txt", "把这次合并解开"} {
		if !strings.Contains(run.prompt, want) {
			t.Fatalf("解冲突 prompt 缺 %q：\n%s", want, run.prompt)
		}
	}
	if got := runFlowGit(t, f.originDir, "show", "feature-branch:conflict.txt"); got != "resolved\n" {
		t.Fatalf("推回的 feature-branch 没带上 agent 的解冲突结果：%q", got)
	}
	parents := strings.Fields(strings.TrimSpace(runFlowGit(t, f.originDir, "show", "-s", "--format=%P", "feature-branch")))
	if len(parents) < 2 {
		t.Fatalf("推回的提交不是合并提交（parents=%v）", parents)
	}
	if err := gitExit(t, f.originDir, "merge-base", "--is-ancestor", "main", "feature-branch"); err != nil {
		t.Fatalf("推回后的 feature-branch 不是 origin/main 的后代：%v", err)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{"pr update-branch 1231 --repo acme/repo", "pr merge 1231 --repo acme/repo --squash --delete-branch"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("gh 调用缺 %q：\n%s", want, calls)
		}
	}
}

const mergeSelectiveAnodeStub = `#!/bin/sh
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
printf '%s %s\n' "$target" "$id" >> "${ANODE_LOG:-/dev/null}"
if [ -n "${ANODE_FAIL_TARGET:-}" ] && [ "$target" = "$ANODE_FAIL_TARGET" ]; then
  printf '%s\n' '{"error":"boom"}'
  exit 1
fi
if [ -n "${ANODE_PRUNED_TARGET:-}" ] && [ "$target" = "$ANODE_PRUNED_TARGET" ]; then
  printf '{"taskId":null,"eventId":"evt_1","to":"%s","pruned":{"reason":"max_hops"}}\n' "$target"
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

func TestIssueFixMergeRedFixEmitFailureEscalates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extras map[string]string
	}{
		{
			name:   "fix-emit-failed",
			extras: map[string]string{"ANODE_FAIL_TARGET": "anotify-fix"},
		},
		{
			name:   "fix-emit-pruned",
			extras: map[string]string{"ANODE_PRUNED_TARGET": "anotify-fix"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecordWatchFlow(t, "feature-branch")
			writeFlowStub(t, f, "anode", mergeSelectiveAnodeStub)
			log := filepath.Join(f.root, "anode.log")
			extras := map[string]string{
				"GH_PR_STATE":     "OPEN",
				"GH_MERGE_STATE":  "BLOCKED",
				"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"FAILURE"}]`,
				"GH_HEAD":         "feature-branch",
				"ROUND_LIMIT":     "3",
				"ANODE_LOG":       log,
				"WATCH_POLL_SEC":  "0",
				"WATCH_MAX_POLLS": "1",
			}
			for k, v := range tc.extras {
				extras[k] = v
			}
			run := f.run("anotify-merge", mergeParams("1"), extras)
			if run.exit != 0 {
				t.Fatalf("回 fix 派发失败应升级 record(merge_escalate) 并退出 0，实际 %d\n%s", run.exit, run.output)
			}
			if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "merge-escalate-1" {
				t.Fatalf("回 fix 失败应 emit 1 条 record(merge_escalate)，实际 %+v\n%s", run.emits, run.output)
			}
			emit := run.emits[0]
			if outcome, _ := emit.data["outcome"].(string); outcome != "merge_escalate" {
				t.Fatalf("outcome=%q，期望 merge_escalate", outcome)
			}
			findings, _ := emit.data["findings"].(string)
			for _, want := range []string{"pr-ready", "上轮回 fix 派发失败", "需要人接手"} {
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
			for _, want := range []string{"issue comment 1228", "review 已通过", "合并未能完成", "pr comment 1231", "anotify:merge-blocked", "上轮回 fix 派发失败"} {
				if !strings.Contains(calls, want) {
					t.Fatalf("交回人缺 %q：\n%s", want, calls)
				}
			}
			if strings.Contains(calls, "anotify:review-rejected") {
				t.Fatalf("review 已通过的红门禁升级不该写 review-rejected：\n%s", calls)
			}
			if strings.Contains(calls, "pr merge 1231") {
				t.Fatalf("门禁红时不该合并：\n%s", calls)
			}
		})
	}
	t.Run("fix-and-record-emit-pruned", func(t *testing.T) {
		f := newRecordWatchFlow(t, "feature-branch")
		writeFlowStub(t, f, "anode", conflictAnodeStub)
		log := filepath.Join(f.root, "anode.log")
		run := f.run("anotify-merge", mergeParams("1"), map[string]string{
			"GH_PR_STATE":     "OPEN",
			"GH_MERGE_STATE":  "BLOCKED",
			"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"FAILURE"}]`,
			"GH_HEAD":         "feature-branch",
			"ROUND_LIMIT":     "3",
			"ANODE_LOG":       log,
			"ANODE_PRUNED":    `{"taskId":null,"eventId":"evt_1","to":"anotify-fix","pruned":{"reason":"max_hops"}}`,
			"WATCH_POLL_SEC":  "0",
			"WATCH_MAX_POLLS": "1",
		})
		if run.exit != 1 {
			t.Fatalf("回 fix 与升级 record 都被剪枝应退出 1，实际 %d\n%s", run.exit, run.output)
		}
		if len(run.emits) != 0 {
			t.Fatalf("被剪枝的 emit 不该算成功，实际 %+v\n%s", run.emits, run.output)
		}
		for _, want := range []string{"emit 被剪枝", "回 fix 派发失败", "升级 record 派发失败"} {
			if !strings.Contains(run.output, want) {
				t.Fatalf("输出缺 %q：\n%s", want, run.output)
			}
		}
		raw, _ := os.ReadFile(f.ghLog)
		calls := string(raw)
		for _, want := range []string{"issue comment 1228", "pr comment 1231", "review 已通过", "anotify:merge-blocked", "回 fix 派发失败"} {
			if !strings.Contains(calls, want) {
				t.Fatalf("emit 失败交回人缺 %q：\n%s", want, calls)
			}
		}
		if strings.Contains(calls, "anotify:review-rejected") {
			t.Fatalf("review 已通过的合并受阻不该写 review-rejected：\n%s", calls)
		}
	})
}

func mergeCloseExtras(body string) map[string]string {
	return map[string]string{
		"GH_PR_STATE":     "OPEN",
		"GH_MERGE_STATE":  "CLEAN",
		"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_HEAD":         "feature-branch",
		"WATCH_POLL_SEC":  "0",
		"WATCH_MAX_POLLS": "1",
		"GH_PR_BODY":      body,
	}
}

func TestIssueFixMergeClosesLinkedIssueWhenAllRefsPRsMerged(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	extras := mergeCloseExtras("改动说明\n\nFixes #0\nRefs #1228")
	extras["GH_PR_LIST_1228"] = `[{"number":1231,"state":"MERGED","body":"Refs #1228"},{"number":1232,"state":"MERGED","body":"Refs #1228"}]`
	run := f.run("anotify-merge", mergeParams("1"), extras)
	if run.exit != 0 {
		t.Fatalf("合并成功并补关 issue 应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	for _, want := range []string{
		"pr merge 1231 --repo acme/repo --squash --delete-branch",
		"pr view 1231 --repo acme/repo --json body",
		"issue view 1228 --repo acme/repo --json state",
		"pr list --repo acme/repo --state all --search Refs #1228 in:body --json number,state,body --limit 200",
		"issue comment 1228 --repo acme/repo",
		"issue close 1228 --repo acme/repo",
	} {
		if !strings.Contains(calls, want) {
			t.Fatalf("合并收尾缺 %q：\n%s", want, calls)
		}
	}
	if !strings.Contains(run.output, "issue #1228 的所有引用 PR 已合并，已评论并关闭") {
		t.Fatalf("日志没有说明已补关 issue：\n%s", run.output)
	}
}

func TestIssueFixMergeKeepsLinkedIssueOpenWhileAnyRefsPRUnmerged(t *testing.T) {
	for _, state := range []string{"OPEN", "CLOSED"} {
		t.Run(state, func(t *testing.T) {
			f := newRecordWatchFlow(t, "feature-branch")
			extras := mergeCloseExtras("Refs #1228")
			extras["GH_PR_LIST_1228"] = `[{"number":1231,"state":"MERGED","body":"Refs #1228"},{"number":1232,"state":"` + state + `","body":"Refs #1228"}]`
			run := f.run("anotify-merge", mergeParams("1"), extras)
			if run.exit != 0 {
				t.Fatalf("合并不受其他 PR 状态影响应退出 0，实际 %d\n%s", run.exit, run.output)
			}
			raw, _ := os.ReadFile(f.ghLog)
			calls := string(raw)
			if strings.Contains(calls, "issue close 1228") || strings.Contains(calls, "issue comment 1228") {
				t.Fatalf("仍有引用 PR 状态为 %s 时不该评论或关闭 issue：\n%s", state, calls)
			}
			if !strings.Contains(run.output, "issue #1228 仍有未合并的引用 PR") || !strings.Contains(run.output, "#1232") {
				t.Fatalf("日志没说明为什么暂不关单：\n%s", run.output)
			}
		})
	}
}

func TestIssueFixMergeIgnoresPRWithOnlyFixesKeyword(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	extras := mergeCloseExtras("Fixes #1228")
	run := f.run("anotify-merge", mergeParams("1"), extras)
	if run.exit != 0 {
		t.Fatalf("单 PR 用 Fixes 合并应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "pr merge 1231 --repo acme/repo --squash --delete-branch") {
		t.Fatalf("没有真的合并 PR：\n%s", calls)
	}
	for _, bad := range []string{"issue view 1228", "issue comment 1228", "issue close 1228", "pr list"} {
		if strings.Contains(calls, bad) {
			t.Fatalf("只有 Fixes 的单 PR 不该按 Refs 补关（命中 %q）：\n%s", bad, calls)
		}
	}
}

func TestIssueFixMergeSkipsLinkedIssueAlreadyClosed(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	extras := mergeCloseExtras("Refs #1228")
	extras["GH_ISSUE_STATE_1228"] = "CLOSED"
	extras["GH_PR_LIST_1228"] = `[{"number":1231,"state":"MERGED","body":"Refs #1228"},{"number":1232,"state":"MERGED","body":"Refs #1228"}]`
	run := f.run("anotify-merge", mergeParams("1"), extras)
	if run.exit != 0 {
		t.Fatalf("issue 已关闭时合并收尾应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if strings.Contains(calls, "issue close 1228") || strings.Contains(calls, "issue comment 1228") {
		t.Fatalf("issue 已关闭不该重复评论/关单：\n%s", calls)
	}
	if strings.Contains(calls, "pr list") {
		t.Fatalf("issue 已关闭不必再查引用 PR：\n%s", calls)
	}
}

func TestIssueFixMergeFailsClosedWhenRefsPRSearchUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extras map[string]string
	}{
		{"malformed", map[string]string{"GH_PR_LIST_1228": "not-json"}},
		{"empty", map[string]string{"GH_PR_LIST_1228": `[]`}},
		{"query-failed", map[string]string{"GH_PR_LIST_EXIT": "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecordWatchFlow(t, "feature-branch")
			extras := mergeCloseExtras("Refs #1228")
			for k, v := range tc.extras {
				extras[k] = v
			}
			run := f.run("anotify-merge", mergeParams("1"), extras)
			if run.exit != 0 {
				t.Fatalf("查不到引用 PR 不应让已成功的合并失败，实际 %d\n%s", run.exit, run.output)
			}
			raw, _ := os.ReadFile(f.ghLog)
			calls := string(raw)
			if strings.Contains(calls, "issue close 1228") || strings.Contains(calls, "issue comment 1228") {
				t.Fatalf("确认不了全部引用 PR 已合并时不许关单：\n%s", calls)
			}
			if !strings.Contains(run.output, "保留不关") {
				t.Fatalf("日志没说明保留不关：\n%s", run.output)
			}
		})
	}
}

func TestIssueFixMergeClosesEachLinkedIssueIndependently(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	extras := mergeCloseExtras("Refs #1228\nRefs #1229")
	extras["GH_PR_LIST_1228"] = `[{"number":1231,"state":"MERGED","body":"Refs #1228"},{"number":1232,"state":"MERGED","body":"Refs #1228"}]`
	extras["GH_PR_LIST_1229"] = `[{"number":1231,"state":"MERGED","body":"Refs #1229"},{"number":1233,"state":"OPEN","body":"Refs #1229"}]`
	run := f.run("anotify-merge", mergeParams("1"), extras)
	if run.exit != 0 {
		t.Fatalf("合并成功应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if !strings.Contains(calls, "issue close 1228") || !strings.Contains(calls, "issue comment 1228") {
		t.Fatalf("全部 PR 已合并的 issue #1228 应评论并关闭：\n%s", calls)
	}
	if strings.Contains(calls, "issue close 1229") || strings.Contains(calls, "issue comment 1229") {
		t.Fatalf("仍有 PR OPEN 的 issue #1229 不该关闭：\n%s", calls)
	}
	if !strings.Contains(run.output, "issue #1229 仍有未合并的引用 PR") {
		t.Fatalf("日志没说明 #1229 仍未合并：\n%s", run.output)
	}
}

func TestIssueFixMergeAlreadyMergedPRStillClosesLinkedIssue(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	extras := mergeCloseExtras("Refs #1228")
	extras["GH_PR_STATE"] = "MERGED"
	extras["GH_PR_LIST_1228"] = `[{"number":1231,"state":"MERGED","body":"Refs #1228"},{"number":1232,"state":"MERGED","body":"Refs #1228"}]`
	run := f.run("anotify-merge", mergeParams("1"), extras)
	if run.exit != 0 {
		t.Fatalf("已合并 PR 的幂等重跑应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	raw, _ := os.ReadFile(f.ghLog)
	calls := string(raw)
	if strings.Contains(calls, "pr merge 1231") {
		t.Fatalf("已合并 PR 不该再合并：\n%s", calls)
	}
	if !strings.Contains(calls, "issue close 1228") || !strings.Contains(calls, "issue comment 1228") {
		t.Fatalf("已合并 PR 的幂等重跑应补评论并关闭 issue：\n%s", calls)
	}
}

func TestIssueFixRecordMergeEscalateKeepsApprovedMarker(t *testing.T) {
	exit, output, ghCalls := runIssueFixRecordScript(t, map[string]string{
		"repo": "acme/repo", "issue": "1224", "round": "2", "outcome": "merge_escalate",
		"pr":       "https://github.com/acme/repo/pull/1231",
		"findings": "合并门禁红了（mergeStateStatus=BLOCKED）：pr-ready",
	})
	if exit != 1 {
		t.Fatalf("merge_escalate 收尾应退出 1，实际 %d\n%s", exit, output)
	}
	for _, want := range []string{
		"issue comment 1224",
		"review 已通过",
		"合并未能完成（第 2 轮）",
		"合并门禁红了",
		"pr comment 1231",
		"anotify:merge-blocked",
	} {
		if !strings.Contains(ghCalls, want) {
			t.Fatalf("merge_escalate 收尾缺 %q：\n%s", want, ghCalls)
		}
	}
	for _, bad := range []string{"第 3 轮 review 仍未通过", "anotify:review-rejected"} {
		if strings.Contains(ghCalls, bad) {
			t.Fatalf("merge_escalate 不该写 %q：\n%s", bad, ghCalls)
		}
	}
}
