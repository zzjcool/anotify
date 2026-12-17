package pkgspec

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

func runRecordFallback(t *testing.T, params map[string]string, extras ...map[string]string) (int, string, string) {
	t.Helper()
	shell := openShell(t)
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	capability := findCap(res.Capabilities, "anotify-record")
	if capability == nil {
		t.Fatal("渲染后找不到 anotify-record")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	artDir := filepath.Join(root, "artifacts")
	ghLog := filepath.Join(root, "gh.log")
	for _, dir := range []string{bin, artDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建 %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(recordJoinGhStub), 0o755); err != nil {
		t.Fatalf("写 gh stub: %v", err)
	}
	script := filepath.Join(root, "run.sh")
	body := capability.Spec.Run.Files[capability.Spec.Run.Entrypoint]
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("写 run.sh: %v", err)
	}
	cmd := exec.Command(shell.path, script)
	cmd.Dir = root
	env := map[string]string{
		"PATH":                 bin + ":" + os.Getenv("PATH"),
		"HOME":                 root,
		"TMPDIR":               root,
		"ANOTIFY_ARTIFACT_DIR": artDir,
		"GH_LOG":               ghLog,
		"BASE_BRANCH":          "develop",
		"REPO_DIR":             root,
		"JOIN_MERGE_POLL_SEC":  "0",
		"JOIN_MERGE_MAX_POLLS": "0",
	}
	for _, key := range sortedKeys(params) {
		env[protocol.ParamEnvName(key)] = params[key]
	}
	for _, extra := range extras {
		for k, v := range extra {
			env[k] = v
		}
	}
	for _, key := range sortedKeys(env) {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	out, err := runStrict(t, shell, capability.Metadata.Name, cmd)
	exit := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("record 起不来: %v", err)
		}
		exit = exitErr.ExitCode()
	}
	ghCalls := ""
	if raw, readErr := os.ReadFile(ghLog); readErr == nil {
		ghCalls = string(raw)
	}
	return exit, out, ghCalls
}

func TestIssueFixRecordInterruptedAddsNextStepAndNoLastAction(t *testing.T) {
	cases := []struct {
		name   string
		reason string
	}{
		{name: "timeout", reason: "timeout"},
		{name: "no_progress", reason: "no_progress"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exit, output, ghCalls := runRecordFallback(t, map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "interrupted",
				"pr":             "https://github.com/acme/repo/pull/1231",
				"round":          "2",
				"area":           "web",
				"areas":          "web",
				"failure_reason": tc.reason,
				"findings":       "现场见 artifacts/agent.log 与 trace",
			})
			if exit != 1 {
				t.Fatalf("中断收尾应非零退出，实际 %d\n%s", exit, output)
			}
			for _, want := range []string{
				"issue comment 1224",
				"因超时或无进展终止（" + tc.reason + "）",
				"现场见 artifacts/agent.log 与 trace",
				"examples/playbooks/issue-fix/README.md",
				"已知边界 §1",
				"拆小范围再投",
				"一个 issue 一个页面 / 一组同构改动",
			} {
				if !strings.Contains(ghCalls, want) {
					t.Fatalf("超时评论缺 %q：\n%s", want, ghCalls)
				}
			}
			if strings.Contains(ghCalls, "最后动作") || strings.Contains(output, "最后动作") {
				t.Fatalf("兜底 record 拿不到失败任务的 agent.log，不许写最后动作：\n%s\n%s", ghCalls, output)
			}
			if strings.Contains(ghCalls, "pr comment") || strings.Contains(ghCalls, "anotify:review-") {
				t.Fatalf("interrupted 不该往 PR 写 review marker：\n%s", ghCalls)
			}
			if strings.Contains(ghCalls, "/tmp/anotify-issue-1224-web") {
				t.Fatalf("评论不该泄漏 worktree 绝对路径：\n%s", ghCalls)
			}
		})
	}
}

func TestIssueFixRecordUnlistedOutcomesKeepOriginalLines(t *testing.T) {
	cases := []struct {
		name      string
		params    map[string]string
		want      string
		inOutput  bool
		noComment bool
		exitCode  int
	}{
		{
			name: "stuck",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "stuck", "findings": "执行体没完成",
			},
			want:     "执行体没能完成：执行体没完成",
			exitCode: 1,
		},
		{
			name: "escalate",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "escalate",
				"pr": "https://github.com/acme/repo/pull/1231",
			},
			want:     "第 3 轮 review 仍未通过",
			exitCode: 1,
		},
		{
			name: "covered",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "covered",
				"pr": "https://github.com/acme/repo/pull/1231",
			},
			want:     "已有 open PR 在修",
			exitCode: 0,
		},
		{
			name: "closed",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "closed",
			},
			want:     "按自动判定关闭：不成立",
			exitCode: 0,
		},
		{
			name: "failure",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "failure",
				"findings": "环境不满足",
			},
			want:     "这一跳没能完成（脚本非零退出 / 超时 / 无进展 / 环境不满足）：环境不满足",
			exitCode: 1,
		},
		{
			name: "failure-resume-blocked",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "failure",
				"findings": "环境不满足", "resume_blocked": "pr 已合并",
			},
			want:     "这一跳没能完成（脚本非零退出 / 超时 / 无进展 / 环境不满足）：环境不满足；续跑前置条件不满足：pr 已合并",
			exitCode: 1,
		},
		{
			name: "interrupted-max-attempts",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "interrupted",
				"failure_reason": "max_attempts_exceeded", "findings": "掉线",
			},
			want:     "重试预算用尽",
			exitCode: 1,
		},
		{
			name: "interrupted-resume-blocked",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "interrupted",
				"failure_reason": "resume_precheck_failed", "resume_blocked": "pr 已合并", "findings": "现场",
			},
			want:     "续跑前置条件不满足，没有自动续跑：pr 已合并",
			exitCode: 1,
		},
		{
			name: "timeout-not-produced",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "timeout", "findings": "未产生",
			},
			want:     "流程结束：timeout",
			exitCode: 1,
		},
		{
			name: "noop",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "noop",
			},
			want:      "issue 不是 OPEN：跳过评论（重跑幂等）",
			inOutput:  true,
			noComment: true,
			exitCode:  0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exit, output, ghCalls := runRecordFallback(t, tc.params)
			if exit != tc.exitCode {
				t.Fatalf("%s 退出码=%d，期望 %d\n%s", tc.name, exit, tc.exitCode, output)
			}
			haystack := ghCalls
			if tc.inOutput {
				haystack = output
			}
			if !strings.Contains(haystack, tc.want) {
				t.Fatalf("%s 文案缺 %q：\n%s", tc.name, tc.want, haystack)
			}
			if tc.noComment && ghCalls != "" {
				t.Fatalf("%s 不该评论，实际 gh 调用：\n%s", tc.name, ghCalls)
			}
			if strings.Contains(ghCalls, "拆小范围再投") || strings.Contains(ghCalls, "最后动作") ||
				strings.Contains(output, "拆小范围再投") || strings.Contains(output, "最后动作") {
				t.Fatalf("%s 文案被超时分支污染：\n%s\n%s", tc.name, ghCalls, output)
			}
		})
	}
}

func TestIssueFixRecordApprovedLineUnchangedByTimeoutHint(t *testing.T) {
	f := newRecordWatchFlow(t, "feature-branch")
	run := f.run("anotify-record", recordWatchParams("feature-branch", "2"), map[string]string{
		"GH_PR_STATE": "MERGED",
		"GH_HEAD":     "feature-branch",
	})
	if run.exit != 0 {
		t.Fatalf("approved 记录合并成功应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	raw, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatalf("读 gh 日志: %v", err)
	}
	calls := string(raw)
	if !strings.Contains(calls, "修复完成，review 通过") {
		t.Fatalf("approved 评论文案变了：\n%s", calls)
	}
	if strings.Contains(calls, "拆小范围再投") || strings.Contains(calls, "最后动作") {
		t.Fatalf("approved 评论被超时提示污染：\n%s", calls)
	}
}
