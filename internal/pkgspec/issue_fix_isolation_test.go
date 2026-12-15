package pkgspec

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIssueFixPublishIsolation(t *testing.T) {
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
		b, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		files[rel] = string(b)
		return nil
	})
	pkg, err := Parse(files)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := CheckPublishConcurrencyIsolation(pkg); err != nil {
		t.Fatalf("issue-fix 发布期隔离检查未过：%v", err)
	}
}

func TestIssueFixWorktreeOpsUseRetryHelper(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	n := 0
	for _, c := range res.Capabilities {
		if strings.Contains(c.Metadata.Name, "-nightly-") || strings.Contains(c.Metadata.Name, "-release-") || c.Metadata.Name == "anotify-record" {
			continue
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		for _, want := range []string{"worktree_add()", "worktree_remove()", "worktree_add "} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s 的脚本缺 %q：并发 worktree add/remove 没有重试", c.Metadata.Name, want)
			}
		}
		if got := strings.Count(body, `git -C "$repo_dir" worktree add `); got != 1 {
			t.Fatalf("%s 有 %d 处直接调用 git worktree add（应只在 worktree_add 的重试循环里）", c.Metadata.Name, got)
		}
		if got := strings.Count(body, `git -C "$repo_dir" worktree remove `); got != 1 {
			t.Fatalf("%s 有 %d 处直接调用 git worktree remove（应只在 worktree_remove 的重试循环里）", c.Metadata.Name, got)
		}
		n++
	}
	if n < 4 {
		t.Fatalf("只检查了 %d 个能力，守卫会空转", n)
	}
}

func installGitWrapper(t *testing.T, f *issueFlow, body string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("没有 git：%v", err)
	}
	wrapper := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$GIT_LOG\"\n" + body + "\nexec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatalf("写 git wrapper：%v", err)
	}
}

func TestIssueFixWorktreeAddAndRemoveRetryGitLock(t *testing.T) {
	f := newIssueFlow(t)
	installGitWrapper(t, f, `case " $* " in
  *" worktree add "*)
    if [ ! -e "$GIT_FAIL_ADD" ]; then
      : > "$GIT_FAIL_ADD"
      echo "fatal: Unable to create '$REPO_DIR/.git/index.lock': File exists." >&2
      exit 128
    fi
    ;;
  *" worktree remove "*)
    if [ ! -e "$GIT_FAIL_REMOVE" ]; then
      : > "$GIT_FAIL_REMOVE"
      echo "fatal: Unable to create '$REPO_DIR/.git/index.lock': File exists." >&2
      exit 128
    fi
    ;;
esac
`)
	gitLog := filepath.Join(f.root, "git.log")
	run := f.run("anotify-implement-web", map[string]string{
		"repo": "acme/repo", "issue": "1234", "round": "1", "areas": "web", "touchesShared": "false",
	}, map[string]string{
		"PI_MODE": "implement", "PI_PR_URL": "https://github.com/acme/repo/pull/1242",
		"GIT_LOG": gitLog, "GIT_FAIL_ADD": filepath.Join(f.root, "fail-add"), "GIT_FAIL_REMOVE": filepath.Join(f.root, "fail-remove"),
	})
	if run.exit != 0 {
		t.Fatalf("worktree add/remove 首次撞锁后重试应成功，退出 %d\n%s", run.exit, run.output)
	}
	for _, want := range []string{"git worktree add 第 1 次失败", "git worktree remove 第 1 次失败", "index.lock"} {
		if !strings.Contains(run.output, want) {
			t.Fatalf("重试日志缺 %q（失败 stderr 必须可见）：\n%s", want, run.output)
		}
	}
	raw, _ := os.ReadFile(gitLog)
	if strings.Count(string(raw), "worktree add") < 2 || strings.Count(string(raw), "worktree remove") < 2 {
		t.Fatalf("worktree add/remove 没有真的重试：\n%s", raw)
	}
}

func TestIssueFixWorktreeAddFailureLogsGitStderr(t *testing.T) {
	f := newIssueFlow(t)
	installGitWrapper(t, f, `case " $* " in
  *" worktree add "*)
    echo "fatal: Unable to create '$REPO_DIR/.git/index.lock': File exists." >&2
    exit 128
    ;;
esac
`)
	run := f.run("anotify-implement-web", map[string]string{
		"repo": "acme/repo", "issue": "1234", "round": "1", "areas": "web", "touchesShared": "false",
	}, map[string]string{
		"PI_MODE": "implement", "PI_PR_URL": "https://github.com/acme/repo/pull/1242",
		"GIT_LOG": filepath.Join(f.root, "git.log"),
	})
	if run.exit == 0 {
		t.Fatalf("worktree add 连续失败仍应让脚本失败：\n%s", run.output)
	}
	for _, want := range []string{"git worktree add 连续 2 次失败", "index.lock"} {
		if !strings.Contains(run.output, want) {
			t.Fatalf("最终失败日志缺 %q（git stderr 必须打出来）：\n%s", want, run.output)
		}
	}
}
