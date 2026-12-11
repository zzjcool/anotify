package pkgspec

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

const prTriageAnodeStub = `#!/bin/sh
cmd=$1
target=$2
shift 2
if [ "$cmd" != emit ]; then
  echo "anode stub 只处理 emit（收到 $cmd）" >&2
  exit 2
fi
datafile=
inline=
id=
while [ $# -gt 0 ]; do
  case "$1" in
    --data-file) datafile=$2; shift 2 ;;
    --data) inline=$2; shift 2 ;;
    --id) id=$2; shift 2 ;;
    *) shift ;;
  esac
done
mkdir -p "$EMIT_DIR"
i=0
while [ -e "$EMIT_DIR/$i.target" ]; do
  i=$((i + 1))
done
printf '%s\n' "$target" > "$EMIT_DIR/$i.target"
if [ -n "$id" ]; then
  printf '%s\n' "$id" > "$EMIT_DIR/$i.id"
fi
if [ -n "$datafile" ]; then
  cp "$datafile" "$EMIT_DIR/$i.json"
elif [ -n "$inline" ]; then
  printf '%s' "$inline" > "$EMIT_DIR/$i.json"
fi
if [ -n "${ANODE_RECEIPT:-}" ]; then
  printf '%s\n' "$ANODE_RECEIPT"
fi
exit "${ANODE_EXIT:-0}"
`

const prTriageCurlStub = `#!/bin/sh
method=GET
url=
body=
fail=0
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method=$2; shift 2 ;;
    -H|-m|-o|-w) shift 2 ;;
    --data-binary) body=${2#@}; shift 2 ;;
    --data) body=$2; shift 2 ;;
    -f|--fail) fail=1; shift ;;
    -*f*) fail=1; shift ;;
    *) url=$1; shift ;;
  esac
done
printf '%s %s\n' "$method" "$url" >> "$CURL_LOG"
if [ -n "$body" ] && [ -f "$body" ]; then
  cp "$body" "$CURL_BODY"
fi
if [ -n "${CURL_EXIT:-}" ] && [ "${CURL_EXIT}" -ne 0 ]; then
  exit "${CURL_EXIT}"
fi
if [ "${CURL_HTTP_STATUS:-200}" -ge 400 ] && [ "$fail" -eq 1 ]; then
  exit 22
fi
exit 0
`

type prTriageEmit struct {
	target string
	id     string
	data   map[string]any
}

type prTriageRun struct {
	exit      int
	output    string
	emits     []prTriageEmit
	curlCalls []string
	curlBody  string
	artifacts string
}

func prTriageNotifyCapability(t *testing.T, name string) *artifact.Artifact {
	t.Helper()
	res := loadExample(t, "../../examples/playbooks/pr-triage-notify")
	for _, c := range res.Capabilities {
		if strings.HasSuffix(c.Metadata.Name, "-"+name) {
			return c
		}
	}
	t.Fatalf("渲染后找不到 %s 能力（有：%v）", name, capNames(res.Capabilities))
	return nil
}

func prTriageNotifyEmits(t *testing.T, dir string) []prTriageEmit {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("读 emit 记录: %v", err)
	}
	var idx []int
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".target")
		if name == e.Name() {
			continue
		}
		n, convErr := strconv.Atoi(name)
		if convErr != nil {
			t.Fatalf("emit 记录文件名 %q 不是序号: %v", e.Name(), convErr)
		}
		idx = append(idx, n)
	}
	sort.Ints(idx)
	out := make([]prTriageEmit, 0, len(idx))
	for _, n := range idx {
		raw, readErr := os.ReadFile(filepath.Join(dir, strconv.Itoa(n)+".json"))
		if readErr != nil {
			t.Fatalf("读 emit payload: %v", readErr)
		}
		var data map[string]any
		if jsonErr := json.Unmarshal(raw, &data); jsonErr != nil {
			t.Fatalf("emit payload 不是合法 JSON（%v）：%q", jsonErr, raw)
		}
		target, _ := os.ReadFile(filepath.Join(dir, strconv.Itoa(n)+".target"))
		id, _ := os.ReadFile(filepath.Join(dir, strconv.Itoa(n)+".id"))
		out = append(out, prTriageEmit{
			target: strings.TrimSpace(string(target)),
			id:     strings.TrimSpace(string(id)),
			data:   data,
		})
	}
	return out
}

func runPrTriageNotify(t *testing.T, name string, params map[string]string, extraEnv ...string) prTriageRun {
	t.Helper()
	for _, tool := range []string{"sh", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("没有 %s，无法实跑 pr-triage-notify 的脚本: %v", tool, err)
		}
	}
	target := prTriageNotifyCapability(t, name)
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("建 stub 目录: %v", err)
	}
	for _, stub := range []struct{ name, body string }{
		{"anode", prTriageAnodeStub},
		{"curl", prTriageCurlStub},
	} {
		if err := os.WriteFile(filepath.Join(bin, stub.name), []byte(stub.body), 0o755); err != nil {
			t.Fatalf("写 %s stub: %v", stub.name, err)
		}
	}
	script := filepath.Join(root, "run.sh")
	body := target.Spec.Run.Files[target.Spec.Run.Entrypoint]
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("写 run.sh: %v", err)
	}
	artifacts := filepath.Join(root, "artifacts")
	emitDir := filepath.Join(root, "emits")
	curlLog := filepath.Join(root, "curl.log")
	curlBody := filepath.Join(root, "curl.body")
	env := map[string]string{
		"PATH":                 bin + ":" + os.Getenv("PATH"),
		"HOME":                 root,
		"ANOTIFY_ARTIFACT_DIR": artifacts,
		"EMIT_DIR":             emitDir,
		"CURL_LOG":             curlLog,
		"CURL_BODY":            curlBody,
	}
	for _, key := range sortedKeys(target.Spec.Run.Env) {
		if value := target.Spec.Run.Env[key]; !value.IsValueFrom() {
			env[key] = value.Value
		}
	}
	for name, value := range params {
		env[protocol.ParamEnvName(name)] = value
	}
	for _, kv := range extraEnv {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("extraEnv %q 不是 KEY=VALUE", kv)
		}
		env[key] = value
	}
	shell := openShell(t)
	cmd := exec.Command(shell.path, script)
	cmd.Dir = root
	for _, key := range sortedKeys(env) {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	out, err := cmd.CombinedOutput()
	if marker := strictModeViolation(string(out)); marker != "" {
		t.Fatalf("%s 在 %s 下撞到 set -u 违规（命中 %q，exit=%v）：bash 只报错不退出，本地必须当场红（#1196）\n%s",
			target.Metadata.Name, shell.name, marker, err, out)
	}
	run := prTriageRun{output: string(out), artifacts: artifacts}
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("%s 起不来: %v", target.Metadata.Name, err)
		}
		run.exit = exitErr.ExitCode()
	}
	run.emits = prTriageNotifyEmits(t, emitDir)
	if raw, readErr := os.ReadFile(curlLog); readErr == nil {
		run.curlCalls = strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	}
	if raw, readErr := os.ReadFile(curlBody); readErr == nil {
		run.curlBody = string(raw)
	}
	return run
}

func prTriageOneEmit(t *testing.T, run prTriageRun, want string) prTriageEmit {
	t.Helper()
	if len(run.emits) != 1 {
		t.Fatalf("期望恰好一次 emit 到 %q，实际 %d 次：%+v\n%s", want, len(run.emits), run.emits, run.output)
	}
	if run.emits[0].target != want {
		t.Fatalf("emit 到 %q，期望 %q（payload=%v）\n%s", run.emits[0].target, want, run.emits[0].data, run.output)
	}
	return run.emits[0]
}

func prTriageArtifact(t *testing.T, run prTriageRun, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(run.artifacts, name))
	if err != nil {
		t.Fatalf("读 artifacts/%s: %v\n%s", name, err, run.output)
	}
	return raw
}

func assertJSONAssembledWithJQ(t *testing.T, res *RenderResult) int {
	t.Helper()
	builtWithJQ := 0
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			for i := 0; ; {
				at := strings.Index(line[i:], "--data")
				if at < 0 {
					break
				}
				i += at + len("--data")
				if i < len(line) && line[i] == '-' {
					continue
				}
				t.Fatalf("%s 用 --data 内联拼 JSON（#829：反斜杠序列仍是合法 JSON，但解码后值被悄悄改写，脚本还 exit 0）\n%s",
					c.Metadata.Name, line)
			}
		}
		if !strings.Contains(body, "jq -n") {
			continue
		}
		builtWithJQ++
		declared := false
		for _, cmd := range c.Spec.Requires.Commands {
			if cmd == "jq" {
				declared = true
			}
		}
		if !declared {
			t.Fatalf("%s 的脚本用 jq 编 JSON，但 requires.commands 没声明 jq：没有 jq 的节点会被当成可跑，"+
				"派过去才缺命令（#829）", c.Metadata.Name)
		}
	}
	return builtWithJQ
}

// TestExamplePlaybooksBuildJSONWithJQ 把 #829 的检查提到全部示例包：用户会照抄这些脚本，
// 手拼 --data 在值含反斜杠序列时是「合法 JSON 但值变了」，脚本还 exit 0。
func TestExamplePlaybooksBuildJSONWithJQ(t *testing.T) {
	dirs, err := filepath.Glob("../../examples/playbooks/*")
	if err != nil || len(dirs) == 0 {
		t.Fatalf("找不到示例包：%v", err)
	}
	builtWithJQ := 0
	for _, dir := range dirs {
		info, statErr := os.Stat(dir)
		if statErr != nil || !info.IsDir() {
			continue
		}
		builtWithJQ += assertJSONAssembledWithJQ(t, loadExample(t, dir))
	}
	if builtWithJQ == 0 {
		t.Fatal("示例包里没有任何能力用 jq 编 JSON：这条断言会空转")
	}
}

// TestPrTriageNotifyBuildsJSONWithJQ 钉住 #829 的现场：pr-triage-notify 的两条 emit
// 与告警正文都只能有一条装配路径（jq 编完落文件）。
func TestPrTriageNotifyBuildsJSONWithJQ(t *testing.T) {
	if assertJSONAssembledWithJQ(t, loadExample(t, "../../examples/playbooks/pr-triage-notify")) == 0 {
		t.Fatal("pr-triage-notify 里没有任何能力用 jq 编 JSON：这条断言会空转")
	}
}

// TestPrTriageNotifyEmitRoundTripsHostileValues 真跑 triage：repo/commit 带引号、反斜杠、
// 换行时，下游拿到的 payload 必须是合法 JSON 且逐字段与输入一致（#829 的现场）；
// 两条臂的 --id 也是 #669 的幂等键，漏写或写反会让重跑重复派发下游。
func TestPrTriageNotifyEmitRoundTripsHostileValues(t *testing.T) {
	const repo = "ac\"me\\corp/repo"
	const commit = "9f2c1ab\n\"oneline\\"
	for _, tc := range []struct {
		lines   string
		target  string
		id      string
		verdict string
	}{
		{"240", "anotify-page", "triage-page", "高危"},
		{"12", "anotify-audit", "triage-audit", "常规"},
	} {
		run := runPrTriageNotify(t, "triage", map[string]string{
			"repo": repo, "commit": commit, "changedLines": tc.lines,
		})
		if run.exit != 0 {
			t.Fatalf("lines=%s：triage 退出 %d\n%s", tc.lines, run.exit, run.output)
		}
		if !strings.Contains(run.output, tc.verdict) {
			t.Fatalf("lines=%s：triage 没走 %s 分支\n%s", tc.lines, tc.verdict, run.output)
		}
		emit := prTriageOneEmit(t, run, tc.target)
		if emit.id != tc.id {
			t.Fatalf("lines=%s：emit --id = %q，期望 %q（#669 的幂等键：漏写或写反会让重跑重复派发下游）",
				tc.lines, emit.id, tc.id)
		}
		data := emit.data
		if data["repo"] != repo {
			t.Fatalf("lines=%s：payload 的 repo = %q，期望 %q（往返不一致）", tc.lines, data["repo"], repo)
		}
		if data["commit"] != commit {
			t.Fatalf("lines=%s：payload 的 commit = %q，期望 %q（往返不一致）", tc.lines, data["commit"], commit)
		}
		lines, convErr := strconv.Atoi(tc.lines)
		if convErr != nil {
			t.Fatalf("夹具 %q 不是整数: %v", tc.lines, convErr)
		}
		if data["changedLines"] != float64(lines) {
			t.Fatalf("lines=%s：payload 的 changedLines = %v，期望 %d（--argjson 把它编成了字符串？）",
				tc.lines, data["changedLines"], lines)
		}
	}
}

// TestPrTriageNotifyTriageFailsLoudly：emit 失败与被剪枝都必须由脚本自己报错并 exit 1。
// emit 非零退出在 set -eu 下本来就会中断；真正静默的是 anode 正常退出、回执里带 pruned
// （#829 / #804 根因 2）。
func TestPrTriageNotifyTriageFailsLoudly(t *testing.T) {
	for _, tc := range []struct {
		why     string
		env     []string
		wantMsg string
	}{
		{"emit 非零退出", []string{"ANODE_EXIT=5"}, "emit anotify-page 失败"},
		{"emit 被剪枝", []string{`ANODE_RECEIPT={"taskId":null,"eventId":"evt_1","to":"anotify-page","pruned":{"reason":"param_missing"}}`}, "被剪枝"},
	} {
		run := runPrTriageNotify(t, "triage", map[string]string{
			"repo": "acme/repo", "commit": "9f2c1ab", "changedLines": "240",
		}, tc.env...)
		if run.exit != 1 {
			t.Fatalf("%s：triage 退出 %d，期望 1（脚本自己的失败分支，不是透传子进程退出码）\n%s",
				tc.why, run.exit, run.output)
		}
		if !strings.Contains(run.output, tc.wantMsg) {
			t.Fatalf("%s：triage 的报错里没有 %q，失败原因不可见\n%s", tc.why, tc.wantMsg, run.output)
		}
	}
}

// TestPrTriageNotifyPagePostsJSONAndEvidence 真跑 page：告警体走 --data-binary @alert.json
// （同一份文件进 artifacts 当证据），verdict.json 与 payload 同源同值（#829）。
func TestPrTriageNotifyPagePostsJSONAndEvidence(t *testing.T) {
	const repo = "ac\"me\\corp/repo"
	const commit = "9f2c1ab\n\"oneline\\"
	run := runPrTriageNotify(t, "page", map[string]string{
		"repo": repo, "commit": commit, "changedLines": "240",
	})
	if run.exit != 0 {
		t.Fatalf("page 退出 %d\n%s", run.exit, run.output)
	}
	if len(run.curlCalls) != 1 || run.curlCalls[0] != "POST https://alerts.example/hook" {
		t.Fatalf("page 的 curl 调用 = %v，期望恰好一次 POST 到告警端点\n%s", run.curlCalls, run.output)
	}
	if strings.TrimSpace(run.curlBody) == "" {
		t.Fatalf("page 没有把告警体落成文件再 --data-binary：curl 收到的是内联字符串\n%s", run.output)
	}
	var alert map[string]any
	if err := json.Unmarshal([]byte(run.curlBody), &alert); err != nil {
		t.Fatalf("告警体不是合法 JSON（%v）：%q", err, run.curlBody)
	}
	if string(prTriageArtifact(t, run, "alert.json")) != run.curlBody {
		t.Fatalf("artifacts/alert.json 与 curl 送出的正文不一致：导出的证据不是真实告警\n%s", run.output)
	}
	text, _ := alert["text"].(string)
	for _, want := range []string{"[anotify/staging]", repo, "240", commit} {
		if !strings.Contains(text, want) {
			t.Fatalf("告警正文 %q 里没有 %q（值被截断或转义坏了）", text, want)
		}
	}
	var verdict map[string]any
	if err := json.Unmarshal(prTriageArtifact(t, run, "verdict.json"), &verdict); err != nil {
		t.Fatalf("verdict.json 不是合法 JSON: %v", err)
	}
	if verdict["verdict"] != "page" || verdict["repo"] != repo || verdict["commit"] != commit {
		t.Fatalf("verdict.json 与输入不一致（%v）：repo/commit 往返断了", verdict)
	}
	if verdict["changedLines"] != float64(240) {
		t.Fatalf("verdict.json 的 changedLines = %v，期望 240（整数）", verdict["changedLines"])
	}
}

// TestPrTriageNotifyPageFailsWhenAlertRejected：告警被网关拒收时 page 自己报错并 exit 1，
// 且不落 verdict.json。旧版 curl -fsS + set -eu 对 HTTP 500 本来就是 exit 22、也不写
// verdict.json；这里钉的是「失败由脚本报出」和「失败不被记成成功」（#829）。
func TestPrTriageNotifyPageFailsWhenAlertRejected(t *testing.T) {
	run := runPrTriageNotify(t, "page", map[string]string{
		"repo": "acme/repo", "commit": "9f2c1ab", "changedLines": "240",
	}, "CURL_HTTP_STATUS=500")
	if run.exit != 1 {
		t.Fatalf("告警被拒（HTTP 500）时 page 退出 %d，期望 1（删掉 curl -f 会变成 0：stub 按真 curl 的行为模拟）\n%s",
			run.exit, run.output)
	}
	if !strings.Contains(run.output, "告警 POST 失败") {
		t.Fatalf("page 的报错里没有说明告警没送到\n%s", run.output)
	}
	if _, err := os.Stat(filepath.Join(run.artifacts, "verdict.json")); err == nil {
		t.Fatalf("告警没送到却落了 verdict.json：失败被当成成功\n%s", run.output)
	}
}
