package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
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
	if info.APIRevision != expectedAPIRevision {
		t.Fatalf("--version apiRevision = %q, want %q", info.APIRevision, expectedAPIRevision)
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
	if full.APIRevision != expectedAPIRevision {
		t.Fatalf("version --json apiRevision = %q, want %q", full.APIRevision, expectedAPIRevision)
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

func TestSkillProjectAndAgentTargets(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(project)

	var out, errOut bytes.Buffer
	code := run([]string{"skill", "setup", "--project", "--agent", "custom-agent", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("project setup exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var setup skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &setup); err != nil {
		t.Fatalf("project setup decode: %v", err)
	}
	wantTargets := []string{
		filepath.Join(project, ".agents", "skills", "custom-agent", "SKILL.md"),
		filepath.Join(project, ".claude", "skills", "custom-agent", "SKILL.md"),
	}
	if len(setup.Targets) != len(wantTargets) {
		t.Fatalf("project setup targets = %d, want %d", len(setup.Targets), len(wantTargets))
	}
	for i, target := range setup.Targets {
		if target.Path != wantTargets[i] {
			t.Fatalf("project setup target[%d] = %q, want %q", i, target.Path, wantTargets[i])
		}
		if target.Status != "created" {
			t.Fatalf("project setup status[%d] = %q, want created", i, target.Status)
		}
		content, err := os.ReadFile(target.Path)
		if err != nil {
			t.Fatalf("read project skill %s: %v", target.Path, err)
		}
		if string(content) != skillShell("custom-agent") {
			t.Fatalf("project skill content mismatch for %s", target.Path)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".agents")); !os.IsNotExist(err) {
		t.Fatalf("project setup touched home: %v", err)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "status", "--project", "--agent", "custom-agent", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("project status exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var status skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &status); err != nil {
		t.Fatalf("project status decode: %v", err)
	}
	for i, target := range status.Targets {
		if target.Status != "unchanged" {
			t.Fatalf("project status[%d] = %q, want unchanged", i, target.Status)
		}
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "status", "--project", "--agent", "bad/name"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("invalid agent exit = %d, want %d", code, exitUsage)
	}
}

func TestSkillStatusStates(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var out, errOut bytes.Buffer
	code := run([]string{"skill", "setup", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("setup exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var setup skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &setup); err != nil {
		t.Fatalf("setup decode: %v", err)
	}
	first := setup.Targets[0].Path
	second := setup.Targets[1].Path

	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "status", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("unchanged status exit = %d, want %d", code, exitOK)
	}
	var unchanged skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &unchanged); err != nil {
		t.Fatalf("unchanged status decode: %v", err)
	}
	if unchanged.Targets[0].Status != "unchanged" || unchanged.Targets[1].Status != "unchanged" {
		t.Fatalf("unchanged statuses = %q/%q, want unchanged/unchanged", unchanged.Targets[0].Status, unchanged.Targets[1].Status)
	}

	if err := os.WriteFile(second, []byte(skillShellMarker+"\nstale guide\n"), 0o644); err != nil {
		t.Fatalf("write stale fixture: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "status", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("stale status exit = %d, want %d", code, exitOK)
	}
	var stale skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &stale); err != nil {
		t.Fatalf("stale status decode: %v", err)
	}
	if stale.Targets[0].Status != "unchanged" || stale.Targets[1].Status != "stale" {
		t.Fatalf("stale statuses = %q/%q, want unchanged/stale", stale.Targets[0].Status, stale.Targets[1].Status)
	}

	if err := os.WriteFile(first, []byte("custom skill"), 0o644); err != nil {
		t.Fatalf("write conflict fixture: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"skill", "status", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("conflict status exit = %d, want %d", code, exitOK)
	}
	var conflict skillResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &conflict); err != nil {
		t.Fatalf("conflict status decode: %v", err)
	}
	if conflict.Targets[0].Status != "conflict" || conflict.Targets[1].Status != "stale" {
		t.Fatalf("conflict statuses = %q/%q, want conflict/stale", conflict.Targets[0].Status, conflict.Targets[1].Status)
	}
}

func TestRuntimeContextRequired(t *testing.T) {
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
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

func TestRuntimeContextNodeSA(t *testing.T) {
	credential := filepath.Join(t.TempDir(), "node-credential")
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "http://127.0.0.1:41237")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", credential)

	st, err := parseArgs([]string{"whoami"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	server, file := resolveRuntimeContext(st)
	if server != "http://127.0.0.1:41237" || file != credential {
		t.Fatalf("env context = (%q, %q), want (%q, %q)", server, file, "http://127.0.0.1:41237", credential)
	}

	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("node sa whoami exit = %d, want %d (stderr=%q)", code, exitUnreachable, errOut.String())
	}
	if strings.Contains(errOut.String(), "server context is required") {
		t.Fatalf("node sa context misclassified as missing: %q", errOut.String())
	}
	var payload map[string]string
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("node sa json decode: %v", err)
	}
	if payload["reason"] != "server_unreachable" {
		t.Fatalf("node sa json reason = %q", payload["reason"])
	}

	st, err = parseArgs([]string{"whoami", "--server", "unix:///tmp/missing.sock", "--credential-file", "/tmp/explicit-credential"})
	if err != nil {
		t.Fatalf("parseArgs explicit: %v", err)
	}
	server, file = resolveRuntimeContext(st)
	if server != "unix:///tmp/missing.sock" || file != "/tmp/explicit-credential" {
		t.Fatalf("explicit context = (%q, %q), want explicit values", server, file)
	}

	t.Setenv("ANOTIFY_CLI_URL", "")
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("credential-only whoami exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut.String(), "server context is required") {
		t.Fatalf("credential-only context message: %q", errOut.String())
	}
}

func metaPayload(service, ver, rev string) serverMeta {
	return serverMeta{Service: service, Version: ver, Commit: "srvcommit", BuiltAt: "2026-01-01T00:00:00Z", APIRevision: rev}
}

func TestVersionCheckCompatible(t *testing.T) {
	oldVersion, oldCommit := version, commit
	version, commit = "1.2.3+srvcommit", "srvcommit"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/meta" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(metaPayload("anotify", "1.2.3+srvcommit", expectedAPIRevision))
	}))
	defer srv.Close()

	secretFile := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(secretFile, []byte("super-secret-token"), 0o600); err != nil {
		t.Fatalf("write credential fixture: %v", err)
	}
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", secretFile)

	var out, errOut bytes.Buffer
	code := run([]string{"version", "--check", "--server", srv.URL, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("version --check exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("version --check stderr = %q, want empty", errOut.String())
	}
	if strings.Contains(out.String(), "super-secret-token") {
		t.Fatalf("version --check leaked credential: %q", out.String())
	}
	if strings.Count(strings.TrimSpace(out.String()), "\n") != 0 {
		t.Fatalf("version --check --json must be one line: %q", out.String())
	}
	var info versionCheckInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		t.Fatalf("version --check JSON decode: %v", err)
	}
	if info.Version != version || info.Commit != commit || info.APIRevision != expectedAPIRevision {
		t.Fatalf("cli fields = %+v", info)
	}
	if info.Server == nil || !info.Server.Compatible || info.Server.Service != "anotify" || info.Server.APIRevision != expectedAPIRevision || info.Server.Version != "1.2.3+srvcommit" {
		t.Fatalf("server check = %+v", info.Server)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"version", "--check", "--server", srv.URL}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("human version --check exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	if !strings.Contains(out.String(), "compatible: true") || !strings.Contains(out.String(), expectedAPIRevision) {
		t.Fatalf("human version --check output = %q", out.String())
	}
}

func TestVersionCheckIncompatible(t *testing.T) {
	oldVersion, oldCommit := version, commit
	version, commit = "1.2.3+abc", "abc"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })

	details := func(service, serverVersion, serverCommit, apiRevision string) map[string]string {
		return map[string]string{
			"cliVersion":        "1.2.3+abc",
			"cliCommit":         "abc",
			"cliApiRevision":    expectedAPIRevision,
			"serverService":     service,
			"serverVersion":     serverVersion,
			"serverCommit":      serverCommit,
			"serverApiRevision": apiRevision,
		}
	}
	cases := []struct {
		name        string
		status      int
		body        string
		wantDetails map[string]string
	}{
		{name: "api revision", status: http.StatusOK, body: `{"service":"anotify","version":"1.2.3+abc","commit":"abc","apiRevision":"v3-old"}`, wantDetails: details("anotify", "1.2.3+abc", "abc", "v3-old")},
		{name: "service", status: http.StatusOK, body: `{"service":"other","version":"1.2.3+abc","commit":"abc","apiRevision":"` + expectedAPIRevision + `"}`, wantDetails: details("other", "1.2.3+abc", "abc", expectedAPIRevision)},
		{name: "major", status: http.StatusOK, body: `{"service":"anotify","version":"2.0.0+abc","commit":"abc","apiRevision":"` + expectedAPIRevision + `"}`, wantDetails: details("anotify", "2.0.0+abc", "abc", expectedAPIRevision)},
		{name: "missing revision", status: http.StatusOK, body: `{"service":"anotify","version":"1.2.3+abc","commit":"abc"}`, wantDetails: details("anotify", "1.2.3+abc", "abc", "")},
		{name: "invalid json", status: http.StatusOK, body: `not-json`},
		{name: "meta missing", status: http.StatusNotFound, body: `{"reason":"NotFound"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			var out, errOut bytes.Buffer
			code := run([]string{"version", "--check", "--server", srv.URL, "--json"}, &out, &errOut)
			if code != exitCommandFailed {
				t.Fatalf("exit = %d, want %d (stderr=%q)", code, exitCommandFailed, errOut.String())
			}
			var payload struct {
				Reason  string            `json:"reason"`
				Message string            `json:"message"`
				Details map[string]string `json:"details,omitempty"`
			}
			if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
				t.Fatalf("error JSON decode: %v (%q)", err, out.String())
			}
			if payload.Reason != "server_incompatible" {
				t.Fatalf("reason = %q, want server_incompatible", payload.Reason)
			}
			if payload.Message == "" || !strings.Contains(errOut.String(), payload.Message) {
				t.Fatalf("error message = %q stderr = %q", payload.Message, errOut.String())
			}
			if len(tc.wantDetails) == 0 {
				if payload.Details != nil {
					t.Fatalf("details = %v, want absent", payload.Details)
				}
				return
			}
			if len(payload.Details) != len(tc.wantDetails) {
				t.Fatalf("details = %v, want %v", payload.Details, tc.wantDetails)
			}
			for key, want := range tc.wantDetails {
				got, ok := payload.Details[key]
				if !ok || got != want {
					t.Fatalf("details[%q] = %q (present=%v), want %q", key, got, ok, want)
				}
			}
		})
	}
}

func TestVersionCheckContextAndUnreachable(t *testing.T) {
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	var out, errOut bytes.Buffer
	code := run([]string{"version", "--check", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("missing context exit = %d, want %d", code, exitUsage)
	}
	var payload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("missing context JSON decode: %v", err)
	}
	if payload["reason"] != "usage" {
		t.Fatalf("missing context reason = %v", payload["reason"])
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"version", "--check", "--server", "unix:///tmp/anotifyctl-missing.sock", "--json"}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("unreachable exit = %d, want %d", code, exitUnreachable)
	}
	payload = nil
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("unreachable JSON decode: %v", err)
	}
	if payload["reason"] != "server_unreachable" {
		t.Fatalf("unreachable reason = %v", payload["reason"])
	}
}

func TestVersionCheckUnixSocket(t *testing.T) {
	oldVersion, oldCommit := version, commit
	version, commit = "1.2.3+abc", "abc"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })

	socket := filepath.Join(t.TempDir(), "anotify.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/meta" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(metaPayload("anotify", "1.2.3+abc", expectedAPIRevision))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	var out, errOut bytes.Buffer
	code := run([]string{"version", "--check", "--server", "unix://" + socket, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("unix version --check exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var info versionCheckInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		t.Fatalf("unix version --check decode: %v", err)
	}
	if info.Server == nil || !info.Server.Compatible {
		t.Fatalf("unix version --check server = %+v", info.Server)
	}
}

func TestRuntimeCheckRejectsIncompatibleServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(metaPayload("anotify", "1.2.3+abc", "v3-old"))
	}))
	defer srv.Close()
	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--server", srv.URL, "--json"}, &out, &errOut)
	if code != exitCommandFailed {
		t.Fatalf("whoami incompatible exit = %d, want %d (stderr=%q)", code, exitCommandFailed, errOut.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("whoami incompatible JSON decode: %v", err)
	}
	if payload["reason"] != "server_incompatible" {
		t.Fatalf("whoami incompatible reason = %v", payload["reason"])
	}
}

func TestVersionCheckLocalSocketEnv(t *testing.T) {
	oldVersion, oldCommit := version, commit
	version, commit = "1.2.3+abc", "abc"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })

	socket := filepath.Join(t.TempDir(), "anotify.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/meta" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(metaPayload("anotify", "1.2.3+abc", expectedAPIRevision))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", socket)

	st, err := parseArgs([]string{"version", "--check"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	server, _ := resolveRuntimeContext(st)
	if server != "unix://"+socket {
		t.Fatalf("bare local socket context = %q, want %q", server, "unix://"+socket)
	}

	var out, errOut bytes.Buffer
	code := run([]string{"version", "--check", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("env local socket version --check exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var info versionCheckInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		t.Fatalf("env local socket version --check decode: %v", err)
	}
	if info.Server == nil || !info.Server.Compatible {
		t.Fatalf("env local socket version --check server = %+v", info.Server)
	}

	missing := filepath.Join(t.TempDir(), "missing.sock")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", missing)
	out.Reset()
	errOut.Reset()
	code = run([]string{"version", "--check", "--json"}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("missing bare local socket exit = %d, want %d (stderr=%q)", code, exitUnreachable, errOut.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("missing bare local socket JSON decode: %v", err)
	}
	if payload["reason"] != "server_unreachable" {
		t.Fatalf("missing bare local socket reason = %v", payload["reason"])
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("missing bare local socket runtime exit = %d, want %d (stderr=%q)", code, exitUnreachable, errOut.String())
	}
	payload = nil
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("missing bare local socket runtime JSON decode: %v", err)
	}
	if payload["reason"] != "server_unreachable" {
		t.Fatalf("missing bare local socket runtime reason = %v", payload["reason"])
	}
}

func TestVersionCheckRetryableMetaStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "rate limited", status: http.StatusTooManyRequests},
		{name: "service unavailable", status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "7")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"reason":"transient"}`))
			}))
			defer srv.Close()

			var out, errOut bytes.Buffer
			code := run([]string{"version", "--check", "--server", srv.URL, "--json"}, &out, &errOut)
			if code != exitUnreachable {
				t.Fatalf("version --check HTTP %d exit = %d, want %d (stderr=%q)", tc.status, code, exitUnreachable, errOut.String())
			}
			var payload map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
				t.Fatalf("version --check HTTP %d JSON decode: %v", tc.status, err)
			}
			if payload["reason"] != "server_unreachable" {
				t.Fatalf("version --check HTTP %d reason = %v", tc.status, payload["reason"])
			}
			if msg, _ := payload["message"].(string); !strings.Contains(msg, fmt.Sprintf("HTTP %d", tc.status)) {
				t.Fatalf("version --check HTTP %d message = %q", tc.status, msg)
			}

			out.Reset()
			errOut.Reset()
			code = run([]string{"whoami", "--server", srv.URL, "--json"}, &out, &errOut)
			if code != exitUnreachable {
				t.Fatalf("whoami HTTP %d exit = %d, want %d (stderr=%q)", tc.status, code, exitUnreachable, errOut.String())
			}
			payload = nil
			if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
				t.Fatalf("whoami HTTP %d JSON decode: %v", tc.status, err)
			}
			if payload["reason"] != "server_unreachable" {
				t.Fatalf("whoami HTTP %d reason = %v", tc.status, payload["reason"])
			}
		})
	}
}

func TestRuntimeCheckAcceptsCompatibleServer(t *testing.T) {
	oldVersion, oldCommit := version, commit
	version, commit = "1.2.3+abc", "abc"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/meta" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(metaPayload("anotify", "1.2.3+abc", expectedAPIRevision))
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--server", srv.URL, "--json"}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("whoami compatible exit = %d, want %d (stderr=%q)", code, exitUnreachable, errOut.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("whoami compatible JSON decode: %v", err)
	}
	if payload["reason"] != "server_unreachable" {
		t.Fatalf("whoami compatible reason = %v", payload["reason"])
	}
	if strings.Contains(errOut.String(), "server_incompatible") {
		t.Fatalf("whoami compatible stderr = %q", errOut.String())
	}
}

func TestInvalidServerURLNotIncompatible(t *testing.T) {
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	for _, server := range []string{"ftp://example.invalid", "unix://relative/socket"} {
		for _, argv := range [][]string{
			{"version", "--check", "--server", server, "--json"},
			{"whoami", "--server", server, "--json"},
		} {
			var out, errOut bytes.Buffer
			code := run(argv, &out, &errOut)
			if code != exitUsage {
				t.Fatalf("%v exit = %d, want %d (stderr=%q)", argv, code, exitUsage, errOut.String())
			}
			var payload map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
				t.Fatalf("%v JSON decode: %v", argv, err)
			}
			if payload["reason"] != "usage" {
				t.Fatalf("%v reason = %v", argv, payload["reason"])
			}
		}
	}
}
