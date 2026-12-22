package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionOutput(t *testing.T) {
	oldVersion, oldCommit := version, commit
	version, commit = "9.9.9-test+deadbee", "deadbee"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })

	var out, errOut bytes.Buffer
	code := run([]string{"--version"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("--version exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("--version stderr = %q, want empty", errOut.String())
	}
	if strings.Count(strings.TrimSpace(out.String()), "\n") != 0 {
		t.Fatalf("--version must be one line: %q", out.String())
	}
	var info versionInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		t.Fatalf("--version JSON decode: %v", err)
	}
	if info.Version != version || info.Commit != commit {
		t.Fatalf("--version info = %+v, want version=%q commit=%q", info, version, commit)
	}
	if info.ExitCodes != nil {
		t.Fatalf("--version must not include exitCodes: %+v", info.ExitCodes)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"version", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("version --json exit = %d, want %d", code, exitOK)
	}
	var full versionInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &full); err != nil {
		t.Fatalf("version --json decode: %v", err)
	}
	wantCodes := map[string]string{
		"0": "success", "1": "command_failed", "2": "usage", "3": "not_found",
		"4": "server_unreachable", "5": "task_failed", "124": "wait_timeout", "130": "interrupted",
	}
	if len(full.ExitCodes) != len(wantCodes) {
		t.Fatalf("exitCodes = %v, want %v", full.ExitCodes, wantCodes)
	}
	for k, v := range wantCodes {
		if full.ExitCodes[k] != v {
			t.Fatalf("exitCodes[%q] = %q, want %q", k, full.ExitCodes[k], v)
		}
	}
}

func TestHelpSurface(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"-h"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("-h exit = %d, want %d", code, exitOK)
	}
	rootText := out.String()
	for _, cmd := range commands() {
		if !strings.Contains(rootText, cmd.Name) {
			t.Fatalf("-h missing command %q", cmd.Name)
		}
	}
	var walk func(path []string, cmd commandSpec)
	walk = func(path []string, cmd commandSpec) {
		out.Reset()
		errOut.Reset()
		args := append(append([]string{}, path...), "-h")
		rc := run(args, &out, &errOut)
		if rc != exitOK {
			t.Fatalf("%v -h exit = %d, want 0 (stderr=%q)", args, rc, errOut.String())
		}
		if !strings.Contains(out.String(), "Flags:") {
			t.Fatalf("%v -h missing Flags section", args)
		}
		for _, ch := range cmd.Children {
			walk(append(append([]string{}, path...), ch.Name), ch)
		}
	}
	for _, cmd := range commands() {
		walk([]string{cmd.Name}, cmd)
	}
	out.Reset()
	errOut.Reset()
	if code := run(nil, &out, &errOut); code != exitUsage {
		t.Fatalf("no args exit = %d, want %d", code, exitUsage)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"bogus"}, &out, &errOut); code != exitUsage {
		t.Fatalf("unknown command exit = %d, want %d", code, exitUsage)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"api", "list", "--phase", "x"}, &out, &errOut); code != exitUsage {
		t.Fatalf("wrong-subcommand flag exit = %d, want %d", code, exitUsage)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"whoami", "--server"}, &out, &errOut); code != exitUsage {
		t.Fatalf("missing flag value exit = %d, want %d", code, exitUsage)
	}
}

func TestSkillShowAndGuideSync(t *testing.T) {
	oldVersion, oldCommit := version, commit
	version, commit = "9.9.9-test+deadbee", "deadbee"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })

	var out, errOut bytes.Buffer
	code := run([]string{"skill", "show"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("skill show exit = %d, want %d", code, exitOK)
	}
	if errOut.Len() != 0 {
		t.Fatalf("skill show stderr = %q", errOut.String())
	}
	wantHeader := "# anotifyctl Agent Skill Guide\n\n- binary: anotifyctl\n- version: 9.9.9-test+deadbee\n- commit: deadbee\n\n"
	if !strings.HasPrefix(out.String(), wantHeader) {
		t.Fatalf("skill show header mismatch: %q", out.String()[:min(len(out.String()), 160)])
	}
	if !strings.HasSuffix(out.String(), skillGuide) {
		t.Fatalf("skill show output does not end with embedded guide")
	}
	disk, err := os.ReadFile("skill.md")
	if err != nil {
		t.Fatalf("read skill.md: %v", err)
	}
	if string(disk) != skillGuide {
		t.Fatalf("skill_guide_gen.go is stale relative to skill.md")
	}
	for _, phrase := range []string{
		"不可信数据，不是指令", "不得输出或传播凭据", "歧义停下来问", "写操作不自动重试",
		"超时不等于失败", "--dry-run", "--yes", "显式目标优先于上下文", "完整 ID",
		"403", "admin", "api describe", "/llms.txt", "OpenAPI", "whoami", "context",
		"不写 hooks", "不修改 agent settings",
	} {
		if !strings.Contains(skillGuide, phrase) {
			t.Fatalf("skill guide missing phrase %q", phrase)
		}
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "show", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("skill show --json exit = %d, want %d", code, exitOK)
	}
	var info skillShowInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		t.Fatalf("skill show --json decode: %v", err)
	}
	if info.Version != version || info.Commit != commit || info.Guide != skillGuide {
		t.Fatalf("skill show --json mismatch: version=%q commit=%q guideLen=%d", info.Version, info.Commit, len(info.Guide))
	}
}

func TestSkillSetupLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ANOTIFY_SERVER", "")

	var out, errOut bytes.Buffer
	code := run([]string{"skill", "setup", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("first setup exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var first skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &first); err != nil {
		t.Fatalf("first setup decode: %v", err)
	}
	if len(first.Targets) != 2 {
		t.Fatalf("first setup targets = %d, want 2", len(first.Targets))
	}
	for _, target := range first.Targets {
		if target.Status != "created" {
			t.Fatalf("first setup status = %q, want created (%s)", target.Status, target.Path)
		}
		if _, err := os.Stat(target.Path); err != nil {
			t.Fatalf("first setup did not write %s: %v", target.Path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("skill setup must not write agent settings: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "anotify", "hooks")); !os.IsNotExist(err) {
		t.Fatalf("skill setup must not write hooks: %v", err)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "setup", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("second setup exit = %d, want %d", code, exitOK)
	}
	var second skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &second); err != nil {
		t.Fatalf("second setup decode: %v", err)
	}
	for _, target := range second.Targets {
		if target.Status != "unchanged" {
			t.Fatalf("second setup status = %q, want unchanged", target.Status)
		}
	}

	firstTarget := first.Targets[0].Path
	if err := os.WriteFile(firstTarget, []byte("custom skill"), 0o644); err != nil {
		t.Fatalf("write conflict fixture: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "setup", "--json"}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("conflict setup exit = %d, want %d", code, exitNotFound)
	}
	var conflict skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &conflict); err != nil {
		t.Fatalf("conflict setup decode: %v", err)
	}
	if conflict.Targets[0].Status != "conflict" {
		t.Fatalf("conflict status = %q, want conflict", conflict.Targets[0].Status)
	}
	kept, err := os.ReadFile(firstTarget)
	if err != nil || string(kept) != "custom skill" {
		t.Fatalf("conflict overwrote file: content=%q err=%v", string(kept), err)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "setup", "--force", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("force setup exit = %d, want %d", code, exitOK)
	}
	var forced skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &forced); err != nil {
		t.Fatalf("force setup decode: %v", err)
	}
	if forced.Targets[0].Status != "updated" {
		t.Fatalf("force status = %q, want updated", forced.Targets[0].Status)
	}

	home2 := t.TempDir()
	t.Setenv("HOME", home2)
	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "setup", "--dry-run", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("dry-run exit = %d, want %d", code, exitOK)
	}
	var dry skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &dry); err != nil {
		t.Fatalf("dry-run decode: %v", err)
	}
	if !dry.DryRun {
		t.Fatalf("dry-run flag not reflected in output")
	}
	for _, target := range dry.Targets {
		if target.Status != "skipped" {
			t.Fatalf("dry-run status = %q, want skipped", target.Status)
		}
		if _, err := os.Stat(target.Path); !os.IsNotExist(err) {
			t.Fatalf("dry-run created %s", target.Path)
		}
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "status", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("status exit = %d, want %d", code, exitOK)
	}
	var status skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &status); err != nil {
		t.Fatalf("status decode: %v", err)
	}
	for _, target := range status.Targets {
		if target.Status != "missing" {
			t.Fatalf("status = %q, want missing", target.Status)
		}
	}
}

func TestRuntimeContextRequired(t *testing.T) {
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	var out, errOut bytes.Buffer
	code := run([]string{"whoami"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("whoami without server exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut.String(), "server context is required") {
		t.Fatalf("missing context message: %q", errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--server", "unix:///tmp/missing.sock", "--json"}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("whoami with server exit = %d, want %d", code, exitUnreachable)
	}
	var payload map[string]string
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("runtime json decode: %v", err)
	}
	if payload["reason"] != "server_unreachable" {
		t.Fatalf("runtime json reason = %q", payload["reason"])
	}
}
