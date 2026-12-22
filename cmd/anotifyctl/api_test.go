package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestEmbeddedAPISpecsMatchCanonical(t *testing.T) {
	if len(embeddedAPISpecBundle) != len(apiSpecFileNames) {
		t.Fatalf("embedded spec count = %d, want %d", len(embeddedAPISpecBundle), len(apiSpecFileNames))
	}
	for _, name := range apiSpecFileNames {
		disk, err := os.ReadFile(filepath.Join("..", "..", "api", name))
		if err != nil {
			t.Fatalf("read canonical %s: %v", name, err)
		}
		encoded, ok := embeddedAPISpecBundle[name]
		if !ok || strings.TrimSpace(encoded) == "" {
			t.Fatalf("embedded bundle missing %s", name)
		}
		embedded, err := decodeAPISpecBase64(encoded)
		if err != nil {
			t.Fatalf("decode embedded %s: %v", name, err)
		}
		if !bytes.Equal(embedded, disk) {
			t.Fatalf("api_specs_gen.go is stale for %s: run make api-bundles", name)
		}
	}
}

func TestAPIListAndFilter(t *testing.T) {
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")

	var out, errOut bytes.Buffer
	code := run([]string{"api", "list", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("api list exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var all apiListResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &all); err != nil {
		t.Fatalf("api list decode: %v", err)
	}
	if all.Total < 150 || len(all.Operations) != all.Total {
		t.Fatalf("api list total=%d operations=%d, want at least 150 and equal", all.Total, len(all.Operations))
	}
	if len(all.SpecFiles) != 5 {
		t.Fatalf("api list specFiles = %v, want 5 canonical files", all.SpecFiles)
	}
	if all.Operations[0].Tags == nil {
		t.Fatalf("api list operation tags must be [] not null")
	}
	foundListTasks := false
	for _, op := range all.Operations {
		if op.OperationID == "listTasks" && op.Method == "GET" && op.Path == "/v1/namespaces/{namespace}/tasks" && op.SpecFile == "resource.yaml" {
			foundListTasks = true
			if len(op.Tags) != 1 || op.Tags[0] != "tasks" {
				t.Fatalf("listTasks tags = %v, want [tasks]", op.Tags)
			}
		}
	}
	if !foundListTasks {
		t.Fatalf("api list did not include listTasks GET /v1/namespaces/{namespace}/tasks")
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "list", "--filter", "tasks", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("filtered api list exit = %d, want %d", code, exitOK)
	}
	var filtered apiListResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &filtered); err != nil {
		t.Fatalf("filtered api list decode: %v", err)
	}
	if filtered.Total == 0 || filtered.Total >= all.Total {
		t.Fatalf("filtered total = %d, want between 1 and %d", filtered.Total, all.Total-1)
	}
	for _, op := range filtered.Operations {
		haystack := strings.ToLower(strings.Join([]string{op.Method, op.Path, op.OperationID, op.Summary, strings.Join(op.Tags, " "), op.SpecFile}, " "))
		if !strings.Contains(haystack, "tasks") {
			t.Fatalf("filtered operation %s %s does not match filter", op.Method, op.Path)
		}
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "list", "--filter", "no-such-operation-xyz", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("empty api list exit = %d, want %d", code, exitOK)
	}
	if !strings.Contains(out.String(), `"operations":[]`) {
		t.Fatalf("empty api list must serialize operations as []: %s", out.String())
	}
	var empty apiListResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &empty); err != nil {
		t.Fatalf("empty api list decode: %v", err)
	}
	if empty.Total != 0 {
		t.Fatalf("empty filter total = %d, want 0", empty.Total)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "list", "--filter", "getMe"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("human api list exit = %d, want %d", code, exitOK)
	}
	if !strings.Contains(out.String(), "GET\t/v1/auth/me\tgetMe") {
		t.Fatalf("human api list missing getMe row: %q", out.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "list", "extra"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("api list positional exit = %d, want %d", code, exitUsage)
	}
}

func TestAPIDescribeOperationLookup(t *testing.T) {
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")

	var out, errOut bytes.Buffer
	code := run([]string{"api", "describe", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("describe getMe exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var me apiOperationDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &me); err != nil {
		t.Fatalf("describe getMe decode: %v", err)
	}
	if me.OperationID != "getMe" || me.Method != "GET" || me.Path != "/v1/auth/me" || me.SpecFile != "auth.yaml" {
		t.Fatalf("describe getMe header = %s %s %s %s", me.OperationID, me.Method, me.Path, me.SpecFile)
	}
	if me.Parameters == nil || len(me.Parameters) != 0 {
		t.Fatalf("getMe parameters = %v, want non-nil empty slice", me.Parameters)
	}
	if me.ValidationNotes == nil {
		t.Fatalf("getMe validationNotes must be [] not null")
	}
	if me.OutputSchema == nil {
		t.Fatalf("getMe outputSchema is nil")
	}
	schemaMap, ok := me.OutputSchema.(map[string]any)
	if !ok {
		t.Fatalf("getMe outputSchema type = %T, want object", me.OutputSchema)
	}
	props, ok := schemaMap["properties"].(map[string]any)
	if !ok {
		t.Fatalf("getMe outputSchema missing resolved properties: %v", schemaMap)
	}
	if _, ok := props["username"]; !ok {
		t.Fatalf("getMe outputSchema missing username property: %v", props)
	}
	if len(me.ResponseExamples) == 0 {
		t.Fatalf("getMe responseExamples is empty")
	}
	exMap, ok := me.ResponseExamples[0].Value.(map[string]any)
	if !ok || exMap["username"] != "alice" {
		t.Fatalf("getMe response example = %v, want username alice", me.ResponseExamples[0].Value)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "describe", "GET /v1/namespaces/{namespace}/tasks", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("describe listTasks exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var tasksDoc apiOperationDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &tasksDoc); err != nil {
		t.Fatalf("describe listTasks decode: %v", err)
	}
	if tasksDoc.OperationID != "listTasks" || tasksDoc.Method != "GET" || tasksDoc.Path != "/v1/namespaces/{namespace}/tasks" {
		t.Fatalf("describe listTasks header = %s %s %s", tasksDoc.OperationID, tasksDoc.Method, tasksDoc.Path)
	}
	foundNamespace := false
	foundLimit := false
	for _, p := range tasksDoc.Parameters {
		if p.Name == "namespace" && p.In == "path" {
			foundNamespace = true
			if !p.Required {
				t.Fatalf("namespace path parameter required = false, want true")
			}
			ps, ok := p.Schema.(map[string]any)
			if !ok || ps["type"] != "string" {
				t.Fatalf("namespace parameter schema = %v, want type string", p.Schema)
			}
		}
		if p.Name == "limit" && p.In == "query" {
			foundLimit = true
		}
	}
	if !foundNamespace || !foundLimit {
		t.Fatalf("listTasks parameters missing namespace=%t limit=%t", foundNamespace, foundLimit)
	}
	if tasksDoc.InputSchema == nil {
		t.Fatalf("listTasks inputSchema is nil")
	}
	inputMap, ok := tasksDoc.InputSchema.(map[string]any)
	if !ok {
		t.Fatalf("listTasks inputSchema type = %T, want object", tasksDoc.InputSchema)
	}
	inputProps, ok := inputMap["properties"].(map[string]any)
	if !ok {
		t.Fatalf("listTasks inputSchema missing properties: %v", inputMap)
	}
	if _, ok := inputProps["namespace"]; !ok {
		t.Fatalf("listTasks inputSchema missing namespace property: %v", inputProps)
	}
	if _, ok := inputProps["limit"]; !ok {
		t.Fatalf("listTasks inputSchema missing limit property: %v", inputProps)
	}
	if tasksDoc.OutputSchema == nil || len(tasksDoc.Responses) == 0 {
		t.Fatalf("listTasks output schema/responses missing")
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "describe", "--operation", "deployCapability", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("describe deployCapability exit = %d, want %d", code, exitOK)
	}
	var deploy apiOperationDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &deploy); err != nil {
		t.Fatalf("describe deployCapability decode: %v", err)
	}
	if deploy.OperationID != "deployCapability" || deploy.Method != "POST" {
		t.Fatalf("describe deployCapability header = %s %s", deploy.OperationID, deploy.Method)
	}
	if deploy.RequestBody == nil || len(deploy.RequestBody.Content) == 0 {
		t.Fatalf("deployCapability requestBody missing")
	}
	if len(deploy.RequestExamples) == 0 {
		t.Fatalf("deployCapability requestExamples empty")
	}
	reqEx, ok := deploy.RequestExamples[0].Value.(map[string]any)
	if !ok || reqEx["version"] == nil {
		t.Fatalf("deployCapability request example = %v", deploy.RequestExamples[0].Value)
	}
	if len(deploy.ValidationNotes) != 2 {
		t.Fatalf("deployCapability validationNotes = %v, want 2", deploy.ValidationNotes)
	}
	if deploy.ValidationNotes[0].Code != "node_not_authorized" || deploy.ValidationNotes[1].Code != "placement_auto" {
		t.Fatalf("deployCapability validation codes = %v", deploy.ValidationNotes)
	}
	if deploy.InputSchema == nil {
		t.Fatalf("deployCapability inputSchema nil")
	}
	deployInput, ok := deploy.InputSchema.(map[string]any)
	if !ok {
		t.Fatalf("deployCapability inputSchema type = %T", deploy.InputSchema)
	}
	deployProps, ok := deployInput["properties"].(map[string]any)
	if !ok {
		t.Fatalf("deployCapability inputSchema missing properties")
	}
	if _, ok := deployProps["nodes"]; !ok {
		t.Fatalf("deployCapability inputSchema missing nodes: %v", deployProps)
	}
	if _, ok := deployProps["version"]; !ok {
		t.Fatalf("deployCapability inputSchema missing version: %v", deployProps)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "describe", "--operation", "listEvents", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("describe listEvents exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var listEvents apiOperationDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &listEvents); err != nil {
		t.Fatalf("describe listEvents decode: %v", err)
	}
	foundCrossFileNamespace := false
	for _, p := range listEvents.Parameters {
		if p.Name == "namespace" && p.In == "path" && p.Description != "" {
			foundCrossFileNamespace = true
		}
	}
	if !foundCrossFileNamespace {
		t.Fatalf("listEvents cross-file NamespacePath ref not resolved: %v", listEvents.Parameters)
	}
	if len(listEvents.Responses) == 0 || listEvents.Responses[0].Description == "" {
		t.Fatalf("listEvents cross-file response ref not resolved: %v", listEvents.Responses)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "describe", "--operation", "noSuchOperation", "--json"}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("describe unknown exit = %d, want %d", code, exitNotFound)
	}
	if !strings.Contains(out.String(), `"reason":"operation_not_found"`) {
		t.Fatalf("describe unknown json = %q", out.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "describe", "--operation", "/v1/namespaces/{namespace}/events", "--json"}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("describe ambiguous exit = %d, want %d", code, exitNotFound)
	}
	if !strings.Contains(out.String(), `"reason":"operation_ambiguous"`) || !strings.Contains(out.String(), "listEvents") || !strings.Contains(out.String(), "ingestEvent") {
		t.Fatalf("describe ambiguous json = %q", out.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "describe", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("describe missing operation exit = %d, want %d", code, exitUsage)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "describe", "--operation", "getMe"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("human describe exit = %d, want %d", code, exitOK)
	}
	if !strings.Contains(out.String(), "GET /v1/auth/me (getMe)") {
		t.Fatalf("human describe missing header: %q", out.String())
	}
}

func TestAPICallHTTPAndInputForms(t *testing.T) {
	type capturedRequest struct {
		Method      string
		Path        string
		RawQuery    string
		Body        string
		ContentType string
		Auth        string
	}
	var mu sync.Mutex
	var requests []capturedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		mu.Lock()
		requests = append(requests, capturedRequest{
			Method:      r.Method,
			Path:        r.URL.Path,
			RawQuery:    r.URL.RawQuery,
			Body:        buf.String(),
			ContentType: r.Header.Get("Content-Type"),
			Auth:        r.Header.Get("Authorization"),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	t.Setenv("ANOTIFY_SERVER", srv.URL)
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
	t.Setenv("ANOTIFY_NAMESPACE", "demo")

	var out, errOut bytes.Buffer
	code := run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("call getMe exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var result map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &result); err != nil {
		t.Fatalf("call getMe decode: %v", err)
	}
	if result["ok"] != true {
		t.Fatalf("call getMe result = %v", result)
	}
	mu.Lock()
	if len(requests) != 1 {
		mu.Unlock()
		t.Fatalf("req count = %d, want 1", len(requests))
	}
	req := requests[0]
	mu.Unlock()
	if req.Method != "GET" || req.Path != "/v1/auth/me" || req.RawQuery != "" || req.Auth != "" {
		t.Fatalf("captured getMe = %+v", req)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--method", "GET", "--path", "/v1/auth/me", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("call method+path exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 2 {
		mu.Unlock()
		t.Fatalf("req count after method+path = %d, want 2", len(requests))
	}
	req = requests[1]
	mu.Unlock()
	if req.Method != "GET" || req.Path != "/v1/auth/me" {
		t.Fatalf("captured method+path = %+v", req)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "deployCapability", "--path", "/v1/namespaces/demo/capabilities/cap_analyze/deploy", "--input", `{"version":1,"nodes":["node-a"]}`, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("call deploy exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 3 {
		mu.Unlock()
		t.Fatalf("req count after deploy = %d, want 3", len(requests))
	}
	req = requests[2]
	mu.Unlock()
	if req.Method != "POST" || req.Path != "/v1/namespaces/demo/capabilities/cap_analyze/deploy" {
		t.Fatalf("captured deploy = %+v", req)
	}
	if req.ContentType != "application/json" || req.Body != `{"version":1,"nodes":["node-a"]}` {
		t.Fatalf("captured deploy body/contentType = %q / %q", req.Body, req.ContentType)
	}

	inputFile := filepath.Join(t.TempDir(), "body.json")
	fileBody := `{"deviceName":"laptop","scopes":["console:read"]}`
	if err := os.WriteFile(inputFile, []byte(fileBody), 0o600); err != nil {
		t.Fatalf("write input file: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "createCLIAuthSession", "--input", "@" + inputFile, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("call @file exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 4 {
		mu.Unlock()
		t.Fatalf("req count after @file = %d, want 4", len(requests))
	}
	req = requests[3]
	mu.Unlock()
	if req.Method != "POST" || req.Path != "/v1/cli-auth/sessions" || req.Body != fileBody {
		t.Fatalf("captured @file = %+v", req)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "createCLIAuthSession", "--input", inputFile, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("call plain path exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 5 {
		mu.Unlock()
		t.Fatalf("req count after plain file = %d, want 5", len(requests))
	}
	req = requests[4]
	mu.Unlock()
	if req.Body != fileBody {
		t.Fatalf("captured plain file body = %q, want %q", req.Body, fileBody)
	}

	st, err := parseArgs([]string{"api", "call", "--operation", "createCLIAuthSession", "--input", "-", "--json"})
	if err != nil {
		t.Fatalf("parse stdin args: %v", err)
	}
	out.Reset()
	errOut.Reset()
	stdinBody := `{"deviceName":"stdin","scopes":["console:write"]}`
	code = runAPICall(st, strings.NewReader(stdinBody), &out, &errOut)
	if code != exitOK {
		t.Fatalf("call stdin exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 6 {
		mu.Unlock()
		t.Fatalf("req count after stdin = %d, want 6", len(requests))
	}
	req = requests[5]
	mu.Unlock()
	if req.Body != stdinBody {
		t.Fatalf("captured stdin body = %q, want %q", req.Body, stdinBody)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--method", "GET", "--path", "/v1/namespaces/demo/capabilities", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("call concrete template path exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 7 {
		mu.Unlock()
		t.Fatalf("req count after concrete path = %d, want 7", len(requests))
	}
	req = requests[6]
	mu.Unlock()
	if req.Path != "/v1/namespaces/demo/capabilities" || req.Method != "GET" {
		t.Fatalf("captured concrete path = %+v", req)
	}

	before := len(requests)
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "createCLIAuthSession", "--input", `{"bad":`, "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("malformed input exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(out.String(), `"reason":"usage"`) {
		t.Fatalf("malformed input json = %q", out.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "createCLIAuthSession", "--input", "@" + filepath.Join(t.TempDir(), "missing.json"), "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("missing @file exit = %d, want %d", code, exitUsage)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "deployCapability", "--input", `{}`, "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("unresolved placeholder exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut.String(), "OpenAPI parameters") {
		t.Fatalf("unresolved placeholder stderr = %q", errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--method", "GET", "--path", "/v1/does-not-exist", "--json"}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("unknown path exit = %d, want %d", code, exitNotFound)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--method", "POST", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("conflicting method exit = %d, want %d", code, exitUsage)
	}
	mu.Lock()
	afterInvalid := len(requests)
	mu.Unlock()
	if afterInvalid != before {
		t.Fatalf("invalid calls reached server: before=%d after=%d", before, afterInvalid)
	}
}

func TestAPICallCredentialRotationAndFailClosed(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	credFile := filepath.Join(t.TempDir(), "cli-credential.json")
	writeCred := func(secret string, mode os.FileMode) {
		body := `{"version":1,"apiBaseUrl":"` + srv.URL + `","credential":"` + secret + `","account":{"id":"nsa_1","name":"default","nodeId":"node_1","nodeName":"node-a"}}`
		if err := os.WriteFile(credFile, []byte(body), mode); err != nil {
			t.Fatalf("write credential: %v", err)
		}
		if err := os.Chmod(credFile, mode); err != nil {
			t.Fatalf("chmod credential: %v", err)
		}
	}
	writeCred("nsa_first_secret", 0o600)
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", srv.URL)
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", credFile)

	var out, errOut bytes.Buffer
	code := run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("credential call exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	if strings.Contains(out.String(), "nsa_first_secret") || strings.Contains(errOut.String(), "nsa_first_secret") {
		t.Fatalf("credential leaked in output: out=%q err=%q", out.String(), errOut.String())
	}
	mu.Lock()
	if len(auths) != 1 || auths[0] != "Bearer nsa_first_secret" {
		mu.Unlock()
		t.Fatalf("first auth header = %v", auths)
	}
	mu.Unlock()

	writeCred("nsa_second_secret", 0o600)
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--server", srv.URL, "--credential-file", credFile, "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("rotated credential explicit flags exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(auths) != 2 || auths[1] != "Bearer nsa_second_secret" {
		mu.Unlock()
		t.Fatalf("rotated auth header = %v", auths)
	}
	mu.Unlock()

	writeCred("nsa_perm_secret", 0o644)
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("bad permissions exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(out.String(), `"reason":"credential_or_server_invalid"`) {
		t.Fatalf("bad permissions json = %q", out.String())
	}
	if strings.Contains(out.String(), "nsa_perm_secret") {
		t.Fatalf("bad permissions leaked credential: %q", out.String())
	}

	if err := os.WriteFile(credFile, []byte(`{"version":1,"credential":`), 0o600); err != nil {
		t.Fatalf("write corrupt credential: %v", err)
	}
	if err := os.Chmod(credFile, 0o600); err != nil {
		t.Fatalf("chmod corrupt credential: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("corrupt credential exit = %d, want %d", code, exitUsage)
	}

	link := filepath.Join(t.TempDir(), "link-credential.json")
	if err := os.Symlink(credFile, link); err != nil {
		t.Fatalf("symlink credential: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--server", srv.URL, "--credential-file", link, "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("symlink credential exit = %d, want %d", code, exitUsage)
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--server", srv.URL, "--credential-file", filepath.Join(t.TempDir(), "missing.json"), "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("missing credential exit = %d, want %d", code, exitUsage)
	}
	mu.Lock()
	after := len(auths)
	mu.Unlock()
	if after != 2 {
		t.Fatalf("fail-closed credential paths reached server: requests=%d want 2", after)
	}
}

func TestAPICallUnixSocketAndErrors(t *testing.T) {
	dir, err := os.MkdirTemp("", "anotifyctl-unix-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "anotify.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	var mu sync.Mutex
	var socketAuth []string
	var socketPaths []string
	unixSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		socketAuth = append(socketAuth, r.Header.Get("Authorization"))
		socketPaths = append(socketPaths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"local":true}`))
	})}
	go func() { _ = unixSrv.Serve(ln) }()
	t.Cleanup(func() { _ = unixSrv.Close() })

	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", filepath.Join(dir, "missing-credential.json"))

	var out, errOut bytes.Buffer
	code := run([]string{"api", "call", "--server", "unix://" + socketPath, "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("unix call exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(socketAuth) != 1 || socketAuth[0] != "" || socketPaths[0] != "/v1/auth/me" {
		mu.Unlock()
		t.Fatalf("unix request auth=%v path=%v", socketAuth, socketPaths)
	}
	mu.Unlock()

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--server", "unix://relative.sock", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("relative unix exit = %d, want %d", code, exitUsage)
	}

	var status int
	var responseBody string
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		currentStatus, currentBody := status, responseBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(currentStatus)
		_, _ = w.Write([]byte(currentBody))
	}))
	defer errSrv.Close()
	t.Setenv("ANOTIFY_SERVER", errSrv.URL)
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
	mu.Lock()
	status = http.StatusConflict
	responseBody = `{"message":"conflict body","reason":"cas_conflict","code":"conflict","details":{"current":{"metadata":{"resourceVersion":"rv1"}}},"requestId":"req-409"}`
	mu.Unlock()
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("409 exit = %d, want %d", code, exitNotFound)
	}
	var errPayload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &errPayload); err != nil {
		t.Fatalf("409 body decode: %v", err)
	}
	if errPayload["message"] != "conflict body" || errPayload["reason"] != "cas_conflict" || errPayload["code"] != "conflict" || errPayload["requestId"] != "req-409" {
		t.Fatalf("409 passthrough fields = %v", errPayload)
	}
	details, ok := errPayload["details"].(map[string]any)
	if !ok || details["current"] == nil {
		t.Fatalf("409 details.current missing: %v", errPayload)
	}
	if !strings.Contains(errOut.String(), "HTTP 409") {
		t.Fatalf("409 stderr = %q", errOut.String())
	}

	mu.Lock()
	status = http.StatusNotFound
	responseBody = `{"message":"missing","reason":"not_found","code":"NotFound"}`
	mu.Unlock()
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitNotFound {
		t.Fatalf("404 exit = %d, want %d", code, exitNotFound)
	}

	mu.Lock()
	status = http.StatusInternalServerError
	responseBody = `{"message":"boom","reason":"internal","code":"Internal"}`
	mu.Unlock()
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitCommandFailed {
		t.Fatalf("500 exit = %d, want %d", code, exitCommandFailed)
	}
	if !strings.Contains(out.String(), `"reason":"internal"`) {
		t.Fatalf("500 passthrough = %q", out.String())
	}

	textSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("plain response"))
	}))
	defer textSrv.Close()
	t.Setenv("ANOTIFY_SERVER", textSrv.URL)
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("text response exit = %d, want %d", code, exitOK)
	}
	var textPayload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &textPayload); err != nil {
		t.Fatalf("text response json decode: %v", err)
	}
	if textPayload["body"] != "plain response" || textPayload["status"] != float64(200) {
		t.Fatalf("text response payload = %v", textPayload)
	}

	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	closedAddr := closedLn.Addr().String()
	if err := closedLn.Close(); err != nil {
		t.Fatalf("close tcp listener: %v", err)
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--server", "http://" + closedAddr, "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitUnreachable {
		t.Fatalf("unreachable exit = %d, want %d (stderr=%q)", code, exitUnreachable, errOut.String())
	}
	if !strings.Contains(out.String(), `"reason":"server_unreachable"`) {
		t.Fatalf("unreachable json = %q", out.String())
	}

	t.Setenv("ANOTIFY_SERVER", "")
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("missing server exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(out.String(), `"reason":"server_context_required"`) {
		t.Fatalf("missing server json = %q", out.String())
	}
}

func TestAPICallOperationPathValidation(t *testing.T) {
	type capturedRequest struct {
		Method   string
		Path     string
		RawQuery string
	}
	var mu sync.Mutex
	var requests []capturedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, capturedRequest{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	t.Setenv("ANOTIFY_SERVER", srv.URL)
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
	t.Setenv("ANOTIFY_NAMESPACE", "demo")

	var out, errOut bytes.Buffer
	code := run([]string{"api", "call", "--operation", "getMe", "--path", "/v1/namespaces/demo/secrets", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("mismatched operation path exit = %d, want %d (stderr=%q)", code, exitUsage, errOut.String())
	}
	if !strings.Contains(out.String(), `"reason":"usage"`) {
		t.Fatalf("mismatched operation path json = %q", out.String())
	}
	mu.Lock()
	if len(requests) != 0 {
		mu.Unlock()
		t.Fatalf("mismatched operation path reached server: %+v", requests)
	}
	mu.Unlock()

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "GET /v1/namespaces/demo/tasks", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("concrete operation path exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 1 || requests[0].Method != "GET" || requests[0].Path != "/v1/namespaces/demo/tasks" || requests[0].RawQuery != "" {
		mu.Unlock()
		t.Fatalf("concrete operation path request = %+v", requests)
	}
	mu.Unlock()

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "POST /v1/namespaces/demo/sources/src_main/fire", "--input", `{"payload":{"k":"v"}}`, "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("concrete fire operation exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 2 || requests[1].Method != "POST" || requests[1].Path != "/v1/namespaces/demo/sources/src_main/fire" {
		mu.Unlock()
		t.Fatalf("concrete fire operation request = %+v", requests)
	}
	mu.Unlock()

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "GET /v1/namespaces/{namespace}/tasks", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("template operation without path exit = %d, want %d (stderr=%q)", code, exitUsage, errOut.String())
	}
	if !strings.Contains(errOut.String(), "OpenAPI parameters") {
		t.Fatalf("template operation without path stderr = %q", errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--method", "GET", "--path", "/v1/namespaces/demo/tasks?limit=5", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("path with query exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 3 || requests[2].Path != "/v1/namespaces/demo/tasks" || requests[2].RawQuery != "limit=5" {
		mu.Unlock()
		t.Fatalf("path with query request = %+v", requests)
	}
	mu.Unlock()

	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "listTasks", "--path", "/v1/namespaces/demo/tasks?limit=2", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("operation path with query exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(requests) != 4 || requests[3].RawQuery != "limit=2" {
		mu.Unlock()
		t.Fatalf("operation path with query request = %+v", requests)
	}
	mu.Unlock()

	for _, flagArgs := range [][]string{{"-n", "demo"}, {"--namespace", "demo"}} {
		out.Reset()
		errOut.Reset()
		args := []string{"api", "call", "--operation", "getMe", "--json"}
		args = append(args, flagArgs...)
		code = run(args, &out, &errOut)
		if code != exitOK {
			t.Fatalf("namespace flag %v exit = %d, want %d (stderr=%q)", flagArgs, code, exitOK, errOut.String())
		}
		mu.Lock()
		last := requests[len(requests)-1]
		mu.Unlock()
		if last.Method != "GET" || last.Path != "/v1/auth/me" || last.RawQuery != "" {
			t.Fatalf("namespace flag %v injected request = %+v", flagArgs, last)
		}
	}
	mu.Lock()
	total := len(requests)
	mu.Unlock()
	if total != 6 {
		t.Fatalf("total requests = %d, want 6", total)
	}
}

func TestAPICallRejectsTrailingJSON(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	t.Setenv("ANOTIFY_SERVER", srv.URL)
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
	trailing := `{"deviceName":"laptop"} {"extra":true}`
	file := filepath.Join(t.TempDir(), "trailing.json")
	if err := os.WriteFile(file, []byte(trailing), 0o600); err != nil {
		t.Fatalf("write trailing input: %v", err)
	}
	cases := []struct {
		name string
		args []string
	}{
		{"inline", []string{"api", "call", "--operation", "createCLIAuthSession", "--input", trailing, "--json"}},
		{"file", []string{"api", "call", "--operation", "createCLIAuthSession", "--input", "@" + file, "--json"}},
	}
	for _, tc := range cases {
		var out, errOut bytes.Buffer
		code := run(tc.args, &out, &errOut)
		if code != exitUsage {
			t.Fatalf("%s trailing JSON exit = %d, want %d (stderr=%q)", tc.name, code, exitUsage, errOut.String())
		}
		if !strings.Contains(out.String(), `"reason":"usage"`) {
			t.Fatalf("%s trailing JSON json = %q", tc.name, out.String())
		}
	}
	st, err := parseArgs([]string{"api", "call", "--operation", "createCLIAuthSession", "--input", "-", "--json"})
	if err != nil {
		t.Fatalf("parse stdin args: %v", err)
	}
	var out, errOut bytes.Buffer
	code := runAPICall(st, strings.NewReader(trailing), &out, &errOut)
	if code != exitUsage {
		t.Fatalf("stdin trailing JSON exit = %d, want %d (stderr=%q)", code, exitUsage, errOut.String())
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got != 0 {
		t.Fatalf("trailing JSON reached server: %d", got)
	}
}

func TestAPICallLocalSocketEnvBarePath(t *testing.T) {
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "anotify.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	var mu sync.Mutex
	var paths []string
	var auths []string
	unixSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"local":true}`))
	})}
	go func() { _ = unixSrv.Serve(ln) }()
	t.Cleanup(func() { _ = unixSrv.Close() })
	t.Setenv("ANOTIFY_SERVER", "")
	t.Setenv("ANOTIFY_LOCAL_SOCKET", " "+socketPath+" ")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")
	st, err := parseArgs([]string{"api", "call", "--operation", "getMe", "--json"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	server, _ := resolveRuntimeContext(st)
	if server != "unix://"+socketPath {
		t.Fatalf("resolved bare socket env = %q, want %q", server, "unix://"+socketPath)
	}
	var out, errOut bytes.Buffer
	code := runAPICall(st, nil, &out, &errOut)
	if code != exitOK {
		t.Fatalf("bare socket env exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	mu.Lock()
	if len(paths) != 1 || paths[0] != "/v1/auth/me" || auths[0] != "" {
		mu.Unlock()
		t.Fatalf("bare socket env request paths=%v auth=%v", paths, auths)
	}
	mu.Unlock()
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "-")
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitUsage {
		t.Fatalf("disabled socket env exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(out.String(), `"reason":"server_context_required"`) {
		t.Fatalf("disabled socket env json = %q", out.String())
	}
}

func TestAPICallEmptyAnd204Responses(t *testing.T) {
	var mu sync.Mutex
	status := http.StatusNoContent
	body := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		currentStatus, currentBody := status, body
		mu.Unlock()
		if currentBody != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(currentStatus)
		if currentBody != "" {
			_, _ = w.Write([]byte(currentBody))
		}
	}))
	defer srv.Close()
	t.Setenv("ANOTIFY_SERVER", srv.URL)
	t.Setenv("ANOTIFY_LOCAL_SOCKET", "")
	t.Setenv("ANOTIFY_CLI_URL", "")
	t.Setenv("ANOTIFY_CLI_CREDENTIAL_FILE", "")

	var out, errOut bytes.Buffer
	code := run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("204 exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("204 payload decode: %v", err)
	}
	if payload["status"] != float64(http.StatusNoContent) {
		t.Fatalf("204 payload = %v", payload)
	}

	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("empty 200 exit = %d, want %d (stderr=%q)", code, exitOK, errOut.String())
	}
	payload = nil
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("empty 200 payload decode: %v", err)
	}
	if payload["status"] != float64(http.StatusOK) {
		t.Fatalf("empty 200 payload = %v", payload)
	}

	oldLimit := maxAPIResponseBytes
	maxAPIResponseBytes = 16
	t.Cleanup(func() { maxAPIResponseBytes = oldLimit })
	mu.Lock()
	body = `{"status":"too-long-response-body"}`
	mu.Unlock()
	out.Reset()
	errOut.Reset()
	code = run([]string{"api", "call", "--operation", "getMe", "--json"}, &out, &errOut)
	if code != exitCommandFailed {
		t.Fatalf("oversized response exit = %d, want %d", code, exitCommandFailed)
	}
	if !strings.Contains(out.String(), `"reason":"response_too_large"`) {
		t.Fatalf("oversized response json = %q", out.String())
	}
}

func TestAPIResolverCycleProtection(t *testing.T) {
	node := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"next": map[string]any{"$ref": "#/components/schemas/Node"},
		},
	}
	schemas := map[string]any{
		"Node":   node,
		"CycleA": map[string]any{"$ref": "#/components/schemas/CycleB"},
		"CycleB": map[string]any{"$ref": "#/components/schemas/CycleA"},
	}
	docs := map[string]map[string]any{
		"cycle.yaml": {
			"components": map[string]any{
				"schemas": schemas,
			},
		},
	}
	resolver := &apiResolver{docs: docs}
	resolved, err := resolver.deep("cycle.yaml", node, map[string]bool{}, 0)
	if err != nil {
		t.Fatalf("deep cycle resolve: %v", err)
	}
	resolvedMap, ok := resolved.(map[string]any)
	if !ok {
		t.Fatalf("deep cycle result type = %T", resolved)
	}
	props, ok := resolvedMap["properties"].(map[string]any)
	if !ok {
		t.Fatalf("deep cycle properties = %v", resolvedMap)
	}
	next, ok := props["next"].(map[string]any)
	if !ok {
		t.Fatalf("deep cycle next = %v", props["next"])
	}
	nextProps, ok := next["properties"].(map[string]any)
	if !ok {
		t.Fatalf("deep cycle next properties = %v", next)
	}
	marker, ok := nextProps["next"].(map[string]any)
	if !ok || marker["$ref"] != "#/components/schemas/Node" {
		t.Fatalf("deep cycle marker = %v", nextProps["next"])
	}
	_, _, err = resolver.object("cycle.yaml", schemas["CycleA"], 0)
	if err == nil || !strings.Contains(err.Error(), "OpenAPI ref cycle") {
		t.Fatalf("object cycle err = %v", err)
	}
}
