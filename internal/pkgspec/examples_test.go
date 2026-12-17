package pkgspec

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/sourcespec"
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

func loadExample(t *testing.T, dir string, values ...map[string]any) *RenderResult {
	t.Helper()
	pkg := loadExamplePackage(t, dir)
	vals := map[string]any{}
	var schema struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	_ = json.Unmarshal(pkg.Values, &schema)
	filler := map[string]string{"project": "anotify", "repo": "zzjcool/anotify"}
	for _, key := range schema.Required {
		if prop, ok := schema.Properties[key].(map[string]any); ok && prop["default"] != nil {
			continue
		}
		if v, ok := filler[key]; ok {
			vals[key] = v
			continue
		}
		vals[key] = "https://alerts.example/hook"
	}
	for _, extra := range values {
		for k, v := range extra {
			if _, declared := schema.Properties[k]; declared {
				vals[k] = v
			}
		}
	}
	res, err := Render(pkg, vals)
	if err != nil {
		t.Fatalf("Render %s: %v", dir, err)
	}
	return res
}

func loadExamplePackage(t *testing.T, dir string) *Package {
	t.Helper()
	files := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, werr error) error {
		if werr != nil || fi.IsDir() {
			return werr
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
		t.Fatalf("Parse %s: %v", dir, err)
	}
	return pkg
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
		res := loadExample(t, dir, map[string]any{"dispatchUrl": "https://alerts.example/hook", "alertUrl": "https://alerts.example/hook"})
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
			if i := strings.Index(body, `prompt="`); i >= 0 {
				rest := body[i+len(`prompt="`):]
				for k := 0; k < len(rest); k++ {
					if rest[k] != '"' || (k > 0 && rest[k-1] == '\\') {
						continue
					}
					after := strings.TrimLeft(rest[k+1:], " \t")
					if after != "" && !strings.HasPrefix(after, "\n") {
						t.Fatalf("%s/%s 的 prompt 里第 %d 个双引号没转义：字面量会被提前截断，后半句会被 shell 当命令执行",
							dir, c.Metadata.Name, k+1)
					}
					break
				}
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

// TestIssueFixAgentLogIsBounded：#601 真跑写出 18MB 日志，超 16MiB 单文件上限，整跳失败。
func TestIssueFixAgentLogIsBounded(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	checked := 0
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, `tee "$log_file"`) {
			continue
		}
		checked++
		if !strings.Contains(body, "log_cap=") || !strings.Contains(body, `tail -c "$log_cap"`) {
			t.Fatalf("%s 把 agent.log 当产物导出却没有截断：长跑会让整跳出 artifact_export_invalid",
				c.Metadata.Name)
		}
	}
	if checked == 0 {
		t.Fatal("没有任何能力写 agent.log：这条守卫会空转")
	}
}

// TestIssueFixCapabilitiesHaveNoNodeLocks pins #1242：triage/implement-*/review/fix 不在节点侧互斥。
func TestIssueFixCapabilitiesHaveNoNodeLocks(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	want := []struct {
		why   string
		match func(string) bool
	}{
		{"triage", func(n string) bool { return n == "anotify-triage" }},
		{"implement-*", func(n string) bool { return strings.Contains(n, "-implement-") }},
		{"review", func(n string) bool { return n == "anotify-review" }},
		{"fix", func(n string) bool { return n == "anotify-fix" }},
	}
	matched := make([]int, len(want))
	for _, c := range res.Capabilities {
		for gi, g := range want {
			if !g.match(c.Metadata.Name) {
				continue
			}
			matched[gi]++
			if locks := c.Spec.Concurrency.EffectiveLocks(); len(locks) != 0 {
				t.Fatalf("%s 不应再声明节点锁（#1242 删锁后跨 issue/scope 才能直接并行），实际 %+v", c.Metadata.Name, locks)
			}
			if c.Spec.Concurrency.MaxPerNode == nil || *c.Spec.Concurrency.MaxPerNode != 4 {
				t.Fatalf("%s 的 concurrency.maxPerNode 必须保留为 4（按能力名限流），实际 %v", c.Metadata.Name, c.Spec.Concurrency.MaxPerNode)
			}
		}
	}
	for gi, g := range want {
		if matched[gi] == 0 {
			t.Fatalf("没有任何能力匹配 %s：守卫会空转", g.why)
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
	if got, _ := res.Values["agentArgs"].(string); strings.Contains(got, "--no-extensions") {
		t.Fatalf("values.agentArgs 默认值是 %q，把扩展发现关掉了：链上 agent 要跑的是机器上那个 pi "+
			"本身（同一套 provider / 包 / 工具），关掉之后 provider 由扩展提供时连模型都没有，"+
			"任务一启动就 \"No API key found for the selected model\"（2026-12-09 连挂三单）", got)
	}
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, "${AGENT_ARGS") {
			continue
		}
		if v := c.Spec.Run.Env["AGENT_ARGS"].Value; strings.Contains(v, "--no-extensions") {
			t.Fatalf("%s 的 run.env.AGENT_ARGS 是 %q，把扩展发现关掉了：provider 由扩展提供时"+
				"连模型都没有（2026-12-09 连挂三单）；要关就得同时显式 -e 回 provider 扩展", c.Metadata.Name, v)
		}
		if !strings.Contains(body, "${AGENT_ARGS:--p --mode json}") {
			t.Fatalf("%s 的脚本兜底值不是 %q：直接跑脚本的人会拿到与 schema 默认不同的参数（#772）", c.Metadata.Name, "-p --mode json")
		}
		if strings.Contains(body, "--no-extensions") && !strings.Contains(body, "prov_ext") {
			t.Fatalf("%s 允许 --no-extensions 却没有补 -e <provider 扩展>：那条路会没有模型可用", c.Metadata.Name)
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
		if c.Metadata.Name == "anotify-record" {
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

func TestIssueFixRecordHandsOffToMergeAndMergeSyncsBaseBeforeMerging(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	var record, merge *artifact.Artifact
	for _, c := range res.Capabilities {
		switch c.Metadata.Name {
		case "anotify-record":
			record = c
		case "anotify-merge":
			merge = c
		}
	}
	if record == nil || merge == nil {
		t.Fatalf("没找到 record/merge 能力：record=%v merge=%v", record != nil, merge != nil)
	}
	hasNext := false
	for _, next := range record.Spec.Next {
		if next == "anotify-merge" {
			hasNext = true
		}
	}
	if !hasNext {
		t.Fatalf("record.next = %v，缺 anotify-merge：approved 交接 merge 会被判成不可达下游", record.Spec.Next)
	}
	recordBody := record.Spec.Run.Files[record.Spec.Run.Entrypoint]
	for _, gone := range []string{"sync_pr_branch", "watch_after_merge", "gh pr merge"} {
		if strings.Contains(recordBody, gone) {
			t.Fatalf("record 脚本里还留着合并段 %q：合并逻辑已搬到 merge 能力", gone)
		}
	}
	if !strings.Contains(recordBody, "anotify-merge") {
		t.Fatal("record 脚本没有 emit anotify-merge：review 通过后链不再延长")
	}

	body := merge.Spec.Run.Files[merge.Spec.Run.Entrypoint]
	if merge.Spec.Lifecycle.TimeoutSec < 3600 {
		t.Fatalf("merge 会等门禁并跑解冲突 agent，timeoutSec=%d 撑不住", merge.Spec.Lifecycle.TimeoutSec)
	}
	if merge.Spec.Lifecycle.IdleTimeoutSec == nil {
		t.Fatal("merge 跑 agent 却没写 idleTimeoutSec：卡死的 agent 会一直占着全局配额 1")
	}
	declared := map[string]bool{}
	for _, cmd := range merge.Spec.Requires.Commands {
		declared[cmd] = true
	}
	for _, cmd := range []string{"gh", "git", "jq", "pi"} {
		if !declared[cmd] {
			t.Fatalf("merge 的脚本用了 %s，但 requires.commands = %v 没声明", cmd, merge.Spec.Requires.Commands)
		}
	}
	if declared["awk"] {
		t.Fatalf("merge 不再用 awk，requires.commands = %v 不该声明它（白拒绝无 awk 节点）", merge.Spec.Requires.Commands)
	}
	if body := merge.Spec.Run.Files[merge.Spec.Run.Entrypoint]; !strings.Contains(body, "MERGE_TIMEOUT_SEC:-7200") {
		t.Fatalf("merge 脚本的轮询预算默认值没跟随 values.mergeTimeoutSec 默认 7200：\n%s", body)
	}
	needsVar := false
	for _, v := range merge.Spec.Requires.Values {
		if v == "vars.REPO_DIR" {
			needsVar = true
		}
	}
	if !needsVar {
		t.Fatalf("merge 要在本地把基线合进 PR 分支，requires.values = %v 缺 vars.REPO_DIR", merge.Spec.Requires.Values)
	}
	if v := merge.Spec.Run.Env["REPO_DIR"]; v.FieldPath != "vars.REPO_DIR" {
		t.Fatalf("run.env.REPO_DIR = %+v，期望引用节点变量 vars.REPO_DIR", v)
	}

	at := func(s string) int {
		t.Helper()
		i := strings.Index(body, s)
		if i < 0 {
			t.Fatalf("merge 脚本缺 %q：合并前要先把 origin/<base> 合进 PR 分支，解不出冲突就不许合闸\n%s", s, body)
		}
		return i
	}
	fn := func(name string) string {
		t.Helper()
		head := name + "() {\n"
		i := strings.Index(body, head)
		if i < 0 {
			t.Fatalf("merge 脚本里没有 %s 函数：同步基线、解冲突、推回这三步必须各有边界\n%s", name, body)
		}
		rest := body[i+len(head):]
		end := strings.Index(rest, "\n}\n")
		if end < 0 {
			t.Fatalf("%s 函数没有闭合\n%s", name, rest)
		}
		return rest[:end]
	}
	inFn := func(name, s string) int {
		t.Helper()
		scope := fn(name)
		i := strings.Index(scope, s)
		if i < 0 {
			t.Fatalf("%s 里缺 %q\n%s", name, s, scope)
		}
		return i
	}
	containsBase := inFn("sync_pr_branch", `merge-base --is-ancestor "origin/$base_branch" "origin/$branch"`)
	updateBranch := inFn("sync_pr_branch", "gh pr update-branch")
	localMerge := inFn("sync_pr_branch", "merge_local")
	if !(containsBase < updateBranch) {
		t.Fatalf("sync_pr_branch 先调 gh pr update-branch（%d）才判「分支已含基线」（%d）：每次重跑都会多一个合并提交",
			updateBranch, containsBase)
	}
	if !(updateBranch < localMerge) {
		t.Fatalf("sync_pr_branch 先走本地合并（%d）才试 gh pr update-branch（%d）：无冲突的白白多跑一次检出",
			localMerge, updateBranch)
	}
	checkout := inFn("merge_local", `worktree_add "$wt" "origin/$branch"`)
	mergeIn := inFn("merge_local", `merge --no-edit "origin/$base_branch"`)
	takeAgent := inFn("merge_local", "if ! resolve_with_agent; then")
	if !(checkout < mergeIn) || !(mergeIn < takeAgent) {
		t.Fatalf("merge_local 的顺序不对：检出(%d) → merge(%d) → 交 agent(%d)，只有 merge 失败才叫 agent",
			checkout, mergeIn, takeAgent)
	}
	syncFail := at("if ! sync_pr_branch; then")
	mergeCall := at(`gh pr merge "$pr_num" --repo "$repo" --squash --delete-branch`)
	if !(syncFail < mergeCall) {
		t.Fatalf("merge 在同步（%d）之前就调用了 gh pr merge（%d）：分支落后/冲突时合并永远过不去",
			syncFail, mergeCall)
	}
	for _, want := range []string{
		`merge --no-edit "origin/$base_branch"`,
		`$agent $agent_args "$prompt"`,
		"if ! resolve_with_agent; then",
		"git checkout --theirs",
		"git checkout --ours",
		`jq -e '.ok == true' "$verdict"`,
		"rev-parse -q --verify MERGE_HEAD",
		"没有开启合并",
		`gh pr merge "$pr_num" --repo "$repo" --squash --delete-branch`,
		`emit_event "merge-sync-fix-$round"`,
		`emit_event "merge-red-fix-$round"`,
	} {
		at(want)
	}
	for _, bad := range []string{"push --force", "push -f"} {
		if strings.Contains(body, bad) {
			t.Fatalf("merge 往 PR 分支推合并时不许出现 %q：会把分支上已有的提交丢掉", bad)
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
	const want = "-p --mode json"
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

func TestIssueFixFallbackCarriesFailureReason(t *testing.T) {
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
	var record *artifact.Artifact
	for _, c := range res.Capabilities {
		if strings.HasSuffix(c.Metadata.Name, "-record") {
			record = c
		}
		fb := c.Spec.Lifecycle.OnFailure
		if fb == nil {
			continue
		}
		var covered bool
		for _, reason := range fb.Reasons {
			if reason == protocol.ReasonMaxAttemptsExceeded {
				covered = true
			}
		}
		if !covered {
			t.Fatalf("%s 的 onFailure.reasons = %v，缺 max_attempts_exceeded：预算用尽后 issue "+
				"上不会再有结论（#771）", c.Metadata.Name, fb.Reasons)
		}
	}
	if record == nil {
		t.Fatal("没找到 record 能力")
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(record.Spec.Params, &schema); err != nil {
		t.Fatalf("record.params 不是对象: %v", err)
	}
	const failureReasonParam = "failure_reason"
	if _, ok := schema.Properties[failureReasonParam]; !ok {
		t.Fatalf("record.params 没声明 %q：平台注入的真实失败码会被 PrepareParams 丢掉，脚本读不到（#771）",
			failureReasonParam)
	}
	if body := record.Spec.Run.Files[record.Spec.Run.Entrypoint]; !strings.Contains(body, "ANOTIFY_PARAM_FAILURE_REASON") {
		t.Fatal("record 脚本没读 ANOTIFY_PARAM_FAILURE_REASON：失败码传到了但话术仍只有一句（#771）")
	}
}

// TestIssueFixResumePreCheckReachesRecord 钉住 #862 review 2 的示例与验收 3：示例链里
// 必须真有一步声明 preCheck，且 preCheck 不满足时能走到 record（onFailure 覆盖那个码、
// record 声明并读 resume_blocked）。只写 README 不写声明的示例会在真链上永远走不到。
func TestIssueFixResumePreCheckReachesRecord(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	var review, record *artifact.Artifact
	for _, c := range res.Capabilities {
		switch {
		case c.Metadata.Name == "anotify-review":
			review = c
		case c.Metadata.Name == "anotify-record":
			record = c
		}
	}
	if review == nil || record == nil {
		t.Fatalf("示例链缺 review/record 能力：%v %v", review != nil, record != nil)
	}
	resume := review.Spec.Lifecycle.Resume
	if resume == nil || len(resume.PreCheck) == 0 || resume.PreCheck[0].Name == "" {
		t.Fatalf("review 必须声明带名字的 resume.preCheck，实际 %+v", resume)
	}
	fb := review.Spec.Lifecycle.OnFailure
	if fb == nil {
		t.Fatal("review 没有 onFailure：preCheck 不满足时链会停在 failed")
	}
	want := map[string]bool{protocol.ReasonResumePreCheckFailed: false, protocol.ReasonScriptFailed: false}
	for _, reason := range fb.Reasons {
		if _, ok := want[reason]; ok {
			want[reason] = true
		}
	}
	for reason, ok := range want {
		if !ok {
			t.Fatalf("review.onFailure.reasons = %v 缺 %s：该码不会走到 record", fb.Reasons, reason)
		}
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(record.Spec.Params, &schema); err != nil {
		t.Fatalf("record.params 不是对象: %v", err)
	}
	const blockedParam = "resume_blocked"
	if _, ok := schema.Properties[blockedParam]; !ok {
		t.Fatalf("record.params 没声明 %q：additionalProperties:false 会把兜底剪掉", blockedParam)
	}
	if body := record.Spec.Run.Files[record.Spec.Run.Entrypoint]; !strings.Contains(body, "ANOTIFY_PARAM_RESUME_BLOCKED") {
		t.Fatal("record 脚本没读 ANOTIFY_PARAM_RESUME_BLOCKED：被拦下的条件名传到了但没人写进 findings")
	}
}

// TestIssueFixFixJudgesRemoteAheadOfCheckout：fix 判「有没有新提交」必须比「远端比检出时多了什么」。
// worktree 是从 agent 跑之前的 origin/<branch> 检出的，agent 推送后远端领先，写反方向
// （origin/<branch>..HEAD）恒为 0，真实的新提交全被记成 stuck（#600 第 4、5 次真跑）。
func TestIssueFixFixJudgesRemoteAheadOfCheckout(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	for _, c := range res.Capabilities {
		if c.Metadata.Name != "anotify-fix" {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if strings.Contains(body, `rev-list --count "origin/$branch..HEAD"`) {
			t.Fatalf("%s 用 origin/<branch>..HEAD 判新提交：方向反了，远端领先时恒为 0", c.Metadata.Name)
		}
		judge := strings.Index(body, `rev-list --count "$base_sha..origin/$branch"`)
		if judge < 0 {
			t.Fatalf("%s 里找不到按 base_sha 的新提交判定：这条守卫会空转", c.Metadata.Name)
		}
		prior := body[:judge]
		checkout := strings.Index(prior, `base_sha=$(git rev-parse HEAD)`)
		added := strings.Index(prior, `worktree_add "$wt" "origin/$branch"`)
		if checkout < 0 || added < 0 || checkout < added {
			t.Fatalf("%s 必须在检出 origin/<branch> 之后立刻记下 base_sha", c.Metadata.Name)
		}
		// 判定前的 fetch 也必须带 refspec（#871 只修了检出前那次，#598 复跑时仍记 stuck）
		if fetch := strings.LastIndex(prior, `fetch_origin "$branch"`); fetch < checkout {
			t.Fatalf("%s 判定之前必须用 fetch_origin 刷新 origin/<branch>", c.Metadata.Name)
		}
	}
}

// TestIssueFixTriageClosedCheckDistinguishesQueryFailure：triage 的「issue 已关闭 → noop」只能在 gh 明确
// 回答 CLOSED 时成立。查询失败时 state 为空，若用 `!= OPEN` 判，网络抖动就会把 OPEN 的 issue 记成 noop（#829）。
func TestIssueFixTriageClosedCheckDistinguishesQueryFailure(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	for _, c := range res.Capabilities {
		if !strings.HasSuffix(c.Metadata.Name, "-triage") {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if strings.Contains(body, `if [ "$state" != "OPEN" ]; then`) {
			t.Fatalf("%s 用 != OPEN 判已关闭：gh 失败时 state 为空也会走 noop", c.Metadata.Name)
		}
		closed := strings.Index(body, `if [ "$state" = "CLOSED" ]; then`)
		empty := strings.Index(body, `if [ -z "$state" ]; then`)
		if closed < 0 || empty < 0 || empty < closed {
			t.Fatalf("%s 必须先判 CLOSED（noop），再对空状态报错退出", c.Metadata.Name)
		}
		after := body[empty:]
		if !strings.Contains(after[:min(len(after), 200)], `fail_record "`) {
			t.Fatalf("%s 读不到 issue 状态时必须走 fail_record（不猜结论，并留一条 record；#1040）", c.Metadata.Name)
		}
		help := body[strings.Index(body, "fail_record() {"):]
		if end := strings.Index(help, "\n}"); end >= 0 {
			help = help[:end]
		}
		if !strings.Contains(help, "exit 1") {
			t.Fatalf("%s 的 fail_record 没有 exit 1：判失败那一步不再是非零退出", c.Metadata.Name)
		}
	}
}

// TestIssueFixEmitRetriesUnknownResult：emit 退出码 5 是「结果未知（可能已派发）」，反代 504 落在这里，
// PR 早已开好整跳却判 failed（#829）。带同一个 --id 重发安全（跨重试只派发一次）。
func TestIssueFixEmitRetriesUnknownResult(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	checked := 0
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, "emit_event()") {
			continue
		}
		checked++
		fn := body[strings.Index(body, "emit_event()"):]
		if end := strings.Index(fn, "\n        }"); end > 0 {
			fn = fn[:end]
		}
		if !strings.Contains(fn, `--id "$_id"`) || !strings.Contains(fn, `-ne 5`) {
			t.Fatalf("%s 的 emit_event 没有带 id 重试退出码 5", c.Metadata.Name)
		}
		// 每个调用点都必须传 id（否则重发可能重复派发）：第一个参数是裸 id，第二个才是目标
		rest := body[strings.Index(body, "emit_event()")+len("emit_event()"):]
		for _, call := range strings.Split(rest, "emit_event ")[1:] {
			if strings.HasPrefix(strings.TrimSpace(call), "()") {
				continue
			}
			fields := strings.Fields(call)
			if len(fields) < 2 || strings.HasPrefix(fields[0], "-") ||
				(!strings.HasPrefix(fields[1], "'") && !strings.HasPrefix(fields[1], "\"")) {
				t.Fatalf("%s 有 emit_event 调用没按 (id, target) 传参：%s", c.Metadata.Name, call[:min(len(call), 60)])
			}
		}
	}
	if checked == 0 {
		t.Fatal("没有能力用 emit_event：这条守卫会空转")
	}
}

// TestIssueFixFetchesWithRetry：fetch 一次不成不能让整跳失败。#598/#626 的 fix 在波动时 `fetch --prune` 挂、
// 远端分支明明在，worktree add 直接 invalid reference。四个脚本都必须显式取目标并重试，--prune 只做清理。
func TestIssueFixFetchesWithRetry(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	n := 0
	for _, c := range res.Capabilities {
		if strings.Contains(c.Metadata.Name, "-nightly-") || strings.Contains(c.Metadata.Name, "-release-") {
			continue
		}
		if c.Metadata.Name == "anotify-record" {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, "fetch_origin()") || !strings.Contains(body, "until git") {
			t.Fatalf("%s 没有 fetch_origin() 重试", c.Metadata.Name)
		}
		if strings.Contains(body, "fetch --prune origin\n") {
			t.Fatalf("%s 的 fetch --prune 仍会让整跳失败", c.Metadata.Name)
		}
		if strings.Contains(body, `"$wt" "origin/$`) && !strings.Contains(body, `+refs/heads/$1:refs/remotes/origin/$1`) {
			t.Fatalf("%s 用 origin/<branch> 检出但 fetch 没带 refspec", c.Metadata.Name)
		}
		n++
	}
	if n < 4 {
		t.Fatalf("只检查了 %d 个能力，守卫会空转", n)
	}
}

// TestIssueFixSourceConcurrencyKeyStaysSkip pins #1242：删掉节点锁后，源上的 issue key + skip 是重复投递唯一防线。
func TestIssueFixSourceConcurrencyKeyStaysSkip(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	var hook *Source
	for i := range res.Sources {
		if res.Sources[i].Name == "anotify-issue-fix-hook" {
			hook = &res.Sources[i]
			break
		}
	}
	if hook == nil {
		t.Fatal("渲染后找不到 anotify-issue-fix-hook")
	}
	var triageTarget *sourcespec.Target
	for i := range hook.Spec.Targets {
		if hook.Spec.Targets[i].Capability == "anotify-triage" {
			triageTarget = &hook.Spec.Targets[i]
			break
		}
	}
	if triageTarget == nil {
		t.Fatal("issue-fix-hook 没有指向 anotify-triage 的 target")
	}
	if triageTarget.Concurrency == nil || triageTarget.Concurrency.Key != "issue-$(payload.issue)" ||
		triageTarget.Concurrency.EffectivePolicy() != sourcespec.PolicySkip {
		t.Fatalf("issue-fix-hook 的 concurrency 必须是 issue-$(payload.issue)/skip（重复投递唯一防线）：%+v", triageTarget.Concurrency)
	}
}

// TestIssueFixEveryRepoHopAllowsTwoPerNode：跨 issue 并行需要按能力名限流 ≥2：maxPerNode 缺省是 1，
// 同节点同一能力只跑 1 个（#625/#626 在 host-ws 上 slot_unavailable 40 分钟）。
func TestIssueFixEveryRepoHopAllowsTwoPerNode(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	n := 0
	for _, c := range res.Capabilities {
		if strings.Contains(c.Metadata.Name, "-nightly-") || strings.Contains(c.Metadata.Name, "-release-") {
			continue
		}
		if strings.HasSuffix(c.Metadata.Name, "-record") || c.Metadata.Name == "anotify-merge" {
			continue
		}
		if c.Spec.Concurrency.MaxPerNode == nil || *c.Spec.Concurrency.MaxPerNode < 2 {
			t.Fatalf("%s 的 maxPerNode=%v：锁已删（#1242），同节点却仍只跑 1 个", c.Metadata.Name, c.Spec.Concurrency.MaxPerNode)
		}
		n++
	}
	if n < 4 {
		t.Fatalf("只检查了 %d 个能力，守卫会空转", n)
	}
}

// TestIssueFixFixTimeoutMatchesImplement：fix 在同分支上追加提交，工作量与 implement 同量级；#598 的 fix
// 推完 2 个提交、在收尾时被 3600s 上限杀掉（agent 还在 thinking，没写 verdict）。两者预算必须一致。
func TestIssueFixFixTimeoutMatchesImplement(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	var fix, impl int
	for _, c := range res.Capabilities {
		switch {
		case c.Metadata.Name == "anotify-fix":
			fix = c.Spec.Lifecycle.TimeoutSec
		case strings.Contains(c.Metadata.Name, "-implement-"):
			if impl == 0 || c.Spec.Lifecycle.TimeoutSec < impl {
				impl = c.Spec.Lifecycle.TimeoutSec
			}
		}
	}
	if fix == 0 || impl == 0 {
		t.Fatal("没找到 fix/implement 的 timeoutSec，守卫会空转")
	}
	if fix < impl {
		t.Fatalf("fix 的 timeoutSec=%d 小于 implement 的 %d", fix, impl)
	}
}

// TestIssueFixFixStopsAfterPush：fix 的 agent 推完代码后不能等 CI。#626 的 fix 把 18 分钟耗在
// sleep 60 × 18 轮询 gh pr checks 上，撞 3600s 上限被杀（#850 只给 implement 写了这条）。
func TestIssueFixFixStopsAfterPush(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	for _, c := range res.Capabilities {
		if c.Metadata.Name != "anotify-fix" {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, "推完就收工") || !strings.Contains(body, "gh pr checks") {
			t.Fatalf("%s 的 prompt 没有「推完就收工、不要轮询 gh pr checks」", c.Metadata.Name)
		}
	}
}

// TestIssueFixRemoteBranchCheckDistinguishesQueryFailure：judge 用 `git ls-remote` 判「分支有没有推到
// origin」，但空输出既可能是「没推」也可能是「查询失败」。#868 的 implement 明明推了（远端有
// 8b1faf5b），一次网络失败就被判 stuck。判据同 #857：只有拿到明确否定才下结论，查询失败就大声退出。
func TestIssueFixRemoteBranchCheckDistinguishesQueryFailure(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	checked := 0
	for _, c := range res.Capabilities {
		name := c.Metadata.Name
		if name != "anotify-fix" && !strings.Contains(name, "-implement-") {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, `branch_on_remote "$branch"`) {
			t.Fatalf("%s 的判定没有用 branch_on_remote（裸 ls-remote 会把查询失败当成没推送）", name)
		}
		if strings.Contains(body, `[ -z "$(git ls-remote`) {
			t.Fatalf("%s 还留着裸 ls-remote 判空", name)
		}
		if !strings.Contains(body, "无法确认分支是否推送") {
			t.Fatalf("%s 的 branch_on_remote 没有「查询失败就大声退出」的分支", name)
		}
		checked++
	}
	if checked < 12 {
		t.Fatalf("只检查了 %d 个能力，守卫会空转", checked)
	}
}

// TestIssueFixPromptsMergeMainAndForbidExplanatoryComments：#598/#863 的 implement 本地跑棘轮全绿
// （目录 0 个超基线），合入最新 main 后却红 —— e2e/suites 与 web-src/pages 顶在基线上，agent
// 跑的是「分支 + 检出时的 main」，看不到 CI 判的那棵树。这条锁住 prompt 里的两句话：
// 先 merge 再跑检查、不写解释性注释（加了就在同目录删等量）。
func TestIssueFixPromptsMergeMainAndForbidExplanatoryComments(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	checked := 0
	for _, c := range res.Capabilities {
		name := c.Metadata.Name
		if name != "anotify-fix" && !strings.Contains(name, "-implement-") {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		for _, want := range []string{"git merge origin/$BASE_BRANCH", "不写解释性注释", "同一目录"} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s 的 prompt 缺少 %q", name, want)
			}
		}
		checked++
	}
	if checked < 12 {
		t.Fatalf("只检查了 %d 个能力，守卫会空转", checked)
	}
}

// TestIssueFixReadsIssueCommentsWithRetry：gh 的 TLS 抖动会让 `gh issue view` 非零退出，
// 2026-12-04 两次 fix 因此在 10 秒内判失败（脚本本身拒绝盲修是对的，但一次抖动不该杀掉整跳）。
func TestIssueFixReadsIssueCommentsWithRetry(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	for _, c := range res.Capabilities {
		if c.Metadata.Name != "anotify-fix" {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, "gh_issue_comments") {
			t.Fatalf("%s 读 issue 评论没有重试包装", c.Metadata.Name)
		}
		if !strings.Contains(body, "连续 4 次") {
			t.Fatalf("%s 的重试没有「连续多次失败才退出」的判据", c.Metadata.Name)
		}
	}
}

func TestIssueFixTriageFailureReachesRecord(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	var triage, record *artifact.Artifact
	for _, c := range res.Capabilities {
		switch {
		case c.Metadata.Name == "anotify-triage":
			triage = c
		case c.Metadata.Name == "anotify-record":
			record = c
		}
	}
	if triage == nil || record == nil {
		t.Fatalf("示例链缺 triage/record 能力：triage=%v record=%v", triage != nil, record != nil)
	}
	fb := triage.Spec.Lifecycle.OnFailure
	if fb == nil {
		t.Fatalf("%s 没有 lifecycle.onFailure：平台超时/掉线终结这一跳时链停在 failed，账本上一条记录都没有（#1040）",
			triage.Metadata.Name)
	}
	if fb.To != record.Metadata.Name {
		t.Fatalf("%s.onFailure.to = %q，失败时落不到 %q", triage.Metadata.Name, fb.To, record.Metadata.Name)
	}
	reachable := false
	for _, next := range triage.Spec.Next {
		if next == record.Metadata.Name {
			reachable = true
		}
	}
	if !reachable {
		t.Fatalf("%s.next 里没有 %q：兜底目标不可达，装包期就会被判成 unreachable",
			triage.Metadata.Name, record.Metadata.Name)
	}
	for _, want := range []string{protocol.ReasonTimeout, protocol.ReasonNoProgress, protocol.ReasonMaxAttemptsExceeded} {
		covered := false
		for _, reason := range fb.Reasons {
			if reason == want {
				covered = true
			}
		}
		if !covered {
			t.Fatalf("%s.onFailure.reasons = %v 缺 %s：这个码失败时不会派 record", triage.Metadata.Name, fb.Reasons, want)
		}
	}
	if outcome, _ := fb.Params["outcome"].(string); outcome == "" {
		t.Fatalf("%s.onFailure.params 没有 outcome：兜底落账时 record 只能记成 unknown", triage.Metadata.Name)
	}
	findings, _ := fb.Params["findings"].(string)
	for _, want := range []string{"triage 失败", "artifacts/agent.log", "trace"} {
		if !strings.Contains(findings, want) {
			t.Fatalf("%s.onFailure.params.findings = %q 缺 %q：拿到结论也指不到现场", triage.Metadata.Name, findings, want)
		}
	}

	var recordSchema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(record.Spec.Params, &recordSchema); err != nil {
		t.Fatalf("%s.params 不是对象: %v", record.Metadata.Name, err)
	}
	body := triage.Spec.Run.Files[triage.Spec.Run.Entrypoint]
	emit := "emit_event triage-failed '" + record.Metadata.Name + "'"
	at := strings.Index(body, emit)
	if at < 0 {
		t.Fatalf("%s 的脚本没有在判失败时 emit 一条 %s（幂等 id triage-failed）：脚本自己 exit 1 的路径仍然绕开出口（#1040）\n%s",
			triage.Metadata.Name, record.Metadata.Name, body)
	}
	call := body[at:]
	if end := strings.Index(call, "\n}"); end >= 0 {
		call = call[:end]
	}
	for _, key := range []string{"repo", "issue", "outcome", "findings"} {
		if _, ok := recordSchema.Properties[key]; !ok {
			t.Fatalf("%s.params 没声明 %q：triage 的兜底 emit 会被当成未声明键剪掉", record.Metadata.Name, key)
		}
		if !strings.Contains(call, "--arg "+key+" ") && !strings.Contains(call, "--argjson "+key+" ") {
			t.Fatalf("%s 的兜底 emit 没带 %q（载荷形状与 record 的 params 不一致）：\n%s", triage.Metadata.Name, key, call)
		}
	}
	if n := strings.Count(body, "exit 1"); n != 1 {
		t.Fatalf("%s 的脚本里有 %d 处 exit 1，只允许 fail_record 内那一处：其余路径判失败时不会留记录（#1040）",
			triage.Metadata.Name, n)
	}

	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("没有 sh，无法校验脚本语法：%v", err)
	}
	path := filepath.Join(t.TempDir(), "run.sh")
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatalf("write: %v", err)
	}
	if out, err := exec.Command(sh, "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("sh -n 失败：%v\n%s", err, out)
	}
}

// TestIssueFixReviewPreCheckRetriesGh：#907 的 review 失败于 resume_precheck_failed——
// preCheck 里的 `gh pr view` 一次 TLS 抖动输出空串，`[ "" = OPEN ]` 恒假，于是「PR 还开着」
// 被判成不满足。续跑被误拒（PR 908 当时确实是 OPEN）。
func TestIssueFixReviewPreCheckRetriesGh(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	for _, c := range res.Capabilities {
		if c.Metadata.Name != "anotify-review" {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		run := c.Spec.Lifecycle.Resume.PreCheck[0].Run
		if strings.Contains(run, `2>/dev/null)" = OPEN ]`) {
			t.Fatalf("review 的 preCheck 仍是「单次 gh + 判空」，一次抖动就会误拒续跑：%q", run)
		}
		if !strings.Contains(run, "for i in 1 2 3") || !strings.Contains(body, "fetch_origin \"${branch:-$BASE_BRANCH}\"") {
			t.Fatalf("review 的 preCheck 没有重试，或取不到 head_sha 时没有先按分支 fetch：%q", run)
		}
	}
}

func TestIssueFixTimeoutValues(t *testing.T) {
	const dir = "../../examples/playbooks/issue-fix"
	checkTimeouts := func(label string, res *RenderResult, implement, fix, merge int) {
		t.Helper()
		seen := map[string]bool{}
		implementCount := 0
		for _, c := range res.Capabilities {
			name := c.Metadata.Name
			switch {
			case strings.Contains(name, "-implement-"):
				seen["implement"] = true
				implementCount++
				if c.Spec.Lifecycle.TimeoutSec != implement {
					t.Fatalf("%s: %s 的 timeoutSec=%d，期望 %d", label, name, c.Spec.Lifecycle.TimeoutSec, implement)
				}
				if c.Spec.Lifecycle.IdleTimeoutSec == nil || *c.Spec.Lifecycle.IdleTimeoutSec != 1800 {
					t.Fatalf("%s: %s 的 idleTimeoutSec 必须保持 1800 作为挂死防线", label, name)
				}
			case name == "anotify-fix":
				seen["fix"] = true
				if c.Spec.Lifecycle.TimeoutSec != fix {
					t.Fatalf("%s: %s 的 timeoutSec=%d，期望 %d", label, name, c.Spec.Lifecycle.TimeoutSec, fix)
				}
				if c.Spec.Lifecycle.IdleTimeoutSec == nil || *c.Spec.Lifecycle.IdleTimeoutSec != 1800 {
					t.Fatalf("%s: %s 的 idleTimeoutSec 必须保持 1800", label, name)
				}
			case name == "anotify-review":
				seen["review"] = true
				if c.Spec.Lifecycle.TimeoutSec != 5400 {
					t.Fatalf("%s: %s 的 timeoutSec=%d，期望 5400", label, name, c.Spec.Lifecycle.TimeoutSec)
				}
			case name == "anotify-triage":
				if c.Spec.Lifecycle.TimeoutSec != 1800 {
					t.Fatalf("%s: %s 的 timeoutSec=%d，期望 1800", label, name, c.Spec.Lifecycle.TimeoutSec)
				}
				seen["triage"] = true
			case name == "anotify-record":
				if c.Spec.Lifecycle.TimeoutSec != 5400 {
					t.Fatalf("%s: %s 的 timeoutSec=%d，期望 5400", label, name, c.Spec.Lifecycle.TimeoutSec)
				}
				seen["record"] = true
			case name == "anotify-merge":
				seen["merge"] = true
				if c.Spec.Lifecycle.TimeoutSec != merge {
					t.Fatalf("%s: %s 的 timeoutSec=%d，期望 %d", label, name, c.Spec.Lifecycle.TimeoutSec, merge)
				}
				if c.Spec.Lifecycle.IdleTimeoutSec == nil || *c.Spec.Lifecycle.IdleTimeoutSec != 1800 {
					t.Fatalf("%s: %s 的 idleTimeoutSec 必须保持 1800", label, name)
				}
			case name == "anotify-release-fix":
				if c.Spec.Lifecycle.TimeoutSec != 7200 {
					t.Fatalf("%s: %s 的 timeoutSec=%d，期望 7200", label, name, c.Spec.Lifecycle.TimeoutSec)
				}
				seen["release-fix"] = true
			case name == "anotify-nightly-fix":
				if c.Spec.Lifecycle.TimeoutSec != 3600 {
					t.Fatalf("%s: %s 的 timeoutSec=%d，不应被本次调时改动（3600）", label, name, c.Spec.Lifecycle.TimeoutSec)
				}
				seen["nightly-fix"] = true
			}
		}
		if implementCount == 0 || !seen["fix"] || !seen["review"] || !seen["triage"] || !seen["record"] ||
			!seen["merge"] || !seen["release-fix"] || !seen["nightly-fix"] {
			t.Fatalf("%s: 超时断言没覆盖到全部能力：implement=%d seen=%v", label, implementCount, seen)
		}
	}

	checkTimeouts("default", loadExample(t, dir), 7200, 7200, 7200)
	checkTimeouts("custom", loadExample(t, dir, map[string]any{
		"implementTimeoutSec": 8100,
		"fixTimeoutSec":       6600,
		"mergeTimeoutSec":     7800,
	}), 8100, 6600, 7800)

	pkg := loadExamplePackage(t, dir)
	boundary := mustRender(t, pkg, map[string]any{
		"project":             "anotify",
		"repo":                "zzjcool/anotify",
		"implementTimeoutSec": 1,
		"fixTimeoutSec":       86400,
		"mergeTimeoutSec":     86400,
	})
	checkTimeouts("bounds", boundary, 1, 86400, 86400)

	for _, tc := range []struct {
		key   string
		value any
	}{
		{"implementTimeoutSec", 0},
		{"implementTimeoutSec", -1},
		{"implementTimeoutSec", 86401},
		{"implementTimeoutSec", "abc"},
		{"implementTimeoutSec", ""},
		{"implementTimeoutSec", "7200"},
		{"fixTimeoutSec", 0},
		{"fixTimeoutSec", -1},
		{"fixTimeoutSec", 86401},
		{"fixTimeoutSec", "abc"},
		{"fixTimeoutSec", ""},
		{"fixTimeoutSec", "7200"},
		{"mergeTimeoutSec", 0},
		{"mergeTimeoutSec", -1},
		{"mergeTimeoutSec", 86401},
		{"mergeTimeoutSec", "abc"},
		{"mergeTimeoutSec", ""},
		{"mergeTimeoutSec", "7200"},
	} {
		vals := map[string]any{"project": "anotify", "repo": "zzjcool/anotify", tc.key: tc.value}
		assertCode(t, renderErr(t, pkg, vals), CodeValuesInvalid)
	}
}

func TestIssueFixTimeoutValueChangePlansUpgrade(t *testing.T) {
	const dir = "../../examples/playbooks/issue-fix"
	pkg := loadExamplePackage(t, dir)
	base := map[string]any{"project": "anotify", "repo": "zzjcool/anotify"}
	oldRes, err := Render(pkg, base)
	if err != nil {
		t.Fatalf("Render default: %v", err)
	}
	old := findCap(oldRes.Capabilities, "anotify-implement-web")
	if old == nil {
		t.Fatal("默认渲染缺 anotify-implement-web")
	}
	fold, err := artifact.FoldKey(old)
	if err != nil {
		t.Fatalf("FoldKey: %v", err)
	}
	oldV1 := *old
	oldV1.Metadata.Version = 1
	digest, err := artifact.Digest(&oldV1)
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	ex := newFakeExisting().withCap("anotify-implement-web", 1, fold, digest, old.Spec.Next...)
	changed := map[string]any{
		"project":             "anotify",
		"repo":                "zzjcool/anotify",
		"implementTimeoutSec": 8100,
	}
	plan, err := Plan(pkg, changed, ex)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	upgraded := false
	for _, up := range plan.Upgraded {
		if up.Capability == "anotify-implement-web" && up.From == 1 && up.To == 2 {
			upgraded = true
		}
	}
	if !upgraded {
		t.Fatalf("改 implementTimeoutSec 后重装应升级为新版本，实际 upgraded=%+v", plan.Upgraded)
	}
	for _, ref := range plan.Skipped.Capabilities {
		if ref == "anotify-implement-web@1" {
			t.Fatalf("改了超时值却把旧能力当成 skipped 复用：%+v", plan.Skipped.Capabilities)
		}
	}
}
