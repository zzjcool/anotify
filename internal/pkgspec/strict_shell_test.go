package pkgspec

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
)

const unsetProbe = "__anotify_strict_probe_unset"

const strictChildEnv = "PKGSPEC_STRICT_CHILD"

var strictModeMarkers = []string{"unbound variable", "parameter not set"}

type strictShell struct {
	name string
	path string
	note string
}

func pickStrictShell(look func(string) (string, error)) (strictShell, error) {
	if path, err := look("dash"); err == nil {
		return strictShell{name: "dash", path: path}, nil
	}
	path, err := look("sh")
	if err != nil {
		return strictShell{}, fmt.Errorf("dash 与 sh 都找不到：%w", err)
	}
	return strictShell{name: "sh", path: path, note: "没有 dash，退回 sh"}, nil
}

func strictModeViolation(out string) string {
	for _, marker := range strictModeMarkers {
		if strings.Contains(out, marker) {
			return marker
		}
	}
	return ""
}

func probeShellStrictness(path string) error {
	script := fmt.Sprintf("f() { : > \"$%s\"; }; if f; then :; fi\n", unsetProbe)
	out, err := exec.Command(path, "-uc", script).CombinedOutput()
	if strictModeViolation(string(out)) == "" {
		return fmt.Errorf("%s 撞上 set -u 未定义变量时没报出可识别的错误（exit=%v output=%q）", path, err, out)
	}
	return nil
}

func runStrict(t *testing.T, shell strictShell, what string, cmd *exec.Cmd) (string, error) {
	t.Helper()
	out, err := cmd.CombinedOutput()
	if marker := strictModeViolation(string(out)); marker != "" {
		t.Fatalf("%s 撞到 set -u 违规（shell=%s，命中 %q，exit=%v）：bash 只报错不退出，本地必须当场红，别等 CI 的 dash（#1196）\n%s",
			what, shell.name, marker, err, out)
	}
	return string(out), err
}

func strictProbeCapability() *artifact.Artifact {
	return &artifact.Artifact{
		Metadata: artifact.Metadata{Name: "anotify-strict-probe"},
		Spec: artifact.Spec{Run: artifact.Run{
			Entrypoint: "run.sh",
			Files: map[string]string{
				"run.sh": "#!/bin/sh\nset -eu\nf() { : > \"$" + unsetProbe + "\"; }\nif f; then :; fi\necho done\n",
			},
		}},
	}
}

func openShell(t *testing.T) strictShell {
	t.Helper()
	shell, err := pickStrictShell(exec.LookPath)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if err := probeShellStrictness(shell.path); err != nil {
		t.Fatalf("严格 shell 探测失败：%v", err)
	}
	if shell.note != "" {
		t.Logf("shell=%s path=%s %s", shell.name, shell.path, shell.note)
	} else {
		t.Logf("shell=%s path=%s", shell.name, shell.path)
	}
	return shell
}

func TestPickStrictShellCoversThreeStates(t *testing.T) {
	look := func(found map[string]string) func(string) (string, error) {
		return func(name string) (string, error) {
			if path, ok := found[name]; ok {
				return path, nil
			}
			return "", exec.ErrNotFound
		}
	}

	t.Run("有 dash 就用 dash", func(t *testing.T) {
		shell, err := pickStrictShell(look(map[string]string{"dash": "/usr/bin/dash", "sh": "/usr/bin/sh"}))
		if err != nil {
			t.Fatalf("有 dash 却报错：%v", err)
		}
		if shell.name != "dash" || shell.path != "/usr/bin/dash" {
			t.Fatalf("没选 dash：%+v", shell)
		}
		if shell.note != "" {
			t.Fatalf("选了 dash 还报降级：%q", shell.note)
		}
	})

	t.Run("没有 dash 退回 sh 并报出降级", func(t *testing.T) {
		shell, err := pickStrictShell(look(map[string]string{"sh": "/usr/bin/sh"}))
		if err != nil {
			t.Fatalf("只有 sh 却报错：%v", err)
		}
		if shell.name != "sh" || shell.path != "/usr/bin/sh" {
			t.Fatalf("没退回 sh：%+v", shell)
		}
		if shell.note == "" {
			t.Fatalf("没有 dash 却按「已用严格 shell」收工：%+v", shell)
		}
	})

	t.Run("两者都没有必须报错", func(t *testing.T) {
		if _, err := pickStrictShell(look(nil)); err == nil {
			t.Fatalf("dash 与 sh 都不存在时静默降级了")
		}
	})
}

func TestStrictModeViolationDetectsBothShellFlavors(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
	}{
		{"bash 只报错不退出", "bash: line 1: gate_log: unbound variable\nRERUN_STUCK\n", "unbound variable"},
		{"dash 直接终止", "sh: 66: gate_log: parameter not set\n", "parameter not set"},
		{"干净输出", "RERUN_OK\n", ""},
		{"无关注释里的半截词", "unbound\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := strictModeViolation(tc.out); got != tc.want {
				t.Fatalf("strictModeViolation(%q)=%q，want %q", tc.out, got, tc.want)
			}
		})
	}
}

func TestShellStrictnessProbeRejectsSilentShell(t *testing.T) {
	silent := filepath.Join(t.TempDir(), "silent-sh")
	if err := os.WriteFile(silent, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("写假 shell：%v", err)
	}
	probeErr := probeShellStrictness(silent)
	if probeErr == nil {
		t.Fatalf("吞掉 set -u 违规的假 shell 被当成了严格 shell")
	}
	if !strings.Contains(probeErr.Error(), "没报出可识别的错误") {
		t.Fatalf("假 shell 被拒的理由不对：%q", probeErr.Error())
	}

	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("没有 sh：%v", err)
	}
	if err := probeShellStrictness(sh); err != nil {
		t.Fatalf("本机 sh 没通过探测：%v", err)
	}
	out, _ := exec.Command(sh, "-uc", fmt.Sprintf("f() { : > \"$%s\"; }; if f; then :; fi\n", unsetProbe)).CombinedOutput()
	if strictModeViolation(string(out)) == "" {
		t.Fatalf("本机 sh 的报错里没指纹，探针成了永真：%q", string(out))
	}
}

func TestRunShFailsOnStrictModeViolation(t *testing.T) {
	if os.Getenv(strictChildEnv) == "1" {
		runSh(t, t.TempDir(), "set -eu\nf() { : > \"$"+unsetProbe+"\"; }\nif f; then :; fi\necho done\n")
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestRunShFailsOnStrictModeViolation$")
	cmd.Env = append(os.Environ(), strictChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("runSh 放过了 set -u 违规（子进程通过）：\n%s", out)
	}
	if !strings.Contains(string(out), "set -u") || strictModeViolation(string(out)) == "" {
		t.Fatalf("子进程不是被 set -u 守卫判红的：\n%s", out)
	}
}

func TestPrTriageNotifyFailsOnStrictModeViolation(t *testing.T) {
	if os.Getenv(strictChildEnv) == "1" {
		runPrTriageCapability(t, strictProbeCapability(), nil)
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestPrTriageNotifyFailsOnStrictModeViolation$")
	cmd.Env = append(os.Environ(), strictChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("pr-triage 入口放过了 set -u 违规（子进程通过）：\n%s", out)
	}
	if !strings.Contains(string(out), "set -u") || strictModeViolation(string(out)) == "" {
		t.Fatalf("子进程不是被 pr-triage 入口的 set -u 守卫判红的：\n%s", out)
	}
	if !strings.Contains(string(out), strictProbeCapability().Metadata.Name) {
		t.Fatalf("pr-triage 入口的判红信息里没有能力名 %q：\n%s", strictProbeCapability().Metadata.Name, out)
	}
}
