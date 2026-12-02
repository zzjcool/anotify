package playbook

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
while [ $# -gt 0 ]; do
  case "$1" in
    --data-file) datafile=$2; shift 2 ;;
    --data) inline=$2; shift 2 ;;
    --id) shift 2 ;;
    *) shift ;;
  esac
done
mkdir -p "$EMIT_DIR"
i=0
while [ -e "$EMIT_DIR/$i.target" ]; do
  i=$((i + 1))
done
printf '%s\n' "$target" > "$EMIT_DIR/$i.target"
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
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method=$2; shift 2 ;;
    -H|-m|-o|-w) shift 2 ;;
    --data-binary) body=${2#@}; shift 2 ;;
    --data) body=$2; shift 2 ;;
    *) url=$1; shift ;;
  esac
done
printf '%s %s\n' "$method" "$url" >> "$CURL_LOG"
if [ -n "$body" ] && [ -f "$body" ]; then
  cp "$body" "$CURL_BODY"
fi
exit "${CURL_EXIT:-0}"
`

type prTriageEmit struct {
	target string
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
		out = append(out, prTriageEmit{target: strings.TrimSpace(string(target)), data: data})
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
	cmd := exec.Command("sh", script)
	cmd.Dir = root
	for _, key := range sortedKeys(env) {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	out, err := cmd.CombinedOutput()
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

func prTriageOneEmit(t *testing.T, run prTriageRun, want string) map[string]any {
	t.Helper()
	if len(run.emits) != 1 {
		t.Fatalf("期望恰好一次 emit 到 %q，实际 %d 次：%+v\n%s", want, len(run.emits), run.emits, run.output)
	}
	if run.emits[0].target != want {
		t.Fatalf("emit 到 %q，期望 %q（payload=%v）\n%s", run.emits[0].target, want, run.emits[0].data, run.output)
	}
	return run.emits[0].data
}

func prTriageArtifact(t *testing.T, run prTriageRun, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(run.artifacts, name))
	if err != nil {
		t.Fatalf("读 artifacts/%s: %v\n%s", name, err, run.output)
	}
	return raw
}

// TestPrTriageNotifyBuildsJSONWithJQ 钉住 #829 的形状：pr-triage-notify 的 payload 与
// 告警正文只有一条装配路径 —— jq 编完落文件；一旦改回 --data 内联，值里的引号/换行
// 就会让 route.emitData 把它归一成 {}，脚本却仍 exit 0。
func TestPrTriageNotifyBuildsJSONWithJQ(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/pr-triage-notify")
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
				t.Fatalf("%s 用 --data 内联拼 JSON（#829：值里有引号/换行就产出坏对象，脚本仍 exit 0）\n%s",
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
	if builtWithJQ == 0 {
		t.Fatal("pr-triage-notify 里没有任何能力用 jq 编 JSON：这条断言会空转")
	}
}

// TestPrTriageNotifyEmitRoundTripsHostileValues 真跑 triage：repo/commit 带引号、反斜杠、
// 换行时，下游拿到的 payload 必须是合法 JSON 且逐字段与输入一致（#829 的现场）。
func TestPrTriageNotifyEmitRoundTripsHostileValues(t *testing.T) {
	const repo = "ac\"me\\corp/repo"
	const commit = "9f2c1ab\n\"oneline\\"
	for _, tc := range []struct {
		lines   string
		target  string
		verdict string
	}{
		{"240", "anotify-page", "高危"},
		{"12", "anotify-audit", "常规"},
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
		data := prTriageOneEmit(t, run, tc.target)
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

// TestPrTriageNotifyTriageFailsLoudly：emit 失败与被剪枝都必须让 triage 非零收场 ——
// 静默 exit 0 会让整条链停在「上游说派出去了、下游什么也没收到」（#829 / #804 根因 2）。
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
		if run.exit == 0 {
			t.Fatalf("%s：triage 仍然 exit 0，下游没收到事件却当成功\n%s", tc.why, run.output)
		}
		if !strings.Contains(run.output, tc.wantMsg) {
			t.Fatalf("%s：triage 的报错里没有 %q，失败原因不可见\n%s", tc.why, tc.wantMsg, run.output)
		}
	}
}

// TestPrTriageNotifyPagePostsJSONAndEvidence 真跑 page：告警体走 --data-binary @file，
// 正文是 jq 编的合法 JSON，verdict.json 与 payload 同源同值（#829）。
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

// TestPrTriageNotifyPageFailsWhenAlertRejected：告警被网关拒收时 page 必须非零收场，
// 而不是「curl 之外没有本地信号」地留一份 verdict.json 当成功（#829）。
func TestPrTriageNotifyPageFailsWhenAlertRejected(t *testing.T) {
	run := runPrTriageNotify(t, "page", map[string]string{
		"repo": "acme/repo", "commit": "9f2c1ab", "changedLines": "240",
	}, "CURL_EXIT=22")
	if run.exit == 0 {
		t.Fatalf("curl 被拒（HTTP 4xx/5xx）时 page 仍 exit 0：告警没送到却当成功\n%s", run.output)
	}
	if !strings.Contains(run.output, "告警 POST 失败") {
		t.Fatalf("page 的报错里没有说明告警没送到\n%s", run.output)
	}
}
