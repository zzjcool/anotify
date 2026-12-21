package pkgspec

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func issueFixScript(t *testing.T, suffix string) string {
	t.Helper()
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	for _, c := range res.Capabilities {
		if strings.HasSuffix(c.Metadata.Name, suffix) {
			return c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		}
	}
	t.Fatalf("issue-fix 里没有 %s 能力", suffix)
	return ""
}

func shFuncBlock(t *testing.T, body, name string) string {
	t.Helper()
	head := "\n" + name + "() {\n"
	start := strings.Index(body, head)
	if start < 0 {
		t.Fatalf("脚本里没有 %s 函数：退出后的门禁清单只能沿用开工时算的那一份（#1050）", name)
	}
	inner := body[start+len(head):]
	end := strings.Index(inner, "\n}\n")
	if end < 0 {
		t.Fatalf("%s 函数没有收尾", name)
	}
	return name + "() {\n" + inner[:end] + "\n}\n"
}

func moduleAgentsSetup(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, "modules=.anotify/modules.json\n")
	if start < 0 {
		t.Fatal("脚本里没有 modules=.anotify/modules.json")
	}
	tail := body[start:]
	end := strings.Index(tail, "if [ -n \"$module_agents\" ]; then")
	if end < 0 {
		t.Fatal("脚本里没有 module_agents 解析后的分支")
	}
	return tail[:end]
}

func runSh(t *testing.T, dir, script string) (string, error) {
	t.Helper()
	shell := openShell(t)
	cmd := exec.Command(shell.path, "-c", script)
	cmd.Dir = dir
	return runStrict(t, shell, "runSh 的脚本", cmd)
}

func writeModulesJSON(t *testing.T, dir string, doc map[string]any) {
	t.Helper()
	p := filepath.Join(dir, ".anotify", "modules.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("建 .anotify 目录: %v", err)
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("序列化 modules.json: %v", err)
	}
	if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
		t.Fatalf("写 modules.json: %v", err)
	}
}

func writeGoModule(t *testing.T, dir string) {
	t.Helper()
	files := map[string]string{
		"go.mod":            "module tmpmod\n\ngo 1.21\n",
		"pkg/a/a.go":        "package a\n\nfunc A() int { return 1 }\n",
		"pkg/a/a_test.go":   "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tif A() != 1 {\n\t\tt.Fatal(\"nope\")\n\t}\n}\n",
		"pkg/bad/b.go":      "package bad\n\nfunc B() int { return 1 }\n",
		"pkg/bad/b_test.go": "package bad\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) {\n\tt.Fatal(\"boom\")\n}\n",
	}
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("建目录 %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("写 %s: %v", rel, err)
		}
	}
}

func TestIssueFixRerunGatesRecomputeFromWorktreeModules(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	checked := 0
	for _, c := range res.Capabilities {
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, "模块门禁") {
			continue
		}
		checked++
		for _, want := range []string{"gate_list() {", "rerun_gates() {", ".verify[]?"} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s 的脚本缺少 %q：退出后只会沿用它开工时算的那一份清单（#1050）", c.Metadata.Name, want)
			}
		}
		if c.Metadata.Name == "anotify-implement" && !strings.Contains(body, ".commonGuards[]?") {
			t.Fatalf("%s 重算清单时漏了 commonGuards", c.Metadata.Name)
		}
		if strings.Contains(body, `.verify[]?' "$modules" >> "$verify_file"`) {
			t.Fatalf("%s 还在把开工时算的清单 append 成快照（#1050）", c.Metadata.Name)
		}
		marker := `if [ ! -f "$verdict" ]`
		at := strings.Index(body, marker)
		if at < 0 {
			t.Fatalf("%s 里找不到裁决文件检查（%s）：守卫会空转", c.Metadata.Name, marker)
		}
		tail := body[at:]
		if !strings.Contains(tail, "rerun_gates") {
			t.Fatalf("%s agent 退出后没有重算门禁清单", c.Metadata.Name)
		}
		if strings.Contains(tail, "$area_verify") {
			t.Fatalf("%s 退出后仍在跑开工时的快照：agent 合法删掉一个包并同步改 .anotify/modules.json 也会被判 stuck（#1050）",
				c.Metadata.Name)
		}
	}
	if checked < 2 {
		t.Fatalf("只检查了 %d 个能力，守卫会空转", checked)
	}
}

func TestIssueFixGateListComesFromWorktreeModules(t *testing.T) {
	t.Run("单模块按 area 取 verify 与 commonGuards", func(t *testing.T) {
		body := issueFixScript(t, "-implement")
		dir := t.TempDir()
		writeModulesJSON(t, dir, map[string]any{
			"modules": []any{
				map[string]any{"area": "server", "agents": "internal/server/AGENTS.md", "verify": []any{"go test ./internal/gone/... -count=1"}},
			},
			"commonGuards": []any{"node scripts/check-agents.mjs"},
		})
		script := "set -eu\narea=server\nareas=server\n" +
			moduleAgentsSetup(t, body) + shFuncBlock(t, body, "gate_list") + "\ngate_list\n"
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("gate_list 执行失败：%v\n%s", err, out)
		}
		want := "go test ./internal/gone/... -count=1\nnode scripts/check-agents.mjs\n"
		if out != want {
			t.Fatalf("清单不是按 worktree 的 modules.json 算的：\n got %q\nwant %q", out, want)
		}
	})

	t.Run("cross 取 areas 并集", func(t *testing.T) {
		body := issueFixScript(t, "-implement")
		dir := t.TempDir()
		writeModulesJSON(t, dir, map[string]any{
			"modules": []any{
				map[string]any{"area": "server", "agents": "internal/server/AGENTS.md", "verify": []any{"go test ./internal/server/... -count=1"}},
				map[string]any{"area": "store", "agents": "internal/store/AGENTS.md", "verify": []any{"go test ./internal/store/... -count=1"}},
			},
			"commonGuards": []any{"node scripts/check-pr-comments.mjs"},
		})
		script := "set -eu\narea=cross\nareas=server,store\n" +
			moduleAgentsSetup(t, body) + shFuncBlock(t, body, "gate_list") + "\ngate_list\n"
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("cross 的 gate_list 执行失败：%v\n%s", err, out)
		}
		want := "go test ./internal/server/... -count=1\ngo test ./internal/store/... -count=1\nnode scripts/check-pr-comments.mjs\n"
		if out != want {
			t.Fatalf("cross 清单不对：\n got %q\nwant %q", out, want)
		}
	})

	t.Run("fix 单模块带合并 main 的门禁第一条", func(t *testing.T) {
		body := issueFixScript(t, "-fix")
		dir := t.TempDir()
		writeModulesJSON(t, dir, map[string]any{
			"modules": []any{
				map[string]any{"area": "server", "agents": "internal/server/AGENTS.md", "verify": []any{"go test ./internal/server/... -count=1"}},
			},
		})
		script := "set -eu\nBASE_BRANCH=main\narea=server\nareas=server\nmodules=.anotify/modules.json\nmodules_rel=.anotify/modules.json\n" +
			shFuncBlock(t, body, "gate_list") + "\ngate_list\n"
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("fix 的 gate_list 执行失败：%v\n%s", err, out)
		}
		want := "git fetch -q origin \"+refs/heads/main:refs/remotes/origin/main\" && git merge --no-edit \"origin/main\"\ngo test ./internal/server/... -count=1\n"
		if out != want {
			t.Fatalf("fix 清单不对：\n got %q\nwant %q", out, want)
		}
	})

	t.Run("fix 未绑定模块只跑合并 main", func(t *testing.T) {
		body := issueFixScript(t, "-fix")
		dir := t.TempDir()
		writeModulesJSON(t, dir, map[string]any{"modules": []any{}})
		script := "set -eu\nBASE_BRANCH=main\narea=\nareas=\nmodules=.anotify/modules.json\nmodules_rel=.anotify/modules.json\n" +
			shFuncBlock(t, body, "gate_list") + "\ngate_list\n"
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("未绑定模块的 gate_list 执行失败：%v\n%s", err, out)
		}
		want := "git fetch -q origin \"+refs/heads/main:refs/remotes/origin/main\" && git merge --no-edit \"origin/main\"\n"
		if out != want {
			t.Fatalf("未绑定模块的清单不对：\n got %q\nwant %q", out, want)
		}
	})
}

func TestIssueFixImplementResolvesModuleAgentsByArea(t *testing.T) {
	body := issueFixScript(t, "-implement")
	setup := moduleAgentsSetup(t, body)
	dir := t.TempDir()
	writeModulesJSON(t, dir, map[string]any{
		"modules": []any{
			map[string]any{"area": "server", "agents": "internal/server/AGENTS.md", "verify": []any{"true"}},
			map[string]any{"area": "store", "agents": "internal/store/AGENTS.md", "verify": []any{"true"}},
		},
	})
	t.Run("单模块 area 从 modules.json 解析 agents", func(t *testing.T) {
		script := "set -eu\narea=server\nareas=server\n" + setup + "printf '%s\\n' \"$module_agents\"\n"
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("解析 module_agents 失败：%v\n%s", err, out)
		}
		if out != "internal/server/AGENTS.md\n" {
			t.Fatalf("module_agents=%q，期望 internal/server/AGENTS.md", out)
		}
	})
	t.Run("area=cross 时 module_agents 为空走跨模块分支", func(t *testing.T) {
		script := "set -eu\narea=cross\nareas=server,store\n" + setup + "printf '%s|%s\\n' \"${module_agents:-}\" \"$area\"\n"
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("area=cross 解析失败：%v\n%s", err, out)
		}
		if out != "|cross\n" {
			t.Fatalf("area=cross 的 module_agents 解析结果 %q，期望空", out)
		}
	})
	t.Run("未知 area 报没有可用的模块约定", func(t *testing.T) {
		script := "set -eu\narea=frontend\nareas=frontend\n" + setup + "printf '%s\\n' \"$module_agents\"\n"
		out, err := runSh(t, dir, script)
		if err == nil {
			t.Fatalf("未知 area 应失败，实际通过：%s", out)
		}
		if !strings.Contains(out, "没有可用的模块约定（area=frontend）") {
			t.Fatalf("未知 area 的失败输出缺模块约定错误：%s", out)
		}
	})
}

func TestIssueFixRerunGatesIgnoresVanishedPackages(t *testing.T) {
	body := issueFixScript(t, "-implement")
	funcs := shFuncBlock(t, body, "pattern_hit") + shFuncBlock(t, body, "verify_applicable") +
		shFuncBlock(t, body, "gate_list") + shFuncBlock(t, body, "rerun_gates")
	dir := t.TempDir()
	writeGoModule(t, dir)
	script := "set -eu\narea=server\nareas=server\nverify_file=" + filepath.Join(dir, "module-verify.txt") +
		"\nlog_file=" + filepath.Join(dir, "agent.log") + "\n" + moduleAgentsSetup(t, body) + funcs +
		"\nif rerun_gates; then echo RERUN_OK; else echo \"RERUN_STUCK $stuck_reason\"; fi\ncat \"$verify_file\"\n"

	t.Run("删掉的包降级为 skipped", func(t *testing.T) {
		writeModulesJSON(t, dir, map[string]any{
			"modules": []any{
				map[string]any{"area": "server", "agents": "internal/server/AGENTS.md", "verify": []any{
					"go test ./pkg/gone/... -count=1",
					"go test ./pkg/a/... -count=1",
				}},
			},
			"commonGuards": []any{},
		})
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("重跑门禁失败：%v\n%s", err, out)
		}
		if !strings.Contains(out, "RERUN_OK") {
			t.Fatalf("匹配不到包的条目把整跳判成 stuck 了：\n%s", out)
		}
		for _, want := range []string{
			"go test ./pkg/gone/... -count=1\ngo test ./pkg/a/... -count=1\n",
			"verify_skipped go test ./pkg/gone/... -count=1\n",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("artifacts 里没有 %q：\n%s", want, out)
			}
		}
	})

	t.Run("包全没了也不判红", func(t *testing.T) {
		writeModulesJSON(t, dir, map[string]any{
			"modules": []any{
				map[string]any{"area": "server", "agents": "internal/server/AGENTS.md", "verify": []any{
					"go test ./pkg/gone/... -count=1",
				}},
			},
			"commonGuards": []any{},
		})
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("重跑门禁失败：%v\n%s", err, out)
		}
		if !strings.Contains(out, "RERUN_OK") {
			t.Fatalf("全部条目都匹配不到包时不该判 stuck：\n%s", out)
		}
		if !strings.Contains(out, "verify_skipped go test ./pkg/gone/... -count=1\n") {
			t.Fatalf("artifacts 里没有 skipped 记录：\n%s", out)
		}
	})

	t.Run("真的失败仍然判红", func(t *testing.T) {
		writeModulesJSON(t, dir, map[string]any{
			"modules": []any{
				map[string]any{"area": "server", "agents": "internal/server/AGENTS.md", "verify": []any{
					"go test ./pkg/bad/... -count=1",
				}},
			},
			"commonGuards": []any{},
		})
		out, err := runSh(t, dir, script)
		if err != nil {
			t.Fatalf("重跑门禁失败：%v\n%s", err, out)
		}
		if !strings.Contains(out, "RERUN_STUCK 模块门禁失败：go test ./pkg/bad/... -count=1") {
			t.Fatalf("门禁真的红了却没判 stuck：\n%s", out)
		}
	})
}
