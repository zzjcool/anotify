package pkgspec

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const retryCountPiStub = `#!/bin/sh
sid=
last=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid=$2; shift 2 ;;
    *) last=$1; shift ;;
  esac
done
n=0
if [ -f "$PI_COUNT" ]; then n=$(cat "$PI_COUNT"); fi
n=$((n + 1))
printf '%s\n' "$n" > "$PI_COUNT"
printf '%s\n' "$sid" >> "$PI_SID_LOG"
printf '%s' "$last" > "$PI_PROMPT_LOG.$n"
write_now=0
for at in $PI_WRITE_AT; do
  if [ "$at" = "$n" ]; then write_now=1; fi
done
if [ "$write_now" = 1 ]; then
  printf '%s' "$PI_VERDICT_JSON" > "$ANOTIFY_ARTIFACT_DIR/$PI_WRITE_NAME"
  if [ -n "${PI_TOUCH_FILE:-}" ]; then
    touch_now=0
    if [ -z "${PI_TOUCH_AT:-}" ]; then touch_now=1; fi
    for at in ${PI_TOUCH_AT:-}; do
      if [ "$at" = "$n" ]; then touch_now=1; fi
    done
    if [ "$touch_now" = 1 ]; then : > "$PI_TOUCH_FILE"; fi
  fi
fi
exit "${PI_EXIT_CODE:-0}"
`

const retryCommitPiStub = `#!/bin/sh
sid=
last=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid=$2; shift 2 ;;
    *) last=$1; shift ;;
  esac
done
n=0
if [ -f "$PI_COUNT" ]; then n=$(cat "$PI_COUNT"); fi
n=$((n + 1))
printf '%s\n' "$n" > "$PI_COUNT"
printf '%s\n' "$sid" >> "$PI_SID_LOG"
printf '%s' "$last" > "$PI_PROMPT_LOG.$n"
if [ "$PI_WRITE_AT" = "$n" ]; then
  branch=$(git rev-parse --abbrev-ref HEAD)
  printf '%s\n' "$branch" > "$PI_BRANCH_LOG"
  echo "impl-$n" > "impl-$n.txt"
  git add -A
  git commit -q -m "impl-$n"
  git push -q origin "HEAD:$branch"
  printf '{"ok":true,"pr":"%s","branch":"%s","reason":"done"}\n' "$PI_PR_URL" "$branch" > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
fi
exit 0
`

const releaseRetryGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'pr checks')
    if [ -f "$GH_CHECKS_GREEN" ]; then
      printf '%s\n' '[{"name":"pr-ready","state":"SUCCESS","link":"","workflow":"ci"}]'
    else
      printf '%s\n' '[{"name":"pr-ready","state":"FAILURE","link":"","workflow":"ci"}]'
    fi
    ;;
esac
exit 0
`

const resolveConflictRetryPiStub = `#!/bin/sh
sid=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid=$2; shift 2 ;;
    *) shift ;;
  esac
done
n=0
if [ -f "$PI_COUNT" ]; then n=$(cat "$PI_COUNT"); fi
n=$((n + 1))
printf '%s\n' "$n" > "$PI_COUNT"
printf '%s\n' "$sid" >> "$PI_SID_LOG"
if [ "$PI_WRITE_AT" = "$n" ]; then
  printf 'resolved\n' > conflict.txt
  git add conflict.txt
  git commit -q --no-edit
  printf '%s' "$PI_VERDICT_JSON" > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
fi
exit 0
`

func readRetryFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	return string(raw)
}

func readRetryLines(t *testing.T, path string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(readRetryFile(t, path), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func retryExtras(root, writeAt, verdict, writeName string) map[string]string {
	return map[string]string{
		"PI_COUNT":        filepath.Join(root, "pi.count"),
		"PI_SID_LOG":      filepath.Join(root, "pi.sids"),
		"PI_PROMPT_LOG":   filepath.Join(root, "pi.prompts"),
		"PI_WRITE_AT":     writeAt,
		"PI_VERDICT_JSON": verdict,
		"PI_WRITE_NAME":   writeName,
	}
}

func assertSameRetrySession(t *testing.T, run issueFlowRun, extras map[string]string, wantCalls string, wantNudge bool) {
	t.Helper()
	if got := strings.TrimSpace(readRetryFile(t, extras["PI_COUNT"])); got != wantCalls {
		t.Fatalf("agent 调用 %q 次，期望 %s 次\n%s", got, wantCalls, run.output)
	}
	sids := readRetryLines(t, extras["PI_SID_LOG"])
	if len(sids) == 0 || sids[0] == "" {
		t.Fatalf("pi 调用没有带 --session-id：%v\n%s", sids, run.output)
	}
	for _, sid := range sids {
		if sid != sids[0] {
			t.Fatalf("续催换了会话 id：%v\n%s", sids, run.output)
		}
	}
	prompts := make([]string, 0, len(sids))
	for i := range sids {
		prompts = append(prompts, readRetryFile(t, fmt.Sprintf("%s.%d", extras["PI_PROMPT_LOG"], i+1)))
	}
	if wantNudge {
		if len(prompts) < 2 {
			t.Fatalf("没有记录到续催 prompt：%d 条\n%s", len(prompts), run.output)
		}
		nudgePrefix := "你还没有把裁决写到"
		if extras["PI_WRITE_NAME"] == "nightly-report.json" {
			nudgePrefix = "你还没有把报告写到"
		}
		for _, want := range []string{nudgePrefix, "脚本在等这个文件", "-p", "结束回合就退出", "完成通知不会唤醒你"} {
			if !strings.Contains(prompts[len(prompts)-1], want) {
				t.Fatalf("续催 prompt 缺 %q：%s\n%s", want, prompts[len(prompts)-1], run.output)
			}
		}
		if strings.Contains(prompts[0], nudgePrefix) {
			t.Fatalf("第一次调用就被当成续催了：%s", prompts[0])
		}
	}
}

func TestIssueFixVerdictRetryStaticCoverage(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	known := map[string]bool{
		"anotify-triage":         true,
		"anotify-fix":            true,
		"anotify-review":         true,
		"anotify-merge":          true,
		"anotify-nightly-check":  true,
		"anotify-nightly-fix":    true,
		"anotify-nightly-review": true,
		"anotify-release-fix":    true,
	}
	seen := map[string]bool{}
	implementCount := 0
	check := func(name, body string) {
		t.Helper()
		for _, want := range []string{
			`agent_sid=""`,
			`case "$(basename "$agent")" in`,
			`run_agent() {`,
			`$agent $agent_args --session-id "$agent_sid" "$1"`,
			`[ "$agent_code" = 0 ]`,
			`-p 模式进程会直接退出`,
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s 缺少 %q：缺裁决时不会在同一会话续催", name, want)
			}
		}
		if strings.Contains(body, `$agent $agent_args "$prompt"`) {
			t.Fatalf("%s 仍在直接调用 agent，绕过 --session-id 与续催封装", name)
		}
		target := "$verdict"
		promptLead := "先把裁决文件写出来再结束回合"
		nudge := "你还没有把裁决写到 $verdict"
		if name == "anotify-nightly-check" {
			target = "$report"
			promptLead = "先把报告文件写出来再结束回合"
			nudge = "你还没有把报告写到 $report"
		}
		for _, want := range []string{
			promptLead,
			"不要结束回合等后台/异步任务",
			nudge,
			`if [ ! -f "` + target + `" ] && [ "$agent_code" = 0 ] && [ -n "$agent_sid" ]; then`,
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s 缺少 %q", name, want)
			}
		}
		if got := strings.Count(body, `if [ ! -f "`+target+`" ]`); got < 2 {
			t.Fatalf("%s 只有 %d 处 %s 检查（应先是续催、再是最终失败）", name, got, target)
		}
	}
	for _, c := range res.Capabilities {
		name := c.Metadata.Name
		if !known[name] && !strings.Contains(name, "-implement-") {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		check(name, body)
		if known[name] {
			seen[name] = true
		}
		if strings.Contains(name, "-implement-") {
			implementCount++
		}
	}
	for name := range known {
		if !seen[name] {
			t.Fatalf("渲染结果里缺 %s，守卫会空转", name)
		}
	}
	if implementCount < 11 {
		t.Fatalf("只检查了 %d 个 implement-* 能力，守卫会空转", implementCount)
	}
}

func TestIssueFixTriageVerdictMissingNudgesSameSessionOnce(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "2", `{"valid":false,"reason":"不成立"}`, "agent-verdict.json")
	run := f.run("anotify-triage", map[string]string{"repo": "acme/repo", "issue": "1311"}, extras)
	if run.exit != 0 {
		t.Fatalf("续催后写出裁决应继续成功，实际退出 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if !strings.Contains(run.output, "续催一次") {
		t.Fatalf("日志里看不到续催动作：\n%s", run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "triage-closed" {
		t.Fatalf("续催写出裁决后应按正常路径收尾，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixTriageVerdictStillMissingFailsAfterOneNudge(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "0", `{"valid":false,"reason":"不成立"}`, "agent-verdict.json")
	run := f.run("anotify-triage", map[string]string{"repo": "acme/repo", "issue": "1311"}, extras)
	if run.exit != 1 {
		t.Fatalf("续催一次仍不写裁决应退出 1，实际 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if !strings.Contains(run.output, "agent 没有写出裁决文件") {
		t.Fatalf("续催失败没有保留原始失败判据：\n%s", run.output)
	}
	if len(run.emits) != 1 || run.emits[0].id != "triage-failed" {
		t.Fatalf("仍缺裁决时应当照旧 emit record 兜底，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixTriageVerdictNormalPathDoesNotNudge(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "1", `{"valid":false,"reason":"不成立"}`, "agent-verdict.json")
	run := f.run("anotify-triage", map[string]string{"repo": "acme/repo", "issue": "1311"}, extras)
	if run.exit != 0 {
		t.Fatalf("正常写裁决路径应退出 0，实际 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "1", false)
	if strings.Contains(run.output, "续催一次") {
		t.Fatalf("裁决正常写出时不该续催：\n%s", run.output)
	}
}

func TestIssueFixTriageVerdictRetryOnlyForPiExitZero(t *testing.T) {
	t.Run("nonzero-exit", func(t *testing.T) {
		f := newIssueFlow(t)
		writeFlowStub(t, f, "pi", retryCountPiStub)
		extras := retryExtras(f.root, "0", `{"valid":false,"reason":"不成立"}`, "agent-verdict.json")
		extras["PI_EXIT_CODE"] = "1"
		run := f.run("anotify-triage", map[string]string{"repo": "acme/repo", "issue": "1311"}, extras)
		if run.exit != 1 {
			t.Fatalf("agent 非零退出应直接失败，实际退出 %d\n%s", run.exit, run.output)
		}
		assertSameRetrySession(t, run, extras, "1", false)
		if strings.Contains(run.output, "续催一次") {
			t.Fatalf("agent 非零退出不该续催：\n%s", run.output)
		}
	})
	t.Run("non-pi", func(t *testing.T) {
		f := newIssueFlow(t)
		writeFlowStub(t, f, "codex", retryCountPiStub)
		extras := retryExtras(f.root, "0", `{"valid":false,"reason":"不成立"}`, "agent-verdict.json")
		extras["AGENT_CMD"] = "codex"
		run := f.run("anotify-triage", map[string]string{"repo": "acme/repo", "issue": "1311"}, extras)
		if run.exit != 1 {
			t.Fatalf("非 pi agent 缺裁决应直接失败，实际退出 %d\n%s", run.exit, run.output)
		}
		if got := strings.TrimSpace(readRetryFile(t, extras["PI_COUNT"])); got != "1" {
			t.Fatalf("非 pi agent 不该续催，实际调用 %q 次\n%s", got, run.output)
		}
		sids := readRetryLines(t, extras["PI_SID_LOG"])
		if len(sids) != 0 {
			t.Fatalf("非 pi agent 不该带 --session-id：%v", sids)
		}
	})
}

func TestIssueFixImplementVerdictMissingNudgesSameSessionOnce(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCommitPiStub)
	extras := retryExtras(f.root, "2", "", "agent-verdict.json")
	extras["PI_PR_URL"] = "https://github.com/acme/repo/pull/1311"
	extras["PI_BRANCH_LOG"] = filepath.Join(f.root, "pi.branch")
	run := f.run("anotify-implement-web", map[string]string{
		"repo": "acme/repo", "issue": "1311", "round": "1",
		"areas": "web", "touchesShared": "false",
	}, extras)
	if run.exit != 0 {
		t.Fatalf("implement 续催后写出裁决应成功，实际退出 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if !strings.Contains(run.output, "续催一次") {
		t.Fatalf("implement 日志里看不到续催：\n%s", run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-review" {
		t.Fatalf("implement 续催写出裁决后应正常派 review，实际 %+v\n%s", run.emits, run.output)
	}
	if got, _ := run.emits[0].data["branch"].(string); got != "pi-subagent/issue-1311-web-r1" {
		t.Fatalf("emit review 的 branch=%q", got)
	}
}

func TestIssueFixImplementVerdictStillMissingFailsAfterOneNudge(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "0", `{"ok":true}`, "agent-verdict.json")
	run := f.run("anotify-implement-web", map[string]string{
		"repo": "acme/repo", "issue": "1311", "round": "1",
		"areas": "web", "touchesShared": "false",
	}, extras)
	if run.exit != 1 {
		t.Fatalf("implement 续催一次仍缺裁决应退出 1，实际 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if !strings.Contains(run.output, "agent 没有写出裁决文件") {
		t.Fatalf("implement 缺裁决没有保留原始失败判据：\n%s", run.output)
	}
}

func TestIssueFixReviewVerdictMissingNudgesSameSessionOnce(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "2", `{"approved":true,"findings":""}`, "agent-verdict.json")
	run := f.run("anotify-review", map[string]string{
		"repo": "acme/repo", "issue": "1311", "round": "1",
	}, extras)
	if run.exit != 0 {
		t.Fatalf("review 续催后写出裁决应成功，实际退出 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" {
		t.Fatalf("review 续催写出裁决后应正常派 record，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixFixVerdictMissingNudgesSameSessionOnce(t *testing.T) {
	f := newIssueFlow(t)
	runFlowGit(t, f.repoDir, "branch", "feature-branch")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "feature-branch")
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "2", `{"ok":false,"reason":"做不了"}`, "agent-verdict.json")
	run := f.run("anotify-fix", map[string]string{
		"repo": "acme/repo", "issue": "1311", "round": "1", "branch": "feature-branch",
		"area": "playbook", "areas": "playbook", "touchesShared": "false",
	}, extras)
	if run.exit != 0 {
		t.Fatalf("fix 续催后写出裁决应走正常收尾，实际退出 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "fix-stuck" {
		t.Fatalf("fix 续催写出裁决后应按裁决收尾，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixNightlyCheckReportMissingNudgesSameSessionOnce(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "2", `{"red":[]}`, "nightly-report.json")
	run := f.run("anotify-nightly-check", map[string]string{
		"repo": "acme/repo", "branch": "main",
	}, extras)
	if run.exit != 0 {
		t.Fatalf("nightly-check 续催后写出报告应成功，实际退出 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if len(run.emits) != 1 || run.emits[0].target != "anotify-nightly-record" || run.emits[0].id != "nightly-clean" {
		t.Fatalf("nightly-check 续催写出报告后应正常收尾，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixNightlyFixVerdictMissingNudgesSameSessionOnce(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "2", `{"ok":true,"reason":"done","fixed":["x"],"pr":"https://github.com/acme/repo/pull/1311"}`, "agent-verdict.json")
	run := f.run("anotify-nightly-fix", map[string]string{
		"repo": "acme/repo", "branch": "main", "round": "1",
	}, extras)
	if run.exit != 0 {
		t.Fatalf("nightly-fix 续催后写出裁决应成功，实际退出 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if len(run.emits) != 1 || run.emits[0].target != "anotify-nightly-review" {
		t.Fatalf("nightly-fix 续催写出裁决后应正常派 review，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixNightlyReviewVerdictMissingNudgesSameSessionOnce(t *testing.T) {
	f := newIssueFlow(t)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "2", `{"approved":true,"findings":""}`, "agent-verdict.json")
	run := f.run("anotify-nightly-review", map[string]string{
		"repo": "acme/repo", "branch": "main", "round": "2",
	}, extras)
	if run.exit != 0 {
		t.Fatalf("nightly-review 续催后写出裁决应成功，实际退出 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if len(run.emits) != 1 || run.emits[0].target != "anotify-nightly-record" {
		t.Fatalf("nightly-review 续催写出裁决后应正常收尾，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixReleaseFixVerdictMissingNudgesSameSessionOnce(t *testing.T) {
	f := newIssueFlow(t)
	runFlowGit(t, f.repoDir, "branch", "release/1.0.0")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "release/1.0.0")
	writeFlowStub(t, f, "gh", releaseRetryGhStub)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	green := filepath.Join(f.root, "checks-green")
	extras := retryExtras(f.root, "2", `{"ok":true,"reason":"done","fixed":["x"]}`, "agent-verdict.json")
	extras["PI_TOUCH_FILE"] = green
	extras["GH_CHECKS_GREEN"] = green
	run := f.run("anotify-release-fix", map[string]string{
		"repo": "acme/repo", "version": "v1.0.0", "branch": "release/1.0.0",
		"source": "main", "main": "main", "pr": "https://github.com/acme/repo/pull/1311",
		"round": "1",
	}, extras)
	if run.exit != 0 {
		t.Fatalf("release-fix 续催后写出裁决应成功，实际退出 %d\n%s", run.exit, run.output)
	}
	assertSameRetrySession(t, run, extras, "2", true)
	if len(run.emits) != 1 || run.emits[0].target != "anotify-release-review" {
		t.Fatalf("release-fix 续催写出裁决、门禁转绿后应派 release-review，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixReleaseFixSecondRoundClearsStaleVerdictBeforeRetry(t *testing.T) {
	f := newIssueFlow(t)
	runFlowGit(t, f.repoDir, "branch", "release/1.0.0")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "release/1.0.0")
	writeFlowStub(t, f, "gh", releaseRetryGhStub)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	green := filepath.Join(f.root, "checks-green")
	extras := retryExtras(f.root, "1 3", `{"ok":true,"reason":"done","fixed":["x"]}`, "agent-verdict.json")
	extras["PI_TOUCH_AT"] = "3"
	extras["PI_TOUCH_FILE"] = green
	extras["GH_CHECKS_GREEN"] = green
	run := f.run("anotify-release-fix", map[string]string{
		"repo": "acme/repo", "version": "v1.0.0", "branch": "release/1.0.0",
		"source": "main", "main": "main", "pr": "https://github.com/acme/repo/pull/1311",
		"round": "1",
	}, extras)
	if run.exit != 0 {
		t.Fatalf("release-fix 第 2 轮清旧裁决后续催应成功，实际退出 %d\n%s", run.exit, run.output)
	}
	if got := strings.TrimSpace(readRetryFile(t, extras["PI_COUNT"])); got != "3" {
		t.Fatalf("release-fix 第 2 轮缺裁决应续催到 3 次，实际 %q 次\n%s", got, run.output)
	}
	sids := readRetryLines(t, extras["PI_SID_LOG"])
	if len(sids) != 3 || sids[0] == "" || sids[1] == "" || sids[0] == sids[1] || sids[1] != sids[2] {
		t.Fatalf("release-fix 第 2 轮续催未复用本轮会话或错用上一轮会话：%v\n%s", sids, run.output)
	}
	prompt3 := readRetryFile(t, extras["PI_PROMPT_LOG"]+".3")
	if !strings.Contains(prompt3, "你还没有把裁决写到") {
		t.Fatalf("release-fix 第 2 轮缺裁决没有续催 prompt：%s\n%s", prompt3, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-release-review" {
		t.Fatalf("release-fix 第 2 轮续催写出裁决、门禁转绿后应派 release-review，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixReleaseFixSecondRoundStaleVerdictNotReusedWhenRetryMissing(t *testing.T) {
	f := newIssueFlow(t)
	runFlowGit(t, f.repoDir, "branch", "release/1.0.0")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "release/1.0.0")
	writeFlowStub(t, f, "gh", releaseRetryGhStub)
	writeFlowStub(t, f, "pi", retryCountPiStub)
	extras := retryExtras(f.root, "1", `{"ok":true,"reason":"done","fixed":["x"]}`, "agent-verdict.json")
	run := f.run("anotify-release-fix", map[string]string{
		"repo": "acme/repo", "version": "v1.0.0", "branch": "release/1.0.0",
		"source": "main", "main": "main", "pr": "https://github.com/acme/repo/pull/1311",
		"round": "1",
	}, extras)
	if run.exit != 1 {
		t.Fatalf("release-fix 第 2 轮旧裁决被清且续催仍缺失应退出 1，实际 %d\n%s", run.exit, run.output)
	}
	if got := strings.TrimSpace(readRetryFile(t, extras["PI_COUNT"])); got != "3" {
		t.Fatalf("release-fix 第 2 轮缺裁决应续催到 3 次，实际 %q 次\n%s", got, run.output)
	}
	sids := readRetryLines(t, extras["PI_SID_LOG"])
	if len(sids) != 3 || sids[0] == "" || sids[1] == "" || sids[0] == sids[1] || sids[1] != sids[2] {
		t.Fatalf("release-fix 第 2 轮续催会话不对：%v\n%s", sids, run.output)
	}
	prompt3 := readRetryFile(t, extras["PI_PROMPT_LOG"]+".3")
	if !strings.Contains(prompt3, "你还没有把裁决写到") {
		t.Fatalf("release-fix 第 2 轮缺裁决没有续催 prompt：%s\n%s", prompt3, run.output)
	}
	if _, err := os.Stat(filepath.Join(run.artDir, "agent-verdict.json")); !os.IsNotExist(err) {
		t.Fatalf("release-fix 第 2 轮失败后残留旧裁决：%v\n%s", err, run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("release-fix 第 2 轮续催仍缺裁决不该 emit，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixMergeConflictVerdictMissingNudgesSameSessionOnce(t *testing.T) {
	f := setupConflictRecordFlow(t)
	writeFlowStub(t, f, "pi", resolveConflictRetryPiStub)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	extras := retryExtras(f.root, "2", `{"ok":true,"reason":"解开了"}`, "agent-verdict.json")
	extras["GH_UPDATE_BRANCH_EXIT"] = "1"
	extras["GH_PR_STATE"] = "OPEN"
	extras["GH_PR_CHECKS"] = `[{"name":"pr-ready","state":"SUCCESS"}]`
	extras["GH_MERGE_STATE"] = "CLEAN"
	extras["ROUND_LIMIT"] = "3"
	extras["WATCH_POLL_SEC"] = "0"
	extras["WATCH_MAX_POLLS"] = "1"
	run := f.run("anotify-merge", mergeParams("1"), extras)
	if run.exit != 0 {
		t.Fatalf("merge 解冲突续催后应成功合并并退出 0，实际退出 %d\n%s", run.exit, run.output)
	}
	if got := strings.TrimSpace(readRetryFile(t, extras["PI_COUNT"])); got != "2" {
		t.Fatalf("merge 解冲突 agent 调用 %q 次，期望续催共 2 次\n%s", got, run.output)
	}
	sids := readRetryLines(t, extras["PI_SID_LOG"])
	if len(sids) != 2 || sids[0] == "" || sids[0] != sids[1] {
		t.Fatalf("merge 解冲突续催没有复用 session-id：%v\n%s", sids, run.output)
	}
	if !strings.Contains(run.output, "续催解冲突 agent") {
		t.Fatalf("merge 日志里看不到解冲突续催：\n%s", run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("解冲突成功并合并后不该再派发下游，实际 %+v\n%s", run.emits, run.output)
	}
}
