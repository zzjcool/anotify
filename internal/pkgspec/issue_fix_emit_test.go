package pkgspec

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

// TestIssueFixEmitParamsAreDeclared 钉住「脚本 emit 的字段必须在该能力的 params.properties 里」：
// 漏声明一个，PrepareParams 会当未声明键剪掉，症状只是下游 prompt 少了那段约定。
func TestIssueFixEmitParamsAreDeclared(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix", nil)
	var mods struct {
		Modules []struct{ Area string } `json:"modules"`
	}
	raw, err := os.ReadFile("../../.anotify/modules.json")
	if err != nil {
		t.Fatalf("读模块清单: %v", err)
	}
	if err := json.Unmarshal(raw, &mods); err != nil {
		t.Fatalf("解析模块清单: %v", err)
	}
	var areas []string
	for _, m := range mods.Modules {
		areas = append(areas, m.Area)
	}
	if len(areas) == 0 {
		t.Fatal("模块清单里没有任何 area：这条守卫会空转")
	}
	declared := map[string]map[string]bool{}
	for _, c := range res.Capabilities {
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(c.Spec.Params, &schema); err != nil {
			t.Fatalf("%s 的 params 不是 JSON: %v", c.Metadata.Name, err)
		}
		keys := map[string]bool{}
		for k := range schema.Properties {
			keys[k] = true
		}
		declared[c.Metadata.Name] = keys
	}

	argName := regexp.MustCompile(`--arg ([a-zA-Z_][a-zA-Z0-9_]*) `)
	jsonKey := regexp.MustCompile(`"?([a-zA-Z_][a-zA-Z0-9_]*)"?:`)
	shellParam := regexp.MustCompile(`\$\{[^}]*\}`)
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		lines := strings.Split(body, "\n")
		for i, line := range lines {
			at := strings.Index(line, "anode emit")
			if at < 0 {
				continue
			}
			seg := line[at+len("anode emit"):]
			target := emitTarget(seg)
			if target == "" {
				continue
			}
			payload := seg
			if strings.Contains(seg, "--data-file") {
				payload = jqPayloadBefore(lines, i)
			}
			payload = shellParam.ReplaceAllString(payload, "\"\"")
			expanded := []string{target}
			if strings.Contains(target, "$area") {
				expanded = nil
				for _, a := range areas {
					expanded = append(expanded, strings.ReplaceAll(target, "$area", a))
				}
			}
			for _, tg := range expanded {
				keys, ok := declared[tg]
				if !ok {
					t.Fatalf("%s emit 到 %q，但包里没有这个能力", c.Metadata.Name, tg)
				}
				for _, re := range []*regexp.Regexp{argName, jsonKey} {
					for _, m := range re.FindAllStringSubmatch(payload, -1) {
						if !keys[m[1]] {
							t.Fatalf("%s emit %q 的字段 %q 没在该能力的 params.properties 里声明（会被当未声明的键剪掉）",
								c.Metadata.Name, tg, m[1])
						}
					}
				}
			}
		}
	}
}

// jq 命令可能用反斜杠续行，所以载荷不止 emit 行本身。
func jqPayloadBefore(lines []string, emit int) string {
	for i := emit - 1; i >= 0 && emit-i <= 8; i-- {
		if strings.Contains(lines[i], "jq -n") {
			return strings.Join(lines[i:emit+1], " ")
		}
	}
	return lines[emit]
}

const fixNoCommitGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'issue view')
    case "$*" in
      *"--json comments"*) printf '%s\n' '{"comments":[]}' ;;
      *) printf '%s\n' "${GH_ISSUE_STATE:-OPEN}" ;;
    esac
    ;;
  'pr checks')
    printf '%s\n' "${GH_PR_CHECKS:-[]}"
    [ "${GH_CHECKS_EXIT:-0}" -eq 0 ] || exit "${GH_CHECKS_EXIT}"
    ;;
  'run view')
    if [ "${GH_RUN_VIEW_EXIT:-0}" -ne 0 ]; then
      printf '%s\n' "${GH_RUN_VIEW_ERR:-run view failed}" >&2
      exit "${GH_RUN_VIEW_EXIT}"
    fi
    case "$*" in
      *"--json attempt"*) printf '%s\n' "${GH_RUN_ATTEMPT-1}" ;;
      *"--json status,conclusion"*)
        if [ "${GH_RUN_STATUS_EXIT:-0}" -ne 0 ]; then
          printf '%s\n' "${GH_RUN_VIEW_ERR:-run view failed}" >&2
          exit "${GH_RUN_STATUS_EXIT}"
        fi
        printf '%s\n' "${GH_RUN_RESULT:-in_progress}"
        ;;
    esac
    ;;
  'run list')
    printf '%s\n' "${GH_RUN_LIST:-[]}"
    ;;
  'run rerun')
    if [ -n "${GH_RERUN_FAIL_ID:-}" ] && [ "$3" = "$GH_RERUN_FAIL_ID" ]; then
      printf '%s\n' "${GH_RERUN_ERR:-rerun rejected}" >&2
      exit 1
    fi
    if [ "${GH_RERUN_EXIT:-0}" -ne 0 ]; then
      printf '%s\n' "${GH_RERUN_ERR:-rerun rejected}" >&2
      exit "${GH_RERUN_EXIT}"
    fi
    ;;
  'issue comment')
    ;;
esac
exit 0
`

const fixNoCommitPiStub = `#!/bin/sh
printf '{"ok":true,"reason":"no new commit"}\n' > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
exit 0
`

type fixNoCommitRun struct {
	exit    int
	output  string
	emits   []prTriageEmit
	ghCalls string
}

type fixNoCommitFixture struct {
	t         *testing.T
	shell     strictShell
	res       *RenderResult
	root      string
	repoDir   string
	originDir string
	bin       string
	branch    string
}

func newFixNoCommitFixture(t *testing.T) *fixNoCommitFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("没有 git：%v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("没有 jq：%v", err)
	}
	root := t.TempDir()
	f := &fixNoCommitFixture{
		t:         t,
		shell:     openShell(t),
		res:       loadExample(t, "../../examples/playbooks/issue-fix"),
		root:      root,
		repoDir:   filepath.Join(root, "repo"),
		originDir: filepath.Join(root, "origin.git"),
		bin:       filepath.Join(root, "bin"),
		branch:    "pi-subagent/issue-1228-playbook-r1",
	}
	for _, dir := range []string{f.repoDir, f.bin, filepath.Join(root, "tmp")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建 %s: %v", dir, err)
		}
	}
	for _, stub := range []struct{ name, body string }{
		{"gh", fixNoCommitGhStub},
		{"anode", triageAnodeStub},
		{"pi", fixNoCommitPiStub},
	} {
		if err := os.WriteFile(filepath.Join(f.bin, stub.name), []byte(stub.body), 0o755); err != nil {
			t.Fatalf("写 %s stub: %v", stub.name, err)
		}
	}
	gitRun := func(dir string, args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v 失败: %v\n%s", dir, args, err, out)
		}
	}
	for _, init := range [][]string{{"init", "-q", f.repoDir}, {"init", "-q", "--bare", f.originDir}} {
		cmd := exec.Command("git", init...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败: %v\n%s", init, err, out)
		}
	}
	gitRun(f.repoDir, "symbolic-ref", "HEAD", "refs/heads/main")
	gitRun(f.repoDir, "config", "user.email", "test@example.com")
	gitRun(f.repoDir, "config", "user.name", "test")
	modules := `{"modules":[{"area":"playbook","agents":"internal/pkgspec/AGENTS.md","verify":[]}],"commonGuards":[]}`
	if err := os.MkdirAll(filepath.Join(f.repoDir, ".anotify"), 0o755); err != nil {
		t.Fatalf("建 .anotify: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, ".anotify", "modules.json"), []byte(modules), 0o644); err != nil {
		t.Fatalf("写 modules.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("写 README: %v", err)
	}
	gitRun(f.repoDir, "add", "-A")
	gitRun(f.repoDir, "commit", "-q", "-m", "base")
	gitRun(f.repoDir, "remote", "add", "origin", f.originDir)
	gitRun(f.repoDir, "push", "-q", "-u", "origin", "main")
	gitRun(f.repoDir, "branch", f.branch)
	gitRun(f.repoDir, "push", "-q", "origin", f.branch)
	return f
}

func (f *fixNoCommitFixture) run(params map[string]string, extra map[string]string) fixNoCommitRun {
	f.t.Helper()
	capability := findCap(f.res.Capabilities, "anotify-fix")
	if capability == nil {
		f.t.Fatalf("渲染后找不到 anotify-fix（有：%v）", capNames(f.res.Capabilities))
	}
	runDir, err := os.MkdirTemp(f.root, "run-")
	if err != nil {
		f.t.Fatalf("建 run 目录: %v", err)
	}
	artDir := filepath.Join(runDir, "artifacts")
	emitDir := filepath.Join(runDir, "emit")
	ghLog := filepath.Join(runDir, "gh.log")
	for _, dir := range []string{artDir, emitDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			f.t.Fatalf("建 %s: %v", dir, err)
		}
	}
	script := filepath.Join(runDir, "run.sh")
	body := capability.Spec.Run.Files[capability.Spec.Run.Entrypoint]
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		f.t.Fatalf("写 run.sh: %v", err)
	}
	env := map[string]string{
		"PATH":                 f.bin + ":" + os.Getenv("PATH"),
		"HOME":                 f.root,
		"TMPDIR":               filepath.Join(f.root, "tmp"),
		"REPO_DIR":             f.repoDir,
		"BASE_BRANCH":          "main",
		"ANOTIFY_ARTIFACT_DIR": artDir,
		"EMIT_DIR":             emitDir,
		"GH_LOG":               ghLog,
		"AGENT_CMD":            "pi",
		"AGENT_ARGS":           "",
		"GH_PR_CHECKS":         `[]`,
	}
	for key, value := range params {
		env[protocol.ParamEnvName(key)] = value
	}
	for key, value := range extra {
		env[key] = value
	}
	cmd := exec.Command(f.shell.path, script)
	cmd.Dir = runDir
	for _, key := range sortedKeys(env) {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	out, runErr := runStrict(f.t, f.shell, capability.Metadata.Name, cmd)
	run := fixNoCommitRun{output: out, emits: prTriageNotifyEmits(f.t, emitDir)}
	if runErr != nil {
		exitErr, ok := runErr.(*exec.ExitError)
		if !ok {
			f.t.Fatalf("fix 起不来: %v", runErr)
		}
		run.exit = exitErr.ExitCode()
	}
	if raw, err := os.ReadFile(ghLog); err == nil {
		run.ghCalls = string(raw)
	}
	return run
}

func fixNoCommitParams() map[string]string {
	return map[string]string{
		"repo":          "acme/repo",
		"issue":         "1228",
		"round":         "1",
		"pr":            "https://github.com/acme/repo/pull/1231",
		"branch":        "pi-subagent/issue-1228-playbook-r1",
		"area":          "playbook",
		"areas":         "playbook",
		"touchesShared": "false",
	}
}

const fixNoCommitRedChecks = `[{"name":"quick（make ci）","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/101"},{"name":"pr-ready","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/102"}]`

func TestIssueFixNoCommitRedGateRerunsOnceAndRecordsCovered(t *testing.T) {
	f := newFixNoCommitFixture(t)
	run := f.run(fixNoCommitParams(), map[string]string{
		"GH_PR_CHECKS":   fixNoCommitRedChecks,
		"GH_CHECKS_EXIT": "1",
	})
	if run.exit != 0 {
		t.Fatalf("门禁红的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if strings.Count(run.ghCalls, "run rerun ") != 1 || !strings.Contains(run.ghCalls, "run rerun 49254631128 --repo acme/repo --failed") {
		t.Fatalf("门禁红必须对失败 run 重跑一次（--failed），实际 gh 调用：\n%s\n%s", run.ghCalls, run.output)
	}
	if strings.Contains(run.ghCalls, "issue comment ") {
		t.Fatalf("门禁红并已重跑时不该留 stuck 评论：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 {
		t.Fatalf("应只 emit 一条 record(covered)，实际 %d 条：%+v\n%s", len(run.emits), run.emits, run.output)
	}
	got := run.emits[0]
	if got.target != "anotify-record" || got.id != "fix-covered" {
		t.Fatalf("emit 目标/幂等 id 不对：target=%q id=%q", got.target, got.id)
	}
	if outcome, _ := got.data["outcome"].(string); outcome != "covered" {
		t.Fatalf("门禁红的无提交分支 outcome=%q，期望 covered", outcome)
	}
	if pr, _ := got.data["pr"].(string); pr != "https://github.com/acme/repo/pull/1231" {
		t.Fatalf("record(covered) 没带上 PR：%q", pr)
	}
	findings, _ := got.data["findings"].(string)
	if !strings.Contains(findings, "已重跑 run 49254631128 --failed") || !strings.Contains(findings, "没有新提交") {
		t.Fatalf("findings 没落重跑 run 或原因：%q", findings)
	}
}

func TestIssueFixNoCommitRedGateAttemptInProgressDoesNotRerunAgain(t *testing.T) {
	f := newFixNoCommitFixture(t)
	run := f.run(fixNoCommitParams(), map[string]string{
		"GH_PR_CHECKS":   fixNoCommitRedChecks,
		"GH_CHECKS_EXIT": "1",
		"GH_RUN_ATTEMPT": "2",
		"GH_RUN_RESULT":  "in_progress",
	})
	if run.exit != 0 {
		t.Fatalf("run attempt=2 无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if strings.Contains(run.ghCalls, "run rerun ") {
		t.Fatalf("run attempt 已大于 1 时说明重跑过，不许再重跑：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "fix-covered" {
		t.Fatalf("应只 emit record(covered)，实际 %+v\n%s", run.emits, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "covered" {
		t.Fatalf("attempt>1 仍在跑的红门禁 outcome=%q，期望 covered", outcome)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "49254631128") || !strings.Contains(findings, "已重跑过一次") || !strings.Contains(findings, "不重复重跑") {
		t.Fatalf("attempt 去重路径 findings 没说明已重跑过：%q", findings)
	}
}

func TestIssueFixNoCommitRedGateAttemptFailedAgainRecordsStuck(t *testing.T) {
	f := newFixNoCommitFixture(t)
	run := f.run(fixNoCommitParams(), map[string]string{
		"GH_PR_CHECKS":   fixNoCommitRedChecks,
		"GH_CHECKS_EXIT": "1",
		"GH_RUN_ATTEMPT": "2",
		"GH_RUN_RESULT":  "completed failure",
	})
	if run.exit != 0 {
		t.Fatalf("run attempt=2 已再次失败的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if strings.Contains(run.ghCalls, "run rerun ") {
		t.Fatalf("attempt=2 已再次失败时不许再重跑：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "fix-stuck" {
		t.Fatalf("应 emit record(stuck)，实际 %+v\n%s", run.emits, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "stuck" {
		t.Fatalf("attempt>1 再次失败 outcome=%q，期望 stuck", outcome)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "已重跑过一次") || !strings.Contains(findings, "再次失败") || !strings.Contains(findings, "需人接手") {
		t.Fatalf("stuck 文案没说明重跑后再次失败：%q", findings)
	}
	if !strings.Contains(run.ghCalls, "issue comment 1228") {
		t.Fatalf("stuck 时应在 issue 留评论：\n%s", run.ghCalls)
	}
}

func TestIssueFixNoCommitRedGateRerunFailureRecordsStuck(t *testing.T) {
	f := newFixNoCommitFixture(t)
	run := f.run(fixNoCommitParams(), map[string]string{
		"GH_PR_CHECKS":   fixNoCommitRedChecks,
		"GH_CHECKS_EXIT": "1",
		"GH_RERUN_EXIT":  "1",
		"GH_RERUN_ERR":   "HTTP 500 rerun rejected",
	})
	if run.exit != 0 {
		t.Fatalf("gh run rerun 失败的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "fix-stuck" {
		t.Fatalf("gh run rerun 失败应 emit record(stuck)，实际 %+v\n%s", run.emits, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "stuck" {
		t.Fatalf("gh run rerun 失败 outcome=%q，期望 stuck", outcome)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "gh run rerun 49254631128 --failed 失败") || !strings.Contains(findings, "HTTP 500 rerun rejected") {
		t.Fatalf("stuck 文案没带上 rerun 失败原因：%q", findings)
	}
	if !strings.Contains(run.ghCalls, "issue comment 1228") {
		t.Fatalf("stuck 时应在 issue 留评论：\n%s", run.ghCalls)
	}
}

func TestIssueFixNoCommitRedGateMultipleRunsMixedResultRecordsStuck(t *testing.T) {
	checks := `[{"name":"quick","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/49254631128/job/1"},{"name":"e2e","state":"FAILURE","link":"https://github.com/acme/repo/actions/runs/777000111/job/2"}]`
	f := newFixNoCommitFixture(t)
	run := f.run(fixNoCommitParams(), map[string]string{
		"GH_PR_CHECKS":     checks,
		"GH_CHECKS_EXIT":   "1",
		"GH_RERUN_FAIL_ID": "777000111",
		"GH_RERUN_ERR":     "second rerun rejected",
	})
	if run.exit != 0 {
		t.Fatalf("多个 run 混合结果的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if !strings.Contains(run.ghCalls, "run rerun 49254631128 --repo acme/repo --failed") || !strings.Contains(run.ghCalls, "run rerun 777000111 --repo acme/repo --failed") {
		t.Fatalf("两个失败 run 都应尝试重跑一次：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "fix-stuck" {
		t.Fatalf("混合结果里有 rerun 失败时必须 emit record(stuck)，不能吞掉 stuck：%+v\n%s", run.emits, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "stuck" {
		t.Fatalf("混合结果 outcome=%q，期望 stuck", outcome)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "777000111") || !strings.Contains(findings, "second rerun rejected") || strings.Contains(findings, "已重跑 run 49254631128") {
		t.Fatalf("混合结果 stuck 文案不对（应清掉 covered 并保留 rerun 失败）：%q", findings)
	}
	if !strings.Contains(run.ghCalls, "issue comment 1228") {
		t.Fatalf("stuck 时应在 issue 留评论：\n%s", run.ghCalls)
	}
}

func TestIssueFixNoCommitChecksUnavailableRecordsStuck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks string
		exit   string
	}{
		{"gh failed", `{"message":"boom"}`, "1"},
		{"non-array", `{"message":"boom"}`, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixNoCommitFixture(t)
			run := f.run(fixNoCommitParams(), map[string]string{
				"GH_PR_CHECKS":   tc.checks,
				"GH_CHECKS_EXIT": tc.exit,
			})
			if run.exit != 0 {
				t.Fatalf("读不到门禁的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
			}
			if strings.Contains(run.ghCalls, "run rerun ") || strings.Contains(run.ghCalls, "run list ") {
				t.Fatalf("读不到门禁时不许猜 run 去重跑：\n%s", run.ghCalls)
			}
			if len(run.emits) != 1 || run.emits[0].id != "fix-stuck" {
				t.Fatalf("应 emit record(stuck)，实际 %+v\n%s", run.emits, run.output)
			}
			if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "stuck" {
				t.Fatalf("读不到门禁 outcome=%q，期望 stuck", outcome)
			}
			if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "读不到 PR #1231 的门禁状态") {
				t.Fatalf("stuck 文案没说明门禁读不到：%q", findings)
			}
		})
	}
}

func TestIssueFixNoCommitWithoutPRRecordsStuck(t *testing.T) {
	f := newFixNoCommitFixture(t)
	params := fixNoCommitParams()
	delete(params, "pr")
	run := f.run(params, nil)
	if run.exit != 0 {
		t.Fatalf("没有 PR 号的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if strings.Contains(run.ghCalls, "pr checks ") || strings.Contains(run.ghCalls, "run rerun ") {
		t.Fatalf("没有 PR 号时不该去查门禁或重跑：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 || run.emits[0].id != "fix-stuck" {
		t.Fatalf("应 emit record(stuck)，实际 %+v\n%s", run.emits, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "stuck" {
		t.Fatalf("没有 PR 号 outcome=%q，期望 stuck", outcome)
	}
	if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "没有 PR 号") {
		t.Fatalf("stuck 文案没说明缺 PR 号：%q", findings)
	}
}

func TestIssueFixNoCommitRedGateRunListFallback(t *testing.T) {
	checks := `[{"name":"quick","state":"FAILURE","link":"https://github.com/acme/repo/pull/1231/checks"}]`
	f := newFixNoCommitFixture(t)
	run := f.run(fixNoCommitParams(), map[string]string{
		"GH_PR_CHECKS":   checks,
		"GH_CHECKS_EXIT": "1",
		"GH_RUN_LIST":    `[{"databaseId":49300000001}]`,
	})
	if run.exit != 0 {
		t.Fatalf("链接无 run-id 回退 gh run list 的分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if !strings.Contains(run.ghCalls, "run list --branch pi-subagent/issue-1228-playbook-r1 --repo acme/repo") {
		t.Fatalf("失败项里没有 Actions run-id 时应回退 gh run list：\n%s", run.ghCalls)
	}
	if !strings.Contains(run.ghCalls, "run rerun 49300000001 --repo acme/repo --failed") {
		t.Fatalf("gh run list 找到的 run 应被重跑一次：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 || run.emits[0].id != "fix-covered" {
		t.Fatalf("回退找到 run 并重跑后应 emit record(covered)，实际 %+v\n%s", run.emits, run.output)
	}
	if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "49300000001") {
		t.Fatalf("findings 没记下回退找到的 run-id：%q", findings)
	}
}

func TestIssueFixNoCommitRedGateRunViewUntrustedRecordsStuck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra map[string]string
		want  string
	}{
		{"query failed", map[string]string{"GH_RUN_VIEW_EXIT": "1"}, "读不到 run 49254631128 的重跑次数"},
		{"non numeric", map[string]string{"GH_RUN_ATTEMPT": "abc"}, "不是数字"},
		{"empty attempt", map[string]string{"GH_RUN_ATTEMPT": ""}, "不是数字"},
		{"status query failed", map[string]string{"GH_RUN_ATTEMPT": "2", "GH_RUN_STATUS_EXIT": "1"}, "读不到 run 49254631128 的重跑结果"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixNoCommitFixture(t)
			extra := map[string]string{
				"GH_PR_CHECKS":   fixNoCommitRedChecks,
				"GH_CHECKS_EXIT": "1",
			}
			for k, v := range tc.extra {
				extra[k] = v
			}
			run := f.run(fixNoCommitParams(), extra)
			if run.exit != 0 {
				t.Fatalf("gh run view 结果不可信的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
			}
			if strings.Contains(run.ghCalls, "run rerun ") {
				t.Fatalf("读不到 run 状态时不许猜 attempt=1 去重跑：\n%s", run.ghCalls)
			}
			if len(run.emits) != 1 || run.emits[0].id != "fix-stuck" {
				t.Fatalf("应 emit record(stuck)，实际 %+v\n%s", run.emits, run.output)
			}
			if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "stuck" {
				t.Fatalf("run view 结果不可信 outcome=%q，期望 stuck", outcome)
			}
			if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, tc.want) {
				t.Fatalf("stuck 文案缺 %q：%q", tc.want, findings)
			}
		})
	}
}

func TestIssueFixNoCommitCancelledCheckIsRedAndReruns(t *testing.T) {
	checks := `[{"name":"pr-ready","state":"CANCELLED","link":"https://github.com/acme/repo/actions/runs/49254631128/job/1"}]`
	f := newFixNoCommitFixture(t)
	run := f.run(fixNoCommitParams(), map[string]string{
		"GH_PR_CHECKS":   checks,
		"GH_CHECKS_EXIT": "1",
	})
	if run.exit != 0 {
		t.Fatalf("CANCELLED 门禁红的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if !strings.Contains(run.ghCalls, "run rerun 49254631128 --repo acme/repo --failed") {
		t.Fatalf("CANCELLED 的门禁红也要重跑失败 run：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 || run.emits[0].id != "fix-covered" {
		t.Fatalf("CANCELLED 门禁红应 emit record(covered)，实际 %+v\n%s", run.emits, run.output)
	}
	if findings, _ := run.emits[0].data["findings"].(string); strings.Contains(findings, "门禁没有失败项") || !strings.Contains(findings, "pr-ready") {
		t.Fatalf("CANCELLED 被误判成门禁没有失败项：%q", findings)
	}
}

func TestIssueFixPromptIncludesUpstreamFindings(t *testing.T) {
	f := newIssueFlow(t)
	const upstream = "重投时发现覆盖 PR 的合并门禁已红：pr-ready；失败日志尾部：--- FAIL: TestDeleteExpiredEventsSteadyStateCost"
	run := f.run("anotify-fix", map[string]string{
		"repo":     "acme/repo",
		"issue":    "1228",
		"round":    "1",
		"branch":   "main",
		"findings": upstream,
	}, map[string]string{
		"PI_MODE":    "fix",
		"FIX_BRANCH": "main",
	})
	if run.exit != 0 {
		t.Fatalf("fix 带 findings 运行退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if !strings.Contains(run.prompt, "上游 findings") || !strings.Contains(run.prompt, upstream) {
		t.Fatalf("fix 的 prompt 没带上上游 findings 失败明细：\n%s", run.prompt)
	}
}

func TestIssueFixNoCommitGreenGateRecordsStuckWithAccurateReason(t *testing.T) {
	f := newFixNoCommitFixture(t)
	green := `[{"name":"pr-ready","state":"SUCCESS","link":"https://github.com/acme/repo/actions/runs/49254631128/job/102"}]`
	params := fixNoCommitParams()
	params["scope"] = "fix-stuck-scope"
	params["touchesShared"] = "true"
	run := f.run(params, map[string]string{"GH_PR_CHECKS": green})
	if run.exit != 0 {
		t.Fatalf("门禁绿的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if strings.Contains(run.ghCalls, "run rerun ") {
		t.Fatalf("门禁不是红的就不该重跑 CI：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "fix-stuck" {
		t.Fatalf("门禁绿的无提交应 emit record(stuck)，实际 %+v\n%s", run.emits, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "stuck" {
		t.Fatalf("门禁绿的无提交 outcome=%q，期望 stuck", outcome)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "没有新提交") || !strings.Contains(findings, "门禁没有失败项") {
		t.Fatalf("stuck 文案没说明无提交且门禁非红：%q", findings)
	}
	if strings.Contains(findings, "review 的意见还没有被处理") {
		t.Fatalf("stuck 文案仍是旧的误判原因：%q", findings)
	}
	if !strings.Contains(run.ghCalls, "issue comment 1228") {
		t.Fatalf("stuck 时应在 issue 留评论：\n%s", run.ghCalls)
	}
	data := run.emits[0].data
	if got, _ := data["round"].(float64); got != 2 {
		t.Fatalf("fix-stuck round=%v，期望消耗一轮为 2", data["round"])
	}
	if got, _ := data["pr"].(string); got != "https://github.com/acme/repo/pull/1231" {
		t.Fatalf("fix-stuck pr=%q", data["pr"])
	}
	if got, _ := data["area"].(string); got != "playbook" {
		t.Fatalf("fix-stuck area=%q，期望 playbook", data["area"])
	}
	if got, _ := data["areas"].(string); got != "playbook" {
		t.Fatalf("fix-stuck areas=%q，期望 playbook", data["areas"])
	}
	if got, _ := data["scope"].(string); got != "fix-stuck-scope" {
		t.Fatalf("fix-stuck scope=%q，期望 fix-stuck-scope", data["scope"])
	}
	if got, _ := data["touchesShared"].(bool); !got {
		t.Fatalf("fix-stuck touchesShared=%v，期望 true", data["touchesShared"])
	}
}

func emitTarget(seg string) string {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return ""
	}
	quote := seg[0]
	if quote != '\'' && quote != '"' {
		return ""
	}
	// emit_event 包装函数的第一个参数是变量（$_target），它的字段由调用点各自声明。
	if strings.HasPrefix(seg[1:], "$") {
		return ""
	}
	rest := seg[1:]
	end := strings.IndexByte(rest, quote)
	if end < 0 {
		return ""
	}
	return rest[:end]
}
