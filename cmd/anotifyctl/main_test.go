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
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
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

func clearAnotifyEnv(t *testing.T) {
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_NAMESPACE", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
	t.Setenv("ANOTIFY_TASK_TOKEN", "")
	t.Setenv("ANOTIFY_EMIT_ENDPOINT", "")
}

func writeCompatibleMeta(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"service":"anotify","version":"dev","commit":"unknown","apiRevision":"` + expectedAPIRevision + `"}`))
}

func startUnixAPI(t *testing.T, handler http.Handler) string {
	sock := filepath.Join(t.TempDir(), "anotify.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sock
}

func writeCredentialFile(t *testing.T, path, apiBaseURL, credential string) {
	raw, err := json.Marshal(map[string]any{
		"version":    1,
		"apiBaseUrl": apiBaseURL,
		"credential": credential,
		"account": map[string]string{
			"id":       "acct_1",
			"name":     "default",
			"nodeId":   "node_1",
			"nodeName": "node-a",
		},
	})
	if err != nil {
		t.Fatalf("marshal credential: %v", err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatalf("write credential file: %v", err)
	}
}

func TestRuntimeContextNodeSA(t *testing.T) {
	clearAnotifyEnv(t)
	credential := filepath.Join(t.TempDir(), "node-credential")
	t.Setenv("ANOTIFY_CLI_URL", "http://127.0.0.1:41237")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", credential)

	st, err := parseArgs([]string{"whoami"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr == nil || cerr.Reason != "invalid_credential" {
		t.Fatalf("missing credential context = (%+v, %v), want invalid_credential", cctx, cerr)
	}

	writeCredentialFile(t, credential, "http://127.0.0.1:41237", "cred-x")
	cctx, cerr = resolveClientContext(st)
	if cerr != nil {
		t.Fatalf("resolveClientContext valid credential: %v", cerr)
	}
	if cctx.Server != "http://127.0.0.1:41237" || cctx.CredentialFile != credential || cctx.CredentialSource != credentialSourceNodeSA {
		t.Fatalf("env context = %+v", cctx)
	}
	if cctx.NodeName != "node-a" || cctx.AccountName != "default" {
		t.Fatalf("resolved node/account = (%q, %q)", cctx.NodeName, cctx.AccountName)
	}

	var out, errOut bytes.Buffer
	code := run([]string{"context", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("context with valid credential exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var ci contextInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &ci); err != nil {
		t.Fatalf("context json decode: %v", err)
	}
	if ci.Server != "http://127.0.0.1:41237" || ci.CredentialFile != credential || ci.Node != "node-a" || ci.Account != "default" || ci.PrincipalKind != principalKindNodeSA {
		t.Fatalf("context info = %+v", ci)
	}
	if strings.Contains(out.String(), "cred-x") {
		t.Fatalf("context leaked credential: %q", out.String())
	}

	st, err = parseArgs([]string{"whoami", "--server", "unix:///tmp/missing.sock", "--credential-file", "/tmp/explicit-credential"})
	if err != nil {
		t.Fatalf("parseArgs explicit: %v", err)
	}
	if cctx, cerr = resolveClientContext(st); cerr == nil || cerr.Reason != "invalid_context" {
		t.Fatalf("explicit unix+credential context = (%+v, %v), want invalid_context", cctx, cerr)
	}

	st, err = parseArgs([]string{"whoami", "--server", "unix:///tmp/missing.sock"})
	if err != nil {
		t.Fatalf("parseArgs explicit unix: %v", err)
	}
	cctx, cerr = resolveClientContext(st)
	if cerr != nil {
		t.Fatalf("resolveClientContext explicit unix: %v", cerr)
	}
	if cctx.Server != "unix:///tmp/missing.sock" || cctx.CredentialSource != credentialSourceLocal || cctx.CredentialFile != "" {
		t.Fatalf("explicit context = %+v", cctx)
	}

	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", credential)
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

func TestLocalSocketWhoamiAndContext(t *testing.T) {
	clearAnotifyEnv(t)
	var mu sync.Mutex
	var requested []string
	var authHeaders []string
	var cookieHeaders []string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/meta", func(w http.ResponseWriter, r *http.Request) {
		writeCompatibleMeta(w)
	})
	record := func(r *http.Request) {
		mu.Lock()
		requested = append(requested, r.URL.Path)
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		cookieHeaders = append(cookieHeaders, r.Header.Get("Cookie"))
		mu.Unlock()
	}
	mux.HandleFunc("/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"local:1000","username":"local:1000","displayName":"local:1000","role":"admin","disabled":false,"createdAt":0}`))
	})
	mux.HandleFunc("/v1/namespaces", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"NamespaceList","metadata":{},"items":[{"metadata":{"name":"demo"}},{"metadata":{"name":"prod"}}]}`))
	})
	sock := startUnixAPI(t, mux)

	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--server", "unix://" + sock, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("whoami exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var info whoamiInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		t.Fatalf("whoami json decode: %v", err)
	}
	if info.Server != "unix://"+sock || info.CredentialSource != credentialSourceLocal || info.PrincipalKind != principalKindLocal {
		t.Fatalf("whoami identity fields = %+v", info)
	}
	if info.User != "local:1000" {
		t.Fatalf("whoami user = %q, want local:1000", info.User)
	}
	if len(info.Scopes) != 3 || info.Scopes[0] != scopeConsoleRead || info.Scopes[1] != scopeConsoleWrite || info.Scopes[2] != scopeAdmin {
		t.Fatalf("whoami scopes = %v", info.Scopes)
	}
	if len(info.AvailableScopes) != 3 {
		t.Fatalf("whoami availableScopes = %v", info.AvailableScopes)
	}
	if len(info.Namespaces) != 2 || info.Namespaces[0] != "demo" || info.Namespaces[1] != "prod" {
		t.Fatalf("whoami namespaces = %v", info.Namespaces)
	}
	mu.Lock()
	gotPaths := append([]string{}, requested...)
	gotAuth := append([]string{}, authHeaders...)
	gotCookies := append([]string{}, cookieHeaders...)
	mu.Unlock()
	if len(gotPaths) != 2 || gotPaths[0] != "/v1/auth/me" || gotPaths[1] != "/v1/namespaces" {
		t.Fatalf("whoami requested %v", gotPaths)
	}
	for i := range gotAuth {
		if gotAuth[i] != "" || gotCookies[i] != "" {
			t.Fatalf("local socket request carried auth=%q cookie=%q", gotAuth[i], gotCookies[i])
		}
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"context", "--server", "unix://" + sock, "-n", "demo", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("context exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var ci contextInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &ci); err != nil {
		t.Fatalf("context json decode: %v", err)
	}
	if ci.Namespace != "demo" || ci.NamespaceSource != "flag" || ci.Server != "unix://"+sock || ci.ServerKind != serverKindUnix || ci.CredentialFile != "" {
		t.Fatalf("context info = %+v", ci)
	}

	t.Setenv("ANOTIFY_LOCAL_SOCKET", sock)
	out.Reset()
	errOut.Reset()
	code = run([]string{"context", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("context via env exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var envCtx contextInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &envCtx); err != nil {
		t.Fatalf("context env json decode: %v", err)
	}
	if envCtx.Server != "unix://"+sock || envCtx.CredentialSource != credentialSourceLocal {
		t.Fatalf("context env = %+v", envCtx)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"context", "--server", "unix://" + sock, "-n", "demo"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("context human exit = %d, want %d", code, exitOK)
	}
	if !strings.Contains(out.String(), "namespace: demo") || !strings.Contains(out.String(), "principalKind: local") {
		t.Fatalf("context human output = %q", out.String())
	}
}

func TestNodeSAWhoamiAndCredentialRotation(t *testing.T) {
	clearAnotifyEnv(t)
	dir := t.TempDir()
	credPath := filepath.Join(dir, "cli-credential.json")
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.URL.Path != "/v1/nodes/node-a/cli-access" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound","message":"no route"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"NodeCLIAccess","metadata":{"name":"node-a","uid":"acct_1"},"spec":{"enabled":true,"scopes":["console:read"],"namespaces":["demo"]},"status":{"credentialIssued":true,"credentialVersion":1}}`))
	}))
	defer srv.Close()
	writeCredentialFile(t, credPath, srv.URL, "cred-v1")
	t.Setenv("ANOTIFY_CLI_URL", srv.URL)
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", credPath)

	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("node sa whoami exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var info whoamiInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		t.Fatalf("node sa whoami decode: %v", err)
	}
	if info.PrincipalKind != principalKindNodeSA || info.Node != "node-a" || info.Account != "default" {
		t.Fatalf("node sa identity = %+v", info)
	}
	if info.Server != srv.URL || info.CredentialSource != credentialSourceNodeSA || info.CredentialFile != credPath {
		t.Fatalf("node sa context fields = %+v", info)
	}
	if len(info.Scopes) != 1 || info.Scopes[0] != scopeConsoleRead {
		t.Fatalf("node sa scopes = %v", info.Scopes)
	}
	if len(info.AvailableScopes) != 2 || info.AvailableScopes[0] != scopeConsoleRead || info.AvailableScopes[1] != scopeConsoleWrite {
		t.Fatalf("node sa availableScopes = %v", info.AvailableScopes)
	}
	if len(info.Namespaces) != 1 || info.Namespaces[0] != "demo" {
		t.Fatalf("node sa namespaces = %v", info.Namespaces)
	}
	if strings.Contains(out.String(), "cred-v1") {
		t.Fatalf("whoami leaked credential: %q", out.String())
	}

	writeCredentialFile(t, credPath, srv.URL, "cred-v2")
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("rotated whoami exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	gotAuth := append([]string{}, auths...)
	mu.Unlock()
	if len(gotAuth) != 2 || gotAuth[0] != "Bearer cred-v1" || gotAuth[1] != "Bearer cred-v2" {
		t.Fatalf("rotation auth headers = %v, want [Bearer cred-v1, Bearer cred-v2]", gotAuth)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"context", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("node sa context exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var ci contextInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &ci); err != nil {
		t.Fatalf("node sa context decode: %v", err)
	}
	if ci.Node != "node-a" || ci.Account != "default" || ci.CredentialFile != credPath || ci.PrincipalKind != principalKindNodeSA || ci.Namespace != "" {
		t.Fatalf("node sa context info = %+v", ci)
	}
	if strings.Contains(out.String(), "cred-v2") {
		t.Fatalf("context leaked credential: %q", out.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"context"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("node sa context human exit = %d, want %d", code, exitOK)
	}
	if !strings.Contains(out.String(), "node: node-a") || !strings.Contains(out.String(), "account: default") {
		t.Fatalf("node sa context human = %q", out.String())
	}
}

func TestNodeSACredentialFailClosed(t *testing.T) {
	clearAnotifyEnv(t)
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"NodeCLIAccess","metadata":{"name":"node-a"},"spec":{"enabled":true,"scopes":["console:read"],"namespaces":[]},"status":{"credentialIssued":true,"credentialVersion":1}}`))
	}))
	defer srv.Close()

	missing := filepath.Join(dir, "missing.json")
	t.Setenv("ANOTIFY_CLI_URL", srv.URL)
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", missing)
	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("missing credential exit = %d, want %d (stderr=%q)", code, exitUsage, errOut.String())
	}
	if strings.Contains(errOut.String(), "server context is required") {
		t.Fatalf("missing credential misclassified as missing server: %q", errOut.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("missing credential json decode: %v", err)
	}
	if payload["reason"] != "invalid_credential" {
		t.Fatalf("missing credential reason = %v, want invalid_credential", payload["reason"])
	}
	if !strings.Contains(errOut.String(), missing) {
		t.Fatalf("missing credential message does not name path: %q", errOut.String())
	}

	badPerm := filepath.Join(dir, "badperm.json")
	writeCredentialFile(t, badPerm, srv.URL, "cred-secret-value")
	if err := os.Chmod(badPerm, 0o644); err != nil {
		t.Fatalf("chmod credential: %v", err)
	}
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", badPerm)
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("bad permission exit = %d, want %d (stderr=%q)", code, exitUsage, errOut.String())
	}
	if !strings.Contains(errOut.String(), "0600") {
		t.Fatalf("bad permission message = %q, want 0600 hint", errOut.String())
	}
	if strings.Contains(out.String(), "cred-secret-value") || strings.Contains(errOut.String(), "cred-secret-value") {
		t.Fatalf("bad permission output leaked credential")
	}

	corrupt := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt credential: %v", err)
	}
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", corrupt)
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "invalid JSON") {
		t.Fatalf("corrupt credential exit=%d stderr=%q", code, errOut.String())
	}

	noNodeName := filepath.Join(dir, "nonodename.json")
	rawNoNode := []byte(`{"version":1,"apiBaseUrl":"` + srv.URL + `","credential":"cred-n","account":{"id":"acct_1","name":"default","nodeId":"node_1","nodeName":""}}`)
	if err := os.WriteFile(noNodeName, rawNoNode, 0o600); err != nil {
		t.Fatalf("write no-node credential: %v", err)
	}
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", noNodeName)
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami"}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "nodeName") {
		t.Fatalf("incomplete account exit=%d stderr=%q", code, errOut.String())
	}

	mismatch := filepath.Join(dir, "mismatch.json")
	writeCredentialFile(t, mismatch, "https://hub.example.com", "cred-m")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", mismatch)
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "apiBaseUrl does not match") {
		t.Fatalf("apiBaseUrl mismatch exit=%d stderr=%q", code, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--server", srv.URL, "--credential-file", mismatch, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("explicit --server should override credential apiBaseUrl: exit=%d stderr=%q", code, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--server", "unix:///tmp/x.sock", "--credential-file", mismatch}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "cannot be combined") {
		t.Fatalf("unix+credential file exit=%d stderr=%q", code, errOut.String())
	}

	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--server", "https://hub.example.com"}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "credential file is required") {
		t.Fatalf("https without credential exit=%d stderr=%q", code, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--server", "ftp://hub.example.com"}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "unsupported server") {
		t.Fatalf("unsupported scheme exit=%d stderr=%q", code, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--server", "unix://relative.sock"}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "unix:///absolute/path") {
		t.Fatalf("relative unix socket exit=%d stderr=%q", code, errOut.String())
	}
}

func TestNeverUsesNotifySendKeyOrTaskToken(t *testing.T) {
	clearAnotifyEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".config", "anotify")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	notifyKey := "ntf_supersecret_notify_key"
	if err := os.WriteFile(filepath.Join(cfgDir, "credentials.json"), []byte(`{"notify:send":"`+notifyKey+`","endpoint":"http://127.0.0.1:9/emit"}`), 0o600); err != nil {
		t.Fatalf("write notify credentials: %v", err)
	}
	t.Setenv("ANOTIFY_TASK_TOKEN", "tok_task_secret")
	t.Setenv("ANOTIFY_EMIT_ENDPOINT", "http://127.0.0.1:9/emit")

	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("notify-only context exit = %d, want %d (stderr=%q)", code, exitUsage, errOut.String())
	}
	if !strings.Contains(errOut.String(), "server context is required") {
		t.Fatalf("notify-only message = %q", errOut.String())
	}
	if strings.Contains(out.String(), notifyKey) || strings.Contains(errOut.String(), notifyKey) || strings.Contains(out.String(), "tok_task_secret") || strings.Contains(errOut.String(), "tok_task_secret") {
		t.Fatalf("notify key or task token leaked: out=%q err=%q", out.String(), errOut.String())
	}

	var mu sync.Mutex
	var authHeader string
	var sawPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		mu.Lock()
		authHeader = r.Header.Get("Authorization")
		sawPath = r.URL.Path
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"NodeCLIAccess","metadata":{"name":"node-a"},"spec":{"enabled":true,"scopes":["console:read"],"namespaces":["demo"]},"status":{"credentialIssued":true,"credentialVersion":1}}`))
	}))
	defer srv.Close()
	credPath := filepath.Join(t.TempDir(), "cli-credential.json")
	writeCredentialFile(t, credPath, srv.URL, "cred-node-only")
	t.Setenv("ANOTIFY_CLI_URL", srv.URL)
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", credPath)

	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("node sa whoami exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	gotAuth := authHeader
	gotPath := sawPath
	mu.Unlock()
	if gotAuth != "Bearer cred-node-only" || gotPath != "/v1/nodes/node-a/cli-access" {
		t.Fatalf("node sa request auth=%q path=%q", gotAuth, gotPath)
	}
	if strings.Contains(gotAuth, notifyKey) || strings.Contains(gotAuth, "tok_task_secret") {
		t.Fatalf("node sa request carried forbidden credential: %q", gotAuth)
	}
}

func TestNamespaceContextFailClosed(t *testing.T) {
	clearAnotifyEnv(t)
	var mu sync.Mutex
	var requested []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		mu.Lock()
		requested = append(requested, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/namespaces/demo/tasks", "/v1/namespaces/envns/tasks", "/v1/namespaces/flagns/tasks":
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"TaskList","metadata":{},"items":[]}`))
		case "/v1/namespaces/demo":
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Namespace","metadata":{"name":"demo"},"spec":{},"status":{}}`))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Status","status":"Failure","code":404,"reason":"NotFound","message":"no route"}`))
		}
	})
	sock := startUnixAPI(t, handler)

	var out, errOut bytes.Buffer
	code := run([]string{"tasks", "ls", "--server", "unix://" + sock}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("tasks ls without namespace exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut.String(), "namespace context is required") {
		t.Fatalf("namespace-required message = %q", errOut.String())
	}
	mu.Lock()
	before := len(requested)
	mu.Unlock()
	if before != 0 {
		t.Fatalf("namespace-scoped command contacted the server before failing closed: %v", requested)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "--server", "unix://" + sock, "-n", "demo", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("tasks ls with namespace exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}

	t.Setenv("ANOTIFY_NAMESPACE", "envns")
	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "--server", "unix://" + sock, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("tasks ls with env namespace exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "--server", "unix://" + sock, "-n", "flagns", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("tasks ls with flag namespace exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}

	mu.Lock()
	got := append([]string{}, requested...)
	mu.Unlock()
	want := []string{"/v1/namespaces/demo/tasks", "/v1/namespaces/envns/tasks", "/v1/namespaces/flagns/tasks"}
	if len(got) != len(want) {
		t.Fatalf("requested paths = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("requested[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	t.Setenv("ANOTIFY_NAMESPACE", "")
	out.Reset()
	errOut.Reset()
	code = run([]string{"status", "--server", "unix://" + sock}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("status without namespace exit = %d, want %d", code, exitUsage)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "capability/cap_analyze", "--server", "unix://" + sock}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("get capability without namespace exit = %d, want %d", code, exitUsage)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "namespace/demo", "--server", "unix://" + sock, "-n", "flagns", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("cluster-scoped get exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	last := requested[len(requested)-1]
	mu.Unlock()
	if last != "/v1/namespaces/demo" {
		t.Fatalf("cluster-scoped get path = %q, want /v1/namespaces/demo", last)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "--server", "unix://" + sock, "--namespace", "", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("empty --namespace exit = %d, want %d", code, exitUsage)
	}

	srv := httptest.NewServer(handler)
	defer srv.Close()
	credPath := filepath.Join(t.TempDir(), "cli-credential.json")
	writeCredentialFile(t, credPath, srv.URL, "cred-ns")
	mu.Lock()
	beforeNode := len(requested)
	mu.Unlock()
	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "--server", srv.URL, "--credential-file", credPath, "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("node sa without namespace exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut.String(), "namespace context is required") {
		t.Fatalf("node sa namespace message = %q", errOut.String())
	}
	mu.Lock()
	afterNode := len(requested)
	mu.Unlock()
	if afterNode != beforeNode {
		t.Fatalf("node sa namespace-scoped command contacted the server before failing closed")
	}
}

func TestReadCommandsHappyPath(t *testing.T) {
	clearAnotifyEnv(t)
	taskListJSON := `{"apiVersion":"anotify/v1","kind":"TaskList","metadata":{},"items":[` +
		`{"apiVersion":"anotify/v1","kind":"Task","metadata":{"name":"tsk_failed1","namespace":"demo","creationTimestamp":"2026-01-01T00:00:00Z"},"spec":{"capability":{"name":"cap_analyze"}},"status":{"phase":"failed","waitingReason":null,"nodeName":"node-a","result":{"summary":"boom","artifacts":[],"error":{"reason":"script_failed"}}}},` +
		`{"apiVersion":"anotify/v1","kind":"Task","metadata":{"name":"tsk_stuck1","namespace":"demo"},"spec":{"capability":{"name":"cap_analyze"}},"status":{"phase":"pending","waitingReason":"not_deployed","nodeName":null,"result":{"summary":"","artifacts":[]}}},` +
		`{"apiVersion":"anotify/v1","kind":"Task","metadata":{"name":"tsk_wait1","namespace":"demo"},"spec":{"capability":{"name":"cap_analyze"}},"status":{"phase":"pending","waitingReason":"waiting_for_slot","nodeName":null,"result":{"summary":"","artifacts":[]}}},` +
		`{"apiVersion":"anotify/v1","kind":"Task","metadata":{"name":"tsk_run1","namespace":"demo"},"spec":{"capability":{"name":"cap_analyze"}},"status":{"phase":"running","waitingReason":null,"nodeName":"node-a","result":{"summary":"","artifacts":[]}}},` +
		`{"apiVersion":"anotify/v1","kind":"Task","metadata":{"name":"tsk_ok1","namespace":"demo"},"spec":{"capability":{"name":"cap_analyze"}},"status":{"phase":"succeeded","waitingReason":null,"nodeName":"node-a","result":{"summary":"done","artifacts":[]}}}` +
		`]}`
	taskDetailJSON := `{"apiVersion":"anotify/v1","kind":"Task","metadata":{"name":"tsk_failed1","namespace":"demo"},"spec":{"capability":{"name":"cap_analyze"}},"status":{"phase":"failed","waitingReason":null,"nodeName":"node-a","result":{"summary":"boom","artifacts":[{"path":"out/report.md","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],"error":{"reason":"script_failed","message":"exit 1"}}}}`
	traceJSON := `{"events":[],"tasks":[],"pruned":[],"relatedTraces":[],"deletedCapabilities":[]}`
	traceOutcomeJSON := `{"kind":"failed","summary":{"kind":"failed"},"findings":[],"artifacts":[]}`
	taskOutcomeJSON := `{"kind":"failed","taskId":"tsk_failed1","summary":{"kind":"failed"},"findings":[],"artifacts":[]}`
	eventsJSON := `{"apiVersion":"anotify/v1","kind":"EventList","metadata":{},"items":[` +
		`{"metadata":{"name":"evt_1","creationTimestamp":"2026-01-01T00:00:00Z"},"spec":{"eventType":"source.ingested","traceUID":"trc_1","origin":"source"}},` +
		`{"metadata":{"name":"evt_2","creationTimestamp":"2026-01-01T00:00:01Z"},"spec":{"eventType":"task.failed","traceUID":"trc_1","origin":"source"}}` +
		`]}`
	logsJSON := `{"taskId":"tsk_failed1","attempt":1,"lines":[{"sequence":1,"stream":"stdout","text":"hello world","at":"2026-01-01T00:00:00Z"},{"sequence":2,"stream":"stderr","text":"boom","at":"2026-01-01T00:00:01Z"}],"truncated":false}`
	capabilityJSON := `{"apiVersion":"anotify/v1","kind":"Capability","metadata":{"name":"cap_analyze","resourceVersion":"rv_1"},"spec":{"run":{"command":"./run.sh"}},"status":{}}`
	capabilityYAMLJSON := `{"yaml":"apiVersion: anotify/v1\nkind: Capability\nmetadata:\n  name: cap_analyze\nspec:\n  run:\n    command: ./run.sh\n"}`
	capabilityListJSON := `{"apiVersion":"anotify/v1","kind":"CapabilityList","metadata":{},"items":[{"metadata":{"name":"cap_analyze"}}]}`
	nodesJSON := `{"apiVersion":"anotify/v1","kind":"NodeList","metadata":{},"items":[{"metadata":{"name":"node-a"}}]}`

	var mu sync.Mutex
	var requested []string
	var lastQuery string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		mu.Lock()
		requested = append(requested, r.URL.Path)
		lastQuery = r.URL.RawQuery
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/namespaces/demo/tasks":
			if r.URL.Query().Get("status") == "failed" {
				_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"TaskList","metadata":{},"items":[` +
					`{"apiVersion":"anotify/v1","kind":"Task","metadata":{"name":"tsk_failed1","namespace":"demo"},"spec":{"capability":{"name":"cap_analyze"}},"status":{"phase":"failed","waitingReason":null,"nodeName":"node-a","result":{"summary":"boom","artifacts":[]}}}]}`))
				return
			}
			_, _ = w.Write([]byte(taskListJSON))
		case "/v1/namespaces/demo/tasks/tsk_failed1":
			_, _ = w.Write([]byte(taskDetailJSON))
		case "/v1/namespaces/demo/tasks/tsk_failed1/outcome":
			_, _ = w.Write([]byte(taskOutcomeJSON))
		case "/v1/namespaces/demo/tasks/tsk_failed1/logs":
			_, _ = w.Write([]byte(logsJSON))
		case "/v1/namespaces/demo/tasks/tsk_failed1/logs/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(": ping\n\n" +
				"event: logs\ndata: {\"taskId\":\"tsk_failed1\",\"attempt\":1,\"lines\":[{\"sequence\":1,\"stream\":\"stdout\",\"text\":\"live line\",\"at\":\"2026-01-01T00:00:00Z\"}],\"truncated\":false}\n\n" +
				"event: end\ndata: {\"taskId\":\"tsk_failed1\",\"attempt\":1,\"phase\":\"failed\"}\n\n"))
		case "/v1/namespaces/demo/traces/trc_1":
			_, _ = w.Write([]byte(traceJSON))
		case "/v1/namespaces/demo/traces/trc_1/outcome":
			_, _ = w.Write([]byte(traceOutcomeJSON))
		case "/v1/namespaces/demo/events":
			_, _ = w.Write([]byte(eventsJSON))
		case "/v1/namespaces/demo/capabilities/cap_analyze":
			_, _ = w.Write([]byte(capabilityJSON))
		case "/v1/namespaces/demo/capabilities/cap_analyze/yaml":
			_, _ = w.Write([]byte(capabilityYAMLJSON))
		case "/v1/namespaces/demo/capabilities":
			_, _ = w.Write([]byte(capabilityListJSON))
		case "/v1/nodes":
			_, _ = w.Write([]byte(nodesJSON))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Status","status":"Failure","code":404,"reason":"NotFound","message":"no route"}`))
		}
	})
	sock := startUnixAPI(t, handler)
	server := "unix://" + sock

	var out, errOut bytes.Buffer
	code := run([]string{"tasks", "ls", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("tasks ls exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var listDoc taskListDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &listDoc); err != nil {
		t.Fatalf("tasks ls decode: %v", err)
	}
	if len(listDoc.Items) != 5 || listDoc.Items[0].Metadata.Name != "tsk_failed1" {
		t.Fatalf("tasks ls items = %d first=%q", len(listDoc.Items), listDoc.Items[0].Metadata.Name)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "-n", "demo", "--phase", "failed", "--limit", "10", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("tasks ls filtered exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var filtered taskListDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &filtered); err != nil {
		t.Fatalf("tasks ls filtered decode: %v", err)
	}
	if len(filtered.Items) != 1 || filtered.Items[0].Metadata.Name != "tsk_failed1" {
		t.Fatalf("filtered items = %+v", filtered.Items)
	}
	mu.Lock()
	gotQuery := lastQuery
	mu.Unlock()
	if !strings.Contains(gotQuery, "status=failed") || !strings.Contains(gotQuery, "limit=10") {
		t.Fatalf("tasks ls query = %q", gotQuery)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "-n", "demo", "--phase", "bogus", "--server", server}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "invalid --phase") {
		t.Fatalf("invalid phase exit=%d stderr=%q", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "-n", "demo", "--limit", "0", "--server", server}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "invalid --limit") {
		t.Fatalf("invalid limit exit=%d stderr=%q", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "ls", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), "tsk_failed1\tfailed\tcap_analyze") {
		t.Fatalf("tasks ls human exit=%d out=%q", code, out.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "tsk_failed1", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"name":"tsk_failed1"`) {
		t.Fatalf("tasks get exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "tsk_failed1", "-n", "demo", "--output", "yaml", "--server", server}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("tasks get yaml exit=%d stderr=%q", code, errOut.String())
	}
	var yamlDoc map[string]any
	if err := yaml.Unmarshal(out.Bytes(), &yamlDoc); err != nil {
		t.Fatalf("tasks get yaml decode: %v (out=%q)", err, out.String())
	}
	meta, _ := yamlDoc["metadata"].(map[string]any)
	if meta["name"] != "tsk_failed1" {
		t.Fatalf("tasks get yaml metadata = %v", yamlDoc["metadata"])
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "badid", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "tsk_") {
		t.Fatalf("tasks get bad id exit=%d stderr=%q", code, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"trace", "trc_1", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"pruned":[]`) {
		t.Fatalf("trace exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"outcome", "trc_1", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"kind":"failed"`) {
		t.Fatalf("trace outcome exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"outcome", "tsk_failed1", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"taskId":"tsk_failed1"`) {
		t.Fatalf("task outcome exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"outcome", "evt_1", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("outcome bad prefix exit=%d want=%d", code, exitUsage)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"status", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("status exit=%d stderr=%q", code, errOut.String())
	}
	var summary statusSummary
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &summary); err != nil {
		t.Fatalf("status decode: %v", err)
	}
	if summary.Counts.Failed != 1 || summary.Counts.Stuck != 1 || summary.Counts.Waiting != 1 {
		t.Fatalf("status counts = %+v", summary.Counts)
	}
	if len(summary.WaitingReasons) != 6 || summary.WaitingReasons["not_deployed"] != 1 || summary.WaitingReasons["waiting_for_slot"] != 1 || summary.WaitingReasons["retry_backoff"] != 0 {
		t.Fatalf("status waitingReasons = %v", summary.WaitingReasons)
	}
	if len(summary.Attention) != 3 {
		t.Fatalf("status attention = %+v", summary.Attention)
	}
	foundFailed, foundStuck, foundWaiting := false, false, false
	for _, item := range summary.Attention {
		switch item.Category {
		case "failed":
			foundFailed = item.TaskID == "tsk_failed1" && strings.Contains(item.NextStep, "anotifyctl logs tsk_failed1")
		case "stuck":
			foundStuck = item.TaskID == "tsk_stuck1" && item.WaitingReason == "not_deployed" && strings.Contains(item.NextStep, "capabilities deploy") && strings.Contains(item.NextStep, "cap_analyze")
		case "waiting":
			foundWaiting = item.TaskID == "tsk_wait1" && item.WaitingReason == "waiting_for_slot"
		}
	}
	if !foundFailed || !foundStuck || !foundWaiting {
		t.Fatalf("status attention missing categories: %+v", summary.Attention)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"status", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), "failed: 1  stuck: 1  waiting: 1") || !strings.Contains(out.String(), "[failed] tsk_failed1") {
		t.Fatalf("status human exit=%d out=%q", code, out.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_failed1", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"text":"hello world"`) {
		t.Fatalf("logs json exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_failed1", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitOK || out.String() != "hello world\nboom\n" {
		t.Fatalf("logs human exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_failed1", "-n", "demo", "--follow", "--json", "--server", server}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("logs follow json exit=%d stderr=%q", code, errOut.String())
	}
	frames := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(frames) != 2 {
		t.Fatalf("logs follow json frames = %d: %q", len(frames), out.String())
	}
	var firstFrame struct {
		Event string `json:"event"`
		Data  struct {
			Lines []logLineDoc `json:"lines"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(frames[0]), &firstFrame); err != nil {
		t.Fatalf("logs follow frame 0 decode: %v", err)
	}
	if firstFrame.Event != "logs" || len(firstFrame.Data.Lines) != 1 || firstFrame.Data.Lines[0].Text != "live line" {
		t.Fatalf("logs follow frame 0 = %+v", firstFrame)
	}
	var secondFrame struct {
		Event string `json:"event"`
		Data  struct {
			Phase string `json:"phase"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(frames[1]), &secondFrame); err != nil {
		t.Fatalf("logs follow frame 1 decode: %v", err)
	}
	if secondFrame.Event != "end" || secondFrame.Data.Phase != "failed" {
		t.Fatalf("logs follow frame 1 = %+v", secondFrame)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_failed1", "-n", "demo", "--follow", "--server", server}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), "live line") || !strings.Contains(errOut.String(), "log stream ended") {
		t.Fatalf("logs follow human exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_failed1", "-n", "demo", "--after-sequence", "0", "--server", server}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "requires --follow") {
		t.Fatalf("after-sequence without follow exit=%d stderr=%q", code, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"events", "ls", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("events ls exit=%d stderr=%q", code, errOut.String())
	}
	var eventDoc struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &eventDoc); err != nil {
		t.Fatalf("events ls decode: %v", err)
	}
	if len(eventDoc.Items) != 2 || eventDoc.Items[0].Metadata.Name != "evt_1" {
		t.Fatalf("events ls items = %+v", eventDoc.Items)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"events", "ls", "-n", "demo", "--type", "task.failed", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("events ls filtered exit=%d stderr=%q", code, errOut.String())
	}
	var filteredEvents struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &filteredEvents); err != nil {
		t.Fatalf("events ls filtered decode: %v", err)
	}
	if len(filteredEvents.Items) != 1 || filteredEvents.Items[0].Metadata.Name != "evt_2" {
		t.Fatalf("events ls filtered items = %+v", filteredEvents.Items)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"events", "ls", "-n", "demo", "--limit", "999", "--server", server}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("events ls bad limit exit=%d want=%d", code, exitUsage)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"events", "ls", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), "evt_1\tsource.ingested") {
		t.Fatalf("events ls human exit=%d out=%q", code, out.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"artifacts", "-n", "demo", "--task", "tsk_failed1", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("artifacts exit=%d stderr=%q", code, errOut.String())
	}
	var artDoc artifactsDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &artDoc); err != nil {
		t.Fatalf("artifacts decode: %v", err)
	}
	if artDoc.TaskID != "tsk_failed1" || artDoc.Namespace != "demo" || len(artDoc.Artifacts) != 1 || artDoc.Artifacts[0].Path != "out/report.md" || !strings.HasPrefix(artDoc.Artifacts[0].SHA256, "aaaa") {
		t.Fatalf("artifacts doc = %+v", artDoc)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"artifacts", "-n", "demo", "--task", "tsk_failed1", "--output", "yaml", "--server", server}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("artifacts yaml exit=%d stderr=%q", code, errOut.String())
	}
	var artYAML map[string]any
	if err := yaml.Unmarshal(out.Bytes(), &artYAML); err != nil {
		t.Fatalf("artifacts yaml decode: %v", err)
	}
	if artYAML["taskId"] != "tsk_failed1" {
		t.Fatalf("artifacts yaml = %v", artYAML)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"artifacts", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("artifacts without --task exit=%d want=%d", code, exitUsage)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "capability/cap_analyze", "-n", "demo", "--output", "yaml", "--server", server}, &out, &errOut)
	if code != exitOK || !strings.HasPrefix(out.String(), "apiVersion: anotify/v1\nkind: Capability") || !strings.Contains(out.String(), "command: ./run.sh") {
		t.Fatalf("get capability yaml exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "capability/cap_analyze", "-n", "demo", "--json", "--server", server}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"kind":"Capability"`) {
		t.Fatalf("get capability json exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	mu.Lock()
	gotPaths := append([]string{}, requested...)
	mu.Unlock()
	hasYAMLPath := false
	for _, p := range gotPaths {
		if p == "/v1/namespaces/demo/capabilities/cap_analyze/yaml" {
			hasYAMLPath = true
		}
	}
	if !hasYAMLPath {
		t.Fatalf("get capability yaml did not use server yaml endpoint: %v", gotPaths)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "capabilities", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), `"kind":"CapabilityList"`) {
		t.Fatalf("get capabilities list exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "nodes", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), "node-a") {
		t.Fatalf("get nodes exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "event/evt_1", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "not supported") {
		t.Fatalf("get event detail exit=%d stderr=%q", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "bogus/x", "--server", server}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "unknown resource kind") {
		t.Fatalf("get bogus kind exit=%d stderr=%q", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "capability/cap_analyze", "-n", "demo", "--output", "xml", "--server", server}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "invalid --output") {
		t.Fatalf("get bad output exit=%d stderr=%q", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "capability/cap_analyze", "-n", "demo", "--json", "--output", "yaml", "--server", server}, &out, &errOut)
	if code != exitUsage || !strings.Contains(errOut.String(), "conflicts") {
		t.Fatalf("get conflicting output exit=%d stderr=%q", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"get", "--server", server}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("get without target exit=%d want=%d", code, exitUsage)
	}
}

func TestErrorPassthroughAndExitCodes(t *testing.T) {
	clearAnotifyEnv(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/namespaces/demo/tasks/tsk_missing":
			w.Header().Set("X-Request-Id", "req-404")
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Status","status":"Failure","code":404,"reason":"NotFound","message":"task not found","details":{"field":"taskId"}}`))
		case "/v1/namespaces/demo/tasks/tsk_conflict":
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Status","status":"Failure","code":409,"reason":"resource_version_conflict","message":"resourceVersion is stale","details":{"current":{"resourceVersion":"rv_2"}}}`))
		case "/v1/namespaces/demo/tasks/tsk_forbidden":
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"error":"权限不足"}`))
		case "/v1/namespaces/demo/tasks/tsk_bad":
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Status","status":"Failure","code":400,"reason":"unknown_field","message":"unknown query parameter"}`))
		case "/v1/namespaces/demo/tasks/tsk_boom":
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Status","status":"Failure","code":503,"reason":"node_offline","message":"node offline"}`))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound","message":"no route"}`))
		}
	})
	sock := startUnixAPI(t, handler)
	server := "unix://" + sock

	var out, errOut bytes.Buffer
	code := run([]string{"tasks", "get", "tsk_missing", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("404 exit = %d, want %d (stderr=%q)", code, exitNotFound, errOut.String())
	}
	var payload struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
		Code    int    `json:"code"`
		Details struct {
			Field string `json:"field"`
		} `json:"details"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("404 error json decode: %v", err)
	}
	if payload.Reason != "NotFound" || payload.Message != "task not found" || payload.Code != 404 || payload.Details.Field != "taskId" || payload.RequestID != "req-404" {
		t.Fatalf("404 error payload = %+v", payload)
	}
	if !strings.Contains(errOut.String(), "reason=NotFound") || !strings.Contains(errOut.String(), "requestId=req-404") {
		t.Fatalf("404 stderr = %q", errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "tsk_missing", "-n", "demo", "--output", "json", "--server", server}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("404 output json exit = %d, want %d (stderr=%q)", code, exitNotFound, errOut.String())
	}
	var outputJSONErr struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &outputJSONErr); err != nil {
		t.Fatalf("404 output json decode: %v (out=%q)", err, out.String())
	}
	if outputJSONErr.Reason != "NotFound" {
		t.Fatalf("404 output json reason = %q", outputJSONErr.Reason)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "tsk_conflict", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("409 exit = %d, want %d", code, exitNotFound)
	}
	var conflict struct {
		Reason  string `json:"reason"`
		Details struct {
			Current struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"current"`
		} `json:"details"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &conflict); err != nil {
		t.Fatalf("409 error json decode: %v", err)
	}
	if conflict.Reason != "resource_version_conflict" || conflict.Details.Current.ResourceVersion != "rv_2" {
		t.Fatalf("409 error payload = %+v", conflict)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "tsk_forbidden", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitCommandFailed {
		t.Fatalf("403 exit = %d, want %d", code, exitCommandFailed)
	}
	var forbidden struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &forbidden); err != nil {
		t.Fatalf("403 error json decode: %v", err)
	}
	if forbidden.Reason != "forbidden" || forbidden.Message != "权限不足" {
		t.Fatalf("403 error payload = %+v", forbidden)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "tsk_bad", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("400 exit = %d, want %d", code, exitUsage)
	}
	var bad struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &bad); err != nil {
		t.Fatalf("400 error json decode: %v", err)
	}
	if bad.Reason != "unknown_field" {
		t.Fatalf("400 reason = %q", bad.Reason)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "tsk_boom", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitCommandFailed {
		t.Fatalf("503 exit = %d, want %d", code, exitCommandFailed)
	}
	var boom struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &boom); err != nil {
		t.Fatalf("503 error json decode: %v", err)
	}
	if boom.Reason != "node_offline" {
		t.Fatalf("503 reason = %q", boom.Reason)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen closed port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	credPath := filepath.Join(t.TempDir(), "cli-credential.json")
	writeCredentialFile(t, credPath, "http://"+addr, "cred-x")
	out.Reset()
	errOut.Reset()
	code = run([]string{"whoami", "--server", "http://" + addr, "--credential-file", credPath, "--json"}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("closed port exit = %d, want %d (stderr=%q)", code, exitUnreachable, errOut.String())
	}
	var unreachable struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &unreachable); err != nil {
		t.Fatalf("closed port json decode: %v", err)
	}
	if unreachable.Reason != "server_unreachable" {
		t.Fatalf("closed port reason = %q", unreachable.Reason)
	}
}

func TestLogsStreamErrors(t *testing.T) {
	clearAnotifyEnv(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		switch r.URL.Path {
		case "/v1/namespaces/demo/tasks/tsk_err/logs/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: error\ndata: {\"taskId\":\"tsk_err\",\"attempt\":1,\"reason\":\"no_local_archive\",\"message\":\"no archive on node\"}\n\n"))
		case "/v1/namespaces/demo/tasks/tsk_drop/logs/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: logs\ndata: {\"taskId\":\"tsk_drop\",\"attempt\":1,\"lines\":[{\"sequence\":1,\"stream\":\"stdout\",\"text\":\"partial\",\"at\":\"2026-01-01T00:00:00Z\"}],\"truncated\":false}\n\n"))
		case "/v1/namespaces/demo/tasks/tsk_snap/logs/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(": ping\n\n" +
				"event: snapshot\ndata: {\"taskId\":\"tsk_snap\",\"attempt\":1,\"lines\":[{\"sequence\":3,\"stream\":\"stdout\",\"text\":\"from snapshot\",\"at\":\"2026-01-01T00:00:00Z\"}],\"snapshot\":true,\"snapshotAt\":\"2026-01-01T00:00:00Z\"}\n\n" +
				"event: end\ndata: {\"taskId\":\"tsk_snap\",\"attempt\":1,\"phase\":\"failed\"}\n\n"))
		case "/v1/namespaces/demo/tasks/tsk_denied/logs/stream":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Status","status":"Failure","code":429,"reason":"TooManyRequests","message":"too many log streams"}`))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound","message":"no route"}`))
		}
	})
	sock := startUnixAPI(t, handler)
	server := "unix://" + sock

	var out, errOut bytes.Buffer
	code := run([]string{"logs", "tsk_err", "-n", "demo", "--follow", "--json", "--server", server}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("error frame exit = %d, want %d (stderr=%q)", code, exitNotFound, errOut.String())
	}
	var errPayload struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &errPayload); err != nil {
		t.Fatalf("error frame json decode: %v", err)
	}
	if errPayload.Reason != "no_local_archive" || errPayload.Message != "no archive on node" {
		t.Fatalf("error frame payload = %+v", errPayload)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_drop", "-n", "demo", "--follow", "--server", server}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("dropped stream exit = %d, want %d (stderr=%q)", code, exitUnreachable, errOut.String())
	}
	if !strings.Contains(out.String(), "partial") || !strings.Contains(errOut.String(), "before an end event") {
		t.Fatalf("dropped stream out=%q err=%q", out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_snap", "-n", "demo", "--follow", "--server", server}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("snapshot stream exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	if out.String() != "from snapshot\n" || !strings.Contains(errOut.String(), "snapshot frame") {
		t.Fatalf("snapshot stream out=%q err=%q", out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_snap", "-n", "demo", "--follow", "--json", "--server", server}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("snapshot json stream exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	snapFrames := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(snapFrames) != 2 || !strings.Contains(snapFrames[0], `"event":"snapshot"`) || !strings.Contains(snapFrames[1], `"event":"end"`) {
		t.Fatalf("snapshot json frames = %q", snapFrames)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"logs", "tsk_denied", "-n", "demo", "--follow", "--json", "--server", server}, &out, &errOut)
	if code != exitCommandFailed {
		t.Fatalf("429 stream exit = %d, want %d (stderr=%q)", code, exitCommandFailed, errOut.String())
	}
	var denied struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &denied); err != nil {
		t.Fatalf("429 stream json decode: %v", err)
	}
	if denied.Reason != "TooManyRequests" {
		t.Fatalf("429 reason = %q", denied.Reason)
	}
}

func TestEventsTypeFilterWindowAndLimit(t *testing.T) {
	clearAnotifyEnv(t)
	var mu sync.Mutex
	var lastQuery string
	validEvents := `{"apiVersion":"anotify/v1","kind":"EventList","metadata":{},"items":[` +
		`{"metadata":{"name":"evt_1","creationTimestamp":"2026-01-01T00:00:00Z"},"spec":{"eventType":"source.ingested","traceUID":"trc_1","origin":"source"}},` +
		`{"metadata":{"name":"evt_2","creationTimestamp":"2026-01-01T00:00:01Z"},"spec":{"eventType":"task.failed","traceUID":"trc_1","origin":"source"}},` +
		`{"metadata":{"name":"evt_3","creationTimestamp":"2026-01-01T00:00:02Z"},"spec":{"eventType":"task.failed","traceUID":"trc_2","origin":"source"}},` +
		`{"metadata":{"name":"evt_4","creationTimestamp":"2026-01-01T00:00:03Z"},"spec":{"eventType":"task.failed","traceUID":"trc_3","origin":"source"}}` +
		`]}`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		mu.Lock()
		lastQuery = r.URL.RawQuery
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/namespaces/demo/events" || r.URL.Query().Get("limit") != "500" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"kind":"Status","code":400,"reason":"bad_request","message":"type filter must scan limit 500"}`))
			return
		}
		_, _ = w.Write([]byte(validEvents))
	})
	sock := startUnixAPI(t, handler)
	server := "unix://" + sock

	var out, errOut bytes.Buffer
	code := run([]string{"events", "ls", "-n", "demo", "--type", "task.failed", "--limit", "2", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("events type+limit exit=%d stderr=%q", code, errOut.String())
	}
	var doc struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &doc); err != nil {
		t.Fatalf("events type+limit decode: %v", err)
	}
	if len(doc.Items) != 2 || doc.Items[0].Metadata.Name != "evt_2" || doc.Items[1].Metadata.Name != "evt_3" {
		t.Fatalf("events type+limit items = %+v", doc.Items)
	}
	mu.Lock()
	gotQuery := lastQuery
	mu.Unlock()
	if gotQuery != "limit=500" {
		t.Fatalf("events type+limit query = %q, want limit=500", gotQuery)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"events", "ls", "-n", "demo", "--type", "task.failed", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("events type exit=%d stderr=%q", code, errOut.String())
	}
	doc.Items = nil
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &doc); err != nil {
		t.Fatalf("events type decode: %v", err)
	}
	if len(doc.Items) != 3 {
		t.Fatalf("events type items = %d, want 3", len(doc.Items))
	}
}

func TestGetYAMLProjections(t *testing.T) {
	clearAnotifyEnv(t)
	var mu sync.Mutex
	var requested []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		mu.Lock()
		requested = append(requested, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/namespaces/demo/yaml":
			_, _ = w.Write([]byte(`{"yaml":"apiVersion: anotify/v1\nkind: Namespace\nmetadata:\n  name: demo\n"}`))
		case "/v1/nodes/node-a/yaml":
			_, _ = w.Write([]byte(`{"yaml":"apiVersion: anotify/v1\nkind: Node\nmetadata:\n  name: node-a\n"}`))
		case "/v1/namespaces/demo/sources/src_main/yaml":
			_, _ = w.Write([]byte(`{"yaml":"apiVersion: anotify/v1\nkind: Source\nmetadata:\n  name: src_main\n"}`))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound","message":"no route"}`))
		}
	})
	sock := startUnixAPI(t, handler)
	server := "unix://" + sock

	cases := []struct {
		args []string
		want string
	}{
		{[]string{"get", "namespace/demo", "--output", "yaml", "--server", server}, "kind: Namespace"},
		{[]string{"get", "node/node-a", "--output", "yaml", "--server", server}, "kind: Node"},
		{[]string{"get", "source/src_main", "-n", "demo", "--output", "yaml", "--server", server}, "kind: Source"},
	}
	for _, tc := range cases {
		var out, errOut bytes.Buffer
		code := run(tc.args, &out, &errOut)
		if code != exitOK || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("%v exit=%d out=%q err=%q", tc.args, code, out.String(), errOut.String())
		}
	}
	mu.Lock()
	got := append([]string{}, requested...)
	mu.Unlock()
	want := []string{"/v1/namespaces/demo/yaml", "/v1/nodes/node-a/yaml", "/v1/namespaces/demo/sources/src_main/yaml"}
	if len(got) != len(want) {
		t.Fatalf("get yaml requested = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("get yaml requested[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestStatusTruncated(t *testing.T) {
	clearAnotifyEnv(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/namespaces/demo/tasks" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound","message":"no route"}`))
			return
		}
		_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"TaskList","metadata":{"continue":"cursor_next"},"items":[]}`))
	})
	sock := startUnixAPI(t, handler)
	server := "unix://" + sock

	var out, errOut bytes.Buffer
	code := run([]string{"status", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("status truncated exit=%d stderr=%q", code, errOut.String())
	}
	var summary statusSummary
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &summary); err != nil {
		t.Fatalf("status truncated decode: %v", err)
	}
	if !summary.Truncated {
		t.Fatalf("status truncated = false, want true")
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"status", "-n", "demo", "--server", server}, &out, &errOut)
	if code != exitOK || !strings.Contains(out.String(), "truncated: true") {
		t.Fatalf("status truncated human exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestNumericFidelityJSONAndYAML(t *testing.T) {
	clearAnotifyEnv(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/meta" {
			writeCompatibleMeta(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/namespaces/demo/tasks/tsk_num" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound","message":"no route"}`))
			return
		}
		_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Task","metadata":{"name":"tsk_num"},"spec":{},"status":{"phase":"failed"},"big":9007199254740993,"dec":1.234567890123456789}`))
	})
	sock := startUnixAPI(t, handler)
	server := "unix://" + sock

	var out, errOut bytes.Buffer
	code := run([]string{"tasks", "get", "tsk_num", "-n", "demo", "--server", server, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("numeric json exit=%d stderr=%q", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"big":9007199254740993`) || !strings.Contains(out.String(), `"dec":1.234567890123456789`) {
		t.Fatalf("numeric json lost precision: %q", out.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"tasks", "get", "tsk_num", "-n", "demo", "--output", "yaml", "--server", server}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("numeric yaml exit=%d stderr=%q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "big: 9007199254740993") || !strings.Contains(out.String(), "dec: 1.234567890123456789") {
		t.Fatalf("numeric yaml lost precision: %q", out.String())
	}
}

func TestWriterIsTerminalDoesNotTreatDevNullAsTTY(t *testing.T) {
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open dev null: %v", err)
	}
	defer func() { _ = f.Close() }()
	if writerIsTerminal(f) {
		t.Fatalf("writerIsTerminal(%s) = true, want false", os.DevNull)
	}
	var buf bytes.Buffer
	if writerIsTerminal(&buf) {
		t.Fatalf("writerIsTerminal(buffer) = true, want false")
	}
}

func TestNodeSACredentialFileValidation(t *testing.T) {
	clearAnotifyEnv(t)
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"NodeCLIAccess","metadata":{"name":"node-a"},"spec":{"enabled":true,"scopes":["console:read"],"namespaces":[]},"status":{"credentialIssued":true,"credentialVersion":1}}`))
	}))
	defer srv.Close()
	t.Setenv("ANOTIFY_CLI_URL", srv.URL)

	check := func(name, path, want string) {
		t.Helper()
		t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", path)
		var out, errOut bytes.Buffer
		code := run([]string{"whoami", "--json"}, &out, &errOut)
		if code != exitUsage || !strings.Contains(errOut.String(), want) {
			t.Fatalf("%s exit=%d stderr=%q, want %q", name, code, errOut.String(), want)
		}
	}

	dirCred := filepath.Join(dir, "as-directory")
	if err := os.Mkdir(dirCred, 0o700); err != nil {
		t.Fatalf("mkdir credential fixture: %v", err)
	}
	check("directory", dirCred, "not a regular file")

	valid := []byte(`{"version":1,"apiBaseUrl":"` + srv.URL + `","credential":"cred-valid","account":{"id":"acct_1","name":"default","nodeId":"node_1","nodeName":"node-a"}}`)
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, append(append([]byte{}, valid...), bytes.Repeat([]byte(" "), maxCredentialBytes)...), 0o600); err != nil {
		t.Fatalf("write big credential: %v", err)
	}
	check("too large", big, "file is too large")

	oldVersion := filepath.Join(dir, "old-version.json")
	if err := os.WriteFile(oldVersion, []byte(`{"version":0,"apiBaseUrl":"`+srv.URL+`","credential":"cred-v0","account":{"id":"acct_1","name":"default","nodeId":"node_1","nodeName":"node-a"}}`), 0o600); err != nil {
		t.Fatalf("write old-version credential: %v", err)
	}
	check("version", oldVersion, "missing or invalid version")

	emptyCred := filepath.Join(dir, "empty-credential.json")
	if err := os.WriteFile(emptyCred, []byte(`{"version":1,"apiBaseUrl":"`+srv.URL+`","credential":"   ","account":{"id":"acct_1","name":"default","nodeId":"node_1","nodeName":"node-a"}}`), 0o600); err != nil {
		t.Fatalf("write empty-credential fixture: %v", err)
	}
	check("empty credential", emptyCred, "missing credential")

	trailing := filepath.Join(dir, "trailing.json")
	if err := os.WriteFile(trailing, append(append([]byte{}, valid...), []byte(` {"extra":true}`)...), 0o600); err != nil {
		t.Fatalf("write trailing credential: %v", err)
	}
	check("trailing json", trailing, "invalid JSON")

	symlinkTarget := filepath.Join(dir, "symlink-target.json")
	if err := os.WriteFile(symlinkTarget, valid, 0o600); err != nil {
		t.Fatalf("write symlink target credential: %v", err)
	}
	symlinkCred := filepath.Join(dir, "symlink.json")
	if err := os.Symlink(symlinkTarget, symlinkCred); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	check("symlink", symlinkCred, "not a regular file")
}

func TestLogsFollowInterruptAndSyncGone(t *testing.T) {
	clearAnotifyEnv(t)
	started := make(chan struct{})
	var once sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/meta":
			writeCompatibleMeta(w)
		case "/v1/namespaces/demo/tasks/tsk_wait/logs/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: logs\ndata: {\"taskId\":\"tsk_wait\",\"attempt\":1,\"lines\":[{\"sequence\":1,\"stream\":\"stdout\",\"text\":\"waiting\",\"at\":\"2026-01-01T00:00:00Z\"}],\"truncated\":false}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			once.Do(func() { close(started) })
			<-r.Context().Done()
		case "/v1/namespaces/demo/tasks/tsk_gone/logs":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"Status","status":"Failure","code":410,"reason":"no_local_archive","message":"no archive on node"}`))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404,"reason":"NotFound","message":"no route"}`))
		}
	})
	sock := startUnixAPI(t, handler)
	server := "unix://" + sock

	var out, errOut bytes.Buffer
	code := run([]string{"logs", "tsk_gone", "-n", "demo", "--json", "--server", server}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("sync gone exit=%d, want %d (stderr=%q)", code, exitNotFound, errOut.String())
	}
	var gone struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &gone); err != nil {
		t.Fatalf("sync gone json decode: %v (out=%q)", err, out.String())
	}
	if gone.Reason != "no_local_archive" {
		t.Fatalf("sync gone reason = %q", gone.Reason)
	}

	var followOut, followErr bytes.Buffer
	result := make(chan int, 1)
	go func() {
		result <- run([]string{"logs", "tsk_wait", "-n", "demo", "--follow", "--server", server}, &followOut, &followErr)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("stream did not start")
	}
	proc, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatalf("find self process: %v", err)
	}
	if err := proc.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal interrupt: %v", err)
	}
	select {
	case rc := <-result:
		if rc != exitInterrupted {
			t.Fatalf("follow SIGINT exit=%d, want %d (err=%q)", rc, exitInterrupted, followErr.String())
		}
		if !strings.Contains(followErr.String(), "interrupted") {
			t.Fatalf("follow SIGINT stderr=%q", followErr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("follow did not exit after SIGINT")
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
	credPath := filepath.Join(t.TempDir(), "cli-credential.json")
	writeCredentialFile(t, credPath, srv.URL, "cred-x")
	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--server", srv.URL, "--credential-file", credPath, "--json"}, &out, &errOut)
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
			credPath := filepath.Join(t.TempDir(), "cli-credential.json")
			writeCredentialFile(t, credPath, srv.URL, "cred-x")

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
			code = run([]string{"whoami", "--server", srv.URL, "--credential-file", credPath, "--json"}, &out, &errOut)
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
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/meta":
			_ = json.NewEncoder(w).Encode(metaPayload("anotify", "1.2.3+abc", expectedAPIRevision))
		case "/v1/nodes/node-a/cli-access":
			_, _ = w.Write([]byte(`{"apiVersion":"anotify/v1","kind":"NodeCLIAccess","metadata":{"name":"node-a"},"spec":{"enabled":true,"scopes":["console:read"],"namespaces":["demo"]},"status":{"credentialIssued":true,"credentialVersion":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	credPath := filepath.Join(t.TempDir(), "cli-credential.json")
	writeCredentialFile(t, credPath, srv.URL, "cred-ok")

	var out, errOut bytes.Buffer
	code := run([]string{"whoami", "--server", srv.URL, "--credential-file", credPath, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("whoami compatible exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var info whoamiInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		t.Fatalf("whoami compatible JSON decode: %v", err)
	}
	if info.PrincipalKind != principalKindNodeSA || info.Node != "node-a" {
		t.Fatalf("whoami compatible info = %+v", info)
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
