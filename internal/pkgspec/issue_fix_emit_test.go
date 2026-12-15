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
    if [ -n "${GH_RUN_ATTEMPT:-}" ]; then printf '%s\n' "$GH_RUN_ATTEMPT"; fi
    ;;
  'run list')
    printf '%s\n' "${GH_RUN_LIST:-[]}"
    ;;
  'run rerun')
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
	first := f.run(fixNoCommitParams(), map[string]string{"GH_PR_CHECKS": fixNoCommitRedChecks})
	if first.exit != 0 {
		t.Fatalf("门禁红的无提交分支退出 %d，期望 0\n%s", first.exit, first.output)
	}
	if strings.Count(first.ghCalls, "run rerun ") != 1 || !strings.Contains(first.ghCalls, "run rerun 49254631128 --repo acme/repo --failed") {
		t.Fatalf("门禁红必须对失败 run 重跑一次（--failed），实际 gh 调用：\n%s\n%s", first.ghCalls, first.output)
	}
	if strings.Contains(first.ghCalls, "issue comment ") {
		t.Fatalf("门禁红并已重跑时不该留 stuck 评论：\n%s", first.ghCalls)
	}
	if len(first.emits) != 1 {
		t.Fatalf("应只 emit 一条 record(covered)，实际 %d 条：%+v\n%s", len(first.emits), first.emits, first.output)
	}
	got := first.emits[0]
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
	if !strings.Contains(findings, "rerun-run-id=49254631128") || !strings.Contains(findings, "没有新提交") {
		t.Fatalf("findings 没落重跑 run-id 或原因：%q", findings)
	}

	params := fixNoCommitParams()
	params["findings"] = findings
	second := f.run(params, map[string]string{"GH_PR_CHECKS": fixNoCommitRedChecks})
	if second.exit != 0 {
		t.Fatalf("带已重跑 run-id 重投退出 %d，期望 0\n%s", second.exit, second.output)
	}
	if strings.Contains(second.ghCalls, "run rerun ") {
		t.Fatalf("findings 已记录同一 run-id 时必须去重，不许再次重跑：\n%s", second.ghCalls)
	}
	if len(second.emits) != 1 {
		t.Fatalf("已重跑过的红门禁应只 emit record(covered)，实际 %+v\n%s", second.emits, second.output)
	}
	if outcome, _ := second.emits[0].data["outcome"].(string); outcome != "covered" {
		t.Fatalf("已重跑过的红门禁 outcome=%q，期望 covered", outcome)
	}
	secondFindings, _ := second.emits[0].data["findings"].(string)
	if !strings.Contains(secondFindings, "rerun-run-id=49254631128") || !strings.Contains(secondFindings, "不重复重跑") {
		t.Fatalf("去重路径的 findings 没说明已重跑过：%q", secondFindings)
	}
}

func TestIssueFixNoCommitRedGateDedupByRunAttempt(t *testing.T) {
	f := newFixNoCommitFixture(t)
	run := f.run(fixNoCommitParams(), map[string]string{
		"GH_PR_CHECKS":   fixNoCommitRedChecks,
		"GH_RUN_ATTEMPT": "2",
	})
	if run.exit != 0 {
		t.Fatalf("run attempt=2 的无提交分支退出 %d，期望 0\n%s", run.exit, run.output)
	}
	if strings.Contains(run.ghCalls, "run rerun ") {
		t.Fatalf("run attempt 已大于 1 时说明重跑过，不许再重跑：\n%s", run.ghCalls)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" {
		t.Fatalf("应只 emit record(covered)，实际 %+v\n%s", run.emits, run.output)
	}
	if outcome, _ := run.emits[0].data["outcome"].(string); outcome != "covered" {
		t.Fatalf("attempt>1 的红门禁 outcome=%q，期望 covered", outcome)
	}
	if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "rerun-run-id=49254631128") {
		t.Fatalf("attempt 去重路径也必须落 run-id：%q", findings)
	}
}

func TestIssueFixNoCommitGreenGateRecordsStuckWithAccurateReason(t *testing.T) {
	f := newFixNoCommitFixture(t)
	green := `[{"name":"pr-ready","state":"SUCCESS","link":"https://github.com/acme/repo/actions/runs/49254631128/job/102"}]`
	run := f.run(fixNoCommitParams(), map[string]string{"GH_PR_CHECKS": green})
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
