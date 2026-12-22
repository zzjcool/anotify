package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zzjcool/anotify/internal/jsonutil"
)

const (
	writeRequestTimeout = 30 * time.Second
	credentialFileLabel = "credential"
)

type controlAPIError struct {
	Status int
	Body   []byte
}

func (e *controlAPIError) Error() string {
	return fmt.Sprintf("HTTP %d", e.Status)
}

type credentialFileError struct {
	err error
}

func (e *credentialFileError) Error() string {
	return e.err.Error()
}

func (e *credentialFileError) Unwrap() error {
	return e.err
}

type controlClient struct {
	baseURL        string
	useAuth        bool
	credentialFile string
	httpClient     *http.Client
}

func newUnixControlClient(socketPath string) (*controlClient, error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return nil, errors.New("unix socket path is empty")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &controlClient{
		baseURL:    "http://localhost",
		httpClient: &http.Client{Transport: transport},
	}, nil
}

func newControlClient(server, credentialFile string) (*controlClient, error) {
	server = strings.TrimSpace(server)
	if server == "" {
		return nil, errors.New("server context is required")
	}
	if strings.HasPrefix(server, "unix://") {
		client, err := newUnixControlClient(strings.TrimPrefix(server, "unix://"))
		if err != nil {
			return nil, err
		}
		return client, nil
	}
	if strings.HasPrefix(server, "/") {
		return newUnixControlClient(server)
	}
	parsed, err := url.Parse(server)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("invalid server URL %q", server)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	return &controlClient{
		baseURL:        strings.TrimRight(server, "/"),
		useAuth:        true,
		credentialFile: strings.TrimSpace(credentialFile),
		httpClient:     &http.Client{Transport: transport},
	}, nil
}

func (c *controlClient) close() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func readCLICredential(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("credential file unavailable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("credential file is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("credential file permissions %04o are too open", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read credential file: %w", err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", errors.New("credential file is not valid JSON")
	}
	var token string
	if field, ok := doc[credentialFileLabel]; ok {
		if err := json.Unmarshal(field, &token); err != nil {
			return "", errors.New("credential file credential field is invalid")
		}
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", errors.New("credential file has no credential")
	}
	return token, nil
}

func (c *controlClient) do(ctx context.Context, method, path string, query url.Values, body []byte) (int, []byte, error) {
	full := c.baseURL + path
	if len(query) > 0 {
		full += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, full, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.useAuth && c.credentialFile != "" {
		token, err := readCLICredential(c.credentialFile)
		if err != nil {
			return 0, nil, &credentialFileError{err: err}
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, raw, nil
}

func writeRequestContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), writeRequestTimeout)
}

func apiErrorExitCode(status int) int {
	switch status {
	case http.StatusNotFound, http.StatusConflict:
		return exitNotFound
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return exitUsage
	default:
		return exitCommandFailed
	}
}

func apiErrorSummary(body []byte, status int) string {
	var doc map[string]any
	if json.Unmarshal(body, &doc) == nil {
		message, _ := doc["message"].(string)
		reason, _ := doc["reason"].(string)
		code, _ := doc["code"].(string)
		requestID, _ := doc["requestId"].(string)
		parts := []string{}
		if message != "" {
			parts = append(parts, message)
		}
		if reason != "" {
			parts = append(parts, "reason="+reason)
		}
		if code != "" {
			parts = append(parts, "code="+code)
		}
		if requestID != "" {
			parts = append(parts, "requestId="+requestID)
		}
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" {
		return trimmed
	}
	return fmt.Sprintf("HTTP %d", status)
}

func handleHTTPFailure(st *cliState, out, errOut io.Writer, action string, status int, body []byte) int {
	code := apiErrorExitCode(status)
	if boolFlag(st, "json") {
		if json.Valid(body) && len(bytes.TrimSpace(body)) > 0 {
			writeSuccessOutput(out, st, body)
		} else {
			raw, err := json.Marshal(map[string]any{
				"reason":  "http_error",
				"message": strings.TrimSpace(string(body)),
				"status":  status,
			})
			if err == nil {
				writeSuccessOutput(out, st, raw)
			}
		}
	}
	fmt.Fprintf(errOut, "anotifyctl %s: HTTP %d: %s\n", action, status, apiErrorSummary(body, status))
	if !boolFlag(st, "json") && len(bytes.TrimSpace(body)) > 0 {
		var buf bytes.Buffer
		if json.Indent(&buf, body, "", "  ") == nil {
			fmt.Fprintln(errOut, buf.String())
		} else {
			fmt.Fprintln(errOut, string(body))
		}
	}
	return code
}

func handleControlError(st *cliState, out, errOut io.Writer, action string, err error) int {
	var apiErr *controlAPIError
	if errors.As(err, &apiErr) {
		return handleHTTPFailure(st, out, errOut, action, apiErr.Status, apiErr.Body)
	}
	var credErr *credentialFileError
	if errors.As(err, &credErr) {
		if boolFlag(st, "json") {
			raw, merr := json.Marshal(map[string]string{"reason": "credential_error", "message": credErr.Error()})
			if merr == nil {
				writeSuccessOutput(out, st, raw)
			}
		}
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", action, credErr)
		return exitUsage
	}
	if boolFlag(st, "json") {
		raw, merr := json.Marshal(map[string]string{"reason": "server_unreachable", "message": err.Error()})
		if merr == nil {
			writeSuccessOutput(out, st, raw)
		}
	}
	fmt.Fprintf(errOut, "anotifyctl %s: server unreachable: %v\n", action, err)
	return exitUnreachable
}

func openWriteClient(st *cliState, action string, out, errOut io.Writer) (*controlClient, bool) {
	server, credentialFile := resolveRuntimeContext(st)
	if server == "" {
		message := "server context is required (--server, ANOTIFY_SERVER, ANOTIFY_LOCAL_SOCKET or ANOTIFY_CLI_URL)"
		if credentialFile != "" {
			message = "server context is required (--server, ANOTIFY_SERVER, ANOTIFY_LOCAL_SOCKET or ANOTIFY_CLI_URL); credential file does not supply a server URL"
		}
		if boolFlag(st, "json") {
			raw, err := json.Marshal(map[string]string{"reason": "usage", "message": message})
			if err == nil {
				writeSuccessOutput(out, st, raw)
			}
		}
		fmt.Fprintf(errOut, "anotifyctl %s: %s\n", action, message)
		return nil, false
	}
	client, err := newControlClient(server, credentialFile)
	if err != nil {
		if boolFlag(st, "json") {
			raw, merr := json.Marshal(map[string]string{"reason": "usage", "message": err.Error()})
			if merr == nil {
				writeSuccessOutput(out, st, raw)
			}
		}
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", action, err)
		return nil, false
	}
	return client, true
}

func writeSuccessOutput(out io.Writer, st *cliState, raw []byte) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if boolFlag(st, "json") {
			fmt.Fprintln(out, "{}")
		}
		return
	}
	if boolFlag(st, "json") {
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err == nil {
			fmt.Fprintln(out, compact.String())
			return
		}
		encoded, err := json.Marshal(string(trimmed))
		if err == nil {
			fmt.Fprintln(out, string(encoded))
			return
		}
		fmt.Fprintln(out, string(trimmed))
		return
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, trimmed, "", "  "); err == nil {
		fmt.Fprintln(out, pretty.String())
		return
	}
	fmt.Fprintln(out, string(trimmed))
}

func resolveWriteNamespace(st *cliState) (string, error) {
	ns := strings.TrimSpace(st.flags["namespace"])
	if ns == "" {
		ns = strings.TrimSpace(os.Getenv("ANOTIFY_NAMESPACE"))
	}
	if ns == "" {
		return "", errors.New("namespace context is required (--namespace/-n or ANOTIFY_NAMESPACE)")
	}
	return ns, nil
}

func resolveDocumentNamespace(st *cliState, docNamespace string) (string, error) {
	flagNS := strings.TrimSpace(st.flags["namespace"])
	if flagNS == "" {
		flagNS = strings.TrimSpace(os.Getenv("ANOTIFY_NAMESPACE"))
	}
	docNamespace = strings.TrimSpace(docNamespace)
	if flagNS != "" && docNamespace != "" && flagNS != docNamespace {
		return "", fmt.Errorf("namespace mismatch: --namespace=%q but metadata.namespace=%q", flagNS, docNamespace)
	}
	if flagNS != "" {
		return flagNS, nil
	}
	if docNamespace != "" {
		return docNamespace, nil
	}
	return "", errors.New("namespace context is required (--namespace/-n, ANOTIFY_NAMESPACE or metadata.namespace)")
}

func readPathOrStdin(path string) ([]byte, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("file path is required")
	}
	if path == "-" {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		return raw, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return raw, nil
}

func decodeJSONObjectFlag(name, raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !json.Valid([]byte(raw)) {
		return nil, fmt.Errorf("invalid --%s JSON", name)
	}
	value, err := jsonutil.Value([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid --%s JSON: %w", name, err)
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid --%s JSON: value must be an object", name)
	}
	return obj, nil
}

func canonicalResourceKind(raw string) (string, error) {
	kind := strings.ToLower(strings.TrimSpace(raw))
	switch kind {
	case "capability", "capabilities":
		return "capability", nil
	case "source", "sources":
		return "source", nil
	case "playbook", "playbooks":
		return "playbook", nil
	case "namespace", "namespaces":
		return "namespace", nil
	case "node", "nodes":
		return "node", nil
	}
	return "", fmt.Errorf("unsupported resource kind %q", raw)
}

type resourceIdentity struct {
	Kind       string `yaml:"kind"`
	APIVersion string `yaml:"apiVersion"`
	Metadata   resourceMeta
}

type resourceMeta struct {
	Name            string `yaml:"name"`
	Namespace       string `yaml:"namespace"`
	ResourceVersion string `yaml:"resourceVersion"`
}

func parseResourceIdentity(raw []byte) (resourceIdentity, error) {
	var doc resourceIdentity
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return resourceIdentity{}, fmt.Errorf("parse resource document: %w", err)
	}
	if strings.TrimSpace(doc.Kind) == "" {
		return resourceIdentity{}, errors.New("resource document is missing kind")
	}
	return doc, nil
}

func normalizeYAMLValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			out[k] = normalizeYAMLValue(v)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			out[fmt.Sprint(k)] = normalizeYAMLValue(v)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, v := range typed {
			out[i] = normalizeYAMLValue(v)
		}
		return out
	default:
		return value
	}
}

func yamlToJSON(raw []byte) ([]byte, error) {
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	out, err := json.Marshal(normalizeYAMLValue(doc))
	if err != nil {
		return nil, fmt.Errorf("encode YAML document: %w", err)
	}
	return out, nil
}

func ensureJSONDocument(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if json.Valid(trimmed) {
		return append([]byte(nil), trimmed...), nil
	}
	return yamlToJSON(raw)
}

func yamlWrapper(raw []byte) ([]byte, error) {
	return json.Marshal(map[string]string{"yaml": string(raw)})
}

type resourceRequest struct {
	Method     string
	Path       string
	Body       []byte
	Kind       string
	Name       string
	Namespace  string
	capability *capabilityWritePlan
}

type capabilityWritePlan struct {
	PatchBody           []byte
	CreateBody          []byte
	CreateBodyNoVersion []byte
	DesiredVersion      *int
	Immutable           map[string]json.RawMessage
	RequestedRV         string
}

func marshalRaw(value any) json.RawMessage {
	raw, _ := json.Marshal(value)
	return raw
}

func buildCapabilityWritePlan(body []byte, name, rv string) (*capabilityWritePlan, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, fmt.Errorf("parse capability document: %w", err)
	}
	var meta map[string]json.RawMessage
	if raw, ok := top["metadata"]; ok {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return nil, fmt.Errorf("parse capability metadata: %w", err)
		}
	}
	patchMeta := map[string]json.RawMessage{
		"name":            marshalRaw(name),
		"resourceVersion": marshalRaw(rv),
	}
	createMetaBase := map[string]json.RawMessage{"name": marshalRaw(name)}
	if value, ok := meta["displayName"]; ok {
		patchMeta["displayName"] = value
		createMetaBase["displayName"] = value
	}
	createMetaWithVersion := map[string]json.RawMessage{"name": marshalRaw(name)}
	for key, value := range createMetaBase {
		createMetaWithVersion[key] = value
	}
	var desiredVersion *int
	if value, ok := meta["version"]; ok {
		patchMeta["version"] = value
		createMetaWithVersion["version"] = value
		var parsed int
		if json.Unmarshal(value, &parsed) == nil {
			desiredVersion = &parsed
		}
	}
	patchSpec := map[string]json.RawMessage{}
	immutable := map[string]json.RawMessage{}
	if rawSpec, ok := top["spec"]; ok {
		var spec map[string]json.RawMessage
		if err := json.Unmarshal(rawSpec, &spec); err != nil {
			return nil, fmt.Errorf("parse capability spec: %w", err)
		}
		for key, value := range spec {
			if key == "next" || key == "join" {
				patchSpec[key] = value
			} else {
				immutable[key] = value
			}
		}
	}
	apiVersion := json.RawMessage(`"anotify/v1"`)
	if value, ok := top["apiVersion"]; ok {
		apiVersion = value
	}
	kind := json.RawMessage(`"Capability"`)
	if value, ok := top["kind"]; ok {
		kind = value
	}
	patchBody, err := json.Marshal(map[string]json.RawMessage{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   marshalRaw(patchMeta),
		"spec":       marshalRaw(patchSpec),
	})
	if err != nil {
		return nil, err
	}
	specRaw := json.RawMessage(`{}`)
	if value, ok := top["spec"]; ok {
		specRaw = value
	}
	createBodyNoVersion, err := json.Marshal(map[string]json.RawMessage{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   marshalRaw(createMetaBase),
		"spec":       specRaw,
	})
	if err != nil {
		return nil, err
	}
	createBody, err := json.Marshal(map[string]json.RawMessage{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   marshalRaw(createMetaWithVersion),
		"spec":       specRaw,
	})
	if err != nil {
		return nil, err
	}
	return &capabilityWritePlan{
		PatchBody:           patchBody,
		CreateBody:          createBody,
		CreateBodyNoVersion: createBodyNoVersion,
		DesiredVersion:      desiredVersion,
		Immutable:           immutable,
		RequestedRV:         rv,
	}, nil
}

func buildResourceWriteRequest(st *cliState, raw []byte, patchOnly bool) (resourceRequest, error) {
	doc, err := parseResourceIdentity(raw)
	if err != nil {
		return resourceRequest{}, err
	}
	kind, err := canonicalResourceKind(doc.Kind)
	if err != nil {
		return resourceRequest{}, err
	}
	name := strings.TrimSpace(doc.Metadata.Name)
	if name == "" {
		return resourceRequest{}, errors.New("metadata.name is required")
	}
	rv := strings.TrimSpace(doc.Metadata.ResourceVersion)
	ns := ""
	switch kind {
	case "capability", "source", "playbook":
		ns, err = resolveDocumentNamespace(st, doc.Metadata.Namespace)
		if err != nil {
			return resourceRequest{}, err
		}
	}
	isJSON := json.Valid(bytes.TrimSpace(raw))
	req := resourceRequest{Kind: kind, Name: name, Namespace: ns}
	if patchOnly {
		if rv == "" {
			return resourceRequest{}, errors.New("metadata.resourceVersion is required for patch")
		}
		body, err := ensureJSONDocument(raw)
		if err != nil {
			return resourceRequest{}, err
		}
		req.Body = body
		switch kind {
		case "capability":
			plan, err := buildCapabilityWritePlan(body, name, rv)
			if err != nil {
				return resourceRequest{}, err
			}
			req.capability = plan
			req.Body = plan.PatchBody
			req.Method = http.MethodPatch
			req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/capabilities/" + url.PathEscape(name)
		case "source":
			req.Method = http.MethodPatch
			req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/sources/" + url.PathEscape(name)
		case "playbook":
			req.Method = http.MethodPut
			req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/playbooks/" + url.PathEscape(name)
		case "namespace":
			req.Method = http.MethodPatch
			req.Path = "/v1/namespaces/" + url.PathEscape(name)
		case "node":
			req.Method = http.MethodPatch
			req.Path = "/v1/nodes/" + url.PathEscape(name)
		}
		return req, nil
	}
	switch kind {
	case "capability":
		if rv != "" {
			body, err := ensureJSONDocument(raw)
			if err != nil {
				return resourceRequest{}, err
			}
			plan, err := buildCapabilityWritePlan(body, name, rv)
			if err != nil {
				return resourceRequest{}, err
			}
			req.capability = plan
			req.Method = http.MethodPatch
			req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/capabilities/" + url.PathEscape(name)
			req.Body = plan.PatchBody
			return req, nil
		}
		req.Method = http.MethodPost
		if isJSON {
			req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/capabilities"
			req.Body = append([]byte(nil), bytes.TrimSpace(raw)...)
			return req, nil
		}
		body, err := yamlWrapper(raw)
		if err != nil {
			return resourceRequest{}, err
		}
		req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/capabilities/yaml"
		req.Body = body
		return req, nil
	case "source":
		if rv != "" {
			body, err := ensureJSONDocument(raw)
			if err != nil {
				return resourceRequest{}, err
			}
			req.Method = http.MethodPatch
			req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/sources/" + url.PathEscape(name)
			req.Body = body
			return req, nil
		}
		req.Method = http.MethodPost
		if isJSON {
			req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/sources"
			req.Body = append([]byte(nil), bytes.TrimSpace(raw)...)
			return req, nil
		}
		body, err := yamlWrapper(raw)
		if err != nil {
			return resourceRequest{}, err
		}
		req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/sources/yaml"
		req.Body = body
		return req, nil
	case "playbook":
		body, err := ensureJSONDocument(raw)
		if err != nil {
			return resourceRequest{}, err
		}
		req.Body = body
		if rv != "" {
			req.Method = http.MethodPut
			req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/playbooks/" + url.PathEscape(name)
			return req, nil
		}
		req.Method = http.MethodPost
		req.Path = "/v1/namespaces/" + url.PathEscape(ns) + "/playbooks"
		return req, nil
	case "namespace":
		if rv != "" {
			if !isJSON {
				body, err := yamlWrapper(raw)
				if err != nil {
					return resourceRequest{}, err
				}
				req.Method = http.MethodPut
				req.Path = "/v1/namespaces/" + url.PathEscape(name) + "/yaml"
				req.Body = body
				return req, nil
			}
			req.Method = http.MethodPatch
			req.Path = "/v1/namespaces/" + url.PathEscape(name)
			req.Body = append([]byte(nil), bytes.TrimSpace(raw)...)
			return req, nil
		}
		body, err := ensureJSONDocument(raw)
		if err != nil {
			return resourceRequest{}, err
		}
		req.Method = http.MethodPost
		req.Path = "/v1/namespaces"
		req.Body = body
		return req, nil
	case "node":
		if rv != "" {
			if !isJSON {
				body, err := yamlWrapper(raw)
				if err != nil {
					return resourceRequest{}, err
				}
				req.Method = http.MethodPut
				req.Path = "/v1/nodes/" + url.PathEscape(name) + "/yaml"
				req.Body = body
				return req, nil
			}
			req.Method = http.MethodPatch
			req.Path = "/v1/nodes/" + url.PathEscape(name)
			req.Body = append([]byte(nil), bytes.TrimSpace(raw)...)
			return req, nil
		}
		body, err := ensureJSONDocument(raw)
		if err != nil {
			return resourceRequest{}, err
		}
		req.Method = http.MethodPost
		req.Path = "/v1/nodes"
		req.Body = body
		return req, nil
	}
	return resourceRequest{}, fmt.Errorf("unsupported resource kind %q", doc.Kind)
}

func emitDryRunPlan(out io.Writer, st *cliState, req resourceRequest) {
	plan := map[string]any{
		"dryRun":    true,
		"action":    strings.ToLower(req.Method),
		"method":    req.Method,
		"path":      req.Path,
		"kind":      req.Kind,
		"name":      req.Name,
		"namespace": req.Namespace,
		"note":      "client-side plan only; no write request was sent and server validation was not performed",
	}
	if req.Namespace == "" {
		delete(plan, "namespace")
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return
	}
	writeSuccessOutput(out, st, raw)
}

func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if _, err := os.Stdin.Seek(0, io.SeekCurrent); err == nil {
		return false
	}
	return true
}

func confirmWrite(st *cliState, errOut io.Writer, action string) bool {
	if boolFlag(st, "yes") {
		return true
	}
	if !stdinIsTerminal() {
		return true
	}
	fmt.Fprintf(errOut, "anotifyctl %s: proceed? [y/N] ", action)
	var answer string
	if _, err := fmt.Fscanln(os.Stdin, &answer); err != nil {
		return false
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

func unsupportedDryRun(st *cliState, errOut io.Writer, action string) bool {
	if !boolFlag(st, "dry-run") {
		return false
	}
	fmt.Fprintf(errOut, "anotifyctl %s: --dry-run is not supported (server has no preview capability for this action); read current state first\n", action)
	return true
}

func finishResourceWrite(st *cliState, out, errOut io.Writer, action string, req resourceRequest, status int, body []byte, err error) int {
	if err != nil {
		return handleControlError(st, out, errOut, action, err)
	}
	if status < 200 || status >= 300 {
		return handleHTTPFailure(st, out, errOut, action, status, body)
	}
	if status == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
		raw, merr := json.Marshal(map[string]any{
			"ok":     true,
			"action": strings.ToLower(req.Method),
			"kind":   req.Kind,
			"name":   req.Name,
		})
		if merr == nil {
			writeSuccessOutput(out, st, raw)
		}
		return exitOK
	}
	writeSuccessOutput(out, st, body)
	return exitOK
}

func executeCapabilityManifestWrite(ctx context.Context, client *controlClient, st *cliState, out, errOut io.Writer, action string, req resourceRequest) int {
	plan := req.capability
	base := "/v1/namespaces/" + url.PathEscape(req.Namespace) + "/capabilities"
	itemPath := base + "/" + url.PathEscape(req.Name)
	status, body, err := client.do(ctx, http.MethodGet, itemPath, url.Values{"includeBody": []string{"true"}}, nil)
	if err != nil {
		return handleControlError(st, out, errOut, action, err)
	}
	if status != http.StatusOK {
		return handleHTTPFailure(st, out, errOut, action, status, body)
	}
	var current struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
			Version         *int   `json:"version"`
		} `json:"metadata"`
		Spec map[string]json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(body, &current); err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: decode capability response: %v\n", action, err)
		return exitCommandFailed
	}
	mismatch := false
	for key, desired := range plan.Immutable {
		currentValue, ok := current.Spec[key]
		if !ok || !jsonutil.Same(desired, currentValue) {
			mismatch = true
			break
		}
	}
	if !mismatch {
		status, body, err = client.do(ctx, http.MethodPatch, itemPath, nil, plan.PatchBody)
		return finishResourceWrite(st, out, errOut, action, req, status, body, err)
	}
	if action == "patch" {
		message := "capability spec content is immutable; use apply or create a new version"
		if boolFlag(st, "json") {
			raw, err := json.Marshal(map[string]string{"reason": "immutable_field", "message": message})
			if err == nil {
				writeSuccessOutput(out, st, raw)
			}
		}
		fmt.Fprintf(errOut, "anotifyctl %s: %s\n", action, message)
		return exitUsage
	}
	if strings.TrimSpace(current.Metadata.ResourceVersion) != strings.TrimSpace(plan.RequestedRV) {
		raw, err := json.Marshal(map[string]any{
			"message": "resourceVersion is stale",
			"reason":  "resource_version_conflict",
			"code":    http.StatusConflict,
			"details": map[string]any{"current": map[string]string{"resourceVersion": current.Metadata.ResourceVersion}},
		})
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: %v\n", action, err)
			return exitCommandFailed
		}
		return handleHTTPFailure(st, out, errOut, action, http.StatusConflict, raw)
	}
	createBody := plan.CreateBody
	if plan.DesiredVersion != nil && current.Metadata.Version != nil && *plan.DesiredVersion == *current.Metadata.Version {
		createBody = plan.CreateBodyNoVersion
	}
	status, body, err = client.do(ctx, http.MethodPost, base, nil, createBody)
	createReq := req
	createReq.Method = http.MethodPost
	return finishResourceWrite(st, out, errOut, action, createReq, status, body, err)
}

func executeResourceWrite(st *cliState, out, errOut io.Writer, action string, req resourceRequest) int {
	if boolFlag(st, "dry-run") {
		emitDryRunPlan(out, st, req)
		return exitOK
	}
	if !confirmWrite(st, errOut, action) {
		fmt.Fprintf(errOut, "anotifyctl %s: aborted\n", action)
		return exitCommandFailed
	}
	client, ok := openWriteClient(st, action, out, errOut)
	if !ok {
		return exitUsage
	}
	defer client.close()
	ctx, cancel := writeRequestContext()
	defer cancel()
	if req.capability != nil && len(req.capability.Immutable) > 0 {
		return executeCapabilityManifestWrite(ctx, client, st, out, errOut, action, req)
	}
	status, body, err := client.do(ctx, req.Method, req.Path, nil, req.Body)
	return finishResourceWrite(st, out, errOut, action, req, status, body, err)
}

func runApplyOrPatch(st *cliState, out, errOut io.Writer, key string) (bool, int) {
	patchOnly := key == "patch"
	file := strings.TrimSpace(st.flags["file"])
	if file == "" && len(st.args) > 0 {
		file = strings.TrimSpace(st.args[0])
	}
	if file == "" {
		fmt.Fprintf(errOut, "anotifyctl %s: --file is required\n", key)
		return true, exitUsage
	}
	raw, err := readPathOrStdin(file)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	req, err := buildResourceWriteRequest(st, raw, patchOnly)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	return true, executeResourceWrite(st, out, errOut, key, req)
}

func parseDeleteTarget(args []string) (string, string, error) {
	if len(args) == 1 {
		parts := strings.SplitN(strings.TrimSpace(args[0]), "/", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return "", "", errors.New("delete target must be kind/name (for example capability/demo)")
		}
		return parts[0], parts[1], nil
	}
	if len(args) == 2 {
		if strings.TrimSpace(args[0]) == "" || strings.TrimSpace(args[1]) == "" {
			return "", "", errors.New("delete target must be kind/name")
		}
		return args[0], args[1], nil
	}
	return "", "", errors.New("delete requires one kind/name target")
}

func runDelete(st *cliState, out, errOut io.Writer) (bool, int) {
	rawKind, rawName, err := parseDeleteTarget(st.args)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl delete: %v\n", err)
		return true, exitUsage
	}
	kind, err := canonicalResourceKind(rawKind)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl delete: %v\n", err)
		return true, exitUsage
	}
	name := strings.TrimSpace(rawName)
	rv := strings.TrimSpace(st.flags["resource-version"])
	if rv == "" {
		fmt.Fprintln(errOut, "anotifyctl delete: --resource-version is required")
		return true, exitUsage
	}
	ns := ""
	if kind == "capability" || kind == "source" || kind == "playbook" {
		ns, err = resolveWriteNamespace(st)
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl delete: %v\n", err)
			return true, exitUsage
		}
	}
	var path string
	switch kind {
	case "capability":
		path = "/v1/namespaces/" + url.PathEscape(ns) + "/capabilities/" + url.PathEscape(name)
	case "source":
		path = "/v1/namespaces/" + url.PathEscape(ns) + "/sources/" + url.PathEscape(name)
	case "playbook":
		path = "/v1/namespaces/" + url.PathEscape(ns) + "/playbooks/" + url.PathEscape(name)
	case "namespace":
		path = "/v1/namespaces/" + url.PathEscape(name)
	case "node":
		path = "/v1/nodes/" + url.PathEscape(name)
	}
	req := resourceRequest{Method: http.MethodDelete, Path: path, Kind: kind, Name: name, Namespace: ns}
	if boolFlag(st, "dry-run") {
		query := url.Values{"resourceVersion": []string{rv}}
		planReq := req
		planReq.Path = path + "?" + query.Encode()
		emitDryRunPlan(out, st, planReq)
		return true, exitOK
	}
	if !confirmWrite(st, errOut, "delete") {
		fmt.Fprintln(errOut, "anotifyctl delete: aborted")
		return true, exitCommandFailed
	}
	client, ok := openWriteClient(st, "delete", out, errOut)
	if !ok {
		return true, exitUsage
	}
	defer client.close()
	ctx, cancel := writeRequestContext()
	defer cancel()
	query := url.Values{"resourceVersion": []string{rv}}
	status, body, err := client.do(ctx, http.MethodDelete, path, query, nil)
	if err != nil {
		return true, handleControlError(st, out, errOut, "delete", err)
	}
	if status < 200 || status >= 300 {
		return true, handleHTTPFailure(st, out, errOut, "delete", status, body)
	}
	if status == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
		outRaw, err := json.Marshal(map[string]any{
			"deleted": true,
			"kind":    kind,
			"name":    name,
			"dryRun":  false,
		})
		if err == nil {
			writeSuccessOutput(out, st, outRaw)
		}
		return true, exitOK
	}
	writeSuccessOutput(out, st, body)
	return true, exitOK
}

func loadSourcePayloadBody(eventFile string) ([]byte, error) {
	eventFile = strings.TrimSpace(eventFile)
	if eventFile == "" {
		return []byte("{}"), nil
	}
	raw, err := readPathOrStdin(eventFile)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []byte("{}"), nil
	}
	jsonBytes := trimmed
	if !json.Valid(trimmed) {
		jsonBytes, err = yamlToJSON(raw)
		if err != nil {
			return nil, fmt.Errorf("parse event file: %w", err)
		}
	}
	value, err := jsonutil.Value(jsonBytes)
	if err != nil {
		return nil, fmt.Errorf("decode event file: %w", err)
	}
	if obj, ok := value.(map[string]any); ok {
		if payload, hasPayload := obj["payload"]; hasPayload {
			body := map[string]any{"payload": payload}
			if eventType, ok := obj["type"].(string); ok && strings.TrimSpace(eventType) != "" {
				body["type"] = eventType
			}
			return json.Marshal(body)
		}
		return json.Marshal(map[string]any{"payload": obj})
	}
	return json.Marshal(map[string]any{"payload": value})
}

func receiptTaskIDs(raw []byte) []string {
	var doc struct {
		Tasks []struct {
			TaskID string `json:"taskId"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	ids := make([]string, 0, len(doc.Tasks))
	for _, task := range doc.Tasks {
		if id := strings.TrimSpace(task.TaskID); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func runReceiptWait(st *cliState, out, errOut io.Writer, action string, client *controlClient, ns string, receipt []byte, wait bool) int {
	if !wait {
		writeSuccessOutput(out, st, receipt)
		return exitOK
	}
	ids := receiptTaskIDs(receipt)
	timeout := defaultWaitTimeout
	if raw := strings.TrimSpace(st.flags["timeout"]); raw != "" {
		parsed, err := parseWaitTimeout(raw)
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: %v\n", action, err)
			return exitUsage
		}
		timeout = parsed
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := waitForTaskIDs(ctx, client, ns, ids, "completed")
	if err != nil {
		return handleControlError(st, out, errOut, action, err)
	}
	waitRaw, err := json.Marshal(res)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", action, err)
		return exitCommandFailed
	}
	var combined []byte
	var receiptObj map[string]json.RawMessage
	if err := json.Unmarshal(receipt, &receiptObj); err == nil && receiptObj != nil {
		receiptObj["wait"] = waitRaw
		combined, err = json.Marshal(receiptObj)
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: %v\n", action, err)
			return exitCommandFailed
		}
	} else {
		combined, err = json.Marshal(map[string]json.RawMessage{
			"result": json.RawMessage(receipt),
			"wait":   waitRaw,
		})
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: %v\n", action, err)
			return exitCommandFailed
		}
	}
	writeSuccessOutput(out, st, combined)
	if res.TimedOut && !boolFlag(st, "json") {
		for _, state := range res.Tasks {
			if state.Terminal {
				continue
			}
			fmt.Fprintf(errOut, "wait: %s phase=%s waitingReason=%s\n", state.TaskID, state.Phase, state.WaitingReason)
		}
		fmt.Fprintln(errOut, "anotifyctl wait: timed out with unfinished tasks")
	}
	return waitExitCode(res, "completed", false)
}

func runSourceCommand(st *cliState, out, errOut io.Writer, key string) (bool, int) {
	ns, err := resolveWriteNamespace(st)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	source := strings.TrimSpace(st.flags["source"])
	if source == "" {
		fmt.Fprintf(errOut, "anotifyctl %s: --source is required\n", key)
		return true, exitUsage
	}
	if key == "sources poll" {
		if unsupportedDryRun(st, errOut, key) {
			return true, exitUsage
		}
		if !confirmWrite(st, errOut, key) {
			fmt.Fprintln(errOut, "anotifyctl sources poll: aborted")
			return true, exitCommandFailed
		}
		client, ok := openWriteClient(st, key, out, errOut)
		if !ok {
			return true, exitUsage
		}
		defer client.close()
		ctx, cancel := writeRequestContext()
		defer cancel()
		path := "/v1/namespaces/" + url.PathEscape(ns) + "/sources/" + url.PathEscape(source) + "/poll"
		status, body, err := client.do(ctx, http.MethodPost, path, nil, nil)
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		if status < 200 || status >= 300 {
			return true, handleHTTPFailure(st, out, errOut, key, status, body)
		}
		writeSuccessOutput(out, st, body)
		return true, exitOK
	}
	body, err := loadSourcePayloadBody(st.flags["event-file"])
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	base := "/v1/namespaces/" + url.PathEscape(ns) + "/sources/" + url.PathEscape(source)
	if key == "sources dry-run" || (key == "sources fire" && boolFlag(st, "dry-run")) {
		client, ok := openWriteClient(st, key, out, errOut)
		if !ok {
			return true, exitUsage
		}
		defer client.close()
		ctx, cancel := writeRequestContext()
		defer cancel()
		status, respBody, err := client.do(ctx, http.MethodPost, base+"/dry-run", nil, body)
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		if status < 200 || status >= 300 {
			return true, handleHTTPFailure(st, out, errOut, key, status, respBody)
		}
		writeSuccessOutput(out, st, respBody)
		return true, exitOK
	}
	if !confirmWrite(st, errOut, key) {
		fmt.Fprintln(errOut, "anotifyctl sources fire: aborted")
		return true, exitCommandFailed
	}
	client, ok := openWriteClient(st, key, out, errOut)
	if !ok {
		return true, exitUsage
	}
	defer client.close()
	ctx, cancel := writeRequestContext()
	defer cancel()
	status, respBody, err := client.do(ctx, http.MethodPost, base+"/fire", nil, body)
	if err != nil {
		return true, handleControlError(st, out, errOut, key, err)
	}
	if status < 200 || status >= 300 {
		return true, handleHTTPFailure(st, out, errOut, key, status, respBody)
	}
	return true, runReceiptWait(st, out, errOut, key, client, ns, respBody, boolFlag(st, "wait"))
}

func runCapabilitiesCommand(st *cliState, out, errOut io.Writer, key string) (bool, int) {
	ns, err := resolveWriteNamespace(st)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	capability := strings.TrimSpace(st.flags["capability"])
	if capability == "" {
		fmt.Fprintf(errOut, "anotifyctl %s: --capability is required\n", key)
		return true, exitUsage
	}
	base := "/v1/namespaces/" + url.PathEscape(ns) + "/capabilities/" + url.PathEscape(capability)
	if key == "capabilities placement" && strings.TrimSpace(st.flags["set"]) == "" {
		client, ok := openWriteClient(st, key, out, errOut)
		if !ok {
			return true, exitUsage
		}
		defer client.close()
		ctx, cancel := writeRequestContext()
		defer cancel()
		status, body, err := client.do(ctx, http.MethodGet, base+"/placement", nil, nil)
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		if status < 200 || status >= 300 {
			return true, handleHTTPFailure(st, out, errOut, key, status, body)
		}
		writeSuccessOutput(out, st, body)
		return true, exitOK
	}
	if unsupportedDryRun(st, errOut, key) {
		return true, exitUsage
	}
	if !confirmWrite(st, errOut, key) {
		fmt.Fprintf(errOut, "anotifyctl %s: aborted\n", key)
		return true, exitCommandFailed
	}
	client, ok := openWriteClient(st, key, out, errOut)
	if !ok {
		return true, exitUsage
	}
	defer client.close()
	ctx, cancel := writeRequestContext()
	defer cancel()
	switch key {
	case "capabilities test":
		params, err := decodeJSONObjectFlag("params", st.flags["params"])
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
			return true, exitUsage
		}
		payload := map[string]any{}
		if params != nil {
			payload["params"] = params
		}
		body, err := json.Marshal(payload)
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
			return true, exitUsage
		}
		status, respBody, err := client.do(ctx, http.MethodPost, base+"/test", nil, body)
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		if status < 200 || status >= 300 {
			return true, handleHTTPFailure(st, out, errOut, key, status, respBody)
		}
		return true, runReceiptWait(st, out, errOut, key, client, ns, respBody, boolFlag(st, "wait"))
	case "capabilities deploy":
		status, respBody, err := client.do(ctx, http.MethodPost, base+"/deploy", nil, []byte("{}"))
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		if status < 200 || status >= 300 {
			return true, handleHTTPFailure(st, out, errOut, key, status, respBody)
		}
		writeSuccessOutput(out, st, respBody)
		return true, exitOK
	case "capabilities enable", "capabilities disable":
		action := "enable"
		if key == "capabilities disable" {
			action = "disable"
		}
		status, respBody, err := client.do(ctx, http.MethodPost, base+"/"+action, nil, []byte("{}"))
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		if status < 200 || status >= 300 {
			return true, handleHTTPFailure(st, out, errOut, key, status, respBody)
		}
		writeSuccessOutput(out, st, respBody)
		return true, exitOK
	case "capabilities placement":
		setMode := strings.TrimSpace(st.flags["set"])
		if setMode != "manual" && setMode != "auto" {
			fmt.Fprintf(errOut, "anotifyctl %s: --set must be manual or auto\n", key)
			return true, exitUsage
		}
		status, currentBody, err := client.do(ctx, http.MethodGet, base+"/placement", nil, nil)
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		if status < 200 || status >= 300 {
			return true, handleHTTPFailure(st, out, errOut, key, status, currentBody)
		}
		var current struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
				Name            string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				MatchTags []string `json:"matchTags"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(currentBody, &current); err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: decode placement: %v\n", key, err)
			return true, exitCommandFailed
		}
		matchTags := []string{}
		if setMode == "auto" && current.Spec.MatchTags != nil {
			matchTags = append(matchTags, current.Spec.MatchTags...)
		}
		meta := map[string]any{"name": capability}
		if rv := strings.TrimSpace(current.Metadata.ResourceVersion); rv != "" {
			meta["resourceVersion"] = rv
		}
		payload, err := json.Marshal(map[string]any{
			"apiVersion": "anotify/v1",
			"kind":       "CapabilityPlacement",
			"metadata":   meta,
			"spec": map[string]any{
				"mode":      setMode,
				"matchTags": matchTags,
			},
		})
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
			return true, exitUsage
		}
		putStatus, putBody, err := client.do(ctx, http.MethodPut, base+"/placement", nil, payload)
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		if putStatus < 200 || putStatus >= 300 {
			return true, handleHTTPFailure(st, out, errOut, key, putStatus, putBody)
		}
		writeSuccessOutput(out, st, putBody)
		return true, exitOK
	}
	return false, exitOK
}

func loadPlaybookPackage(path string) (string, map[string]any, map[string]string, error) {
	raw, err := readPathOrStdin(path)
	if err != nil {
		return "", nil, nil, err
	}
	var decoded any
	if err := yaml.Unmarshal(raw, &decoded); err != nil {
		return "", nil, nil, fmt.Errorf("parse playbook file: %w", err)
	}
	normalized, ok := normalizeYAMLValue(decoded).(map[string]any)
	if !ok {
		return "", nil, nil, errors.New("playbook file must be a YAML or JSON object")
	}
	meta, _ := normalized["metadata"].(map[string]any)
	slug, _ := meta["name"].(string)
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return "", nil, nil, errors.New("playbook file is missing metadata.name")
	}
	spec, _ := normalized["spec"].(map[string]any)
	files := map[string]string{}
	if spec != nil {
		if rawFiles, exists := spec["files"]; exists && rawFiles != nil {
			fileMap, ok := rawFiles.(map[string]any)
			if !ok {
				return "", nil, nil, errors.New("playbook spec.files must be an object of path to content")
			}
			for name, value := range fileMap {
				content, ok := value.(string)
				if !ok {
					return "", nil, nil, fmt.Errorf("playbook spec.files[%q] must be a string", name)
				}
				files[name] = content
			}
		} else {
			files["playbook.yaml"] = string(raw)
			if path != "-" {
				dir := filepath.Dir(path)
				for _, field := range []string{"capabilities", "sources"} {
					entries, ok := spec[field].([]any)
					if !ok {
						continue
					}
					for _, entry := range entries {
						rel, ok := entry.(string)
						if !ok {
							continue
						}
						rel = strings.TrimSpace(rel)
						if rel == "" {
							continue
						}
						content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
						if err != nil {
							return "", nil, nil, fmt.Errorf("read playbook file %s: %w", rel, err)
						}
						files[rel] = string(content)
					}
				}
			}
		}
	} else {
		files["playbook.yaml"] = string(raw)
	}
	writeMeta := map[string]any{"name": slug}
	if meta != nil {
		if displayName, ok := meta["displayName"].(string); ok && strings.TrimSpace(displayName) != "" {
			writeMeta["displayName"] = displayName
		}
		if version, ok := meta["version"]; ok && version != nil {
			writeMeta["version"] = version
		}
	}
	writeBody := map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "Playbook",
		"metadata":   writeMeta,
		"spec":       map[string]any{"files": files},
	}
	return slug, writeBody, files, nil
}

func playbookFilesEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for name, content := range a {
		other, ok := b[name]
		if !ok || other != content {
			return false
		}
	}
	return true
}

func syncPlaybookPackage(ctx context.Context, client *controlClient, ns, slug string, writeBody map[string]any, files map[string]string) (int, []byte, error) {
	base := "/v1/namespaces/" + url.PathEscape(ns) + "/playbooks"
	itemPath := base + "/" + url.PathEscape(slug)
	status, body, err := client.do(ctx, http.MethodGet, itemPath, url.Values{"includeBody": []string{"true"}}, nil)
	if err != nil {
		return 0, nil, err
	}
	if status == http.StatusNotFound {
		raw, err := json.Marshal(writeBody)
		if err != nil {
			return 0, nil, err
		}
		return client.do(ctx, http.MethodPost, base, nil, raw)
	}
	if status < 200 || status >= 300 {
		return status, body, nil
	}
	var current struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Spec struct {
			Files map[string]string `json:"files"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &current); err != nil {
		return 0, nil, fmt.Errorf("decode playbook response: %w", err)
	}
	if playbookFilesEqual(current.Spec.Files, files) {
		return http.StatusOK, nil, nil
	}
	meta, _ := writeBody["metadata"].(map[string]any)
	updatedMeta := make(map[string]any, len(meta)+1)
	for key, value := range meta {
		updatedMeta[key] = value
	}
	updatedMeta["resourceVersion"] = current.Metadata.ResourceVersion
	updated := make(map[string]any, len(writeBody))
	for key, value := range writeBody {
		updated[key] = value
	}
	updated["metadata"] = updatedMeta
	raw, err := json.Marshal(updated)
	if err != nil {
		return 0, nil, err
	}
	return client.do(ctx, http.MethodPut, itemPath, nil, raw)
}

func runPlaybooksCommand(st *cliState, out, errOut io.Writer, key string) (bool, int) {
	ns, err := resolveWriteNamespace(st)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	file := strings.TrimSpace(st.flags["file"])
	if file == "" && len(st.args) > 0 {
		file = strings.TrimSpace(st.args[0])
	}
	if file == "" {
		fmt.Fprintf(errOut, "anotifyctl %s: --file is required\n", key)
		return true, exitUsage
	}
	slug, writeBody, files, err := loadPlaybookPackage(file)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	values, err := decodeJSONObjectFlag("params", st.flags["params"])
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	dryRun := boolFlag(st, "dry-run")
	if key == "playbooks install" && !dryRun {
		if !confirmWrite(st, errOut, key) {
			fmt.Fprintln(errOut, "anotifyctl playbooks install: aborted")
			return true, exitCommandFailed
		}
	}
	payload := map[string]any{}
	if values != nil {
		payload["values"] = values
	}
	if key == "playbooks install" && dryRun {
		payload["dryRun"] = true
	}
	body, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	client, ok := openWriteClient(st, key, out, errOut)
	if !ok {
		return true, exitUsage
	}
	defer client.close()
	ctx, cancel := writeRequestContext()
	defer cancel()
	syncStatus, syncBody, err := syncPlaybookPackage(ctx, client, ns, slug, writeBody, files)
	if err != nil {
		return true, handleControlError(st, out, errOut, key, err)
	}
	if syncStatus < 200 || syncStatus >= 300 {
		return true, handleHTTPFailure(st, out, errOut, key, syncStatus, syncBody)
	}
	action := "render"
	if key == "playbooks install" {
		action = "install"
	}
	path := "/v1/namespaces/" + url.PathEscape(ns) + "/playbooks/" + url.PathEscape(slug) + "/" + action
	status, respBody, err := client.do(ctx, http.MethodPost, path, nil, body)
	if err != nil {
		return true, handleControlError(st, out, errOut, key, err)
	}
	if status < 200 || status >= 300 {
		return true, handleHTTPFailure(st, out, errOut, key, status, respBody)
	}
	writeSuccessOutput(out, st, respBody)
	return true, exitOK
}

func runTaskAction(st *cliState, out, errOut io.Writer, key string) (bool, int) {
	ns, err := resolveWriteNamespace(st)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	if len(st.args) != 1 || strings.TrimSpace(st.args[0]) == "" {
		fmt.Fprintf(errOut, "anotifyctl %s: exactly one task ID is required\n", key)
		return true, exitUsage
	}
	taskID := strings.TrimSpace(st.args[0])
	if unsupportedDryRun(st, errOut, key) {
		return true, exitUsage
	}
	if !confirmWrite(st, errOut, key) {
		fmt.Fprintf(errOut, "anotifyctl %s: aborted\n", key)
		return true, exitCommandFailed
	}
	client, ok := openWriteClient(st, key, out, errOut)
	if !ok {
		return true, exitUsage
	}
	defer client.close()
	ctx, cancel := writeRequestContext()
	defer cancel()
	action := ""
	payload := map[string]any{}
	switch key {
	case "tasks rerun":
		action = "rerun"
	case "tasks cancel":
		action = "cancel"
		if reason := strings.TrimSpace(st.flags["reason"]); reason != "" {
			payload["reason"] = reason
		}
	case "tasks abandon":
		action = "abandon"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	path := "/v1/namespaces/" + url.PathEscape(ns) + "/tasks/" + url.PathEscape(taskID) + "/" + action
	status, respBody, err := client.do(ctx, http.MethodPost, path, nil, body)
	if err != nil {
		return true, handleControlError(st, out, errOut, key, err)
	}
	if status < 200 || status >= 300 {
		return true, handleHTTPFailure(st, out, errOut, key, status, respBody)
	}
	writeSuccessOutput(out, st, respBody)
	return true, exitOK
}

func runEventReplay(st *cliState, out, errOut io.Writer) (bool, int) {
	ns, err := resolveWriteNamespace(st)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl events replay: %v\n", err)
		return true, exitUsage
	}
	eventID := strings.TrimSpace(st.flags["event"])
	if eventID == "" {
		fmt.Fprintln(errOut, "anotifyctl events replay: --event is required")
		return true, exitUsage
	}
	dryRun := boolFlag(st, "dry-run")
	if !dryRun {
		if !confirmWrite(st, errOut, "events replay") {
			fmt.Fprintln(errOut, "anotifyctl events replay: aborted")
			return true, exitCommandFailed
		}
	}
	body, err := json.Marshal(map[string]bool{"dryRun": dryRun})
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl events replay: %v\n", err)
		return true, exitUsage
	}
	client, ok := openWriteClient(st, "events replay", out, errOut)
	if !ok {
		return true, exitUsage
	}
	defer client.close()
	ctx, cancel := writeRequestContext()
	defer cancel()
	path := "/v1/namespaces/" + url.PathEscape(ns) + "/events/" + url.PathEscape(eventID) + "/replay"
	status, respBody, err := client.do(ctx, http.MethodPost, path, nil, body)
	if err != nil {
		return true, handleControlError(st, out, errOut, "events replay", err)
	}
	if status < 200 || status >= 300 {
		return true, handleHTTPFailure(st, out, errOut, "events replay", status, respBody)
	}
	writeSuccessOutput(out, st, respBody)
	return true, exitOK
}

func runNodeAction(st *cliState, out, errOut io.Writer, key string) (bool, int) {
	node := strings.TrimSpace(st.flags["node"])
	if node == "" {
		fmt.Fprintf(errOut, "anotifyctl %s: --node is required\n", key)
		return true, exitUsage
	}
	if unsupportedDryRun(st, errOut, key) {
		return true, exitUsage
	}
	slot := 0
	if key == "nodes reclaim" {
		rawSlot := strings.TrimSpace(st.flags["slot"])
		if rawSlot == "" {
			fmt.Fprintln(errOut, "anotifyctl nodes reclaim: --slot is required")
			return true, exitUsage
		}
		parsed, err := strconv.Atoi(rawSlot)
		if err != nil || parsed < 0 {
			fmt.Fprintf(errOut, "anotifyctl nodes reclaim: --slot must be a non-negative integer\n")
			return true, exitUsage
		}
		slot = parsed
		if strings.TrimSpace(st.flags["reason"]) == "" {
			fmt.Fprintln(errOut, "anotifyctl nodes reclaim: --reason is required")
			return true, exitUsage
		}
	}
	if !confirmWrite(st, errOut, key) {
		fmt.Fprintf(errOut, "anotifyctl %s: aborted\n", key)
		return true, exitCommandFailed
	}
	client, ok := openWriteClient(st, key, out, errOut)
	if !ok {
		return true, exitUsage
	}
	defer client.close()
	ctx, cancel := writeRequestContext()
	defer cancel()
	base := "/v1/nodes/" + url.PathEscape(node)
	var method, path string
	var body []byte
	switch key {
	case "nodes drain":
		method, path = http.MethodPost, base+"/drain"
	case "nodes undrain":
		method, path = http.MethodPost, base+"/undrain"
	case "nodes upgrade":
		method, path = http.MethodPost, base+"/upgrade"
		if version := strings.TrimSpace(st.flags["version"]); version != "" {
			encoded, err := json.Marshal(map[string]string{"version": version})
			if err != nil {
				fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
				return true, exitUsage
			}
			body = encoded
		}
	case "nodes reclaim":
		method = http.MethodPost
		path = base + "/slots/" + strconv.Itoa(slot) + "/reclaim"
		encoded, err := json.Marshal(map[string]any{
			"confirm": true,
			"reason":  strings.TrimSpace(st.flags["reason"]),
		})
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
			return true, exitUsage
		}
		body = encoded
	}
	status, respBody, err := client.do(ctx, method, path, nil, body)
	if err != nil {
		return true, handleControlError(st, out, errOut, key, err)
	}
	if status < 200 || status >= 300 {
		return true, handleHTTPFailure(st, out, errOut, key, status, respBody)
	}
	writeSuccessOutput(out, st, respBody)
	return true, exitOK
}

func runWriteCommand(st *cliState, out, errOut io.Writer) (bool, int) {
	key := strings.Join(st.pathNames, " ")
	switch key {
	case "apply", "patch":
		return runApplyOrPatch(st, out, errOut, key)
	case "delete":
		return runDelete(st, out, errOut)
	case "sources dry-run", "sources fire", "sources poll":
		return runSourceCommand(st, out, errOut, key)
	case "capabilities test", "capabilities deploy", "capabilities placement", "capabilities enable", "capabilities disable":
		return runCapabilitiesCommand(st, out, errOut, key)
	case "playbooks render", "playbooks install":
		return runPlaybooksCommand(st, out, errOut, key)
	case "tasks rerun", "tasks cancel", "tasks abandon":
		return runTaskAction(st, out, errOut, key)
	case "events replay":
		return runEventReplay(st, out, errOut)
	case "nodes drain", "nodes undrain", "nodes upgrade", "nodes reclaim":
		return runNodeAction(st, out, errOut, key)
	}
	return false, exitOK
}
