package pkgspec

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

const triageGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'issue view') printf '%s\n' "${GH_ISSUE_STATE:-OPEN}" ;;
  'pr checks')
    printf '%s\n' "${GH_PR_CHECKS:-[]}"
    [ "${GH_CHECKS_EXIT:-0}" -eq 0 ] || exit "${GH_CHECKS_EXIT}"
    ;;
  'pr merge')
    if [ "${GH_MERGE_EXIT:-0}" -ne 0 ]; then
      printf '%s\n' "${GH_MERGE_ERR:-merge rejected}" >&2
      exit "${GH_MERGE_EXIT}"
    fi
    ;;
  'pr view')
    case "$*" in
      *"--json mergeable,mergeStateStatus"*)
        if [ "${GH_PR_MERGE_EXIT:-0}" -ne 0 ]; then exit "${GH_PR_MERGE_EXIT}"; fi
        if [ -n "${GH_PR_MERGE_SEQ:-}" ]; then
          seq_file="${GH_LOG}.merge-seq"
          seq_n=0
          if [ -f "$seq_file" ]; then seq_n=$(cat "$seq_file"); fi
          seq_n=$((seq_n + 1))
          printf '%s\n' "$seq_n" > "$seq_file"
          seq_line=$(printf '%s\n' "$GH_PR_MERGE_SEQ" | sed -n "${seq_n}p")
          if [ -n "$seq_line" ]; then printf '%s\n' "$seq_line"; fi
        elif [ -n "${GH_PR_MERGE_JSON:-}" ]; then
          printf '%s\n' "$GH_PR_MERGE_JSON"
        else
          printf '%s\n' '{"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}'
        fi
        ;;
      *"--json headRefName"*)
        if [ "${GH_PR_HEAD_EXIT:-0}" -ne 0 ]; then exit "${GH_PR_HEAD_EXIT}"; fi
        printf '%s\n' "${GH_PR_HEAD-issue-1213-r1}"
        ;;
      *"--json state"*)
        if [ "${GH_PR_STATE_EXIT:-0}" -ne 0 ]; then exit "${GH_PR_STATE_EXIT}"; fi
        printf '%s\n' "${GH_PR_STATE:-OPEN}"
        ;;
    esac
    ;;
  'run view')
    if [ "${GH_RUN_VIEW_EXIT:-0}" -ne 0 ]; then
      printf '%s\n' "${GH_RUN_VIEW_ERR:-run view failed}" >&2
      exit "${GH_RUN_VIEW_EXIT}"
    fi
    if [ "${GH_RUN_LOG_INCLUDE_ID:-0}" = 1 ]; then
      printf 'logtail for run %s\n' "$3"
    else
      printf '%s\n' "${GH_RUN_LOG:-}"
    fi
    ;;
esac
exit 0
`

const triageGitStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GIT_LOG"
exit 0
`

const triageAnodeStub = `#!/bin/sh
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
mkdir -p "$EMIT_DIR"
i=0
while [ -e "$EMIT_DIR/$i.target" ]; do i=$((i + 1)); done
printf '%s\n' "$target" > "$EMIT_DIR/$i.target"
printf '%s\n' "$id" > "$EMIT_DIR/$i.id"
if [ -n "$datafile" ]; then cp "$datafile" "$EMIT_DIR/$i.json"; fi
exit 0
`

const triageAgentStub = `#!/bin/sh
printf '%s' "${TRIAGE_VERDICT:?}" > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
exit 0
`

type triageRun struct {
	exit    int
	output  string
	emits   []prTriageEmit
	ghCalls []string
}

func triageLogLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("读 %s: %v", path, err)
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func runIssueFixTriage(t *testing.T, extra map[string]string) triageRun {
	t.Helper()
	for _, cmd := range []string{"git", "jq"} {
		if _, err := exec.LookPath(cmd); err != nil {
			t.Fatalf("没有 %s，无法实跑 triage 的脚本: %v", cmd, err)
		}
	}
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	capability := findCap(res.Capabilities, "anotify-triage")
	if capability == nil {
		t.Fatalf("渲染后找不到 anotify-triage（有：%v）", capNames(res.Capabilities))
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	emitDir := filepath.Join(root, "emit")
	artDir := filepath.Join(root, "artifacts")
	tmpDir := filepath.Join(root, "tmp")
	repoDir := filepath.Join(root, "repo")
	ghLog := filepath.Join(root, "gh.log")
	gitLog := filepath.Join(root, "git.log")
	for _, dir := range []string{bin, emitDir, artDir, tmpDir, repoDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建 %s: %v", dir, err)
		}
	}
	for _, stub := range []struct{ name, body string }{
		{"gh", triageGhStub},
		{"git", triageGitStub},
		{"anode", triageAnodeStub},
		{"pi", triageAgentStub},
		{"sleep", "#!/bin/sh\nexit 0\n"},
	} {
		if err := os.WriteFile(filepath.Join(bin, stub.name), []byte(stub.body), 0o755); err != nil {
			t.Fatalf("写 %s stub: %v", stub.name, err)
		}
	}
	script := filepath.Join(root, "run.sh")
	body := capability.Spec.Run.Files[capability.Spec.Run.Entrypoint]
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("写 run.sh: %v", err)
	}
	env := map[string]string{
		"PATH":                         bin + ":" + os.Getenv("PATH"),
		"HOME":                         root,
		"TMPDIR":                       tmpDir,
		"REPO_DIR":                     repoDir,
		"ANOTIFY_ARTIFACT_DIR":         artDir,
		"EMIT_DIR":                     emitDir,
		"GH_LOG":                       ghLog,
		"GIT_LOG":                      gitLog,
		"AGENT_CMD":                    "pi",
		"AGENT_ARGS":                   "",
		"BASE_BRANCH":                  "develop",
		protocol.ParamEnvName("repo"):  "acme/repo",
		protocol.ParamEnvName("issue"): "1213",
	}
	for _, key := range sortedKeys(extra) {
		env[key] = extra[key]
	}
	shell := openShell(t)
	cmd := exec.Command(shell.path, script)
	cmd.Dir = root
	for _, key := range sortedKeys(env) {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	out, err := runStrict(t, shell, capability.Metadata.Name, cmd)
	run := triageRun{output: out, emits: prTriageNotifyEmits(t, emitDir), ghCalls: triageLogLines(t, ghLog)}
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("triage 起不来: %v", err)
		}
		run.exit = exitErr.ExitCode()
	}
	return run
}

func triageMerges(run triageRun) []string {
	var out []string
	for _, call := range run.ghCalls {
		if strings.HasPrefix(call, "pr merge ") {
			out = append(out, call)
		}
	}
	return out
}

func triageRunViews(run triageRun) []string {
	var out []string
	for _, call := range run.ghCalls {
		if strings.HasPrefix(call, "run view ") {
			out = append(out, call)
		}
	}
	return out
}

func triageMergeStateQueries(run triageRun) int {
	n := 0
	for _, call := range run.ghCalls {
		if strings.Contains(call, "--json mergeable,mergeStateStatus") {
			n++
		}
	}
	return n
}

const triageCoveredVerdict = `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修"}`

func TestIssueFixTriageCoveredGreenMerges(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT": triageCoveredVerdict,
		"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"SUCCESS"},{"name":"unit","state":"SUCCESS"}]`,
		"GH_PR_STATE":    "OPEN",
	})
	if run.exit != 0 {
		t.Fatalf("pr-ready 已全绿的覆盖 PR：triage 退出 %d，期望 0\n%s", run.exit, run.output)
	}
	merges := triageMerges(run)
	if len(merges) != 1 {
		t.Fatalf("pr-ready 已全绿却没有（唯一一次）调 gh pr merge：%d 次，gh 调用记录=%v\n%s",
			len(merges), run.ghCalls, run.output)
	}
	if !strings.Contains(merges[0], "1208") || !strings.Contains(merges[0], "--squash") {
		t.Fatalf("合并调用不是对覆盖 PR 1208 的 squash：%q", merges[0])
	}
	if len(run.emits) != 1 {
		t.Fatalf("合并后应当只 emit 一条收尾，实际 %d 条：%+v", len(run.emits), run.emits)
	}
	if got := run.emits[0]; got.target != "anotify-record" || got.id != "triage-covered" {
		t.Fatalf("合并后 emit %q（id=%q），期望 anotify-record（id=triage-covered）：不许重新开工\n%s",
			got.target, got.id, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "covered" {
		t.Fatalf("收尾 outcome = %q，期望 covered", outcome)
	}
}

func TestIssueFixTriageCoveredPendingLeavesPRAlone(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT": triageCoveredVerdict,
		"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"PENDING"},{"name":"unit","state":"SUCCESS"}]`,
		"GH_CHECKS_EXIT": "8",
		"GH_PR_STATE":    "OPEN",
	})
	if run.exit != 0 {
		t.Fatalf("门禁仍 pending 的覆盖 PR：triage 退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if merges := triageMerges(run); len(merges) != 0 {
		t.Fatalf("门禁还 pending 就调了 gh pr merge：%v\n%s", merges, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" {
		t.Fatalf("pending 时应当只 emit record 交回人，实际：%+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixTriageCoveredRedReentersFix(t *testing.T) {
	const failedLog = "2026-12-14T09:36:00Z --- FAIL: TestDeleteExpiredEventsSteadyStateCost (12.00s)\n2026-12-14T09:36:00Z expected steady state cost <= 3, got 12"
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT": triageCoveredVerdict,
		"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/1"},{"name":"quick（make ci）","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/2"}]`,
		"GH_CHECKS_EXIT": "1",
		"GH_PR_HEAD":     "issue-1213-r1",
		"GH_PR_STATE":    "OPEN",
		"GH_RUN_LOG":     failedLog,
	})
	if run.exit != 0 {
		t.Fatalf("门禁已红的覆盖 PR：triage 退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if merges := triageMerges(run); len(merges) != 0 {
		t.Fatalf("门禁已红却调了 gh pr merge：%v\n%s", merges, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "triage-red-fix" {
		t.Fatalf("门禁已红时应当重入 fix，实际 emit：%+v\n%s", run.emits, run.output)
	}
	if branch, _ := run.emits[0].data["branch"].(string); branch != "issue-1213-r1" {
		t.Fatalf("重入 fix 时带上分支 %q，期望 issue-1213-r1", branch)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	for _, want := range []string{"pr-ready", "quick（make ci）", "--- FAIL: TestDeleteExpiredEventsSteadyStateCost", "expected steady state cost <= 3, got 12"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("重入 fix 的 findings 缺 %q（%q）：fix 拿不到失败明细只能凭记忆判断\n%s", want, findings, run.output)
		}
	}
	views := triageRunViews(run)
	if len(views) != 1 {
		t.Fatalf("同一 run 的两个失败 check 应当只取一次失败日志，实际 %d 次：%v\n%s", len(views), views, run.output)
	}
	if !strings.Contains(views[0], "49254631128") || !strings.Contains(views[0], "--log-failed") || !strings.Contains(views[0], "--repo acme/repo") {
		t.Fatalf("取失败日志的命令不对：%q", views[0])
	}
}

func TestIssueFixTriageCoveredRedLogTailTrimmed(t *testing.T) {
	log := "EARLY_MARKER_SHOULD_NOT_APPEAR\n" + strings.Repeat("noise line\n", 30) + "--- FAIL: TestGeometrySnapshot expected sidebar reservation 7 == 264"
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT": triageCoveredVerdict,
		"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/1"}]`,
		"GH_CHECKS_EXIT": "1",
		"GH_RUN_LOG":     log,
	})
	if run.exit != 0 || len(run.emits) != 1 || run.emits[0].id != "triage-red-fix" {
		t.Fatalf("门禁已红应重入 fix，退出 %d，emits=%+v\n%s", run.exit, run.emits, run.output)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "--- FAIL: TestGeometrySnapshot expected sidebar reservation 7 == 264") {
		t.Fatalf("findings 没有带上失败日志尾部断言行（%q）\n%s", findings, run.output)
	}
	if strings.Contains(findings, "EARLY_MARKER_SHOULD_NOT_APPEAR") {
		t.Fatalf("findings 带了失败日志开头（未取尾部，载荷会膨胀）：%q", findings)
	}
}

func TestIssueFixTriageCoveredRedLogFailureStillReentersFix(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT":   triageCoveredVerdict,
		"GH_PR_CHECKS":     `[{"name":"pr-ready","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/1"}]`,
		"GH_CHECKS_EXIT":   "1",
		"GH_RUN_VIEW_EXIT": "1",
	})
	if run.exit != 0 {
		t.Fatalf("取失败日志失败不应吞掉重入 fix：triage 退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "triage-red-fix" {
		t.Fatalf("取失败日志失败时仍应重入 fix，实际 emit：%+v\n%s", run.emits, run.output)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "pr-ready") {
		t.Fatalf("日志取不到时 findings 仍应保留失败 check 名（%q）", findings)
	}
}

func TestIssueFixTriageCoveredRedWithoutActionLinksFallsBackToCheckNames(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT": triageCoveredVerdict,
		"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"FAILURE"},{"name":"unit","state":"FAILURE","link":"https://github.com/acme/repo/pull/1208/checks"},{"name":"lint","state":"SUCCESS","link":"https://github.com/acme/repo/actions/runs/999/job/1"}]`,
		"GH_CHECKS_EXIT": "1",
		"GH_RUN_LOG":     "SHOULD_NOT_BE_FETCHED",
	})
	if run.exit != 0 {
		t.Fatalf("无 actions 链接的失败 check 仍应重入 fix：triage 退出 %d\n%s", run.exit, run.output)
	}
	if views := triageRunViews(run); len(views) != 0 {
		t.Fatalf("链接缺失/非 actions 链接不该调用 gh run view：%v\n%s", views, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "triage-red-fix" {
		t.Fatalf("无日志可取时仍应重入 fix，实际 emit：%+v\n%s", run.emits, run.output)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	for _, want := range []string{"pr-ready", "unit"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings 缺失败 check 名 %q（%q）\n%s", want, findings, run.output)
		}
	}
	if strings.Contains(findings, "失败日志尾部") || strings.Contains(findings, "SHOULD_NOT_BE_FETCHED") {
		t.Fatalf("没有可用 run 链接却带上了日志段（%q）\n%s", findings, run.output)
	}
}

func TestIssueFixTriageCoveredRedMultipleRunsFetchedOnceEach(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT": triageCoveredVerdict,
		"GH_PR_CHECKS": `[{"name":"pr-ready","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/1"},` +
			`{"name":"unit","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/2"},` +
			`{"name":"quick","state":"ERROR","link":"https://github.com/acme/repo/actions/runs/777000111/job/3"},` +
			`{"name":"lint","state":"SUCCESS","link":"https://github.com/acme/repo/actions/runs/999/job/4"}]`,
		"GH_CHECKS_EXIT":        "1",
		"GH_RUN_LOG_INCLUDE_ID": "1",
	})
	if run.exit != 0 {
		t.Fatalf("多个失败 run 的覆盖 PR：triage 退出 %d\n%s", run.exit, run.output)
	}
	views := triageRunViews(run)
	if len(views) != 2 {
		t.Fatalf("两个不同 run id 应各取一次日志，实际 %d 次：%v\n%s", len(views), views, run.output)
	}
	for _, id := range []string{"49254631128", "777000111"} {
		if strings.Count(strings.Join(views, "\n"), id) != 1 {
			t.Fatalf("run %s 应恰好取一次日志：%v\n%s", id, views, run.output)
		}
	}
	if strings.Contains(strings.Join(views, "\n"), "999") {
		t.Fatalf("成功的 check 不该取日志：%v", views)
	}
	if len(run.emits) != 1 || run.emits[0].id != "triage-red-fix" {
		t.Fatalf("应重入 fix，实际 emit：%+v\n%s", run.emits, run.output)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	for _, want := range []string{
		"run 49254631128: logtail for run 49254631128",
		"run 777000111: logtail for run 777000111",
	} {
		if !strings.Contains(findings, want) {
			t.Fatalf("findings 缺 %q（%q）\n%s", want, findings, run.output)
		}
	}
}

func TestIssueFixTriageCoveredRedFindingsReachFixPrompt(t *testing.T) {
	const failedLog = "--- FAIL: TestDeleteExpiredEventsSteadyStateCost expected steady state cost <= 3, got 12"
	f := newIssueFlow(t)
	tr := f.run("anotify-triage", map[string]string{
		"repo":  "acme/repo",
		"issue": "1213",
	}, map[string]string{
		"PI_MODE":         "triage",
		"PI_VERDICT_JSON": triageCoveredVerdict,
		"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/1"}]`,
		"GH_CHECKS_EXIT":  "1",
		"GH_PR_HEAD":      "main",
		"GH_RUN_LOG":      failedLog,
	})
	if tr.exit != 0 {
		t.Fatalf("覆盖 PR 门禁已红时 triage 退出 %d\n%s", tr.exit, tr.output)
	}
	if len(tr.emits) != 1 || tr.emits[0].target != "anotify-fix" || tr.emits[0].id != "triage-red-fix" {
		t.Fatalf("triage 应重入 fix，实际 emit：%+v\n%s", tr.emits, tr.output)
	}
	fix := f.run("anotify-fix", emitParams(tr.emits[0]), map[string]string{
		"PI_MODE":    "fix",
		"FIX_BRANCH": "main",
	})
	if fix.exit != 0 {
		t.Fatalf("fix 退出 %d\n%s", fix.exit, fix.output)
	}
	if !strings.Contains(fix.prompt, "上游 findings") || !strings.Contains(fix.prompt, failedLog) {
		t.Fatalf("fix 的 prompt 没带上 triage 传来的失败日志明细：\n%s", fix.prompt)
	}
}

func TestIssueFixTriageCoveredMergeFailureIsRed(t *testing.T) {
	const why = "Pull request is not mergeable: required status check is expected"
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT": triageCoveredVerdict,
		"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_PR_STATE":    "OPEN",
		"GH_MERGE_EXIT":  "1",
		"GH_MERGE_ERR":   why,
	})
	if run.exit != 1 {
		t.Fatalf("合并被拒时 triage 退出 %d，期望 1（显式红，不静默放过）\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 {
		t.Fatalf("合并被拒时应当只 emit 一条 record 兜底，实际 %d 条：%+v\n%s", len(run.emits), run.emits, run.output)
	}
	got := run.emits[0]
	if got.target != "anotify-record" || got.id != "triage-failed" {
		t.Fatalf("合并被拒时 emit %q（id=%q），期望 anotify-record（id=triage-failed）", got.target, got.id)
	}
	if outcome, _ := got.data["outcome"].(string); outcome != "failure" {
		t.Fatalf("合并被拒时 outcome = %q，期望 failure", outcome)
	}
	findings, _ := got.data["findings"].(string)
	if !strings.Contains(findings, "合并失败") || !strings.Contains(findings, "required status check") {
		t.Fatalf("findings 没有带上 gh 的拒绝原因（%q）：红得没有线索\n%s", findings, run.output)
	}
}

func TestIssueFixTriageCoveredAlreadyMergedDoesNotMergeAgain(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT": triageCoveredVerdict,
		"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_PR_STATE":    "MERGED",
	})
	if run.exit != 0 {
		t.Fatalf("覆盖 PR 已合并：triage 退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if merges := triageMerges(run); len(merges) != 0 {
		t.Fatalf("覆盖 PR 已合并还再调一次 gh pr merge（活性变成重投环）：%v\n%s", merges, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "triage-covered" {
		t.Fatalf("已合并时应直接按已覆盖收尾，实际 emit：%+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixTriageCoveredUnknownStateIsRed(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT":   triageCoveredVerdict,
		"GH_PR_CHECKS":     `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_PR_STATE_EXIT": "1",
	})
	if run.exit != 1 {
		t.Fatalf("读不到覆盖 PR 状态时 triage 退出 %d，期望 1（不猜结论）\n%s", run.exit, run.output)
	}
	if merges := triageMerges(run); len(merges) != 0 {
		t.Fatalf("状态读不到就调了 gh pr merge：%v\n%s", merges, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].id != "triage-failed" {
		t.Fatalf("状态读不到时应当 emit record 兜底（id=triage-failed），实际：%+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixTriageCoveredConflictingReentersFix(t *testing.T) {
	const conflictVerdict = `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修", "area": "playbook", "areas": "playbook", "scope": "single", "touchesShared": false}`
	for _, tc := range []struct {
		name  string
		merge string
	}{
		{"conflicting", `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`},
		{"dirty", `{"mergeable":"MERGEABLE","mergeStateStatus":"DIRTY"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runIssueFixTriage(t, map[string]string{
				"TRIAGE_VERDICT":   conflictVerdict,
				"GH_PR_CHECKS":     `[{"name":"pr-ready","state":"PENDING"}]`,
				"GH_CHECKS_EXIT":   "8",
				"GH_PR_STATE":      "OPEN",
				"GH_PR_MERGE_JSON": tc.merge,
				"GH_PR_HEAD":       "issue-1213-r1",
			})
			if run.exit != 0 {
				t.Fatalf("覆盖 PR 与基线冲突时 triage 退出 %d，期望 0\n%s", run.exit, run.output)
			}
			if merges := triageMerges(run); len(merges) != 0 {
				t.Fatalf("冲突 PR 不能直接调 gh pr merge：%v\n%s", merges, run.output)
			}
			if len(run.emits) != 1 {
				t.Fatalf("冲突覆盖应 emit 1 条，实际 %d 条：%+v\n%s", len(run.emits), run.emits, run.output)
			}
			emit := run.emits[0]
			if emit.target != "anotify-fix" || emit.id != "triage-conflict-fix" {
				t.Fatalf("emit = %q（id=%q），期望 anotify-fix（id=triage-conflict-fix）\n%s", emit.target, emit.id, run.output)
			}
			if got, _ := emit.data["branch"].(string); got != "issue-1213-r1" {
				t.Fatalf("冲突重入 fix 的 branch=%q，期望 issue-1213-r1", got)
			}
			if got, _ := emit.data["pr"].(string); got != "https://github.com/acme/repo/pull/1208" {
				t.Fatalf("冲突重入 fix 的 pr=%q", got)
			}
			if got, _ := emit.data["round"].(float64); got != 1 {
				t.Fatalf("冲突重入 fix 的 round=%v，期望 1", got)
			}
			if got, _ := emit.data["area"].(string); got != "playbook" {
				t.Fatalf("冲突重入 fix 的 area=%q，期望 playbook", got)
			}
			if got, _ := emit.data["areas"].(string); got != "playbook" {
				t.Fatalf("冲突重入 fix 的 areas=%q，期望 playbook", got)
			}
			if got, _ := emit.data["scope"].(string); got != "single" {
				t.Fatalf("冲突重入 fix 的 scope=%q，期望 single", got)
			}
			if got, _ := emit.data["touchesShared"].(bool); got {
				t.Fatalf("冲突重入 fix 的 touchesShared=%v，期望 false", got)
			}
			findings, _ := emit.data["findings"].(string)
			for _, want := range []string{"origin/develop", "合并冲突", "解冲突", "mergeable="} {
				if !strings.Contains(findings, want) {
					t.Fatalf("findings=%q 缺 %q\n%s", findings, want, run.output)
				}
			}
			joined := strings.Join(run.ghCalls, "\n")
			if !strings.Contains(joined, "pr view 1208 --repo acme/repo --json mergeable,mergeStateStatus") {
				t.Fatalf("triage 没有查询覆盖 PR 的 mergeable/mergeStateStatus：\n%s", joined)
			}
		})
	}
}

func TestIssueFixTriageCoveredMergeStateUnknownIsRed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		extras map[string]string
	}{
		{"unknown", map[string]string{"GH_PR_MERGE_JSON": `{"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN"}`}},
		{"gh-failed", map[string]string{"GH_PR_MERGE_EXIT": "1"}},
		{"empty", map[string]string{"GH_PR_MERGE_JSON": `{}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extras := map[string]string{
				"TRIAGE_VERDICT": triageCoveredVerdict,
				"GH_PR_CHECKS":   `[{"name":"pr-ready","state":"SUCCESS"}]`,
				"GH_PR_STATE":    "OPEN",
			}
			for k, v := range tc.extras {
				extras[k] = v
			}
			run := runIssueFixTriage(t, extras)
			if run.exit != 1 {
				t.Fatalf("无法确认合并状态时 triage 退出 %d，期望 1（不猜结论）\n%s", run.exit, run.output)
			}
			if merges := triageMerges(run); len(merges) != 0 {
				t.Fatalf("合并状态不可确认时不能调 gh pr merge：%v\n%s", merges, run.output)
			}
			if len(run.emits) != 1 || run.emits[0].id != "triage-failed" {
				t.Fatalf("合并状态不可确认时应当只 emit record 兜底（id=triage-failed），实际：%+v\n%s", run.emits, run.output)
			}
			joined := strings.Join(run.ghCalls, "\n")
			if n := strings.Count(joined, "pr view 1208 --repo acme/repo --json mergeable,mergeStateStatus"); n != 3 {
				t.Fatalf("合并状态不可确认时应重试 3 次，实际 %d 次：\n%s", n, joined)
			}
		})
	}
}

func TestIssueFixTriageCoveredCleanOpenQueriesMergeState(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{
		"TRIAGE_VERDICT":   triageCoveredVerdict,
		"GH_PR_CHECKS":     `[{"name":"pr-ready","state":"SUCCESS"}]`,
		"GH_PR_STATE":      "OPEN",
		"GH_PR_MERGE_JSON": `{"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}`,
	})
	if run.exit != 0 {
		t.Fatalf("干净 open 覆盖 PR：triage 退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if len(triageMerges(run)) != 1 {
		t.Fatalf("干净且 pr-ready 全绿的覆盖 PR 仍应 squash 合并：%v\n%s", run.ghCalls, run.output)
	}
	joined := strings.Join(run.ghCalls, "\n")
	if !strings.Contains(joined, "--json mergeable,mergeStateStatus") {
		t.Fatalf("干净 open PR 也应在合并前查 mergeable/mergeStateStatus：\n%s", joined)
	}
	if len(run.emits) != 1 || run.emits[0].id != "triage-covered" {
		t.Fatalf("干净 open PR 合并后应照旧 emit record(covered)，实际 %+v\n%s", run.emits, run.output)
	}
}

func TestIssueFixTriageCoveredConflictNormalizesRoute(t *testing.T) {
	for _, tc := range []struct {
		name       string
		verdict    string
		wantArea   string
		wantAreas  string
		wantScope  string
		wantShared bool
	}{
		{
			name:      "multi-area",
			verdict:   `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修", "area": "playbook", "areas": "playbook,web", "scope": "single", "touchesShared": false}`,
			wantArea:  "cross",
			wantAreas: "playbook,web",
			wantScope: "single",
		},
		{
			name:       "touches-shared",
			verdict:    `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修", "area": "server", "areas": "server", "scope": "single", "touchesShared": true}`,
			wantArea:   "cross",
			wantAreas:  "server",
			wantScope:  "single",
			wantShared: true,
		},
		{
			name:      "areas-fallback",
			verdict:   `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修", "area": "web"}`,
			wantArea:  "web",
			wantAreas: "web",
			wantScope: "single",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runIssueFixTriage(t, map[string]string{
				"TRIAGE_VERDICT":   tc.verdict,
				"GH_PR_CHECKS":     `[{"name":"pr-ready","state":"PENDING"}]`,
				"GH_CHECKS_EXIT":   "8",
				"GH_PR_STATE":      "OPEN",
				"GH_PR_MERGE_JSON": `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`,
				"GH_PR_HEAD":       "issue-1213-r1",
			})
			if run.exit != 0 {
				t.Fatalf("冲突覆盖 PR 重入 fix：triage 退出 %d，期望 0\n%s", run.exit, run.output)
			}
			if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "triage-conflict-fix" {
				t.Fatalf("冲突覆盖应只 emit fix（id=triage-conflict-fix），实际：%+v\n%s", run.emits, run.output)
			}
			emit := run.emits[0]
			if got, _ := emit.data["area"].(string); got != tc.wantArea {
				t.Fatalf("冲突重入 fix 的 area=%q，期望 %q\n%s", got, tc.wantArea, run.output)
			}
			if got, _ := emit.data["areas"].(string); got != tc.wantAreas {
				t.Fatalf("冲突重入 fix 的 areas=%q，期望 %q\n%s", got, tc.wantAreas, run.output)
			}
			if got, _ := emit.data["scope"].(string); got != tc.wantScope {
				t.Fatalf("冲突重入 fix 的 scope=%q，期望 %q\n%s", got, tc.wantScope, run.output)
			}
			if got, _ := emit.data["touchesShared"].(bool); got != tc.wantShared {
				t.Fatalf("冲突重入 fix 的 touchesShared=%v，期望 %v\n%s", got, tc.wantShared, run.output)
			}
		})
	}
}

func TestIssueFixTriageCoveredConflictInvalidRouteIsRed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict string
		want    string
	}{
		{
			name:    "missing-area",
			verdict: `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修"}`,
			want:    "area",
		},
		{
			name:    "unknown-area",
			verdict: `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修", "area": "frontend", "areas": "frontend"}`,
			want:    "frontend",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runIssueFixTriage(t, map[string]string{
				"TRIAGE_VERDICT":   tc.verdict,
				"GH_PR_CHECKS":     `[{"name":"pr-ready","state":"PENDING"}]`,
				"GH_CHECKS_EXIT":   "8",
				"GH_PR_STATE":      "OPEN",
				"GH_PR_MERGE_JSON": `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`,
				"GH_PR_HEAD":       "issue-1213-r1",
			})
			if run.exit != 1 {
				t.Fatalf("冲突覆盖但路由不可用时 triage 退出 %d，期望 1\n%s", run.exit, run.output)
			}
			if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "triage-failed" {
				t.Fatalf("路由不可用时应当只 emit record(triage-failed)，实际：%+v\n%s", run.emits, run.output)
			}
			findings, _ := run.emits[0].data["findings"].(string)
			if !strings.Contains(findings, tc.want) {
				t.Fatalf("findings=%q 缺 %q\n%s", findings, tc.want, run.output)
			}
		})
	}
}

func TestIssueFixTriageCoveredMergeStateRetrySucceeds(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		run := runIssueFixTriage(t, map[string]string{
			"TRIAGE_VERDICT":  triageCoveredVerdict,
			"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"SUCCESS"}]`,
			"GH_PR_STATE":     "OPEN",
			"GH_PR_MERGE_SEQ": "{\"mergeable\":\"UNKNOWN\",\"mergeStateStatus\":\"UNKNOWN\"}\n{\"mergeable\":\"MERGEABLE\",\"mergeStateStatus\":\"CLEAN\"}",
		})
		if run.exit != 0 {
			t.Fatalf("重试后拿到 CLEAN：triage 退出 %d，期望 0\n%s", run.exit, run.output)
		}
		if n := triageMergeStateQueries(run); n != 2 {
			t.Fatalf("首次 UNKNOWN 后应重试一次再成功，实际查询 %d 次\n%s", n, run.output)
		}
		if len(triageMerges(run)) != 1 {
			t.Fatalf("重试拿到 CLEAN 后应 squash 合并：%v\n%s", run.ghCalls, run.output)
		}
		if len(run.emits) != 1 || run.emits[0].id != "triage-covered" {
			t.Fatalf("合并后应照旧 emit record(covered)，实际：%+v\n%s", run.emits, run.output)
		}
	})
	t.Run("conflicting", func(t *testing.T) {
		const conflictVerdict = `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修", "area": "playbook", "areas": "playbook", "scope": "single", "touchesShared": false}`
		run := runIssueFixTriage(t, map[string]string{
			"TRIAGE_VERDICT":  conflictVerdict,
			"GH_PR_CHECKS":    `[{"name":"pr-ready","state":"PENDING"}]`,
			"GH_CHECKS_EXIT":  "8",
			"GH_PR_STATE":     "OPEN",
			"GH_PR_MERGE_SEQ": "{\"mergeable\":\"UNKNOWN\",\"mergeStateStatus\":\"UNKNOWN\"}\n{\"mergeable\":\"CONFLICTING\",\"mergeStateStatus\":\"DIRTY\"}",
			"GH_PR_HEAD":      "issue-1213-r1",
		})
		if run.exit != 0 {
			t.Fatalf("重试后拿到 CONFLICTING：triage 退出 %d，期望 0\n%s", run.exit, run.output)
		}
		if n := triageMergeStateQueries(run); n != 2 {
			t.Fatalf("首次 UNKNOWN 后应重试一次再判冲突，实际查询 %d 次\n%s", n, run.output)
		}
		if len(triageMerges(run)) != 0 {
			t.Fatalf("冲突 PR 不能调 gh pr merge：%v\n%s", run.ghCalls, run.output)
		}
		if len(run.emits) != 1 || run.emits[0].target != "anotify-fix" || run.emits[0].id != "triage-conflict-fix" {
			t.Fatalf("重试后判冲突应重入 fix，实际：%+v\n%s", run.emits, run.output)
		}
	})
}

func TestIssueFixTriageCoveredConflictUnknownHeadIsRed(t *testing.T) {
	const conflictVerdict = `{"valid": true, "covered": true, "pr": "https://github.com/acme/repo/pull/1208", "reason": "已有 PR 在修", "area": "playbook", "areas": "playbook", "scope": "single", "touchesShared": false}`
	for _, tc := range []struct {
		name   string
		extras map[string]string
	}{
		{"empty", map[string]string{"GH_PR_HEAD": ""}},
		{"gh-failed", map[string]string{"GH_PR_HEAD_EXIT": "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extras := map[string]string{
				"TRIAGE_VERDICT":   conflictVerdict,
				"GH_PR_CHECKS":     `[{"name":"pr-ready","state":"PENDING"}]`,
				"GH_CHECKS_EXIT":   "8",
				"GH_PR_STATE":      "OPEN",
				"GH_PR_MERGE_JSON": `{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY"}`,
			}
			for k, v := range tc.extras {
				extras[k] = v
			}
			run := runIssueFixTriage(t, extras)
			if run.exit != 1 {
				t.Fatalf("冲突分支读不到 headRefName 时 triage 退出 %d，期望 1\n%s", run.exit, run.output)
			}
			if len(triageMerges(run)) != 0 {
				t.Fatalf("读不到 headRefName 时不能调 gh pr merge：%v\n%s", run.ghCalls, run.output)
			}
			if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "triage-failed" {
				t.Fatalf("读不到 headRefName 时应当只 emit record(triage-failed)，实际：%+v\n%s", run.emits, run.output)
			}
			findings, _ := run.emits[0].data["findings"].(string)
			if !strings.Contains(findings, "head 分支") {
				t.Fatalf("findings=%q 没说明读不到 head 分支\n%s", findings, run.output)
			}
		})
	}
}
