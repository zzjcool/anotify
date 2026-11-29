package playbook

import (
	"encoding/json"
	"os"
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
		raw, err := os.ReadFile(filepath.Join(dir, "values.demo.json"))
		if err != nil {
			t.Fatalf("%s 缺少 values.demo.json（示例必须能一键渲染）: %v", dir, err)
		}
		var values map[string]any
		if err := json.Unmarshal(raw, &values); err != nil {
			t.Fatalf("%s values.demo.json: %v", dir, err)
		}
		files := map[string]string{}
		root := dir
		_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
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
			rel, _ := filepath.Rel(root, p)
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
		t.Fatalf("读 %s/values.demo.json: %v", dir, err)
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

func TestIssueFixFallbackRoutesEveryFailureToRecord(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	byName := make(map[string]*artifact.Artifact, len(res.Capabilities))
	for _, c := range res.Capabilities {
		byName[c.Metadata.Name] = c
	}
	var record *artifact.Artifact
	for _, c := range res.Capabilities {
		if strings.HasSuffix(c.Metadata.Name, "-record") {
			record = c
		}
	}
	if record == nil {
		t.Fatal("渲染后找不到 record 能力")
	}
	recordScript := record.Spec.Run.Files[record.Spec.Run.Entrypoint]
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
		c := byName[prefix+suffix]
		if c == nil {
			t.Fatalf("渲染后找不到能力 %q", prefix+suffix)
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
		outcome, ok := fb.Params["outcome"].(string)
		if !ok || strings.TrimSpace(outcome) == "" {
			t.Fatalf("%s 的 onFailure.params 必须写 outcome（record 靠它选评论文案），实际 %v",
				c.Metadata.Name, fb.Params["outcome"])
		}
		if !strings.Contains(recordScript, outcome+")") {
			t.Fatalf("%s 的 onFailure.params.outcome = %q，但 record 脚本没有这个分支：结论会掉进默认分支（%q）",
				c.Metadata.Name, outcome, "流程结束")
		}
	}
}
