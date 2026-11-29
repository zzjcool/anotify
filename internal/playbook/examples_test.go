package playbook

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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

// #804：roundLimit 之前是彻底的死配置 —— playbook.yaml 声明了它，review 里却硬编码
// `round -lt 3`，改 values 一轮都不变。这里把「schema 默认 → run.env → 脚本判据 → escalate
// 文案」四段钉在一起：断任何一段，roundLimit 就又是空转。
func TestIssueFixRoundLimitReachesBothScripts(t *testing.T) {
	const dir = "../../examples/playbooks/issue-fix"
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
		t.Fatalf("Parse: %v", err)
	}
	res, err := Render(pkg, map[string]any{"project": "demo", "repo": "zzjcool/anotify"})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got, _ := res.Values["roundLimit"].(string); got != "3" {
		t.Fatalf("values.roundLimit 的有效默认值 = %q，期望 \"3\"（README 的口径是第 3 轮留在环里）", got)
	}
	var record *artifact.Artifact
	for _, c := range res.Capabilities {
		if strings.HasSuffix(c.Metadata.Name, "-record") {
			record = c
		}
		if !strings.HasSuffix(c.Metadata.Name, "-review") && !strings.HasSuffix(c.Metadata.Name, "-record") {
			continue
		}
		if got := c.Spec.Run.Env["ROUND_LIMIT"].Value; got != "3" {
			t.Fatalf("%s 的 run.env.ROUND_LIMIT = %q，没接上 values.roundLimit（#804 死配置）", c.Metadata.Name, got)
		}
		if body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]; !strings.Contains(body, "${ROUND_LIMIT:-3}") {
			t.Fatalf("%s 的脚本没读 ${ROUND_LIMIT}（roundLimit 又变成死配置了）", c.Metadata.Name)
		}
	}
	if record == nil {
		t.Fatal("渲染后找不到 record 能力")
	}
	got := runRecord(t, record, map[string]string{
		"REPO": "zzjcool/anotify", "ISSUE": "804", "OUTCOME": "escalate",
		"PR": "https://github.com/zzjcool/anotify/pull/806", "FINDINGS": "",
	}, "ROUND_LIMIT=5")
	if !strings.Contains(got.issueComment, "第 5 轮 review 仍未通过") {
		t.Fatalf("ROUND_LIMIT=5 时 issue 评论是 %q：record 没读配置值，文案与实际上限不一致", got.issueComment)
	}
	if !strings.Contains(got.pullComment, "第 5 轮未通过") {
		t.Fatalf("ROUND_LIMIT=5 时 PR 评论是 %q：record 没读配置值", got.pullComment)
	}
}
