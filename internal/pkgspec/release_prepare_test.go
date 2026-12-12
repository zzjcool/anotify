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
)

const releaseGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'pr list')
    if [ -n "${GH_EXISTING_PR:-}" ]; then printf '%s\n' "$GH_EXISTING_PR"; fi
    exit 0
    ;;
  'pr create')
    printf '%s\n' "${GH_NEW_PR:-https://github.com/acme/repo/pull/7}"
    exit 0
    ;;
esac
exit 0
`

const releaseAnodeStub = `#!/bin/sh
target=$2
shift 2
datafile=
while [ $# -gt 0 ]; do
  case "$1" in
    --data-file) datafile=$2; shift 2 ;;
    *) shift ;;
  esac
done
printf '%s\n' "$target" > "$EMIT_DIR/target"
if [ -n "$datafile" ]; then cp "$datafile" "$EMIT_DIR/payload.json"; fi
exit 0
`

type releaseFixture struct {
	root    string
	origin  string
	seed    string
	repoDir string
	bin     string
	ghLog   string
	emitDir string
	artDir  string
	tmpDir  string
}

type releaseRun struct {
	exit     int
	output   string
	target   string
	payload  map[string]any
	hasEmit  bool
	ghCalls  []string
	artifact string
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	for _, cmd := range []string{"git", "jq"} {
		if _, err := exec.LookPath(cmd); err != nil {
			t.Fatalf("没有 %s，无法实跑 release-prepare 的脚本: %v", cmd, err)
		}
	}
	root := t.TempDir()
	fx := &releaseFixture{
		root:    root,
		origin:  filepath.Join(root, "origin.git"),
		seed:    filepath.Join(root, "seed"),
		repoDir: filepath.Join(root, "repo"),
		bin:     filepath.Join(root, "bin"),
		ghLog:   filepath.Join(root, "gh.log"),
		emitDir: filepath.Join(root, "emit"),
		artDir:  filepath.Join(root, "artifacts"),
		tmpDir:  filepath.Join(root, "tmp"),
	}
	for _, dir := range []string{fx.bin, fx.emitDir, fx.artDir, fx.tmpDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建 %s: %v", dir, err)
		}
	}
	for _, stub := range []struct{ name, body string }{
		{"gh", releaseGhStub},
		{"anode", releaseAnodeStub},
	} {
		if err := os.WriteFile(filepath.Join(fx.bin, stub.name), []byte(stub.body), 0o755); err != nil {
			t.Fatalf("写 %s stub: %v", stub.name, err)
		}
	}
	gitIn(t, root, "init", "--bare", "-q", fx.origin)
	gitIn(t, root, "init", "-q", "-b", "main", fx.seed)
	gitIn(t, fx.seed, "config", "user.name", "tester")
	gitIn(t, fx.seed, "config", "user.email", "tester@example.com")
	writeFixtureFile(t, filepath.Join(fx.seed, "README.md"), "v1\n")
	writeFixtureFile(t, filepath.Join(fx.seed, "develop.txt"), "d1\n")
	gitIn(t, fx.seed, "add", "-A")
	gitIn(t, fx.seed, "commit", "-q", "-m", "base")
	gitIn(t, fx.seed, "checkout", "-q", "-b", "develop")
	writeFixtureFile(t, filepath.Join(fx.seed, "develop.txt"), "d1 develop\n")
	gitIn(t, fx.seed, "commit", "-q", "-am", "develop work")
	gitIn(t, fx.seed, "remote", "add", "origin", fx.origin)
	gitIn(t, fx.seed, "push", "-q", "origin", "main", "develop")
	gitIn(t, root, "clone", "-q", fx.origin, fx.repoDir)
	gitIn(t, fx.repoDir, "config", "user.name", "tester")
	gitIn(t, fx.repoDir, "config", "user.email", "tester@example.com")
	return fx
}

func writeFixtureFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("写 %s: %v", path, err)
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v（在 %s）失败: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func releasePrepareCapability(t *testing.T) *artifact.Artifact {
	t.Helper()
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	for _, c := range res.Capabilities {
		if c.Metadata.Name == "anotify-release-prepare" {
			return c
		}
	}
	t.Fatalf("渲染后找不到 anotify-release-prepare（有：%v）", capNames(res.Capabilities))
	return nil
}

func runReleasePrepare(t *testing.T, fx *releaseFixture, version string, extraEnv ...string) releaseRun {
	t.Helper()
	capability := releasePrepareCapability(t)
	shell := openShell(t)
	script := filepath.Join(fx.root, "run.sh")
	body := capability.Spec.Run.Files[capability.Spec.Run.Entrypoint]
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("写 run.sh: %v", err)
	}
	env := map[string]string{
		"PATH":                 fx.bin + ":" + os.Getenv("PATH"),
		"HOME":                 fx.root,
		"TMPDIR":               fx.tmpDir,
		"REPO_DIR":             fx.repoDir,
		"ANOTIFY_ARTIFACT_DIR": fx.artDir,
		"EMIT_DIR":             fx.emitDir,
		"GH_LOG":               fx.ghLog,
	}
	for _, key := range sortedKeys(capability.Spec.Run.Env) {
		if value := capability.Spec.Run.Env[key]; !value.IsValueFrom() {
			env[key] = value.Value
		}
	}
	env[protocol.ParamEnvName("repo")] = "acme/repo"
	env[protocol.ParamEnvName("version")] = version
	for _, kv := range extraEnv {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("extraEnv %q 不是 KEY=VALUE", kv)
		}
		env[key] = value
	}
	cmd := exec.Command(shell.path, script)
	cmd.Dir = fx.root
	for _, key := range sortedKeys(env) {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	for _, stale := range []string{
		filepath.Join(fx.emitDir, "target"),
		filepath.Join(fx.emitDir, "payload.json"),
		fx.ghLog,
	} {
		if rmErr := os.Remove(stale); rmErr != nil && !os.IsNotExist(rmErr) {
			t.Fatalf("清上一轮的 %s: %v", stale, rmErr)
		}
	}
	out, err := runStrict(t, shell, capability.Metadata.Name, cmd)
	run := releaseRun{output: out, artifact: fx.artDir}
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("release-prepare 起不来: %v", err)
		}
		run.exit = exitErr.ExitCode()
	}
	if raw, readErr := os.ReadFile(filepath.Join(fx.emitDir, "target")); readErr == nil {
		run.hasEmit = true
		run.target = strings.TrimSpace(string(raw))
		if payload, payloadErr := os.ReadFile(filepath.Join(fx.emitDir, "payload.json")); payloadErr == nil {
			if jsonErr := json.Unmarshal(payload, &run.payload); jsonErr != nil {
				t.Fatalf("emit payload 不是合法 JSON（%v）：%q", jsonErr, payload)
			}
		}
	}
	if raw, readErr := os.ReadFile(fx.ghLog); readErr == nil {
		run.ghCalls = strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	}
	return run
}

func remoteTip(t *testing.T, fx *releaseFixture, branch string) string {
	t.Helper()
	return gitIn(t, fx.origin, "rev-parse", "refs/heads/"+branch)
}

func remoteHasBranch(fx *releaseFixture, branch string) bool {
	cmd := exec.Command("git", "-C", fx.origin, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return cmd.Run() == nil
}

func pushReleaseSideFile(t *testing.T, fx *releaseFixture, relBranch, name, body string) string {
	t.Helper()
	gitIn(t, fx.seed, "fetch", "-q", "origin")
	gitIn(t, fx.seed, "checkout", "-q", "-B", "rel-side", "origin/"+relBranch)
	writeFixtureFile(t, filepath.Join(fx.seed, name), body)
	gitIn(t, fx.seed, "add", "-A")
	gitIn(t, fx.seed, "commit", "-q", "-m", "release side fix")
	gitIn(t, fx.seed, "push", "-q", "origin", "HEAD:refs/heads/"+relBranch)
	return gitIn(t, fx.seed, "rev-parse", "HEAD")
}

func pushDevelopFile(t *testing.T, fx *releaseFixture, name, body string) string {
	t.Helper()
	gitIn(t, fx.seed, "checkout", "-q", "develop")
	writeFixtureFile(t, filepath.Join(fx.seed, name), body)
	gitIn(t, fx.seed, "add", "-A")
	gitIn(t, fx.seed, "commit", "-q", "-m", "develop change")
	gitIn(t, fx.seed, "push", "-q", "origin", "develop")
	return gitIn(t, fx.seed, "rev-parse", "develop")
}

func TestReleasePrepareThreeStates(t *testing.T) {
	const version = "v0.1.0"
	const relBranch = "release/0.1.0"
	fx := newReleaseFixture(t)
	developTip := gitIn(t, fx.seed, "rev-parse", "develop")

	t.Run("①分支不存在则从 source 切出", func(t *testing.T) {
		run := runReleasePrepare(t, fx, version)
		if run.exit != 0 {
			t.Fatalf("切分支退出 %d\n%s", run.exit, run.output)
		}
		if !remoteHasBranch(fx, relBranch) {
			t.Fatalf("远端没有切出 %s\n%s", relBranch, run.output)
		}
		if tip := remoteTip(t, fx, relBranch); tip != developTip {
			t.Fatalf("%s 的 HEAD=%s，期望等于 develop 的 %s（切出来就得是 source 的当前头）", relBranch, tip, developTip)
		}
		if !strings.Contains(run.output, "已从 develop 切出 "+relBranch) || !strings.Contains(run.output, "HEAD="+developTip) {
			t.Fatalf("切出分支的日志没有写明分支名与新 HEAD\n%s", run.output)
		}
		if !run.hasEmit || run.target != "anotify-release-fix" {
			t.Fatalf("切完没有 emit 到 anotify-release-fix：target=%q hasEmit=%v\n%s", run.target, run.hasEmit, run.output)
		}
		if run.payload["branch"] != relBranch || run.payload["pr"] != "https://github.com/acme/repo/pull/7" {
			t.Fatalf("emit 载荷与现场不一致（payload=%v）\n%s", run.payload, run.output)
		}
	})

	t.Run("②已含 source 时复用且不产生提交", func(t *testing.T) {
		run := runReleasePrepare(t, fx, version)
		if run.exit != 0 {
			t.Fatalf("复用退出 %d\n%s", run.exit, run.output)
		}
		if tip := remoteTip(t, fx, relBranch); tip != developTip {
			t.Fatalf("%s 的 HEAD 从 %s 变成 %s：已含 source 时复用不该动分支", relBranch, developTip, tip)
		}
		if !strings.Contains(run.output, "落后 develop 0 个提交") {
			t.Fatalf("复用的日志没有报出落后量 0（复用时必须写明落后多少）\n%s", run.output)
		}
		merges := gitIn(t, fx.origin, "rev-list", "--count", "--merges", "refs/heads/"+relBranch)
		if merges != "0" {
			t.Fatalf("%s 上有 %s 个合并提交：已含 source 时不许合并", relBranch, merges)
		}
	})

	t.Run("③落后则把 source 合入并报出落后量", func(t *testing.T) {
		releaseSide := pushReleaseSideFile(t, fx, relBranch, "CHANGELOG.md", "release notes\n")
		newDevelop := pushDevelopFile(t, fx, "develop.txt", "d2\n")
		run := runReleasePrepare(t, fx, version)
		if run.exit != 0 {
			t.Fatalf("落后一提交时退出 %d\n%s", run.exit, run.output)
		}
		if !strings.Contains(run.output, "落后 develop 1 个提交") {
			t.Fatalf("复用时的落后量没写进日志（期望 1 个提交）\n%s", run.output)
		}
		tip := remoteTip(t, fx, relBranch)
		if tip == releaseSide {
			t.Fatalf("%s 仍停在 %s：落后 1 个提交却什么都没做（#1198 的原始缺陷）\n%s", relBranch, releaseSide, run.output)
		}
		if out, err := exec.Command("git", "-C", fx.origin, "merge-base", "--is-ancestor", newDevelop, "refs/heads/"+relBranch).CombinedOutput(); err != nil {
			t.Fatalf("合入后 %s 仍不含 develop 的 %s: %v\n%s", relBranch, newDevelop, err, out)
		}
		if got := gitIn(t, fx.origin, "rev-list", "--count", releaseSide+"..refs/heads/"+relBranch); got != "2" {
			t.Fatalf("%s 相对 %s 多出 %s 个提交，期望 2（develop 那 1 个 + 1 个合并提交）", relBranch, releaseSide, got)
		}
		if got := gitIn(t, fx.origin, "rev-list", "--count", "--merges", releaseSide+"..refs/heads/"+relBranch); got != "1" {
			t.Fatalf("合入产生了 %s 个合并提交，期望 1", got)
		}
		if !strings.Contains(run.output, "已把 origin/develop 合入 "+relBranch+"：新 HEAD="+tip) {
			t.Fatalf("合入后的日志没写明新 HEAD=%s\n%s", tip, run.output)
		}
		if !run.hasEmit || run.target != "anotify-release-fix" {
			t.Fatalf("合入后没有 emit 到 anotify-release-fix：target=%q\n%s", run.target, run.output)
		}
	})
}

func TestReleasePrepareReuseConflictIsExplicitRed(t *testing.T) {
	const version = "v0.2.0"
	const relBranch = "release/0.2.0"
	fx := newReleaseFixture(t)
	if run := runReleasePrepare(t, fx, version); run.exit != 0 {
		t.Fatalf("切分支退出 %d\n%s", run.exit, run.output)
	}
	releaseSide := pushReleaseSideFile(t, fx, relBranch, "README.md", "release side\n")
	pushDevelopFile(t, fx, "README.md", "develop side\n")

	run := runReleasePrepare(t, fx, version)
	if run.exit != 1 {
		t.Fatalf("冲突时退出 %d，期望 1（显式红）\n%s", run.exit, run.output)
	}
	if !strings.Contains(run.output, "落后 develop 1 个提交") {
		t.Fatalf("冲突的报错里没有落后量\n%s", run.output)
	}
	for _, want := range []string{"合并起冲突", "删掉 " + relBranch + " 重发", "先把 origin/develop 合进它"} {
		if !strings.Contains(run.output, want) {
			t.Fatalf("冲突的报错里没有 %q（决定权要交给人）\n%s", want, run.output)
		}
	}
	if tip := remoteTip(t, fx, relBranch); tip != releaseSide {
		t.Fatalf("冲突后 %s 被改成 %s，期望仍是 %s（不许带着冲突推、也不许 force push）", relBranch, tip, releaseSide)
	}
	if run.hasEmit {
		t.Fatalf("冲突时仍然 emit 到了 %q：解不了冲突不该进入后续步骤", run.target)
	}
}

const releaseGitLsRemoteBrokenStub = `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "ls-remote" ]; then
    echo "fatal: unable to access origin" >&2
    exit 128
  fi
done
exec "$GIT_REAL" "$@"
`

func TestReleasePrepareRemoteProbeFailureIsNotTreatedAsMissingBranch(t *testing.T) {
	const version = "v0.3.0"
	const relBranch = "release/0.3.0"
	fx := newReleaseFixture(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("没有 git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fx.bin, "git"), []byte(releaseGitLsRemoteBrokenStub), 0o755); err != nil {
		t.Fatalf("写 git stub: %v", err)
	}
	run := runReleasePrepare(t, fx, version, "GIT_REAL="+realGit)
	if run.exit != 1 {
		t.Fatalf("探不到远端时退出 %d，期望 1（把 ls-remote 失败当成「分支不存在」会重切已有发布分支）\n%s", run.exit, run.output)
	}
	if !strings.Contains(run.output, "无法确认分支是否存在，不猜") {
		t.Fatalf("ls-remote 失败的报错没有点明无法确认分支存在\n%s", run.output)
	}
	if remoteHasBranch(fx, relBranch) {
		t.Fatalf("探不到远端却照样切出了 %s", relBranch)
	}
}

func TestReleasePrepareDeclaresRepeatableLifecycle(t *testing.T) {
	capability := releasePrepareCapability(t)
	if !capability.Spec.Lifecycle.Idempotent {
		t.Fatalf("release-prepare 现在重跑会收敛到「含最新 source」，lifecycle.idempotent=false 与它自己的行为相反")
	}
	if got := capability.Spec.Lifecycle.EffectiveMaxAttempts(); got != 1 {
		t.Fatalf("release-prepare 的 maxAttempts=%d，期望 1：合并冲突必须显式红交回人，不许自动重试", got)
	}
}
