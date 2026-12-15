package pkgspec

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

func runRecordTimeout(t *testing.T, params map[string]string, agentLog string) (int, string, string) {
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
	if agentLog != "" {
		if err := os.WriteFile(filepath.Join(artDir, "agent.log"), []byte(agentLog), 0o644); err != nil {
			t.Fatalf("写 agent.log: %v", err)
		}
	}
	script := filepath.Join(root, "run.sh")
	body := capability.Spec.Run.Files[capability.Spec.Run.Entrypoint]
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("写 run.sh: %v", err)
	}
	cmd := exec.Command(shell.path, script)
	cmd.Dir = root
	cmd.Env = []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + root,
		"TMPDIR=" + root,
		"ANOTIFY_ARTIFACT_DIR=" + artDir,
		"GH_LOG=" + ghLog,
		"BASE_BRANCH=develop",
		"REPO_DIR=" + root,
	}
	for _, key := range sortedKeys(params) {
		cmd.Env = append(cmd.Env, protocol.ParamEnvName(key)+"="+params[key])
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

const recordTimeoutAgentLog = `{"type":"session","version":3,"id":"s1","timestamp":"2024-12-03T14:00:00.000Z","cwd":"/tmp/wt"}
{"type":"message_end","message":{"role":"assistant","timestamp":1733234401000,"content":[{"type":"toolCall","id":"c1","name":"read","arguments":{"path":"web-src/pages/node.html"}}]}}
{"type":"tool_execution_start","toolCallId":"c1","toolName":"read","args":{"path":"web-src/pages/node.html"}}
{"type":"message_end","message":{"role":"toolResult","toolCallId":"c1","toolName":"read","content":[{"type":"text","text":"ok"}],"timestamp":1733234402000}}
{"type":"message_end","message":{"role":"assistant","timestamp":1733235361000,"content":[{"type":"thinking","thinking":"edit"},{"type":"toolCall","id":"c2","name":"edit","arguments":{"path":"/tmp/anotify-issue-1224-web/web-src/pages/node.html"}}]}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"still working"}}
{"type":"message_end","message":{"role":"assistant","timestamp":1733235400000,"content":[{"type":"text","text":"body too big"}]}}
`

func TestIssueFixRecordTimeoutAddsNextStepAndLastToolAction(t *testing.T) {
	cases := []struct {
		name   string
		reason string
	}{
		{name: "timeout", reason: "timeout"},
		{name: "no_progress", reason: "no_progress"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exit, output, ghCalls := runRecordTimeout(t, map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "interrupted",
				"pr":             "https://github.com/acme/repo/pull/1231",
				"failure_reason": tc.reason,
				"findings":       "现场见 artifacts/agent.log 与 trace",
			}, recordTimeoutAgentLog)
			if exit != 1 {
				t.Fatalf("中断收尾应非零退出，实际 %d\n%s", exit, output)
			}
			for _, want := range []string{
				"issue comment 1224",
				"因超时或无进展终止（" + tc.reason + "）",
				"现场见 artifacts/agent.log 与 trace",
				"已知边界 §1",
				"拆小范围再投",
				"一个 issue 一个页面 / 一组同构改动",
				"最后动作：2024-12-03T14:16:01Z edit node.html。",
			} {
				if !strings.Contains(ghCalls, want) {
					t.Fatalf("超时评论缺 %q：\n%s", want, ghCalls)
				}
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

func TestIssueFixRecordTimeoutOutcomeAlsoHasNextStep(t *testing.T) {
	exit, output, ghCalls := runRecordTimeout(t, map[string]string{
		"repo": "acme/repo", "issue": "1224", "outcome": "timeout",
		"findings": "现场见 artifacts/agent.log 与 trace",
	}, recordTimeoutAgentLog)
	if exit != 1 {
		t.Fatalf("outcome=timeout 应非零退出，实际 %d\n%s", exit, output)
	}
	for _, want := range []string{
		"因超时或无进展终止：现场见 artifacts/agent.log 与 trace",
		"拆小范围再投",
		"最后动作：2024-12-03T14:16:01Z edit node.html。",
	} {
		if !strings.Contains(ghCalls, want) {
			t.Fatalf("outcome=timeout 评论缺 %q：\n%s", want, ghCalls)
		}
	}
}

func TestIssueFixRecordTimeoutWithoutReadableAgentLogFallsBack(t *testing.T) {
	cases := []struct {
		name     string
		agentLog string
	}{
		{name: "missing", agentLog: ""},
		{name: "malformed", agentLog: "not json\n{broken\n"},
		{name: "no-tool-call", agentLog: `{"type":"message_end","message":{"role":"assistant","timestamp":1733234401000,"content":[{"type":"text","text":"hello"}]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exit, output, ghCalls := runRecordTimeout(t, map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "interrupted",
				"failure_reason": "timeout", "findings": "现场见 artifacts/agent.log 与 trace",
			}, tc.agentLog)
			if exit != 1 {
				t.Fatalf("读不到 agent.log 时仍应按中断结论非零退出，实际 %d\n%s", exit, output)
			}
			for _, want := range []string{
				"因超时或无进展终止（timeout）：现场见 artifacts/agent.log 与 trace",
				"拆小范围再投",
			} {
				if !strings.Contains(ghCalls, want) {
					t.Fatalf("退回文案缺 %q：\n%s", want, ghCalls)
				}
			}
			if strings.Contains(ghCalls, "最后动作") {
				t.Fatalf("读不到 agent.log 时不许猜最后动作：\n%s", ghCalls)
			}
		})
	}
}

func TestIssueFixRecordUnlistedOutcomesKeepOriginalLines(t *testing.T) {
	cases := []struct {
		name     string
		params   map[string]string
		want     string
		banned   string
		exitCode int
	}{
		{
			name: "stuck",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "stuck", "findings": "执行体没完成",
			},
			want:     "执行体没能完成：执行体没完成",
			banned:   "拆小范围再投",
			exitCode: 1,
		},
		{
			name: "escalate",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "escalate",
				"pr": "https://github.com/acme/repo/pull/1231",
			},
			want:     "第 3 轮 review 仍未通过",
			banned:   "拆小范围再投",
			exitCode: 1,
		},
		{
			name: "covered",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "covered",
				"pr": "https://github.com/acme/repo/pull/1231",
			},
			want:     "已有 open PR 在修",
			banned:   "拆小范围再投",
			exitCode: 0,
		},
		{
			name: "interrupted-max-attempts",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "interrupted",
				"failure_reason": "max_attempts_exceeded", "findings": "掉线",
			},
			want:     "重试预算用尽",
			banned:   "拆小范围再投",
			exitCode: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exit, output, ghCalls := runRecordTimeout(t, tc.params, recordTimeoutAgentLog)
			if exit != tc.exitCode {
				t.Fatalf("%s 退出码=%d，期望 %d\n%s", tc.name, exit, tc.exitCode, output)
			}
			if !strings.Contains(ghCalls, tc.want) {
				t.Fatalf("%s 文案缺 %q：\n%s", tc.name, tc.want, ghCalls)
			}
			if strings.Contains(ghCalls, tc.banned) || strings.Contains(ghCalls, "最后动作") {
				t.Fatalf("%s 文案被超时分支污染：\n%s", tc.name, ghCalls)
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
