package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type writeTestCall struct {
	Method      string
	Path        string
	RawQuery    string
	Auth        string
	ContentType string
	Body        []byte
}

type writeTestServer struct {
	server  *httptest.Server
	mu      sync.Mutex
	calls   []writeTestCall
	respond func(http.ResponseWriter, *http.Request, []byte)
}

func newWriteTestServer(t *testing.T, respond func(http.ResponseWriter, *http.Request, []byte)) *writeTestServer {
	t.Helper()
	ts := &writeTestServer{respond: respond}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		ts.mu.Lock()
		ts.calls = append(ts.calls, writeTestCall{
			Method:      r.Method,
			Path:        r.URL.Path,
			RawQuery:    r.URL.RawQuery,
			Auth:        r.Header.Get("Authorization"),
			ContentType: r.Header.Get("Content-Type"),
			Body:        append([]byte(nil), raw...),
		})
		ts.mu.Unlock()
		ts.respond(w, r, raw)
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func (ts *writeTestServer) snapshot() []writeTestCall {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]writeTestCall(nil), ts.calls...)
}

func (ts *writeTestServer) url() string {
	return ts.server.URL
}

func cleanWriteEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
	t.Setenv("ANOTIFY_NAMESPACE", "")
}

func runCLI(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func writeTestFile(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func respondJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func TestApplyWritesJSONAndYAMLResources(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	capJSON := writeTestFile(t, dir, "capability.json", `{"apiVersion":"anotify/v1","kind":"Capability","metadata":{"name":"analyze"},"spec":{"run":{"command":"echo hi"}}}`, 0o600)
	sourceYAML := writeTestFile(t, dir, "source.yaml", "apiVersion: anotify/v1\nkind: Source\nmetadata:\n  name: hook\nspec:\n  kind: webhook\n  config:\n    token: do-not-print-this-secret\n  targets: []\n", 0o600)
	updateJSON := writeTestFile(t, dir, "capability-update.json", `{"apiVersion":"anotify/v1","kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv1:abc:1"},"spec":{"next":["other"]}}`, 0o600)

	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/capabilities":
			respondJSON(w, http.StatusCreated, `{"kind":"Capability","metadata":{"name":"analyze"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/sources/yaml":
			respondJSON(w, http.StatusCreated, `{"kind":"Source","metadata":{"name":"hook"}}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/namespaces/demo/capabilities/analyze":
			respondJSON(w, http.StatusOK, `{"kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv1:abc:2"}}`)
		default:
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		}
	})

	code, out, errOut := runCLI("apply", "--server", ts.url(), "--namespace", "demo", "--file", capJSON, "--yes", "--json")
	if code != exitOK {
		t.Fatalf("apply json exit = %d, stderr=%s", code, errOut)
	}
	var applied map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &applied); err != nil {
		t.Fatalf("apply json output decode: %v (%q)", err, out)
	}
	if applied["kind"] != "Capability" {
		t.Fatalf("apply json kind = %v", applied["kind"])
	}

	code, _, errOut = runCLI("apply", "--server", ts.url(), "--namespace", "demo", "--file", sourceYAML, "--yes")
	if code != exitOK {
		t.Fatalf("apply yaml exit = %d, stderr=%s", code, errOut)
	}
	if strings.Contains(errOut, "do-not-print-this-secret") {
		t.Fatalf("apply leaked source secret in stderr")
	}

	code, _, errOut = runCLI("apply", "--server", ts.url(), "--namespace", "demo", "--file", updateJSON, "--yes", "--json")
	if code != exitOK {
		t.Fatalf("apply update exit = %d, stderr=%s", code, errOut)
	}

	calls := ts.snapshot()
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(calls))
	}
	if calls[0].Method != http.MethodPost || calls[0].Path != "/v1/namespaces/demo/capabilities" {
		t.Fatalf("call[0] = %s %s", calls[0].Method, calls[0].Path)
	}
	if calls[0].ContentType != "application/json" {
		t.Fatalf("call[0] content-type = %q", calls[0].ContentType)
	}
	var firstBody map[string]any
	if err := json.Unmarshal(calls[0].Body, &firstBody); err != nil || firstBody["kind"] != "Capability" {
		t.Fatalf("call[0] body = %s (err=%v)", calls[0].Body, err)
	}
	if calls[1].Method != http.MethodPost || calls[1].Path != "/v1/namespaces/demo/sources/yaml" {
		t.Fatalf("call[1] = %s %s", calls[1].Method, calls[1].Path)
	}
	var yamlBody map[string]string
	if err := json.Unmarshal(calls[1].Body, &yamlBody); err != nil {
		t.Fatalf("yaml body decode: %v", err)
	}
	if yamlBody["yaml"] != "apiVersion: anotify/v1\nkind: Source\nmetadata:\n  name: hook\nspec:\n  kind: webhook\n  config:\n    token: do-not-print-this-secret\n  targets: []\n" {
		t.Fatalf("yaml wrapper body mismatch: %q", yamlBody["yaml"])
	}
	if calls[2].Method != http.MethodPatch || calls[2].Path != "/v1/namespaces/demo/capabilities/analyze" {
		t.Fatalf("call[2] = %s %s", calls[2].Method, calls[2].Path)
	}
	if !strings.Contains(string(calls[2].Body), `"resourceVersion":"rv1:abc:1"`) {
		t.Fatalf("patch body missing CAS token: %s", calls[2].Body)
	}
}

func TestPatchDeleteCASConflictPreservesDraft(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	patchDraft := `{"apiVersion":"anotify/v1","kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv-old"},"spec":{"next":["other"]}}`
	patchFile := writeTestFile(t, dir, "patch.json", patchDraft, 0o600)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/v1/namespaces/demo/capabilities/analyze" && r.Method == http.MethodPatch {
			respondJSON(w, http.StatusConflict, `{"message":"resourceVersion is stale","reason":"resource_version_conflict","code":409,"details":{"current":{"resourceVersion":"rv-current"}},"requestId":"req-42"}`)
			return
		}
		if r.URL.Path == "/v1/namespaces/demo/capabilities/analyze" && r.Method == http.MethodDelete {
			respondJSON(w, http.StatusNoContent, ``)
			return
		}
		respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
	})

	code, out, errOut := runCLI("patch", "--server", ts.url(), "--namespace", "demo", "--file", patchFile, "--yes", "--json")
	if code != exitNotFound {
		t.Fatalf("patch conflict exit = %d, want %d (stderr=%s)", code, exitNotFound, errOut)
	}
	var errDoc map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &errDoc); err != nil {
		t.Fatalf("conflict output is not JSON: %v (%q)", err, out)
	}
	if errDoc["reason"] != "resource_version_conflict" {
		t.Fatalf("conflict reason = %v", errDoc["reason"])
	}
	if errDoc["requestId"] != "req-42" {
		t.Fatalf("conflict requestId = %v", errDoc["requestId"])
	}
	details, _ := errDoc["details"].(map[string]any)
	current, _ := details["current"].(map[string]any)
	if current["resourceVersion"] != "rv-current" {
		t.Fatalf("conflict details.current = %v", details)
	}
	kept, err := os.ReadFile(patchFile)
	if err != nil || string(kept) != patchDraft {
		t.Fatalf("draft file changed after conflict: %q err=%v", string(kept), err)
	}

	code, out, errOut = runCLI("delete", "--server", ts.url(), "--namespace", "demo", "capability/analyze", "--resource-version", "rv-local", "--yes", "--json")
	if code != exitOK {
		t.Fatalf("delete exit = %d, stderr=%s", code, errOut)
	}
	var deleted map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &deleted); err != nil {
		t.Fatalf("delete output decode: %v (%q)", err, out)
	}
	if deleted["deleted"] != true || deleted["name"] != "analyze" {
		t.Fatalf("delete output = %v", deleted)
	}
	calls := ts.snapshot()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if calls[1].Method != http.MethodDelete || calls[1].Path != "/v1/namespaces/demo/capabilities/analyze" {
		t.Fatalf("delete call = %s %s", calls[1].Method, calls[1].Path)
	}
	if calls[1].RawQuery != "resourceVersion=rv-local" {
		t.Fatalf("delete query = %q", calls[1].RawQuery)
	}

	code, _, _ = runCLI("delete", "--server", ts.url(), "--namespace", "demo", "capability/analyze", "--yes", "--json")
	if code != exitUsage {
		t.Fatalf("delete missing resource-version exit = %d, want %d", code, exitUsage)
	}
	if len(ts.snapshot()) != 2 {
		t.Fatalf("delete without resource-version must not call server")
	}
}

func TestDeleteConflictPassesCurrentVersion(t *testing.T) {
	cleanWriteEnv(t)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		respondJSON(w, http.StatusConflict, `{"reason":"resource_version_conflict","message":"stale","details":{"current":{"resourceVersion":"rv2"}}}`)
	})
	code, out, _ := runCLI("delete", "--server", ts.url(), "--namespace", "demo", "source/hook", "--resource-version", "rv1", "--yes", "--json")
	if code != exitNotFound {
		t.Fatalf("delete conflict exit = %d, want %d", code, exitNotFound)
	}
	if !strings.Contains(out, `"resourceVersion":"rv2"`) {
		t.Fatalf("delete conflict output missing current version: %s", out)
	}
}

func TestDryRunBehaviorAndZeroWrites(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	capFile := writeTestFile(t, dir, "capability.yaml", "apiVersion: anotify/v1\nkind: Capability\nmetadata:\n  name: analyze\nspec:\n  run:\n    command: echo hi\n  env:\n    TOKEN: secret-value\n", 0o600)
	patchFile := writeTestFile(t, dir, "patch.json", `{"apiVersion":"anotify/v1","kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv_123"},"spec":{"next":["other"]}}`, 0o600)
	eventFile := writeTestFile(t, dir, "event.json", `{"repo":"acme/x"}`, 0o600)
	playbookFile := writeTestFile(t, dir, "playbook.yaml", "apiVersion: anotify/v1\nkind: Playbook\nmetadata:\n  name: demo-pb\nspec:\n  files: {}\n", 0o600)

	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.URL.Path == "/v1/namespaces/demo/sources/src_main/dry-run":
			respondJSON(w, http.StatusOK, `{"targets":[{"capability":"cap","state":"ready","params":{}}],"pruned":[]}`)
		case r.URL.Path == "/v1/namespaces/demo/events/evt_1/replay":
			respondJSON(w, http.StatusOK, `{"dryRun":true,"replayedFromEventId":"evt_1","eventId":"","traceId":"","targets":[{"capability":"cap_analyze","state":"ready","params":{}}],"tasks":[],"pruned":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb":
			if r.URL.Query().Get("includeBody") != "true" {
				respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"missing includeBody"}`)
				return
			}
			respondJSON(w, http.StatusOK, `{"kind":"Playbook","metadata":{"name":"demo-pb","resourceVersion":"rv-pb"},"spec":{"files":{}}}`)
		case r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb/install":
			respondJSON(w, http.StatusOK, `{"kind":"InstallReceipt","install":{"dryRun":true}}`)
		default:
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		}
	})

	code, out, errOut := runCLI("apply", "--server", ts.url(), "--namespace", "demo", "--file", capFile, "--dry-run", "--json")
	if code != exitOK {
		t.Fatalf("apply dry-run exit = %d, stderr=%s", code, errOut)
	}
	if len(ts.snapshot()) != 0 {
		t.Fatalf("apply --dry-run must not call server, got %d calls", len(ts.snapshot()))
	}
	if strings.Contains(out, "secret-value") {
		t.Fatalf("apply dry-run leaked input secret: %s", out)
	}
	var plan map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &plan); err != nil {
		t.Fatalf("apply dry-run output decode: %v", err)
	}
	if plan["dryRun"] != true || plan["method"] != "POST" || plan["path"] != "/v1/namespaces/demo/capabilities/yaml" {
		t.Fatalf("apply dry-run plan = %v", plan)
	}

	code, out, errOut = runCLI("sources", "fire", "--server", ts.url(), "--namespace", "demo", "--source", "src_main", "--event-file", eventFile, "--dry-run", "--json")
	if code != exitOK {
		t.Fatalf("sources fire dry-run exit = %d, stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"capability":"cap"`) {
		t.Fatalf("sources dry-run output = %s", out)
	}

	callsBeforeDryRun := len(ts.snapshot())
	code, out, errOut = runCLI("patch", "--server", ts.url(), "--namespace", "demo", "--file", patchFile, "--dry-run", "--json")
	if code != exitOK {
		t.Fatalf("patch dry-run exit = %d, stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"method":"PATCH"`) || !strings.Contains(out, `/v1/namespaces/demo/capabilities/analyze`) {
		t.Fatalf("patch dry-run output = %s", out)
	}

	code, out, errOut = runCLI("delete", "--server", ts.url(), "--namespace", "demo", "capability/analyze", "--resource-version", "rv_123", "--dry-run", "--json")
	if code != exitOK {
		t.Fatalf("delete dry-run exit = %d, stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"method":"DELETE"`) || !strings.Contains(out, `/v1/namespaces/demo/capabilities/analyze?resourceVersion=rv_123`) {
		t.Fatalf("delete dry-run output = %s", out)
	}
	if len(ts.snapshot()) != callsBeforeDryRun {
		t.Fatalf("patch/delete --dry-run must not call server, got %d calls", len(ts.snapshot())-callsBeforeDryRun)
	}

	code, out, errOut = runCLI("events", "replay", "--server", ts.url(), "--namespace", "demo", "--event", "evt_1", "--dry-run", "--json")
	if code != exitOK {
		t.Fatalf("replay dry-run exit = %d, stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"dryRun":true`) {
		t.Fatalf("replay dry-run output = %s", out)
	}

	code, out, errOut = runCLI("playbooks", "install", "--server", ts.url(), "--namespace", "demo", "--file", playbookFile, "--params", `{"env":"prod"}`, "--dry-run", "--json")
	if code != exitOK {
		t.Fatalf("playbook install dry-run exit = %d, stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"dryRun":true`) {
		t.Fatalf("playbook install dry-run output = %s", out)
	}

	calls := ts.snapshot()
	if len(calls) != 4 {
		t.Fatalf("dry-run calls = %d, want 4", len(calls))
	}
	if calls[0].Path != "/v1/namespaces/demo/sources/src_main/dry-run" {
		t.Fatalf("call[0] path = %s", calls[0].Path)
	}
	var payload map[string]any
	if err := json.Unmarshal(calls[0].Body, &payload); err != nil {
		t.Fatalf("source dry-run body decode: %v", err)
	}
	inner, _ := payload["payload"].(map[string]any)
	if inner["repo"] != "acme/x" {
		t.Fatalf("source dry-run payload = %v", payload)
	}
	if calls[1].Path != "/v1/namespaces/demo/events/evt_1/replay" || !strings.Contains(string(calls[1].Body), `"dryRun":true`) {
		t.Fatalf("replay call = %s %s", calls[1].Path, calls[1].Body)
	}
	if calls[2].Method != http.MethodGet || calls[2].Path != "/v1/namespaces/demo/playbooks/demo-pb" || calls[2].RawQuery != "includeBody=true" {
		t.Fatalf("playbook sync GET = %s %s?%s", calls[2].Method, calls[2].Path, calls[2].RawQuery)
	}
	if calls[3].Path != "/v1/namespaces/demo/playbooks/demo-pb/install" || !strings.Contains(string(calls[3].Body), `"dryRun":true`) {
		t.Fatalf("playbook install call = %s %s", calls[3].Path, calls[3].Body)
	}
	if !strings.Contains(string(calls[3].Body), `"env":"prod"`) {
		t.Fatalf("playbook install params missing: %s", calls[3].Body)
	}
	for _, call := range calls {
		if call.Method == http.MethodPost && call.Path == "/v1/namespaces/demo/playbooks" {
			t.Fatalf("playbook install dry-run must not create package: %s", call.Body)
		}
		if call.Method == http.MethodPut && call.Path == "/v1/namespaces/demo/playbooks/demo-pb" {
			t.Fatalf("playbook install dry-run must not update package: %s", call.Body)
		}
	}
}

func TestUnsupportedDryRunFailsClosed(t *testing.T) {
	cleanWriteEnv(t)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		respondJSON(w, http.StatusOK, `{}`)
	})
	code, _, errOut := runCLI("capabilities", "deploy", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--dry-run", "--json")
	if code != exitUsage {
		t.Fatalf("capabilities deploy dry-run exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut, "not supported") {
		t.Fatalf("expected unsupported dry-run message, got %q", errOut)
	}
	code, _, _ = runCLI("nodes", "drain", "--server", ts.url(), "--node", "node-a", "--dry-run", "--json")
	if code != exitUsage {
		t.Fatalf("nodes drain dry-run exit = %d, want %d", code, exitUsage)
	}
	if len(ts.snapshot()) != 0 {
		t.Fatalf("unsupported dry-run must not call server")
	}
}

func TestTaskCapabilityPlaybookWrites(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	playbookFile := writeTestFile(t, dir, "playbook.yaml", "apiVersion: anotify/v1\nkind: Playbook\nmetadata:\n  name: demo-pb\n", 0o600)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/tasks/tsk_1/rerun":
			respondJSON(w, http.StatusOK, `{"kind":"Task","metadata":{"name":"tsk_2"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/tasks/tsk_1/cancel":
			respondJSON(w, http.StatusOK, `{"kind":"Task","metadata":{"name":"tsk_1"},"status":{"phase":"cancelled"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/tasks/tsk_1/abandon":
			respondJSON(w, http.StatusOK, `{"kind":"Task","metadata":{"name":"tsk_1"},"status":{"phase":"abandoned"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/capabilities/cap/deploy":
			respondJSON(w, http.StatusOK, `{"deployed":[],"version":1}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/capabilities/cap/enable":
			respondJSON(w, http.StatusOK, `{"kind":"Capability","status":{"enabled":true}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/capabilities/cap/disable":
			respondJSON(w, http.StatusOK, `{"kind":"Capability","status":{"enabled":false}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/capabilities/cap/placement":
			respondJSON(w, http.StatusOK, `{"apiVersion":"anotify/v1","kind":"CapabilityPlacement","metadata":{"name":"cap","resourceVersion":"rv-placement"},"spec":{"mode":"auto","matchTags":["gpu"]},"status":{"matchedNodes":[],"excludedNodes":[]}}`)
		case r.Method == http.MethodPut && r.URL.Path == "/v1/namespaces/demo/capabilities/cap/placement":
			respondJSON(w, http.StatusOK, `{"apiVersion":"anotify/v1","kind":"CapabilityPlacement","metadata":{"name":"cap","resourceVersion":"rv-placement"},"spec":{"mode":"auto","matchTags":["gpu"]},"status":{"matchedNodes":[],"excludedNodes":[]}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/playbooks":
			respondJSON(w, http.StatusCreated, `{"kind":"Playbook","metadata":{"name":"demo-pb","resourceVersion":"rv-pb"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb/render":
			respondJSON(w, http.StatusOK, `{"values":{"env":"prod"},"valuesDigest":"sha256:x","files":{},"capabilities":[],"sources":[]}`)
		default:
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		}
	})

	if code, _, errOut := runCLI("tasks", "rerun", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--yes", "--json"); code != exitOK {
		t.Fatalf("tasks rerun exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("tasks", "cancel", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--reason", "operator-request", "--yes", "--json"); code != exitOK {
		t.Fatalf("tasks cancel exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("tasks", "abandon", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--yes", "--json"); code != exitOK {
		t.Fatalf("tasks abandon exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("capabilities", "deploy", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--yes", "--json"); code != exitOK {
		t.Fatalf("capabilities deploy exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("capabilities", "enable", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--yes", "--json"); code != exitOK {
		t.Fatalf("capabilities enable exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("capabilities", "disable", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--yes", "--json"); code != exitOK {
		t.Fatalf("capabilities disable exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("capabilities", "placement", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--set", "auto", "--yes", "--json"); code != exitOK {
		t.Fatalf("capabilities placement exit = %d, stderr=%s", code, errOut)
	}
	if code, out, errOut := runCLI("playbooks", "render", "--server", ts.url(), "--namespace", "demo", "--file", playbookFile, "--params", `{"env":"prod"}`, "--json"); code != exitOK {
		t.Fatalf("playbooks render exit = %d, stderr=%s", code, errOut)
	} else if !strings.Contains(out, `"valuesDigest":"sha256:x"`) {
		t.Fatalf("playbooks render output = %s", out)
	}

	calls := ts.snapshot()
	if len(calls) != 11 {
		t.Fatalf("calls = %d, want 11", len(calls))
	}
	wantPaths := []string{
		"/v1/namespaces/demo/tasks/tsk_1/rerun",
		"/v1/namespaces/demo/tasks/tsk_1/cancel",
		"/v1/namespaces/demo/tasks/tsk_1/abandon",
		"/v1/namespaces/demo/capabilities/cap/deploy",
		"/v1/namespaces/demo/capabilities/cap/enable",
		"/v1/namespaces/demo/capabilities/cap/disable",
		"/v1/namespaces/demo/capabilities/cap/placement",
		"/v1/namespaces/demo/capabilities/cap/placement",
		"/v1/namespaces/demo/playbooks/demo-pb",
		"/v1/namespaces/demo/playbooks",
		"/v1/namespaces/demo/playbooks/demo-pb/render",
	}
	for i, want := range wantPaths {
		if calls[i].Path != want {
			t.Fatalf("call[%d] path = %s, want %s", i, calls[i].Path, want)
		}
	}
	if !strings.Contains(string(calls[1].Body), `"reason":"operator-request"`) {
		t.Fatalf("cancel body = %s", calls[1].Body)
	}
	var placementBody map[string]any
	if err := json.Unmarshal(calls[7].Body, &placementBody); err != nil {
		t.Fatalf("placement PUT body decode: %v", err)
	}
	meta, _ := placementBody["metadata"].(map[string]any)
	if meta["resourceVersion"] != "rv-placement" {
		t.Fatalf("placement PUT metadata = %v", meta)
	}
	spec, _ := placementBody["spec"].(map[string]any)
	if spec["mode"] != "auto" {
		t.Fatalf("placement PUT spec = %v", spec)
	}
	tags, _ := spec["matchTags"].([]any)
	if len(tags) != 1 || tags[0] != "gpu" {
		t.Fatalf("placement PUT matchTags = %v", spec["matchTags"])
	}
	if calls[8].Method != http.MethodGet || calls[8].RawQuery != "includeBody=true" {
		t.Fatalf("playbook sync GET call = %s %s?%s", calls[8].Method, calls[8].Path, calls[8].RawQuery)
	}
	var createBody map[string]any
	if err := json.Unmarshal(calls[9].Body, &createBody); err != nil {
		t.Fatalf("playbook create body decode: %v", err)
	}
	createSpec, _ := createBody["spec"].(map[string]any)
	createFiles, _ := createSpec["files"].(map[string]any)
	if !strings.Contains(createFiles["playbook.yaml"].(string), "kind: Playbook") {
		t.Fatalf("playbook create files = %v", createFiles)
	}
	if calls[10].Method != http.MethodPost || calls[10].Path != "/v1/namespaces/demo/playbooks/demo-pb/render" {
		t.Fatalf("playbook render call = %s %s", calls[10].Method, calls[10].Path)
	}
	if !strings.Contains(string(calls[10].Body), `"env":"prod"`) {
		t.Fatalf("playbook render body = %s", calls[10].Body)
	}
}

func TestNodeSourceEventWrites(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	eventFile := writeTestFile(t, dir, "event.json", `{"id":"evt_source","payload":{"repo":"acme/x"},"type":"push"}`, 0o600)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/drain"):
			respondJSON(w, http.StatusOK, `{"kind":"Node","metadata":{"name":"node-a"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/undrain"):
			respondJSON(w, http.StatusOK, `{"kind":"Node","metadata":{"name":"node-a"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/upgrade"):
			respondJSON(w, http.StatusOK, `{"status":"sent","targetVersion":"1.2.3"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reclaim"):
			respondJSON(w, http.StatusOK, `{"status":"reclaimed","node":"node-a","slot":1}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/poll"):
			respondJSON(w, http.StatusOK, `{"items":1,"created":1,"duplicates":0,"durationMs":3,"cursorAdvanced":true}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/dry-run"):
			respondJSON(w, http.StatusOK, `{"targets":[{"capability":"cap","state":"ready","params":{}}],"pruned":[]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events/evt_1/replay"):
			respondJSON(w, http.StatusOK, `{"dryRun":false,"replayedFromEventId":"evt_1","eventId":"evt_2","traceId":"trc_2","tasks":[{"taskId":"tsk_2","capability":"cap_analyze"}],"pruned":[],"targets":[]}`)
		default:
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		}
	})

	if code, _, errOut := runCLI("nodes", "drain", "--server", ts.url(), "--node", "node-a", "--yes", "--json"); code != exitOK {
		t.Fatalf("nodes drain exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("nodes", "undrain", "--server", ts.url(), "--node", "node-a", "--yes", "--json"); code != exitOK {
		t.Fatalf("nodes undrain exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("nodes", "upgrade", "--server", ts.url(), "--node", "node-a", "--version", "1.2.3", "--yes", "--json"); code != exitOK {
		t.Fatalf("nodes upgrade exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("nodes", "reclaim", "--server", ts.url(), "--node", "node-a", "--slot", "1", "--reason", "host rebuilt", "--yes", "--json"); code != exitOK {
		t.Fatalf("nodes reclaim exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("sources", "poll", "--server", ts.url(), "--namespace", "demo", "--source", "src_main", "--yes", "--json"); code != exitOK {
		t.Fatalf("sources poll exit = %d, stderr=%s", code, errOut)
	}
	if code, _, errOut := runCLI("sources", "dry-run", "--server", ts.url(), "--namespace", "demo", "--source", "src_main", "--event-file", eventFile, "--json"); code != exitOK {
		t.Fatalf("sources dry-run envelope exit = %d, stderr=%s", code, errOut)
	}
	if code, out, errOut := runCLI("events", "replay", "--server", ts.url(), "--namespace", "demo", "--event", "evt_1", "--yes", "--json"); code != exitOK {
		t.Fatalf("events replay exit = %d, stderr=%s", code, errOut)
	} else if !strings.Contains(out, `"eventId":"evt_2"`) || !strings.Contains(out, `"traceId":"trc_2"`) {
		t.Fatalf("events replay receipt = %s", out)
	}

	calls := ts.snapshot()
	if len(calls) != 7 {
		t.Fatalf("calls = %d, want 7", len(calls))
	}
	if calls[0].Path != "/v1/nodes/node-a/drain" {
		t.Fatalf("drain path = %s", calls[0].Path)
	}
	if calls[2].Path != "/v1/nodes/node-a/upgrade" || !strings.Contains(string(calls[2].Body), `"version":"1.2.3"`) {
		t.Fatalf("upgrade call = %s %s", calls[2].Path, calls[2].Body)
	}
	if calls[3].Path != "/v1/nodes/node-a/slots/1/reclaim" {
		t.Fatalf("reclaim path = %s", calls[3].Path)
	}
	var reclaim map[string]any
	if err := json.Unmarshal(calls[3].Body, &reclaim); err != nil {
		t.Fatalf("reclaim body decode: %v", err)
	}
	if reclaim["confirm"] != true || reclaim["reason"] != "host rebuilt" {
		t.Fatalf("reclaim body = %v", reclaim)
	}
	if calls[4].Path != "/v1/namespaces/demo/sources/src_main/poll" {
		t.Fatalf("poll path = %s", calls[4].Path)
	}
	if calls[5].Path != "/v1/namespaces/demo/sources/src_main/dry-run" {
		t.Fatalf("source dry-run path = %s", calls[5].Path)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(calls[5].Body, &envelope); err != nil {
		t.Fatalf("source dry-run envelope decode: %v", err)
	}
	if string(envelope["type"]) != `"push"` || !strings.Contains(string(envelope["payload"]), `"repo":"acme/x"`) {
		t.Fatalf("source dry-run envelope body = %s", calls[5].Body)
	}
	if calls[6].Path != "/v1/namespaces/demo/events/evt_1/replay" || !strings.Contains(string(calls[6].Body), `"dryRun":false`) {
		t.Fatalf("replay call = %s %s", calls[6].Path, calls[6].Body)
	}
}

func TestWaitTaskCommand(t *testing.T) {
	cleanWriteEnv(t)
	var mu sync.Mutex
	polls := 0
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/v1/namespaces/demo/tasks/tsk_1" {
			mu.Lock()
			polls++
			n := polls
			mu.Unlock()
			if n < 3 {
				respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_1"},"status":{"phase":"pending","waitingReason":"waiting_for_slot"}}`)
				return
			}
			respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_1"},"status":{"phase":"succeeded","waitingReason":null}}`)
			return
		}
		respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
	})

	code, out, errOut := runCLI("wait", "task", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--timeout", "2s", "--json")
	if code != exitOK {
		t.Fatalf("wait task exit = %d, stderr=%s", code, errOut)
	}
	var res waitResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); err != nil {
		t.Fatalf("wait output decode: %v (%q)", err, out)
	}
	if res.TimedOut || len(res.Tasks) != 1 || res.Tasks[0].TaskID != "tsk_1" || res.Tasks[0].Phase != "succeeded" || !res.Tasks[0].Terminal {
		t.Fatalf("wait result = %+v", res)
	}
	mu.Lock()
	gotPolls := polls
	mu.Unlock()
	if gotPolls != 3 {
		t.Fatalf("polls = %d, want 3", gotPolls)
	}
}

func TestWaitTaskTimeoutFailureAndValidation(t *testing.T) {
	cleanWriteEnv(t)
	mode := "pending"
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if strings.HasPrefix(r.URL.Path, "/v1/namespaces/demo/tasks/") {
			switch mode {
			case "pending":
				respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_1"},"status":{"phase":"pending","waitingReason":"waiting_for_slot"}}`)
			case "failed":
				respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_1"},"status":{"phase":"failed","waitingReason":null}}`)
			}
			return
		}
		respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
	})

	code, out, errOut := runCLI("wait", "task", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--timeout", "500ms", "--json")
	if code != exitWaitTimeout {
		t.Fatalf("wait timeout exit = %d, want %d (stderr=%s)", code, exitWaitTimeout, errOut)
	}
	var res waitResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); err != nil {
		t.Fatalf("timeout output decode: %v (%q)", err, out)
	}
	if !res.TimedOut || len(res.Tasks) != 1 || res.Tasks[0].TaskID != "tsk_1" || res.Tasks[0].Phase != "pending" || res.Tasks[0].WaitingReason != "waiting_for_slot" {
		t.Fatalf("timeout result = %+v", res)
	}

	mode = "failed"
	code, _, errOut = runCLI("wait", "task", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--for", "completed", "--timeout", "200ms", "--json")
	if code != exitTaskFailed {
		t.Fatalf("wait failed task exit = %d, want %d (stderr=%s)", code, exitTaskFailed, errOut)
	}
	code, _, errOut = runCLI("wait", "task", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--for", "failed", "--timeout", "200ms", "--json")
	if code != exitOK {
		t.Fatalf("wait --for failed exit = %d, want %d (stderr=%s)", code, exitOK, errOut)
	}
	code, _, _ = runCLI("wait", "task", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--for", "bogus")
	if code != exitUsage {
		t.Fatalf("invalid --for exit = %d, want %d", code, exitUsage)
	}
	code, _, _ = runCLI("wait", "task", "tsk_1", "--server", ts.url(), "--namespace", "demo", "--timeout", "0s")
	if code != exitUsage {
		t.Fatalf("invalid timeout exit = %d, want %d", code, exitUsage)
	}
	code, _, _ = runCLI("wait", "task", "tsk_1", "--server", ts.url())
	if code != exitUsage {
		t.Fatalf("missing namespace exit = %d, want %d", code, exitUsage)
	}
}

func TestWaitTraceCommand(t *testing.T) {
	cleanWriteEnv(t)
	var mu sync.Mutex
	polls := 0
	mode := "settle"
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/v1/namespaces/demo/traces/trc_1" {
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			return
		}
		mu.Lock()
		polls++
		n := polls
		mu.Unlock()
		if mode == "failed" {
			respondJSON(w, http.StatusOK, `{"events":[],"tasks":[{"metadata":{"name":"tsk_1"},"status":{"phase":"failed","waitingReason":null}}],"pruned":[]}`)
			return
		}
		if n == 1 {
			respondJSON(w, http.StatusOK, `{"events":[],"tasks":[{"metadata":{"name":"tsk_1"},"status":{"phase":"pending","waitingReason":"waiting_for_slot"}},{"metadata":{"name":"tsk_2"},"status":{"phase":"succeeded","waitingReason":null}}],"pruned":[]}`)
			return
		}
		respondJSON(w, http.StatusOK, `{"events":[],"tasks":[{"metadata":{"name":"tsk_1"},"status":{"phase":"succeeded","waitingReason":null}},{"metadata":{"name":"tsk_2"},"status":{"phase":"succeeded","waitingReason":null}}],"pruned":[]}`)
	})

	code, out, errOut := runCLI("wait", "trace", "trc_1", "--server", ts.url(), "--namespace", "demo", "--timeout", "2s", "--json")
	if code != exitOK {
		t.Fatalf("wait trace exit = %d, stderr=%s", code, errOut)
	}
	var res waitResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); err != nil {
		t.Fatalf("wait trace output decode: %v", err)
	}
	if res.TraceID != "trc_1" || res.TimedOut || len(res.Tasks) != 2 || !res.Tasks[0].Terminal || !res.Tasks[1].Terminal {
		t.Fatalf("wait trace result = %+v", res)
	}

	mode = "failed"
	code, out, errOut = runCLI("wait", "trace", "trc_1", "--server", ts.url(), "--namespace", "demo", "--timeout", "2s", "--json")
	if code != exitTaskFailed {
		t.Fatalf("wait trace failed exit = %d, want %d (stderr=%s)", code, exitTaskFailed, errOut)
	}
	if !strings.Contains(out, `"phase":"failed"`) {
		t.Fatalf("wait trace failed output = %s", out)
	}
}

func TestReceiptWaitFireAndCapabilityTest(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	eventFile := writeTestFile(t, dir, "event.json", `{"repo":"acme/x"}`, 0o600)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/v1/namespaces/demo/sources/src_main/fire":
			respondJSON(w, http.StatusOK, `{"eventId":"evt_1","traceId":"trc_1","duplicate":false,"tasks":[{"taskId":"tsk_9","capability":"cap"}],"pruned":[]}`)
		case "/v1/namespaces/demo/tasks/tsk_9":
			respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_9"},"status":{"phase":"failed","waitingReason":null}}`)
		case "/v1/namespaces/demo/capabilities/cap/test":
			respondJSON(w, http.StatusOK, `{"traceId":"trc_2","origin":"test","tasks":[{"taskId":"tsk_2","capability":"cap"}],"pruned":[],"warnings":[]}`)
		case "/v1/namespaces/demo/tasks/tsk_2":
			respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_2"},"status":{"phase":"succeeded","waitingReason":null}}`)
		default:
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		}
	})

	code, out, errOut := runCLI("sources", "fire", "--server", ts.url(), "--namespace", "demo", "--source", "src_main", "--event-file", eventFile, "--wait", "--yes", "--json")
	if code != exitTaskFailed {
		t.Fatalf("sources fire --wait failed exit = %d, want %d (stderr=%s)", code, exitTaskFailed, errOut)
	}
	var fireOut map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &fireOut); err != nil {
		t.Fatalf("fire wait output decode: %v (%q)", err, out)
	}
	if fireOut["eventId"] != "evt_1" || fireOut["traceId"] != "trc_1" {
		t.Fatalf("fire receipt fields lost: %v", fireOut)
	}
	waitDoc, _ := fireOut["wait"].(map[string]any)
	waitTasks, _ := waitDoc["tasks"].([]any)
	if len(waitTasks) != 1 {
		t.Fatalf("fire wait tasks = %v", waitDoc)
	}
	firstTask, _ := waitTasks[0].(map[string]any)
	if firstTask["taskId"] != "tsk_9" || firstTask["phase"] != "failed" {
		t.Fatalf("fire wait task = %v", firstTask)
	}

	code, out, errOut = runCLI("capabilities", "test", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--params", `{"repo":"acme/x"}`, "--wait", "--yes", "--json")
	if code != exitOK {
		t.Fatalf("capabilities test --wait exit = %d, stderr=%s", code, errOut)
	}
	var testOut map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &testOut); err != nil {
		t.Fatalf("capabilities test wait output decode: %v (%q)", err, out)
	}
	if testOut["traceId"] != "trc_2" {
		t.Fatalf("capabilities test receipt traceId = %v", testOut)
	}
	testWait, _ := testOut["wait"].(map[string]any)
	if testWait["timedOut"] != false {
		t.Fatalf("capabilities test wait = %v", testWait)
	}

	calls := ts.snapshot()
	fireCalls := 0
	var testBody []byte
	for _, call := range calls {
		if call.Path == "/v1/namespaces/demo/sources/src_main/fire" {
			fireCalls++
		}
		if call.Path == "/v1/namespaces/demo/capabilities/cap/test" {
			testBody = call.Body
		}
	}
	if fireCalls != 1 {
		t.Fatalf("write fire calls = %d, want 1 (no retry)", fireCalls)
	}
	if !strings.Contains(string(testBody), `"params":{"repo":"acme/x"}`) {
		t.Fatalf("capabilities test body = %s", testBody)
	}
}

func TestCredentialFileRotationAndFailClosed(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	credPath := writeTestFile(t, dir, "cli-credential.json", `{"version":1,"apiBaseUrl":"http://example","credential":"tok-one","account":{"id":"a","name":"n","nodeId":"nid","nodeName":"node"}}`, 0o600)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Header.Get("Authorization") == "Bearer tok-bad" {
			respondJSON(w, http.StatusUnauthorized, `{"message":"Unauthorized"}`)
			return
		}
		respondJSON(w, http.StatusOK, `{"items":1,"created":1,"duplicates":0,"durationMs":1,"cursorAdvanced":true}`)
	})

	code, out, errOut := runCLI("sources", "poll", "--server", ts.url(), "--credential-file", credPath, "--namespace", "demo", "--source", "src", "--yes", "--json")
	if code != exitOK {
		t.Fatalf("first credentialed poll exit = %d, stderr=%s", code, errOut)
	}
	if strings.Contains(out, "tok-one") || strings.Contains(errOut, "tok-one") {
		t.Fatalf("credential leaked in output")
	}
	if err := os.WriteFile(credPath, []byte(`{"version":2,"apiBaseUrl":"http://example","credential":"tok-two","account":{"id":"a","name":"n","nodeId":"nid","nodeName":"node"}}`), 0o600); err != nil {
		t.Fatalf("rotate credential file: %v", err)
	}
	code, _, errOut = runCLI("sources", "poll", "--server", ts.url(), "--credential-file", credPath, "--namespace", "demo", "--source", "src", "--yes", "--json")
	if code != exitOK {
		t.Fatalf("second credentialed poll exit = %d, stderr=%s", code, errOut)
	}
	calls := ts.snapshot()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if calls[0].Auth != "Bearer tok-one" || calls[1].Auth != "Bearer tok-two" {
		t.Fatalf("auth headers = %q / %q", calls[0].Auth, calls[1].Auth)
	}

	missing := filepath.Join(dir, "missing.json")
	code, out, _ = runCLI("sources", "poll", "--server", ts.url(), "--credential-file", missing, "--namespace", "demo", "--source", "src", "--yes", "--json")
	if code != exitUsage {
		t.Fatalf("missing credential exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(out, `"credential_error"`) {
		t.Fatalf("missing credential output = %s", out)
	}
	badPerm := writeTestFile(t, dir, "wide.json", `{"credential":"tok-bad"}`, 0o644)
	if err := os.Chmod(badPerm, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	code, _, _ = runCLI("sources", "poll", "--server", ts.url(), "--credential-file", badPerm, "--namespace", "demo", "--source", "src", "--yes", "--json")
	if code != exitUsage {
		t.Fatalf("wide-permission credential exit = %d, want %d", code, exitUsage)
	}
	corrupt := writeTestFile(t, dir, "corrupt.json", `{not-json`, 0o600)
	code, _, _ = runCLI("sources", "poll", "--server", ts.url(), "--credential-file", corrupt, "--namespace", "demo", "--source", "src", "--yes", "--json")
	if code != exitUsage {
		t.Fatalf("corrupt credential exit = %d, want %d", code, exitUsage)
	}
	if len(ts.snapshot()) != 2 {
		t.Fatalf("invalid credential cases must fail closed before any request")
	}
}

func TestUnixSocketTransportAndIgnoresNotifyKey(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "anotify.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	var mu sync.Mutex
	var auths []string
	var paths []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		respondJSON(w, http.StatusOK, `{"items":0,"created":0,"duplicates":0,"durationMs":1,"cursorAdvanced":false}`)
	})
	unixSrv := &http.Server{Handler: handler}
	go func() {
		if err := unixSrv.Serve(ln); err != nil && !strings.Contains(err.Error(), "closed") {
			t.Errorf("unix serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		if err := unixSrv.Close(); err != nil {
			t.Errorf("unix server close: %v", err)
		}
	})

	code, _, errOut := runCLI("sources", "poll", "--server", "unix://"+socketPath, "--namespace", "demo", "--source", "src", "--yes", "--json")
	if code != exitOK {
		t.Fatalf("unix poll exit = %d, stderr=%s", code, errOut)
	}
	mu.Lock()
	if len(auths) != 1 || auths[0] != "" || paths[0] != "/v1/namespaces/demo/sources/src/poll" {
		mu.Unlock()
		t.Fatalf("unix request auth=%v paths=%v", auths, paths)
	}
	mu.Unlock()

	home := t.TempDir()
	t.Setenv("HOME", home)
	notifyDir := filepath.Join(home, ".config", "anotify")
	if err := os.MkdirAll(notifyDir, 0o700); err != nil {
		t.Fatalf("mkdir notify dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(notifyDir, "credentials.json"), []byte(`{"apiKey":"notify-send-key"}`), 0o600); err != nil {
		t.Fatalf("write notify credentials fixture: %v", err)
	}
	httpTS := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		respondJSON(w, http.StatusOK, `{"items":0,"created":0,"duplicates":0,"durationMs":1,"cursorAdvanced":false}`)
	})
	code, _, errOut = runCLI("sources", "poll", "--server", httpTS.url(), "--namespace", "demo", "--source", "src", "--yes", "--json")
	if code != exitOK {
		t.Fatalf("http poll without credential file exit = %d, stderr=%s", code, errOut)
	}
	httpCalls := httpTS.snapshot()
	if len(httpCalls) != 1 || httpCalls[0].Auth != "" {
		t.Fatalf("must not read ~/.config/anotify/credentials.json, auth=%q", httpCalls[0].Auth)
	}
}

func TestHTTPErrorMappingAndEnvelopePassthrough(t *testing.T) {
	cleanWriteEnv(t)
	cases := []struct {
		name       string
		status     int
		body       string
		wantExit   int
		wantReason string
	}{
		{"bad_request", http.StatusBadRequest, `{"message":"invalid","reason":"BadRequest","code":"bad_request","details":{"field":"x"},"requestId":"req-1"}`, exitUsage, "BadRequest"},
		{"forbidden", http.StatusForbidden, `{"message":"denied","reason":"Forbidden","requestId":"req-2"}`, exitCommandFailed, "Forbidden"},
		{"not_found", http.StatusNotFound, `{"message":"missing","reason":"NotFound","requestId":"req-3"}`, exitNotFound, "NotFound"},
		{"conflict", http.StatusConflict, `{"message":"stale","reason":"resource_version_conflict","details":{"current":{"resourceVersion":"rv2"}},"requestId":"req-4"}`, exitNotFound, "resource_version_conflict"},
		{"server_error", http.StatusInternalServerError, `{"message":"boom","reason":"InternalError"}`, exitCommandFailed, "InternalError"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				respondJSON(w, tc.status, tc.body)
			})
			code, out, errOut := runCLI("sources", "poll", "--server", ts.url(), "--namespace", "demo", "--source", "src", "--yes", "--json")
			if code != tc.wantExit {
				t.Fatalf("exit = %d, want %d (stderr=%s)", code, tc.wantExit, errOut)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
				t.Fatalf("error stdout not JSON: %v (%q)", err, out)
			}
			if doc["reason"] != tc.wantReason {
				t.Fatalf("reason = %v, want %s", doc["reason"], tc.wantReason)
			}
			if doc["message"] == "" {
				t.Fatalf("message not passed through: %v", doc)
			}
			if !strings.Contains(errOut, "HTTP") {
				t.Fatalf("stderr missing HTTP status: %q", errOut)
			}
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		addr := ln.Addr().String()
		if err := ln.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		code, out, errOut := runCLI("sources", "poll", "--server", "http://"+addr, "--namespace", "demo", "--source", "src", "--yes", "--json")
		if code != exitUnreachable {
			t.Fatalf("unreachable exit = %d, want %d (stderr=%s)", code, exitUnreachable, errOut)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
			t.Fatalf("unreachable output decode: %v (%q)", err, out)
		}
		if doc["reason"] != "server_unreachable" {
			t.Fatalf("unreachable reason = %v", doc["reason"])
		}
	})
}

func TestNonTTYWriteDoesNotBlockWithoutYes(t *testing.T) {
	cleanWriteEnv(t)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		respondJSON(w, http.StatusOK, `{"kind":"Node","metadata":{"name":"node-a"}}`)
	})
	code, _, errOut := runCLI("nodes", "drain", "--server", ts.url(), "--node", "node-a", "--json")
	if code != exitOK {
		t.Fatalf("non-tty drain exit = %d, stderr=%s", code, errOut)
	}
	if len(ts.snapshot()) != 1 {
		t.Fatalf("non-tty write did not reach server")
	}
}

func TestEventsReplayContractNoTarget(t *testing.T) {
	cleanWriteEnv(t)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/events/evt_1/replay" {
			if strings.Contains(string(body), "target") {
				respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"unexpected target"}`)
				return
			}
			respondJSON(w, http.StatusOK, `{"dryRun":false,"replayedFromEventId":"evt_1","eventId":"evt_2","traceId":"trc_2","tasks":[],"pruned":[],"targets":[]}`)
			return
		}
		respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
	})
	code, _, _ := runCLI("events", "replay", "--server", ts.url(), "--namespace", "demo", "--event", "evt_1", "--target", "cap_analyze", "--yes", "--json")
	if code != exitUsage {
		t.Fatalf("chained replay target exit = %d, want %d", code, exitUsage)
	}
	if len(ts.snapshot()) != 0 {
		t.Fatalf("replay with removed --target must not call server")
	}
	code, out, errOut := runCLI("events", "replay", "--server", ts.url(), "--namespace", "demo", "--event", "evt_1", "--yes", "--json")
	if code != exitOK {
		t.Fatalf("replay exit = %d, stderr=%s", code, errOut)
	}
	if !strings.Contains(out, `"eventId":"evt_2"`) || !strings.Contains(out, `"traceId":"trc_2"`) {
		t.Fatalf("replay receipt lost: %s", out)
	}
	calls := ts.snapshot()
	if len(calls) != 1 || calls[0].Path != "/v1/namespaces/demo/events/evt_1/replay" {
		t.Fatalf("replay calls = %+v", calls)
	}
	var request map[string]any
	if err := json.Unmarshal(calls[0].Body, &request); err != nil {
		t.Fatalf("replay request decode: %v", err)
	}
	if len(request) != 1 || request["dryRun"] != false {
		t.Fatalf("replay request body = %v", request)
	}
}

func TestPlaybookFileContentSync(t *testing.T) {
	cleanWriteEnv(t)

	t.Run("render creates new package from local directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "capabilities"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		capContent := "apiVersion: anotify/v1\nkind: Capability\nmetadata:\n  name: echo\nspec:\n  run:\n    command: echo hi\n"
		playbookContent := "apiVersion: anotify/v1\nkind: Playbook\nmetadata:\n  name: demo-pb\n  displayName: Demo\nspec:\n  values:\n    type: object\n    properties:\n      env:\n        type: string\n  capabilities:\n    - capabilities/echo.yaml\n  sources: []\n"
		if err := os.WriteFile(filepath.Join(dir, "capabilities", "echo.yaml"), []byte(capContent), 0o600); err != nil {
			t.Fatalf("write capability: %v", err)
		}
		playbookPath := writeTestFile(t, dir, "playbook.yaml", playbookContent, 0o600)
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb":
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"missing"}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/playbooks":
				var doc map[string]any
				if err := json.Unmarshal(body, &doc); err != nil {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"bad json"}`)
					return
				}
				spec, _ := doc["spec"].(map[string]any)
				files, _ := spec["files"].(map[string]any)
				if files["playbook.yaml"] != playbookContent || files["capabilities/echo.yaml"] != capContent {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"files mismatch"}`)
					return
				}
				respondJSON(w, http.StatusCreated, `{"kind":"Playbook","metadata":{"name":"demo-pb","resourceVersion":"rv1"}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb/render":
				if !strings.Contains(string(body), `"env":"prod"`) {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"values missing"}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"values":{"env":"prod"},"valuesDigest":"sha256:new","files":{},"capabilities":[],"sources":[]}`)
			default:
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			}
		})
		code, out, errOut := runCLI("playbooks", "render", "--server", ts.url(), "--namespace", "demo", "--file", playbookPath, "--params", `{"env":"prod"}`, "--json")
		if code != exitOK {
			t.Fatalf("render new package exit = %d, stderr=%s", code, errOut)
		}
		if !strings.Contains(out, `"valuesDigest":"sha256:new"`) {
			t.Fatalf("render output = %s", out)
		}
		calls := ts.snapshot()
		if len(calls) != 3 {
			t.Fatalf("render calls = %d, want 3", len(calls))
		}
		if calls[0].Method != http.MethodGet || calls[1].Method != http.MethodPost || calls[2].Path != "/v1/namespaces/demo/playbooks/demo-pb/render" {
			t.Fatalf("render calls = %+v", calls)
		}
	})

	t.Run("install updates changed local package", func(t *testing.T) {
		dir := t.TempDir()
		playbookContent := "apiVersion: anotify/v1\nkind: Playbook\nmetadata:\n  name: demo-pb\nspec:\n  files: {\"playbook.yaml\": \"new-body\"}\n"
		playbookPath := writeTestFile(t, dir, "playbook.yaml", playbookContent, 0o600)
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb":
				respondJSON(w, http.StatusOK, `{"kind":"Playbook","metadata":{"name":"demo-pb","resourceVersion":"rv-old"},"spec":{"files":{"playbook.yaml":"old-body"}}}`)
			case r.Method == http.MethodPut && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb":
				var doc map[string]any
				if err := json.Unmarshal(body, &doc); err != nil {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"bad json"}`)
					return
				}
				meta, _ := doc["metadata"].(map[string]any)
				if meta["resourceVersion"] != "rv-old" {
					respondJSON(w, http.StatusConflict, `{"reason":"resource_version_conflict","message":"stale"}`)
					return
				}
				spec, _ := doc["spec"].(map[string]any)
				files, _ := spec["files"].(map[string]any)
				if files["playbook.yaml"] != "new-body" {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"new body not sent"}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"kind":"Playbook","metadata":{"name":"demo-pb","resourceVersion":"rv-new"}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb/install":
				if !strings.Contains(string(body), `"env":"prod"`) {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"values missing"}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"kind":"InstallReceipt","install":{"dryRun":false}}`)
			default:
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			}
		})
		code, _, errOut := runCLI("playbooks", "install", "--server", ts.url(), "--namespace", "demo", "--file", playbookPath, "--params", `{"env":"prod"}`, "--yes", "--json")
		if code != exitOK {
			t.Fatalf("install changed package exit = %d, stderr=%s", code, errOut)
		}
		calls := ts.snapshot()
		if len(calls) != 3 {
			t.Fatalf("install calls = %d, want 3", len(calls))
		}
		if calls[0].Method != http.MethodGet || calls[1].Method != http.MethodPut || calls[2].Path != "/v1/namespaces/demo/playbooks/demo-pb/install" {
			t.Fatalf("install calls = %+v", calls)
		}
	})

	t.Run("unchanged package skips write", func(t *testing.T) {
		dir := t.TempDir()
		playbookContent := "apiVersion: anotify/v1\nkind: Playbook\nmetadata:\n  name: demo-pb\nspec:\n  files: {\"playbook.yaml\": \"same-body\"}\n"
		playbookPath := writeTestFile(t, dir, "playbook.yaml", playbookContent, 0o600)
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb":
				respondJSON(w, http.StatusOK, `{"kind":"Playbook","metadata":{"name":"demo-pb","resourceVersion":"rv-same"},"spec":{"files":{"playbook.yaml":"same-body"}}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/playbooks/demo-pb/render":
				respondJSON(w, http.StatusOK, `{"values":{},"valuesDigest":"sha256:same","files":{},"capabilities":[],"sources":[]}`)
			default:
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			}
		})
		code, _, errOut := runCLI("playbooks", "render", "--server", ts.url(), "--namespace", "demo", "--file", playbookPath, "--json")
		if code != exitOK {
			t.Fatalf("render unchanged package exit = %d, stderr=%s", code, errOut)
		}
		calls := ts.snapshot()
		if len(calls) != 2 || calls[0].Method != http.MethodGet || calls[1].Method != http.MethodPost {
			t.Fatalf("unchanged calls = %+v", calls)
		}
	})
}

func TestApplyFullCapabilityManifestWithResourceVersion(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	fullManifest := `{
		"apiVersion":"anotify/v1",
		"kind":"Capability",
		"metadata":{"name":"analyze","namespace":"demo","resourceVersion":"rv1","version":1,"uid":"uid-1","creationTimestamp":"2026-01-01T00:00:00Z"},
		"spec":{"run":{"command":"echo hi"},"params":{"type":"object"},"next":["other"]},
		"status":{"enabled":true}
	}`
	fullFile := writeTestFile(t, dir, "capability-full.json", fullManifest, 0o600)
	changedFile := writeTestFile(t, dir, "capability-changed.json", strings.Replace(fullManifest, `"echo hi"`, `"echo new"`, 1), 0o600)

	t.Run("unchanged immutable content patches mutable fields", func(t *testing.T) {
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/capabilities/analyze":
				if r.URL.Query().Get("includeBody") != "true" {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"missing includeBody"}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv1"},"spec":{"run":{"command":"echo hi"},"params":{"type":"object"},"next":[]}}`)
			case r.Method == http.MethodPatch && r.URL.Path == "/v1/namespaces/demo/capabilities/analyze":
				var doc map[string]json.RawMessage
				if err := json.Unmarshal(body, &doc); err != nil {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"bad json"}`)
					return
				}
				var meta map[string]json.RawMessage
				_ = json.Unmarshal(doc["metadata"], &meta)
				if _, has := meta["uid"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"uid leaked"}`)
					return
				}
				if _, has := meta["creationTimestamp"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"creationTimestamp leaked"}`)
					return
				}
				var spec map[string]json.RawMessage
				_ = json.Unmarshal(doc["spec"], &spec)
				if _, has := spec["run"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"immutable_field","message":"run present"}`)
					return
				}
				if _, has := spec["params"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"immutable_field","message":"params present"}`)
					return
				}
				if _, has := spec["next"]; !has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"next missing"}`)
					return
				}
				if _, has := doc["status"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"status_not_writable","message":"status present"}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv2"}}`)
			default:
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			}
		})
		code, _, errOut := runCLI("apply", "--server", ts.url(), "--namespace", "demo", "--file", fullFile, "--yes", "--json")
		if code != exitOK {
			t.Fatalf("apply full manifest exit = %d, stderr=%s", code, errOut)
		}
		calls := ts.snapshot()
		if len(calls) != 2 || calls[0].Method != http.MethodGet || calls[1].Method != http.MethodPatch {
			t.Fatalf("full manifest calls = %+v", calls)
		}
	})

	t.Run("changed immutable content creates new version", func(t *testing.T) {
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/capabilities/analyze":
				respondJSON(w, http.StatusOK, `{"kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv1","version":1},"spec":{"run":{"command":"echo hi"},"params":{"type":"object"},"next":[]}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/capabilities":
				var doc map[string]json.RawMessage
				if err := json.Unmarshal(body, &doc); err != nil {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"bad json"}`)
					return
				}
				var meta map[string]json.RawMessage
				_ = json.Unmarshal(doc["metadata"], &meta)
				if _, has := meta["resourceVersion"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"resourceVersion on create"}`)
					return
				}
				if _, has := meta["uid"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"uid leaked"}`)
					return
				}
				if _, has := meta["version"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"stale version must be omitted"}`)
					return
				}
				if !strings.Contains(string(doc["spec"]), `"echo new"`) {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"new content missing"}`)
					return
				}
				respondJSON(w, http.StatusCreated, `{"kind":"Capability","metadata":{"name":"analyze","version":2,"resourceVersion":"rv2"}}`)
			default:
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			}
		})
		code, _, errOut := runCLI("apply", "--server", ts.url(), "--namespace", "demo", "--file", changedFile, "--yes", "--json")
		if code != exitOK {
			t.Fatalf("apply changed manifest exit = %d, stderr=%s", code, errOut)
		}
		calls := ts.snapshot()
		if len(calls) != 2 || calls[0].Method != http.MethodGet || calls[1].Method != http.MethodPost {
			t.Fatalf("changed manifest calls = %+v", calls)
		}
	})

	t.Run("stale resourceVersion fails closed", func(t *testing.T) {
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/capabilities/analyze" {
				respondJSON(w, http.StatusOK, `{"kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv-new"},"spec":{"run":{"command":"echo hi"},"params":{"type":"object"},"next":[]}}`)
				return
			}
			respondJSON(w, http.StatusInternalServerError, `{"reason":"InternalError","message":"unexpected write"}`)
		})
		code, out, _ := runCLI("apply", "--server", ts.url(), "--namespace", "demo", "--file", changedFile, "--yes", "--json")
		if code != exitNotFound {
			t.Fatalf("stale apply exit = %d, want %d", code, exitNotFound)
		}
		if !strings.Contains(out, `"resource_version_conflict"`) || !strings.Contains(out, `"rv-new"`) {
			t.Fatalf("stale apply output = %s", out)
		}
		if len(ts.snapshot()) != 1 {
			t.Fatalf("stale apply must not write")
		}
	})

	t.Run("patch command rejects changed immutable content", func(t *testing.T) {
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/capabilities/analyze" {
				respondJSON(w, http.StatusOK, `{"kind":"Capability","metadata":{"name":"analyze","resourceVersion":"rv1"},"spec":{"run":{"command":"echo hi"},"params":{"type":"object"},"next":[]}}`)
				return
			}
			respondJSON(w, http.StatusInternalServerError, `{"reason":"InternalError","message":"unexpected write"}`)
		})
		code, _, errOut := runCLI("patch", "--server", ts.url(), "--namespace", "demo", "--file", changedFile, "--yes", "--json")
		if code != exitUsage {
			t.Fatalf("patch changed content exit = %d, stderr=%s", code, errOut)
		}
		if len(ts.snapshot()) != 1 {
			t.Fatalf("patch changed content must not write")
		}
	})
}

func TestPlacementCreateAndMatchTagsPreservation(t *testing.T) {
	cleanWriteEnv(t)

	t.Run("create without resourceVersion", func(t *testing.T) {
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch r.Method {
			case http.MethodGet:
				respondJSON(w, http.StatusOK, `{"apiVersion":"anotify/v1","kind":"CapabilityPlacement","metadata":{"name":"cap"},"spec":{"mode":"manual","matchTags":[]},"status":{"matchedNodes":[],"excludedNodes":[]}}`)
			case http.MethodPut:
				var doc map[string]any
				if err := json.Unmarshal(body, &doc); err != nil {
					t.Fatalf("placement PUT decode: %v", err)
				}
				meta, _ := doc["metadata"].(map[string]any)
				if _, has := meta["resourceVersion"]; has {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"resourceVersion must be omitted on create"}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"apiVersion":"anotify/v1","kind":"CapabilityPlacement","metadata":{"name":"cap","resourceVersion":"rv1"},"spec":{"mode":"auto","matchTags":[]},"status":{"matchedNodes":[],"excludedNodes":[]}}`)
			default:
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			}
		})
		code, _, errOut := runCLI("capabilities", "placement", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--set", "auto", "--yes", "--json")
		if code != exitOK {
			t.Fatalf("placement create exit = %d, stderr=%s", code, errOut)
		}
		calls := ts.snapshot()
		if len(calls) != 2 || calls[1].Method != http.MethodPut {
			t.Fatalf("placement create calls = %+v", calls)
		}
	})

	t.Run("preserves non-empty matchTags", func(t *testing.T) {
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch r.Method {
			case http.MethodGet:
				respondJSON(w, http.StatusOK, `{"apiVersion":"anotify/v1","kind":"CapabilityPlacement","metadata":{"name":"cap","resourceVersion":"rv-1"},"spec":{"mode":"auto","matchTags":["gpu","prod"]},"status":{"matchedNodes":[],"excludedNodes":[]}}`)
			case http.MethodPut:
				var doc map[string]any
				if err := json.Unmarshal(body, &doc); err != nil {
					t.Fatalf("placement PUT decode: %v", err)
				}
				spec, _ := doc["spec"].(map[string]any)
				tags, _ := spec["matchTags"].([]any)
				if len(tags) != 2 || tags[0] != "gpu" || tags[1] != "prod" {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"matchTags lost"}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"apiVersion":"anotify/v1","kind":"CapabilityPlacement","metadata":{"name":"cap","resourceVersion":"rv-2"},"spec":{"mode":"auto","matchTags":["gpu","prod"]},"status":{"matchedNodes":[],"excludedNodes":[]}}`)
			default:
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			}
		})
		code, _, errOut := runCLI("capabilities", "placement", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--set", "auto", "--yes", "--json")
		if code != exitOK {
			t.Fatalf("placement preserve tags exit = %d, stderr=%s", code, errOut)
		}
	})
}

func TestWaitTraceTimeoutAndNon200(t *testing.T) {
	cleanWriteEnv(t)

	t.Run("timeout", func(t *testing.T) {
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			respondJSON(w, http.StatusOK, `{"events":[],"tasks":[{"metadata":{"name":"tsk_1"},"status":{"phase":"pending","waitingReason":"waiting_for_slot"}}],"pruned":[]}`)
		})
		code, out, errOut := runCLI("wait", "trace", "trc_1", "--server", ts.url(), "--namespace", "demo", "--timeout", "500ms", "--json")
		if code != exitWaitTimeout {
			t.Fatalf("wait trace timeout exit = %d, want %d (stderr=%s)", code, exitWaitTimeout, errOut)
		}
		var res waitResult
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); err != nil {
			t.Fatalf("wait trace timeout output decode: %v (%q)", err, out)
		}
		if !res.TimedOut || len(res.Tasks) != 1 || res.Tasks[0].Phase != "pending" {
			t.Fatalf("wait trace timeout result = %+v", res)
		}
	})

	t.Run("non 200", func(t *testing.T) {
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			respondJSON(w, http.StatusInternalServerError, `{"reason":"InternalError","message":"trace backend down"}`)
		})
		code, out, errOut := runCLI("wait", "trace", "trc_1", "--server", ts.url(), "--namespace", "demo", "--timeout", "2s", "--json")
		if code != exitCommandFailed {
			t.Fatalf("wait trace non-200 exit = %d, want %d (stderr=%s)", code, exitCommandFailed, errOut)
		}
		if !strings.Contains(out, `"reason":"InternalError"`) || !strings.Contains(errOut, "HTTP 500") {
			t.Fatalf("wait trace non-200 output=%s stderr=%s", out, errOut)
		}
	})
}

func TestReceiptWaitTimeoutExit124(t *testing.T) {
	cleanWriteEnv(t)
	dir := t.TempDir()
	eventFile := writeTestFile(t, dir, "event.json", `{"repo":"acme/x"}`, 0o600)
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/v1/namespaces/demo/sources/src_main/fire":
			respondJSON(w, http.StatusOK, `{"eventId":"evt_1","traceId":"trc_1","duplicate":false,"tasks":[{"taskId":"tsk_9","capability":"cap"}],"pruned":[]}`)
		case "/v1/namespaces/demo/tasks/tsk_9":
			respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_9"},"status":{"phase":"pending","waitingReason":"waiting_for_slot"}}`)
		case "/v1/namespaces/demo/capabilities/cap/test":
			respondJSON(w, http.StatusOK, `{"traceId":"trc_2","origin":"test","tasks":[{"taskId":"tsk_2","capability":"cap"}],"pruned":[],"warnings":[]}`)
		case "/v1/namespaces/demo/tasks/tsk_2":
			respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_2"},"status":{"phase":"pending","waitingReason":"waiting_for_slot"}}`)
		default:
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		}
	})

	code, out, errOut := runCLI("sources", "fire", "--server", ts.url(), "--namespace", "demo", "--source", "src_main", "--event-file", eventFile, "--wait", "--timeout", "500ms", "--yes", "--json")
	if code != exitWaitTimeout {
		t.Fatalf("sources fire wait timeout exit = %d, want %d (stderr=%s)", code, exitWaitTimeout, errOut)
	}
	var fireOut map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &fireOut); err != nil {
		t.Fatalf("fire timeout output decode: %v (%q)", err, out)
	}
	if fireOut["eventId"] != "evt_1" || fireOut["traceId"] != "trc_1" {
		t.Fatalf("fire timeout receipt lost: %v", fireOut)
	}
	waitDoc, _ := fireOut["wait"].(map[string]any)
	if waitDoc["timedOut"] != true {
		t.Fatalf("fire timeout wait = %v", waitDoc)
	}

	code, out, errOut = runCLI("capabilities", "test", "--server", ts.url(), "--namespace", "demo", "--capability", "cap", "--wait", "--timeout", "500ms", "--yes", "--json")
	if code != exitWaitTimeout {
		t.Fatalf("capabilities test wait timeout exit = %d, want %d (stderr=%s)", code, exitWaitTimeout, errOut)
	}
	var testOut map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &testOut); err != nil {
		t.Fatalf("capabilities test timeout output decode: %v (%q)", err, out)
	}
	if testOut["traceId"] != "trc_2" {
		t.Fatalf("capabilities test timeout receipt lost: %v", testOut)
	}
	testWait, _ := testOut["wait"].(map[string]any)
	if testWait["timedOut"] != true {
		t.Fatalf("capabilities test timeout wait = %v", testWait)
	}
}

func TestCredentialRotationWithinSingleCommand(t *testing.T) {
	cleanWriteEnv(t)

	t.Run("wait poll", func(t *testing.T) {
		dir := t.TempDir()
		credPath := writeTestFile(t, dir, "cli-credential.json", `{"version":1,"credential":"tok-one"}`, 0o600)
		polls := 0
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			polls++
			if polls == 1 {
				if err := os.WriteFile(credPath, []byte(`{"version":1,"credential":"tok-two"}`), 0o600); err != nil {
					t.Fatalf("rotate credential: %v", err)
				}
				respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_1"},"status":{"phase":"pending","waitingReason":"waiting_for_slot"}}`)
				return
			}
			respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_1"},"status":{"phase":"succeeded","waitingReason":null}}`)
		})
		code, _, errOut := runCLI("wait", "task", "tsk_1", "--server", ts.url(), "--credential-file", credPath, "--namespace", "demo", "--timeout", "2s", "--json")
		if code != exitOK {
			t.Fatalf("wait credential rotation exit = %d, stderr=%s", code, errOut)
		}
		calls := ts.snapshot()
		if len(calls) != 2 || calls[0].Auth != "Bearer tok-one" || calls[1].Auth != "Bearer tok-two" {
			t.Fatalf("wait auth rotation = %+v", calls)
		}
	})

	t.Run("placement get put", func(t *testing.T) {
		dir := t.TempDir()
		credPath := writeTestFile(t, dir, "cli-credential.json", `{"version":1,"credential":"tok-one"}`, 0o600)
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch r.Method {
			case http.MethodGet:
				if err := os.WriteFile(credPath, []byte(`{"version":1,"credential":"tok-two"}`), 0o600); err != nil {
					t.Fatalf("rotate credential: %v", err)
				}
				respondJSON(w, http.StatusOK, `{"apiVersion":"anotify/v1","kind":"CapabilityPlacement","metadata":{"name":"cap","resourceVersion":"rv-1"},"spec":{"mode":"manual","matchTags":[]},"status":{"matchedNodes":[],"excludedNodes":[]}}`)
			case http.MethodPut:
				respondJSON(w, http.StatusOK, `{"apiVersion":"anotify/v1","kind":"CapabilityPlacement","metadata":{"name":"cap","resourceVersion":"rv-2"},"spec":{"mode":"auto","matchTags":[]},"status":{"matchedNodes":[],"excludedNodes":[]}}`)
			}
		})
		code, _, errOut := runCLI("capabilities", "placement", "--server", ts.url(), "--credential-file", credPath, "--namespace", "demo", "--capability", "cap", "--set", "auto", "--yes", "--json")
		if code != exitOK {
			t.Fatalf("placement credential rotation exit = %d, stderr=%s", code, errOut)
		}
		calls := ts.snapshot()
		if len(calls) != 2 || calls[0].Auth != "Bearer tok-one" || calls[1].Auth != "Bearer tok-two" {
			t.Fatalf("placement auth rotation = %+v", calls)
		}
	})
}

func TestEnvContextRawSocketAndNodeCLI(t *testing.T) {
	t.Run("raw local socket env drives write and wait", func(t *testing.T) {
		cleanWriteEnv(t)
		dir := t.TempDir()
		socketPath := filepath.Join(dir, "anotify.sock")
		ln, err := net.Listen("unix", socketPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		var mu sync.Mutex
		var auths []string
		var paths []string
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			if strings.Contains(r.URL.Path, "/tasks/") {
				respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_1"},"status":{"phase":"succeeded","waitingReason":null}}`)
				return
			}
			respondJSON(w, http.StatusOK, `{"items":1,"created":1,"duplicates":0,"durationMs":1,"cursorAdvanced":true}`)
		})
		unixSrv := &http.Server{Handler: handler}
		go func() {
			if err := unixSrv.Serve(ln); err != nil && !strings.Contains(err.Error(), "closed") {
				t.Errorf("unix serve: %v", err)
			}
		}()
		t.Cleanup(func() {
			if err := unixSrv.Close(); err != nil {
				t.Errorf("unix server close: %v", err)
			}
		})
		t.Setenv("ANOTIFY_LOCAL_SOCKET", socketPath)
		code, _, errOut := runCLI("sources", "poll", "--namespace", "demo", "--source", "src", "--yes", "--json")
		if code != exitOK {
			t.Fatalf("raw socket poll exit = %d, stderr=%s", code, errOut)
		}
		code, _, errOut = runCLI("wait", "task", "tsk_1", "--namespace", "demo", "--timeout", "2s", "--json")
		if code != exitOK {
			t.Fatalf("raw socket wait exit = %d, stderr=%s", code, errOut)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(paths) != 2 || paths[0] != "/v1/namespaces/demo/sources/src/poll" || paths[1] != "/v1/namespaces/demo/tasks/tsk_1" {
			t.Fatalf("raw socket paths = %v", paths)
		}
		if len(auths) != 2 || auths[0] != "" || auths[1] != "" {
			t.Fatalf("raw socket auth = %v", auths)
		}
	})

	t.Run("node cli env drives write and wait", func(t *testing.T) {
		cleanWriteEnv(t)
		dir := t.TempDir()
		credPath := writeTestFile(t, dir, "cli-credential.json", `{"version":1,"credential":"tok-env"}`, 0o600)
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			if strings.Contains(r.URL.Path, "/tasks/") {
				respondJSON(w, http.StatusOK, `{"metadata":{"name":"tsk_1"},"status":{"phase":"succeeded","waitingReason":null}}`)
				return
			}
			respondJSON(w, http.StatusOK, `{"items":0,"created":0,"duplicates":0,"durationMs":1,"cursorAdvanced":false}`)
		})
		t.Setenv("ANOTIFY_CLI_URL", ts.url())
		t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", credPath)
		code, _, errOut := runCLI("sources", "poll", "--namespace", "demo", "--source", "src", "--yes", "--json")
		if code != exitOK {
			t.Fatalf("node sa env poll exit = %d, stderr=%s", code, errOut)
		}
		code, _, errOut = runCLI("wait", "task", "tsk_1", "--namespace", "demo", "--timeout", "2s", "--json")
		if code != exitOK {
			t.Fatalf("node sa env wait exit = %d, stderr=%s", code, errOut)
		}
		calls := ts.snapshot()
		if len(calls) != 2 || calls[0].Auth != "Bearer tok-env" || calls[1].Auth != "Bearer tok-env" {
			t.Fatalf("node sa env calls = %+v", calls)
		}
	})
}

func withStdinContent(t *testing.T, content string) {
	t.Helper()
	path := writeTestFile(t, t.TempDir(), "stdin", content, 0o600)
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open stdin fixture: %v", err)
	}
	old := os.Stdin
	os.Stdin = file
	t.Cleanup(func() {
		os.Stdin = old
		_ = file.Close()
	})
}

func TestStdinFileInputs(t *testing.T) {
	cleanWriteEnv(t)

	t.Run("apply file dash", func(t *testing.T) {
		withStdinContent(t, `{"apiVersion":"anotify/v1","kind":"Capability","metadata":{"name":"stdin-cap"},"spec":{"run":{"command":"echo stdin"}}}`)
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			if r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/capabilities" {
				if !strings.Contains(string(body), `"name":"stdin-cap"`) {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"stdin body lost"}`)
					return
				}
				respondJSON(w, http.StatusCreated, `{"kind":"Capability","metadata":{"name":"stdin-cap"}}`)
				return
			}
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		})
		code, _, errOut := runCLI("apply", "--server", ts.url(), "--namespace", "demo", "--file", "-", "--yes", "--json")
		if code != exitOK {
			t.Fatalf("apply stdin exit = %d, stderr=%s", code, errOut)
		}
		if len(ts.snapshot()) != 1 {
			t.Fatalf("apply stdin calls = %d", len(ts.snapshot()))
		}
	})

	t.Run("event file dash", func(t *testing.T) {
		withStdinContent(t, `{"type":"push","payload":{"repo":"stdin/x"}}`)
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			if r.URL.Path == "/v1/namespaces/demo/sources/src/dry-run" {
				if !strings.Contains(string(body), `"repo":"stdin/x"`) || !strings.Contains(string(body), `"type":"push"`) {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"stdin event lost"}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"targets":[],"pruned":[]}`)
				return
			}
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		})
		code, _, errOut := runCLI("sources", "dry-run", "--server", ts.url(), "--namespace", "demo", "--source", "src", "--event-file", "-", "--json")
		if code != exitOK {
			t.Fatalf("event-file stdin exit = %d, stderr=%s", code, errOut)
		}
		if len(ts.snapshot()) != 1 {
			t.Fatalf("event-file stdin calls = %d", len(ts.snapshot()))
		}
	})

	t.Run("playbook file dash", func(t *testing.T) {
		content := "apiVersion: anotify/v1\nkind: Playbook\nmetadata:\n  name: stdin-pb\nspec:\n  values:\n    type: object\n  capabilities: []\n  sources: []\n"
		withStdinContent(t, content)
		ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/namespaces/demo/playbooks/stdin-pb":
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"missing"}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/playbooks":
				if !strings.Contains(string(body), `"playbook.yaml"`) {
					respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"stdin playbook lost"}`)
					return
				}
				respondJSON(w, http.StatusCreated, `{"kind":"Playbook","metadata":{"name":"stdin-pb","resourceVersion":"rv1"}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/namespaces/demo/playbooks/stdin-pb/render":
				respondJSON(w, http.StatusOK, `{"values":{},"valuesDigest":"sha256:stdin","files":{},"capabilities":[],"sources":[]}`)
			default:
				respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
			}
		})
		code, _, errOut := runCLI("playbooks", "render", "--server", ts.url(), "--namespace", "demo", "--file", "-", "--json")
		if code != exitOK {
			t.Fatalf("playbook stdin exit = %d, stderr=%s", code, errOut)
		}
		if len(ts.snapshot()) != 3 {
			t.Fatalf("playbook stdin calls = %d, want 3", len(ts.snapshot()))
		}
	})
}

func splitCommandLine(line string) []string {
	var out []string
	var b strings.Builder
	var quote rune
	inToken := false
	for _, r := range line {
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				b.WriteRune(r)
			}
			inToken = true
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			inToken = true
			continue
		}
		if r == ' ' || r == '\t' {
			if inToken {
				out = append(out, b.String())
				b.Reset()
				inToken = false
			}
			continue
		}
		b.WriteRune(r)
		inToken = true
	}
	if inToken {
		out = append(out, b.String())
	}
	return out
}

func TestDocsWriteExamplesExecutable(t *testing.T) {
	cleanWriteEnv(t)
	raw, err := os.ReadFile("../../docs/anotifyctl-cli.md")
	if err != nil {
		t.Fatalf("read manual: %v", err)
	}
	var deleteLine, reclaimLine string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "anotifyctl delete ") {
			deleteLine = trimmed
		}
		if strings.HasPrefix(trimmed, "anotifyctl nodes reclaim ") {
			reclaimLine = trimmed
		}
	}
	if deleteLine == "" || reclaimLine == "" {
		t.Fatalf("manual write examples missing: delete=%q reclaim=%q", deleteLine, reclaimLine)
	}
	ts := newWriteTestServer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/namespaces/demo/capabilities/cap_analyze":
			if r.URL.Query().Get("resourceVersion") != "rv_123" {
				respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"resourceVersion missing"}`)
				return
			}
			respondJSON(w, http.StatusNoContent, ``)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/nodes/node-a/slots/1/reclaim":
			if !strings.Contains(string(body), `"reason":"host rebuilt"`) || !strings.Contains(string(body), `"confirm":true`) {
				respondJSON(w, http.StatusBadRequest, `{"reason":"BadRequest","message":"reclaim body mismatch"}`)
				return
			}
			respondJSON(w, http.StatusOK, `{"status":"reclaimed","node":"node-a","slot":1}`)
		default:
			respondJSON(w, http.StatusNotFound, `{"reason":"NotFound","message":"unexpected"}`)
		}
	})
	t.Setenv("ANOTIFY_SERVER", ts.url())
	t.Setenv("ANOTIFY_NAMESPACE", "demo")
	for _, line := range []string{deleteLine, reclaimLine} {
		tokens := splitCommandLine(line)
		if len(tokens) < 2 || tokens[0] != "anotifyctl" {
			t.Fatalf("invalid documented command: %q", line)
		}
		code, _, errOut := runCLI(tokens[1:]...)
		if code != exitOK {
			t.Fatalf("documented command failed (%d): %s\nstderr=%s", code, line, errOut)
		}
	}
	calls := ts.snapshot()
	if len(calls) != 2 || calls[0].Method != http.MethodDelete || calls[1].Method != http.MethodPost {
		t.Fatalf("documented commands calls = %+v", calls)
	}
}
