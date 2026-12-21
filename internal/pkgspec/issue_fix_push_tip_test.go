package pkgspec

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func singleBranchFlow(t *testing.T) *issueFlow {
	t.Helper()
	f := newIssueFlow(t)
	runFlowGit(t, f.repoDir, "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	return f
}

func commitAndPushModules(t *testing.T, f *issueFlow, doc map[string]any) {
	t.Helper()
	writeModulesJSON(t, f.repoDir, doc)
	runFlowGit(t, f.repoDir, "add", "-A")
	runFlowGit(t, f.repoDir, "commit", "-q", "-m", "modules")
	runFlowGit(t, f.repoDir, "push", "-q", "origin", "main")
}

func TestIssueFixImplementSingleBranchCloneAfterInPlaceFixEmitsReview(t *testing.T) {
	f := singleBranchFlow(t)
	commitAndPushModules(t, f, map[string]any{
		"modules": []any{
			map[string]any{"area": "web", "agents": "web-src/AGENTS.md", "verify": []any{"test -f fixed.txt"}},
		},
		"commonGuards": []any{},
	})
	countFile := filepath.Join(f.root, "pi-count")
	writeFlowStub(t, f, "pi", `#!/bin/sh
last=
for a in "$@"; do last=$a; done
printf '%s' "$last" > "$PI_PROMPT_LOG"
n=0
if [ -f "$PI_COUNT" ]; then n=$(cat "$PI_COUNT"); fi
n=$((n + 1))
printf '%s\n' "$n" > "$PI_COUNT"
branch=$(git rev-parse --abbrev-ref HEAD)
if [ "$n" -eq 1 ]; then
  echo impl > impl.txt
else
  echo fixed > fixed.txt
fi
git add -A
git commit -q -m "impl-$n"
git push -q origin "HEAD:$branch"
printf '{"ok":true,"pr":"%s","branch":"%s","reason":"done"}\n' "$PI_PR_URL" "$branch" > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
`)
	prURL := "https://github.com/acme/repo/pull/1259"
	run := f.run("anotify-implement", map[string]string{
		"repo": "acme/repo", "issue": "1259", "round": "1", "area": "web", "areas": "web", "touchesShared": "false",
	}, map[string]string{
		"PI_COUNT": countFile, "PI_PR_URL": prURL,
	})
	if run.exit != 0 {
		t.Fatalf("单分支 clone 原地修复后退出 %d\n%s", run.exit, run.output)
	}
	rawCount, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("读 agent 调用次数: %v", err)
	}
	if strings.TrimSpace(string(rawCount)) != "2" {
		t.Fatalf("agent 调用 %q 次，期望首轮 + 门禁红原地修共 2 次\n%s", rawCount, run.output)
	}
	if !strings.Contains(run.output, "门禁红了，第 1/2 次") {
		t.Fatalf("没有走门禁红原地修路径：\n%s", run.output)
	}
	branch := "pi-subagent/issue-1259-web-r1"
	cmd := exec.Command("git", "-C", f.repoDir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch)
	if err := cmd.Run(); err == nil {
		t.Fatalf("单分支 clone 竟然存在 origin/%s 远端跟踪 ref，测试场景不成立", branch)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-review" {
		t.Fatalf("原地修复并推送后应 emit review，实际 %+v\n%s", run.emits, run.output)
	}
	if got, _ := run.emits[0].data["branch"].(string); got != branch {
		t.Fatalf("emit review 的 branch=%q，期望 %q", got, branch)
	}
}

func TestIssueFixImplementLocalAheadStillStuck(t *testing.T) {
	f := singleBranchFlow(t)
	writeFlowStub(t, f, "pi", `#!/bin/sh
last=
for a in "$@"; do last=$a; done
printf '%s' "$last" > "$PI_PROMPT_LOG"
branch=$(git rev-parse --abbrev-ref HEAD)
echo impl > impl.txt
git add -A
git commit -q -m "impl"
git push -q origin "HEAD:$branch"
echo local > local-only.txt
git add -A
git commit -q -m "local only"
printf '{"ok":true,"pr":"%s","branch":"%s","reason":"done"}\n' "$PI_PR_URL" "$branch" > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
`)
	run := f.run("anotify-implement", map[string]string{
		"repo": "acme/repo", "issue": "1259", "round": "1", "area": "web", "areas": "web", "touchesShared": "false",
	}, map[string]string{
		"PI_PR_URL": "https://github.com/acme/repo/pull/1259",
	})
	if run.exit != 0 {
		t.Fatalf("本地领先远端应正常 emit record(stuck)，实际退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "implement-stuck" {
		t.Fatalf("本地领先远端应 emit record(implement-stuck)，实际 %+v\n%s", run.emits, run.output)
	}
	findings, _ := run.emits[0].data["findings"].(string)
	if !strings.Contains(findings, "原地修复后 commit 没有推到 origin/pi-subagent/issue-1259-web-r1") {
		t.Fatalf("findings=%q 缺未推送判据", findings)
	}
}

func TestIssueFixImplementFinalTipCheckQueryFailureExits(t *testing.T) {
	f := singleBranchFlow(t)
	writeFlowStub(t, f, "sleep", "#!/bin/sh\nexit 0\n")
	installGitWrapper(t, f, `case " $* " in
  *" ls-remote --heads origin pi-subagent/"*)
    if [ -e "$LS_REMOTE_MARKER" ]; then
      echo "simulated ls-remote failure" >&2
      exit 128
    fi
    : > "$LS_REMOTE_MARKER"
    ;;
esac
`)
	run := f.run("anotify-implement", map[string]string{
		"repo": "acme/repo", "issue": "1259", "round": "1", "area": "web", "areas": "web", "touchesShared": "false",
	}, map[string]string{
		"PI_MODE": "implement", "PI_PR_URL": "https://github.com/acme/repo/pull/1259",
		"GIT_LOG":          filepath.Join(f.root, "git.log"),
		"LS_REMOTE_MARKER": filepath.Join(f.root, "ls-remote-seen"),
	})
	if run.exit == 0 {
		t.Fatalf("收尾 ls-remote 连续失败时不该判成功，退出 0\n%s", run.output)
	}
	if !strings.Contains(run.output, "无法确认分支是否推送") {
		t.Fatalf("收尾 ls-remote 查询失败应大声退出，实际输出：\n%s", run.output)
	}
	if len(run.emits) != 0 {
		t.Fatalf("查询失败不该猜成 stuck/success 并 emit，实际 %+v\n%s", run.emits, run.output)
	}
}
