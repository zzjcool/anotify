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
	"github.com/zzjcool/anotify/internal/schema"
)

var machinePathPrefixes = []string{"/home/", "/Users/", "/root/"}

func machinePathIn(s string) string {
	for _, prefix := range machinePathPrefixes {
		if strings.HasPrefix(s, prefix) {
			return prefix
		}
	}
	return ""
}

// 例包必须真的可渲染：库里的示例被人 copy 出去当模板用，它红比它"看起来对"重要。
func TestExamplePackagesRender(t *testing.T) {
	dirs, err := filepath.Glob("../../examples/playbooks/*")
	if err != nil || len(dirs) == 0 {
		t.Fatalf("找不到示例包：%v", err)
	}
	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		res := loadExample(t, dir)
		for _, c := range res.Capabilities {
			if strings.TrimSpace(c.Spec.Run.Entrypoint) == "" {
				t.Fatalf("%s/%s 没有 entrypoint", dir, c.Metadata.Name)
			}
			body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
			if !strings.HasPrefix(body, "#!") {
				t.Fatalf("%s/%s 的 %s 不以 #! 开头", dir, c.Metadata.Name, c.Spec.Run.Entrypoint)
			}
			if strings.Contains(body, "`") {
				t.Fatalf("%s/%s 的脚本里有反引号：prompt 是双引号字符串，反引号会被 shell 当命令替换执行"+
					"（实测 `Fixes #12` 直接报 command not found，整跳 0.0min 失败）", dir, c.Metadata.Name)
			}
			for key, value := range c.Spec.Run.Env {
				if value.IsValueFrom() {
					continue
				}
				if prefix := machinePathIn(value.Value); prefix != "" {
					t.Fatalf("%s/%s 把机器路径 %q 写进了 run.env.%s 的字面值（命中前缀 %q）："+
						"这个包装一次就对所有节点生效，机器路径必须写成 valueFrom 引用节点变量",
						dir, c.Metadata.Name, value.Value, key, prefix)
				}
			}
			if prefix := machinePathIn(c.Spec.Run.WorkDir); prefix != "" {
				t.Fatalf("%s/%s 把机器路径 %q 写成了 run.workDir 字面量（命中前缀 %q）："+
					"workDir 要用 $(vars.X) 引用节点变量", dir, c.Metadata.Name, c.Spec.Run.WorkDir, prefix)
			}
			if err := artifact.Validate(c); err != nil {
				t.Fatalf("%s/%s 过不了 artifact 校验（渲染出来的产物用户装不上）：%v",
					dir, c.Metadata.Name, err)
			}
			for _, key := range []string{"REPO_DIR", "AGENT_CMD", "AGENT_ARGS", "BASE_BRANCH"} {
				if !strings.Contains(body, "${"+key) {
					continue
				}
				if strings.TrimSpace(c.Spec.Run.Env[key].Value) == "" && c.Spec.Run.Env[key].FieldPath == "" {
					t.Fatalf("%s/%s 的脚本用了 ${%s}，但 run.env 没声明它（脚本会立刻退出）", dir, c.Metadata.Name, key)
				}
			}
			for _, ln := range strings.Split(body, "\n") {
				freeText := []string{"${findings", "${reason", "${note", "${title", "${review_notes", "${line"}
				if strings.Contains(ln, "json_str") {
					continue
				}
				hit := false
				for _, v := range freeText {
					if strings.Contains(ln, v) {
						hit = true
					}
				}
				if strings.Contains(ln, "anode emit") && hit {
					t.Fatalf("%s/%s 把自由文本拼进了 emit 的 JSON（引号/换行会打爆 JSON）：请通过 issue 评论或文件传递", dir, c.Metadata.Name)
				}
				if strings.TrimSpace(ln) == "env:" {
					t.Fatalf("%s/%s 的脚本里出现了被吞掉的 YAML 键 %q：run.env 缩进错了，整块会变成脚本文本", dir, c.Metadata.Name, "env:")
				}
			}
		}
	}
}

func TestIssueFixAgentArgsDisableExtensionDiscovery(t *testing.T) {
	dir := "../../examples/playbooks/issue-fix"
	files := map[string]string{}
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		switch filepath.Ext(p) {
		case ".yaml", ".json", ".md":
		default:
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(dir, p)
		files[rel] = string(b)
		return nil
	})
	pkg, err := Parse(files)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	res, err := Render(pkg, map[string]any{"project": "anotify", "repo": "zzjcool/anotify"})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got, _ := res.Values["agentArgs"].(string); !strings.Contains(got, "--no-extensions") {
		t.Fatalf("values.agentArgs 默认值是 %q，没关扩展发现：链上 agent 会继承用户装的全局扩展，"+
			"一次 newSession 就能把整跳拖成 script_failed（#752 / #597）", got)
	}
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, "${AGENT_ARGS") {
			continue
		}
		if v := c.Spec.Run.Env["AGENT_ARGS"].Value; !strings.Contains(v, "--no-extensions") {
			t.Fatalf("%s 的 run.env.AGENT_ARGS 是 %q，没关扩展发现（#752）", c.Metadata.Name, v)
		}
		if !strings.Contains(body, "${AGENT_ARGS:--p --no-extensions --mode json}") {
			t.Fatalf("%s 的脚本兜底值没关扩展发现：AGENT_ARGS 缺省时 agent 仍会加载全局扩展（#752）", c.Metadata.Name)
		}
	}
}

func TestRecordPinsReviewMarkerOnPullRequest(t *testing.T) {
	dir := "../../examples/playbooks/issue-fix"
	raw, err := os.ReadFile(filepath.Join(dir, "values.demo.json"))
	if err != nil {
		t.Fatalf("读 values.demo.json: %v", err)
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		t.Fatalf("values.demo.json: %v", err)
	}
	files := map[string]string{}
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		switch filepath.Ext(p) {
		case ".yaml", ".json", ".md":
		default:
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(dir, p)
		files[rel] = string(b)
		return nil
	})
	pkg, err := Parse(files)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	res, err := Render(pkg, values)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var script string
	for _, c := range res.Capabilities {
		if strings.HasSuffix(c.Metadata.Name, "-record") {
			script = c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		}
	}
	if script == "" {
		t.Fatal("渲染后找不到 record 能力")
	}
	for _, want := range []string{"anotify:review-approved", "anotify:review-rejected", "gh pr comment"} {
		if !strings.Contains(script, want) {
			t.Fatalf("record 渲染后必须含 %q（合并闸靠它判断 review 结论）：\n%s", want, script)
		}
	}
}

// #772 review：只改脚本兜底等于没改 —— install 先按 schema default 落成 values.agentArgs，
// 再内插进 run.env.AGENT_ARGS，兜底走不到。这里只给必填的 project/repo 渲染，复现装包路径。
func TestIssueFixAgentArgsDefaultStreamsJSON(t *testing.T) {
	const dir = "../../examples/playbooks/issue-fix"
	files := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return nil
		}
		switch filepath.Ext(p) {
		case ".yaml", ".json", ".md":
		default:
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(dir, p)
		files[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("读 %s: %v", dir, err)
	}
	pkg, err := Parse(files)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	res, err := Render(pkg, map[string]any{"project": "demo", "repo": "zzjcool/anotify"})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	const want = "-p --no-extensions --mode json"
	if got, _ := res.Values["agentArgs"].(string); got != want {
		t.Fatalf("values.agentArgs 的有效默认值 = %q，期望 %q：schema default 会内插进 "+
			"run.env.AGENT_ARGS，脚本里的 ${AGENT_ARGS:-…} 兜底永远走不到（#772）", got, want)
	}
	if len(res.Capabilities) == 0 {
		t.Fatal("渲染后没有能力")
	}
	for _, c := range res.Capabilities {
		env, ok := c.Spec.Run.Env["AGENT_ARGS"]
		if !ok {
			continue // record 不跑 agent
		}
		if env.Value != want {
			t.Fatalf("%s 的 run.env.AGENT_ARGS = %q，与 schema 默认值 %q 不一致",
				c.Metadata.Name, env.Value, want)
		}
		if body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]; !strings.Contains(body, "agent_args=${AGENT_ARGS:-"+want+"}") {
			t.Fatalf("%s 的脚本兜底与 schema 默认值 %q 不一致：直接跑脚本的人会拿到另一个参数",
				c.Metadata.Name, want)
		}
	}
}

func loadExample(t *testing.T, dir string) *RenderResult {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "values.demo.json"))
	if err != nil {
		t.Fatalf("%s 缺少 values.demo.json（示例必须能一键渲染）: %v", dir, err)
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		t.Fatalf("%s/values.demo.json: %v", dir, err)
	}
	files := map[string]string{}
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		switch filepath.Ext(p) {
		case ".yaml", ".json", ".md":
		default:
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(dir, p)
		files[rel] = string(b)
		return nil
	})
	pkg, err := Parse(files)
	if err != nil {
		t.Fatalf("%s Parse: %v", dir, err)
	}
	res, err := Render(pkg, values)
	if err != nil {
		t.Fatalf("%s Render: %v", dir, err)
	}
	return res
}

func recordCapability(t *testing.T, res *RenderResult) *artifact.Artifact {
	t.Helper()
	for _, c := range res.Capabilities {
		if strings.HasSuffix(c.Metadata.Name, "-record") {
			return c
		}
	}
	t.Fatal("渲染后找不到 record 能力")
	return nil
}

const ghStub = `#!/bin/sh
eval "body=\${$#}"
printf '%s %s|%s\n' "$1" "$2" "$body" >> "$GH_LOG"
if [ "$1 $2" = "issue view" ]; then
  if [ -n "${GH_VIEW_FAIL:-}" ]; then
    echo "gh: getting issue failed" >&2
    exit 1
  fi
  if [ -n "${GH_VIEW_JSON:-}" ]; then
    cat "$GH_VIEW_JSON"
  else
    printf '{"comments":[]}'
  fi
fi
exit 0
`

const agentStub = `#!/bin/sh
: > "$AGENT_CALLED"
printf 'agent stub: stdout line\n'
printf 'agent stub: stderr line\n' >&2
if [ -n "${AGENT_VERDICT:-}" ]; then
  printf '%s' "$AGENT_VERDICT" > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
fi
exit "${AGENT_EXIT:-0}"
`

const anodeStub = `#!/bin/sh
cmd=$1
target=$2
shift 2
if [ "$cmd" != emit ]; then
  echo "anode stub 只处理 emit（收到 $cmd）" >&2
  exit 2
fi
datafile=
while [ $# -gt 0 ]; do
  case "$1" in
    --data-file) datafile=$2; shift 2 ;;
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
fi
if [ -n "${ANODE_RECEIPT:-}" ]; then
  printf '%s\n' "$ANODE_RECEIPT"
fi
exit "${ANODE_EXIT:-0}"
`

type recordRun struct {
	issueComment string
	pullComment  string
	recordJSON   string
}

// runRecord 按 params 实跑渲染出的 record 脚本。必须真跑：`failure)` 在脚本里出现两次
// （issue 结论与 PR 标记），grep 式的「脚本里出现过 failure)」删掉任一条臂都还成立。
func runRecord(t *testing.T, record *artifact.Artifact, params map[string]string, extraEnv ...string) recordRun {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("没有 sh，无法实跑 record 脚本：%v", err)
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("建 stub 目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(ghStub), 0o755); err != nil {
		t.Fatalf("写 gh stub: %v", err)
	}
	script := filepath.Join(root, "run.sh")
	if err := os.WriteFile(script, []byte(record.Spec.Run.Files[record.Spec.Run.Entrypoint]), 0o755); err != nil {
		t.Fatalf("写 record 脚本: %v", err)
	}
	artifacts := filepath.Join(root, "artifacts")
	calls := filepath.Join(root, "gh.log")
	cmd := exec.Command(sh, script)
	cmd.Dir = root
	cmd.Env = []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"GH_LOG=" + calls,
		"ANOTIFY_ARTIFACT_DIR=" + artifacts,
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	for _, key := range sortedKeys(params) {
		cmd.Env = append(cmd.Env, "ANOTIFY_PARAM_"+key+"="+params[key])
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("record 脚本跑失败：%v\n%s", err, out)
	}
	body, err := os.ReadFile(filepath.Join(artifacts, "record.json"))
	if err != nil {
		t.Fatalf("record 脚本没写 record.json：%v", err)
	}
	got := recordRun{recordJSON: string(body)}
	logBody, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("读 gh 调用记录: %v", err)
	}
	for _, line := range strings.Split(string(logBody), "\n") {
		call, text, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		switch call {
		case "issue comment":
			got.issueComment = text
		case "pr comment":
			got.pullComment = text
		}
	}
	return got
}

func TestIssueFixFallbackRoutesEveryFailureToRecord(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	record := recordCapability(t, res)
	byName := make(map[string]*artifact.Artifact, len(res.Capabilities))
	for _, c := range res.Capabilities {
		byName[c.Metadata.Name] = c
	}
	prefix := strings.TrimSuffix(record.Metadata.Name, "-record")
	required := []string{
		protocol.ReasonTimeout,
		protocol.ReasonNoProgress,
		protocol.ReasonScriptFailed,
		protocol.ReasonFilesEscape,
		protocol.ReasonWorkDirUnavailable,
		protocol.ReasonHomeUnavailable,
		protocol.ReasonMissingRequirement,
		protocol.ReasonArtifactExportInvalid,
	}
	for _, suffix := range []string{"-triage", "-implement", "-review", "-fix"} {
		name := prefix + suffix
		c := byName[name]
		if c == nil {
			t.Fatalf("渲染后找不到能力 %q", name)
		}
		fb := c.Spec.Lifecycle.OnFailure
		if fb == nil {
			t.Fatalf("%s 没有 lifecycle.onFailure：这一跳失败后 trace 静默终止，issue 上没有任何结论（#760）",
				c.Metadata.Name)
		}
		target, _, _ := schema.SplitRef(fb.To)
		if target != record.Metadata.Name || byName[target] == nil {
			t.Fatalf("%s 的 onFailure.to = %q，必须指向本包里的 %q", c.Metadata.Name, fb.To, record.Metadata.Name)
		}
		have := make(map[string]bool, len(fb.Reasons))
		for _, reason := range fb.Reasons {
			if !protocol.IsTaskFailureReason(reason) {
				t.Fatalf("%s 的 onFailure.reasons 里的 %q 不是任务失败码（允许：%v）",
					c.Metadata.Name, reason, protocol.TaskFailureReasons())
			}
			have[reason] = true
		}
		for _, reason := range required {
			if !have[reason] {
				t.Fatalf("%s 的 onFailure.reasons 少了 %q：这种失败不会落 record（#760）",
					c.Metadata.Name, reason)
			}
		}
		outcome, _ := fb.Params["outcome"].(string)
		if outcome != "failure" {
			t.Fatalf("%s 的 onFailure.params.outcome = %v，必须写成字面量 failure："+
				"timeout 会把「脚本非零退出」记成「超时」（#760 第 2 点）", c.Metadata.Name, fb.Params["outcome"])
		}
		got := runRecord(t, record, map[string]string{
			"REPO": "zzjcool/anotify", "ISSUE": "760", "OUTCOME": outcome,
			"PR": "https://github.com/zzjcool/anotify/pull/770", "FINDINGS": "脚本退出码 1",
		})
		if !strings.Contains(got.issueComment, "这一跳没能完成") || !strings.Contains(got.issueComment, "脚本退出码 1") {
			t.Fatalf("%s 的 outcome=%q 实跑 record 后 issue 评论是 %q：结论没落在 failure 分支（掉进了默认分支）",
				c.Metadata.Name, outcome, got.issueComment)
		}
		if !strings.Contains(got.pullComment, "anotify:review-rejected") || !strings.Contains(got.pullComment, "review 未发生") {
			t.Fatalf("%s 的 outcome=%q 实跑 record 后 PR 评论是 %q：没 review 的 PR 会继续被当通过",
				c.Metadata.Name, outcome, got.pullComment)
		}
		if !strings.Contains(got.recordJSON, `"outcome":"failure"`) {
			t.Fatalf("%s 的 record.json 不是 failure 结论：%s", c.Metadata.Name, got.recordJSON)
		}
	}
}

func TestRecordScriptPublishesEachOutcome(t *testing.T) {
	record := recordCapability(t, loadExample(t, "../../examples/playbooks/issue-fix"))
	for _, tc := range []struct {
		outcome string
		line    string
		marker  string
		why     string
	}{
		{"closed", "按自动判定关闭", "", "triage 判定不成立"},
		{"approved", "修复完成，review 通过", "anotify:review-approved", "review 通过，等人合"},
		{"escalate", "第 3 轮 review 仍未通过", "anotify:review-rejected", "业务上限用尽"},
		{"stuck", "执行体没能完成", "anotify:review-rejected", "agent 没写裁决文件"},
		{"failure", "这一跳没能完成", "anotify:review-rejected", "lifecycle 失败兜底（#760）"},
		{"timeout", "因超时或无进展终止", "", "线上 v3/v10/v11 装的包还在用 outcome=timeout，这条臂必须留着"},
		{"whatever", "流程结束：whatever", "", "没声明的 outcome 走默认分支，不能扔出 PR 标记"},
	} {
		got := runRecord(t, record, map[string]string{
			"REPO": "zzjcool/anotify", "ISSUE": "760", "OUTCOME": tc.outcome,
			"PR": "https://github.com/zzjcool/anotify/pull/770", "FINDINGS": "脚本退出码 1",
		})
		if !strings.Contains(got.issueComment, tc.line) {
			t.Fatalf("outcome=%q（%s）的 issue 评论是 %q，应当含 %q", tc.outcome, tc.why, got.issueComment, tc.line)
		}
		if tc.marker == "" {
			if got.pullComment != "" {
				t.Fatalf("outcome=%q（%s）不该在 PR 上留标记，实际 %q", tc.outcome, tc.why, got.pullComment)
			}
			continue
		}
		if !strings.Contains(got.pullComment, tc.marker) {
			t.Fatalf("outcome=%q（%s）的 PR 评论是 %q，应当含 %q", tc.outcome, tc.why, got.pullComment, tc.marker)
		}
	}
}

type emitCall struct {
	target string
	data   map[string]any
}

type capRun struct {
	exit     int
	output   string
	agentLog string
	agentRan bool
	emits    []emitCall
	ghCalls  []string
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写 %s: %v", path, err)
	}
}

func loadExamplePackage(t *testing.T, dir string) *Package {
	t.Helper()
	files := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil || fi.IsDir() {
			return walkErr
		}
		switch filepath.Ext(p) {
		case ".yaml", ".json", ".md":
		default:
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(dir, p)
		files[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("读 %s: %v", dir, err)
	}
	pkg, err := Parse(files)
	if err != nil {
		t.Fatalf("%s Parse: %v", dir, err)
	}
	return pkg
}

func capabilityNamed(t *testing.T, res *RenderResult, suffix string) *artifact.Artifact {
	t.Helper()
	for _, c := range res.Capabilities {
		if strings.HasSuffix(c.Metadata.Name, suffix) {
			return c
		}
	}
	t.Fatalf("渲染后找不到 %s 能力", suffix)
	return nil
}

func readEmits(t *testing.T, dir string) []emitCall {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("读 emit 记录: %v", err)
	}
	idx := make([]int, 0, len(entries))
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
	out := make([]emitCall, 0, len(idx))
	for _, n := range idx {
		raw, readErr := os.ReadFile(filepath.Join(dir, strconv.Itoa(n)+".json"))
		if readErr != nil {
			t.Fatalf("读 emit payload: %v", readErr)
		}
		var data map[string]any
		if jsonErr := json.Unmarshal(raw, &data); jsonErr != nil {
			t.Fatalf("emit payload 不是合法 JSON（%v）：%s", jsonErr, raw)
		}
		target, _ := os.ReadFile(filepath.Join(dir, strconv.Itoa(n)+".target"))
		out = append(out, emitCall{target: strings.TrimSpace(string(target)), data: data})
	}
	return out
}

func runCapability(t *testing.T, target *artifact.Artifact, params map[string]string, extraEnv ...string) capRun {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("没有 sh，无法实跑 %s：%v", target.Metadata.Name, err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("没有 jq，无法实跑 %s（脚本用 jq 编 emit 的 JSON）：%v", target.Metadata.Name, err)
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("建 stub 目录: %v", err)
	}
	writeExecutable(t, filepath.Join(bin, "gh"), ghStub)
	writeExecutable(t, filepath.Join(bin, "anode"), anodeStub)
	writeExecutable(t, filepath.Join(bin, "agent"), agentStub)
	repoDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("建 repo 目录: %v", err)
	}
	script := filepath.Join(root, "run.sh")
	writeExecutable(t, script, target.Spec.Run.Files[target.Spec.Run.Entrypoint])
	artifacts := filepath.Join(root, "artifacts")
	emitDir := filepath.Join(root, "emits")
	ghLog := filepath.Join(root, "gh.log")
	agentCalled := filepath.Join(root, "agent.called")

	env := map[string]string{
		"PATH":                 bin + ":" + os.Getenv("PATH"),
		"HOME":                 root,
		"GH_LOG":               ghLog,
		"EMIT_DIR":             emitDir,
		"ANOTIFY_ARTIFACT_DIR": artifacts,
		"AGENT_CALLED":         agentCalled,
		"AGENT_CMD":            filepath.Join(bin, "agent"),
		"REPO_DIR":             repoDir,
	}
	for _, key := range sortedKeys(target.Spec.Run.Env) {
		value := target.Spec.Run.Env[key]
		if value.IsValueFrom() || key == "AGENT_CMD" || key == "REPO_DIR" {
			continue
		}
		env[key] = value.Value
	}
	for _, key := range sortedKeys(params) {
		env["ANOTIFY_PARAM_"+key] = params[key]
	}
	for _, kv := range extraEnv {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("extraEnv %q 不是 KEY=VALUE", kv)
		}
		env[key] = value
	}
	cmd := exec.Command(sh, script)
	cmd.Dir = root
	for _, key := range sortedKeys(env) {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	out, runErr := cmd.CombinedOutput()
	got := capRun{output: string(out), agentRan: fileExists(agentCalled)}
	if runErr != nil {
		exitErr, ok := runErr.(*exec.ExitError)
		if !ok {
			t.Fatalf("%s 起不来：%v", target.Metadata.Name, runErr)
		}
		got.exit = exitErr.ExitCode()
	}
	got.agentLog = string(readFileOrEmpty(filepath.Join(artifacts, "agent.log")))
	got.emits = readEmits(t, emitDir)
	if log := strings.TrimRight(string(readFileOrEmpty(ghLog)), "\n"); log != "" {
		got.ghCalls = strings.Split(log, "\n")
	}
	return got
}

func readFileOrEmpty(path string) []byte {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return b
}

func ghCalled(run capRun, call string) []string {
	var out []string
	for _, line := range run.ghCalls {
		head, _, ok := strings.Cut(line, "|")
		if ok && head == call {
			out = append(out, line)
		}
	}
	return out
}

func oneEmit(t *testing.T, run capRun, want string) map[string]any {
	t.Helper()
	if len(run.emits) != 1 {
		t.Fatalf("期望恰好一次 emit 到 %q，实际 %d 次：%+v\n%s", want, len(run.emits), run.emits, run.output)
	}
	if run.emits[0].target != want {
		t.Fatalf("emit 到 %q，期望 %q（payload=%v）\n%s", run.emits[0].target, want, run.emits[0].data, run.output)
	}
	return run.emits[0].data
}

func TestIssueFixRoundLimitReachesBothScripts(t *testing.T) {
	pkg := loadExamplePackage(t, "../../examples/playbooks/issue-fix")
	defaults := map[string]any{"project": "demo", "repo": "zzjcool/anotify"}
	res := mustRender(t, pkg, defaults)
	if got, _ := res.Values["roundLimit"].(string); got != "3" {
		t.Fatalf("values.roundLimit 的有效默认值 = %q，期望 \"3\"（README 的口径是第 3 轮留在环里）", got)
	}

	const pr = "https://github.com/zzjcool/anotify/pull/825"
	const branch = "pi-subagent/issue-804-r1"
	for _, limit := range []int{1, 3, 5} {
		values := map[string]any{
			"project": "demo", "repo": "zzjcool/anotify", "roundLimit": strconv.Itoa(limit),
		}
		rendered := mustRender(t, pkg, values)
		review := capabilityNamed(t, rendered, "-review")
		record := capabilityNamed(t, rendered, "-record")
		for name, c := range map[string]*artifact.Artifact{"review": review, "record": record} {
			if got := c.Spec.Run.Env["ROUND_LIMIT"].Value; got != strconv.Itoa(limit) {
				t.Fatalf("roundLimit=%d 时 %s 的 run.env.ROUND_LIMIT = %q：values→env 这段模板断了，脚本读的还是旧值",
					limit, name, got)
			}
		}

		for round := 1; round <= limit+1; round++ {
			run := runCapability(t, review, map[string]string{
				"REPO": "zzjcool/anotify", "ISSUE": "804", "ROUND": strconv.Itoa(round),
				"PR": pr, "BRANCH": branch,
			}, `AGENT_VERDICT={"approved": false, "findings": "还得改"}`)
			if run.exit != 0 {
				t.Fatalf("roundLimit=%d round=%d：review 脚本退出 %d\n%s", limit, round, run.exit, run.output)
			}
			if round < limit {
				data := oneEmit(t, run, "demo-fix")
				if data["round"] != float64(round) {
					t.Fatalf("roundLimit=%d round=%d：回到 fix 的 payload round = %v，期望 %d",
						limit, round, data["round"], round)
				}
				if len(ghCalled(run, "issue comment")) != 1 {
					t.Fatalf("roundLimit=%d round=%d：回到 fix 前没在 issue 上留 findings\n%s", limit, round, run.output)
				}
				continue
			}
			data := oneEmit(t, run, "demo-record")
			if data["outcome"] != "escalate" {
				t.Fatalf("roundLimit=%d round=%d：交回人的 outcome = %v，期望 escalate", limit, round, data["outcome"])
			}
			if len(ghCalled(run, "issue comment")) != 0 {
				t.Fatalf("roundLimit=%d round=%d：已经交回人却还在 issue 上重复贴 findings\n%s", limit, round, run.output)
			}
		}

		rec := runCapability(t, record, map[string]string{
			"REPO": "zzjcool/anotify", "ISSUE": "804", "OUTCOME": "escalate", "PR": pr, "FINDINGS": "",
		})
		if !strings.Contains(rec.output, "第 "+strconv.Itoa(limit)+" 轮 review 仍未通过") {
			t.Fatalf("roundLimit=%d：record 的 escalate 文案是 %q，没读同一个上限", limit, rec.output)
		}
	}

	for _, bad := range []string{"", "0", "-1", "abc", "01", "3 ", "3.5"} {
		err := renderErr(t, pkg, map[string]any{
			"project": "demo", "repo": "zzjcool/anotify", "roundLimit": bad,
		})
		if !IsCode(err, CodeValuesInvalid) {
			t.Fatalf("roundLimit=%q 没被 spec.values 的 pattern 拒绝（实际 %v）：装包期不拦，review 会静默把环降成一轮", bad, err)
		}
	}
}

func TestIssueFixCapabilitiesRunScriptPath(t *testing.T) {
	res := mustRender(t, loadExamplePackage(t, "../../examples/playbooks/issue-fix"),
		map[string]any{"project": "demo", "repo": "zzjcool/anotify"})
	triage := capabilityNamed(t, res, "-triage")
	implement := capabilityNamed(t, res, "-implement")
	review := capabilityNamed(t, res, "-review")
	fix := capabilityNamed(t, res, "-fix")

	const repo = "zzjcool/anotify"
	const pr = "https://github.com/zzjcool/anotify/pull/825"
	const branch = "pi-subagent/issue-804-r1"
	reviewParams := map[string]string{
		"REPO": repo, "ISSUE": "804", "ROUND": "2", "PR": pr, "BRANCH": branch,
	}

	t.Run("triage_valid_emits_implement", func(t *testing.T) {
		run := runCapability(t, triage, map[string]string{"REPO": repo, "ISSUE": "804"},
			`AGENT_VERDICT={"valid": true, "reason": "成立"}`)
		if run.exit != 0 {
			t.Fatalf("triage 退出 %d\n%s", run.exit, run.output)
		}
		data := oneEmit(t, run, "demo-implement")
		if data["issue"] != float64(804) || data["round"] != float64(1) {
			t.Fatalf("triage 判成立后的 payload = %v，期望 issue=804 round=1", data)
		}
	})

	t.Run("triage_invalid_closes_issue", func(t *testing.T) {
		run := runCapability(t, triage, map[string]string{"REPO": repo, "ISSUE": "804"},
			`AGENT_VERDICT={"valid": false, "reason": "他说 \"不行\"\n第二行"}`)
		data := oneEmit(t, run, "demo-record")
		if data["outcome"] != "closed" {
			t.Fatalf("triage 判不成立的 payload = %v，期望 outcome=closed", data)
		}
		if len(ghCalled(run, "issue close")) != 1 {
			t.Fatalf("triage 判不成立却没关 issue\n%s", run.output)
		}
	})

	t.Run("implement_quotes_roundtrip", func(t *testing.T) {
		wantPR := `https://github.com/zzjcool/anotify/pull/"825"\x`
		wantBranch := "br\nanch\\x"
		run := runCapability(t, implement, map[string]string{"REPO": repo, "ISSUE": "804"},
			`AGENT_VERDICT={"ok": true, "pr": "https://github.com/zzjcool/anotify/pull/\"825\"\\x", "branch": "br\nanch\\x"}`)
		data := oneEmit(t, run, "demo-review")
		if data["pr"] != wantPR {
			t.Fatalf("emit 的 pr = %#v，期望 %#v（引号/反斜杠被手拼 JSON 吃掉）", data["pr"], wantPR)
		}
		if data["branch"] != wantBranch {
			t.Fatalf("emit 的 branch = %#v，期望 %#v（换行被手拼 JSON 吃掉）", data["branch"], wantBranch)
		}
		if data["round"] != float64(1) {
			t.Fatalf("implement 之后的 review round = %v，期望 1", data["round"])
		}
	})

	t.Run("implement_failure_emits_stuck", func(t *testing.T) {
		run := runCapability(t, implement, map[string]string{"REPO": repo, "ISSUE": "804"},
			`AGENT_VERDICT={"ok": false, "reason": "改不动"}`)
		data := oneEmit(t, run, "demo-record")
		if data["outcome"] != "stuck" {
			t.Fatalf("implement 失败的 payload = %v，期望 outcome=stuck", data)
		}
		if len(ghCalled(run, "issue comment")) != 1 {
			t.Fatalf("implement 失败却没在 issue 上写原因\n%s", run.output)
		}
	})

	t.Run("fix_gh_failure_stops_before_agent", func(t *testing.T) {
		run := runCapability(t, fix, map[string]string{
			"REPO": repo, "ISSUE": "804", "ROUND": "1", "PR": pr, "BRANCH": branch,
		}, "GH_VIEW_FAIL=1")
		if run.exit == 0 {
			t.Fatalf("gh issue view 失败时 fix 仍 exit 0\n%s", run.output)
		}
		if run.agentRan {
			t.Fatalf("gh issue view 失败后仍把 agent 拉起来盲修\n%s", run.output)
		}
		if len(run.emits) != 0 {
			t.Fatalf("gh issue view 失败后仍 emit 了下游：%+v", run.emits)
		}
		if !strings.Contains(run.output, "不拿空意见盲修") {
			t.Fatalf("gh 非零退出没有明确原因\n%s", run.output)
		}
	})

	t.Run("fix_bumps_round", func(t *testing.T) {
		run := runCapability(t, fix, map[string]string{
			"REPO": repo, "ISSUE": "804", "ROUND": "2", "PR": pr, "BRANCH": branch,
		}, `AGENT_VERDICT={"ok": true, "reason": "改好了"}`)
		data := oneEmit(t, run, "demo-review")
		if data["round"] != float64(3) {
			t.Fatalf("fix 之后的 review round = %v，期望 3（round+1）", data["round"])
		}
	})

	t.Run("review_agent_exit_code_reaches_stdout", func(t *testing.T) {
		run := runCapability(t, review, reviewParams,
			`AGENT_VERDICT={"approved": true, "findings": ""}`, "AGENT_EXIT=3")
		if run.exit != 0 {
			t.Fatalf("review 退出 %d\n%s", run.exit, run.output)
		}
		if !strings.Contains(run.output, "agent exit=3") {
			t.Fatalf("子壳的退出码没传回来（期望 agent exit=3）\n%s", run.output)
		}
		for _, want := range []string{"agent stub: stdout line", "agent stub: stderr line"} {
			if !strings.Contains(run.output, want) {
				t.Fatalf("运行期日志没 tee 到任务 stdout：缺 %q\n%s", want, run.output)
			}
			if !strings.Contains(run.agentLog, want) {
				t.Fatalf("agent.log 缺 %q：%s", want, run.agentLog)
			}
		}
		data := oneEmit(t, run, "demo-record")
		if data["outcome"] != "approved" {
			t.Fatalf("review 通过的 payload = %v，期望 outcome=approved", data)
		}
	})

	t.Run("review_pruned_receipt_fails", func(t *testing.T) {
		run := runCapability(t, review, reviewParams,
			`AGENT_VERDICT={"approved": true, "findings": ""}`,
			`ANODE_RECEIPT={"status":"pruned","reason":"param_missing"}`)
		if run.exit == 0 {
			t.Fatalf("emit 被剪枝时 review 仍 exit 0（结论静默丢失）\n%s", run.output)
		}
		if !strings.Contains(run.output, "剪枝") {
			t.Fatalf("剪枝回执没有明确报错\n%s", run.output)
		}
	})

	t.Run("review_anode_failure_propagates", func(t *testing.T) {
		run := runCapability(t, review, reviewParams,
			`AGENT_VERDICT={"approved": true, "findings": ""}`, "ANODE_EXIT=5")
		if run.exit != 5 {
			t.Fatalf("anode emit 退 5 时 review 退 %d，期望 5", run.exit)
		}
	})

	for _, bad := range []string{"abc", "0"} {
		run := runCapability(t, review, reviewParams,
			`AGENT_VERDICT={"approved": true, "findings": ""}`, "ROUND_LIMIT="+bad)
		if run.exit == 0 {
			t.Fatalf("ROUND_LIMIT=%q 时 review 仍 exit 0（第 1 轮就静默交回人）\n%s", bad, run.output)
		}
		if run.agentRan || len(run.emits) != 0 {
			t.Fatalf("ROUND_LIMIT=%q 应在上限校验处失败，实际 agentRan=%v emits=%+v", bad, run.agentRan, run.emits)
		}
	}
}

func TestRecordJSONEscapesFreeText(t *testing.T) {
	record := recordCapability(t, loadExample(t, "../../examples/playbooks/issue-fix"))
	const pr = `https://github.com/zzjcool/anotify/pull/"825"\x`
	findings := "他说 \"不行\" \\ 反斜杠\ttab\n第二行"
	got := runRecord(t, record, map[string]string{
		"REPO": "zzjcool/anotify", "ISSUE": "804", "OUTCOME": "stuck", "PR": pr, "FINDINGS": findings,
	})
	var rec struct {
		Repo    string `json:"repo"`
		Issue   int    `json:"issue"`
		Outcome string `json:"outcome"`
		PR      string `json:"pr"`
		Line    string `json:"line"`
	}
	if err := json.Unmarshal([]byte(got.recordJSON), &rec); err != nil {
		t.Fatalf("record.json 不是合法 JSON（%v）：%s", err, got.recordJSON)
	}
	if rec.Line != "执行体没能完成："+findings {
		t.Fatalf("record.json 的 line = %q，期望 %q", rec.Line, "执行体没能完成："+findings)
	}
	if rec.PR != pr {
		t.Fatalf("record.json 的 pr = %q，期望 %q", rec.PR, pr)
	}
	if rec.Repo != "zzjcool/anotify" || rec.Issue != 804 || rec.Outcome != "stuck" {
		t.Fatalf("record.json 其余字段错了：%s", got.recordJSON)
	}
}
