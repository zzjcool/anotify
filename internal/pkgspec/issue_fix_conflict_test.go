package pkgspec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

func TestIssueFixImplementStuckCarriesRoundAndContextToRecord(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", `#!/bin/sh
printf '{"ok":true,"pr":"https://github.com/acme/repo/pull/1245","branch":"pi-subagent/issue-1245-web-part-a-r2","reason":"no commit"}\n' > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
exit 0
`)
	run := f.run("anotify-implement-web", map[string]string{
		"repo": "acme/repo", "issue": "1245", "round": "2",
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
