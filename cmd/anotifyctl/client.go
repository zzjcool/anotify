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

	"github.com/zzjcool/anotify/internal/jsonutil"
	"gopkg.in/yaml.v3"
)

const (
	envServer            = "ANOTIFY_SERVER"
	envNamespace         = "ANOTIFY_NAMESPACE"
	envLocalSocket       = "ANOTIFY_LOCAL_SOCKET"
	envCLIURL            = "ANOTIFY_CLI_URL"
	envCLICredentialFile = "ANOTIFY_CLI_CREDENTIAL_FILE"

	credentialSourceLocal  = "local_socket"
	credentialSourceNodeSA = "node_service_account"

	principalKindLocal  = "local"
	principalKindNodeSA = "node_service_account"

	serverKindUnix  = "unix"
	serverKindHTTP  = "http"
	serverKindHTTPS = "https"

	scopeConsoleRead  = "console:read"
	scopeConsoleWrite = "console:write"
	scopeAdmin        = "admin"

	maxCredentialBytes = 1 << 20
	maxResponseBytes   = 64 << 20
	requestTimeout     = 30 * time.Second
	errorBodySnippet   = 512
)

type cliError struct {
	Exit      int
	Reason    string
	Message   string
	Code      int
	Details   json.RawMessage
	RequestID string
}

func (e *cliError) Error() string { return e.Message }

func newCLIError(exit int, reason, format string, args ...any) *cliError {
	return &cliError{Exit: exit, Reason: reason, Message: fmt.Sprintf(format, args...)}
}

func contextError(reason, format string, args ...any) *cliError {
	return newCLIError(exitUsage, reason, format, args...)
}

type errorPayload struct {
	Reason    string          `json:"reason"`
	Message   string          `json:"message,omitempty"`
	Code      int             `json:"code,omitempty"`
	Details   json.RawMessage `json:"details,omitempty"`
	RequestID string          `json:"requestId,omitempty"`
}

func humanErrorText(e *cliError) string {
	var attrs []string
	if e.Reason != "" {
		attrs = append(attrs, "reason="+e.Reason)
	}
	if e.Code != 0 {
		attrs = append(attrs, fmt.Sprintf("code=%d", e.Code))
	}
	if e.RequestID != "" {
		attrs = append(attrs, "requestId="+e.RequestID)
	}
	if len(attrs) == 0 {
		return e.Message
	}
	if e.Message == "" {
		return strings.Join(attrs, " ")
	}
	return e.Message + " (" + strings.Join(attrs, " ") + ")"
}

func emitCLIError(out, errOut io.Writer, jsonMode bool, e *cliError) int {
	fmt.Fprintf(errOut, "anotifyctl: %s\n", humanErrorText(e))
	if jsonMode {
		payload := errorPayload{Reason: e.Reason, Message: e.Message, Code: e.Code, Details: e.Details, RequestID: e.RequestID}
		if payload.Reason == "" {
			payload.Reason = "command_failed"
		}
		if raw, err := json.Marshal(payload); err == nil {
			fmt.Fprintln(out, string(raw))
		}
	}
	return e.Exit
}

func jsonErrorOutput(st *cliState) bool {
	if boolFlag(st, "json") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(st.flags["output"]), "json")
}

func emitError(out, errOut io.Writer, st *cliState, e *cliError) int {
	return emitCLIError(out, errOut, jsonErrorOutput(st), e)
}

type nodeSACredentialAccount struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	NodeID   string `json:"nodeId"`
	NodeName string `json:"nodeName"`
}

type nodeSACredential struct {
	Version    int64                   `json:"version"`
	APIBaseURL string                  `json:"apiBaseUrl"`
	Credential string                  `json:"credential"`
	Account    nodeSACredentialAccount `json:"account"`
}

func loadNodeSACredential(path string) (*nodeSACredential, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("file not found")
		}
		return nil, errors.New("file cannot be inspected")
	}
	if !pathInfo.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("file not found")
		}
		return nil, errors.New("file cannot be inspected")
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, errors.New("file cannot be inspected")
	}
	if !info.Mode().IsRegular() || !os.SameFile(pathInfo, info) {
		return nil, errors.New("not a regular file")
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		return nil, fmt.Errorf("permissions %04o are not 0600", perm)
	}
	if info.Size() > maxCredentialBytes {
		return nil, errors.New("file is too large")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxCredentialBytes+1))
	if err != nil {
		return nil, errors.New("file cannot be read")
	}
	if len(raw) > maxCredentialBytes {
		return nil, errors.New("file is too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var cred nodeSACredential
	if err := dec.Decode(&cred); err != nil {
		return nil, errors.New("invalid JSON")
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid JSON")
	}
	if cred.Version < 1 {
		return nil, errors.New("missing or invalid version")
	}
	if strings.TrimSpace(cred.Credential) == "" {
		return nil, errors.New("missing credential")
	}
	if _, err := normalizeHTTPOrigin(cred.APIBaseURL); err != nil {
		return nil, errors.New("missing or invalid apiBaseUrl")
	}
	if strings.TrimSpace(cred.Account.ID) == "" || strings.TrimSpace(cred.Account.Name) == "" ||
		strings.TrimSpace(cred.Account.NodeID) == "" || strings.TrimSpace(cred.Account.NodeName) == "" {
		return nil, errors.New("missing account id/name/nodeId/nodeName")
	}
	return &cred, nil
}

func normalizeHTTPOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("scheme must be http or https")
	}
	if u.Host == "" {
		return "", errors.New("host is required")
	}
	if u.User != nil {
		return "", errors.New("userinfo is not allowed")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("query and fragment are not allowed")
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

type clientContext struct {
	Server           string
	ServerKind       string
	SocketPath       string
	CredentialSource string
	CredentialFile   string
	Namespace        string
	NamespaceSource  string
	NodeName         string
	AccountName      string
}

func resolveNamespaceContext(st *cliState) (string, string, *cliError) {
	if v, ok := st.flags["namespace"]; ok {
		ns := strings.TrimSpace(v)
		if ns == "" {
			return "", "", contextError("invalid_context", "--namespace must not be empty")
		}
		return ns, "flag", nil
	}
	if v := strings.TrimSpace(os.Getenv(envNamespace)); v != "" {
		return v, "env", nil
	}
	return "", "", nil
}

func resolveClientContext(st *cliState) (*clientContext, *cliError) {
	ns, nsSource, nerr := resolveNamespaceContext(st)
	if nerr != nil {
		return nil, nerr
	}
	rawServer := ""
	serverFlag := false
	if v, ok := st.flags["server"]; ok {
		rawServer = strings.TrimSpace(v)
		serverFlag = true
		if rawServer == "" {
			return nil, contextError("invalid_context", "--server must not be empty")
		}
	}
	if rawServer == "" {
		rawServer = strings.TrimSpace(os.Getenv(envServer))
	}
	if rawServer == "" {
		if v := strings.TrimSpace(os.Getenv(envLocalSocket)); v != "" {
			if strings.Contains(v, "://") {
				rawServer = v
			} else {
				rawServer = "unix://" + v
			}
		}
	}
	if rawServer == "" {
		rawServer = strings.TrimSpace(os.Getenv(envCLIURL))
	}
	if rawServer == "" {
		return nil, contextError("missing_context", "server context is required (--server, ANOTIFY_SERVER, ANOTIFY_LOCAL_SOCKET or ANOTIFY_CLI_URL)")
	}
	ctx := &clientContext{Namespace: ns, NamespaceSource: nsSource}
	if strings.HasPrefix(rawServer, "unix://") {
		sock := strings.TrimPrefix(rawServer, "unix://")
		if sock == "" || !filepath.IsAbs(sock) {
			return nil, contextError("invalid_context", "unix server must be unix:///absolute/path")
		}
		if _, ok := st.flags["credential-file"]; ok {
			return nil, contextError("invalid_context", "--credential-file cannot be combined with a unix socket server")
		}
		ctx.Server = "unix://" + sock
		ctx.ServerKind = serverKindUnix
		ctx.SocketPath = sock
		ctx.CredentialSource = credentialSourceLocal
		return ctx, nil
	}
	origin, err := normalizeHTTPOrigin(rawServer)
	if err != nil {
		return nil, contextError("invalid_context", "unsupported server %q: expected unix:///path or http(s)://host", rawServer)
	}
	ctx.Server = origin
	if strings.HasPrefix(origin, "https://") {
		ctx.ServerKind = serverKindHTTPS
	} else {
		ctx.ServerKind = serverKindHTTP
	}
	ctx.CredentialSource = credentialSourceNodeSA
	credFile := ""
	if v, ok := st.flags["credential-file"]; ok {
		credFile = strings.TrimSpace(v)
		if credFile == "" {
			return nil, contextError("invalid_context", "--credential-file must not be empty")
		}
	}
	if credFile == "" {
		credFile = strings.TrimSpace(os.Getenv(envCLICredentialFile))
	}
	if credFile == "" {
		return nil, contextError("missing_context", "credential file is required for http(s) server context (--credential-file or ANOTIFY_CLI_CREDENTIAL_FILE)")
	}
	ctx.CredentialFile = credFile
	cred, cerr := loadNodeSACredential(credFile)
	if cerr != nil {
		return nil, contextError("invalid_credential", "credential file %s: %v", credFile, cerr)
	}
	if !serverFlag {
		credOrigin, perr := normalizeHTTPOrigin(cred.APIBaseURL)
		if perr != nil || credOrigin != origin {
			return nil, contextError("invalid_credential", "credential file %s apiBaseUrl does not match server %s", credFile, origin)
		}
	}
	ctx.NodeName = cred.Account.NodeName
	ctx.AccountName = cred.Account.Name
	return ctx, nil
}

func requireNamespace(c *clientContext) (string, *cliError) {
	if c.Namespace == "" {
		return "", contextError("namespace_required", "namespace context is required for this command (--namespace/-n or ANOTIFY_NAMESPACE); refusing to guess")
	}
	return c.Namespace, nil
}

type credentialProvider interface {
	attach(req *http.Request) *cliError
}

type localSocketProvider struct{}

func (localSocketProvider) attach(*http.Request) *cliError { return nil }

type nodeSAFileProvider struct{ path string }

func (p nodeSAFileProvider) attach(req *http.Request) *cliError {
	cred, err := loadNodeSACredential(p.path)
	if err != nil {
		return contextError("invalid_credential", "credential file %s: %v", p.path, err)
	}
	req.Header.Set("Authorization", "Bearer "+cred.Credential)
	return nil
}

type apiClient struct {
	baseURL  string
	http     *http.Client
	stream   *http.Client
	provider credentialProvider
}

func newAPIClient(c *clientContext) *apiClient {
	if c.ServerKind == serverKindUnix {
		sock := c.SocketPath
		dialer := &net.Dialer{Timeout: 10 * time.Second}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sock)
			},
		}
		return &apiClient{
			baseURL:  "http://localhost",
			http:     &http.Client{Timeout: requestTimeout, Transport: tr},
			stream:   &http.Client{Transport: tr},
			provider: localSocketProvider{},
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	return &apiClient{
		baseURL:  c.Server,
		http:     &http.Client{Timeout: requestTimeout, Transport: tr},
		stream:   &http.Client{Transport: tr},
		provider: nodeSAFileProvider{path: c.CredentialFile},
	}
}

func (c *apiClient) newRequest(ctx context.Context, method, path string, query url.Values) (*http.Request, *cliError) {
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, contextError("invalid_context", "invalid request path %q", path)
	}
	req.Header.Set("Accept", "application/json")
	if cerr := c.provider.attach(req); cerr != nil {
		return nil, cerr
	}
	return req, nil
}

func transportError(err error) *cliError {
	if errors.Is(err, context.Canceled) {
		return newCLIError(exitInterrupted, "interrupted", "interrupted")
	}
	return newCLIError(exitUnreachable, "server_unreachable", "server is unreachable: %v", err)
}

func (c *apiClient) doJSON(ctx context.Context, method, path string, query url.Values) (json.RawMessage, *cliError) {
	req, cerr := c.newRequest(ctx, method, path, query)
	if cerr != nil {
		return nil, cerr
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if rerr != nil {
		if errors.Is(rerr, context.Canceled) {
			return nil, newCLIError(exitInterrupted, "interrupted", "interrupted")
		}
		return nil, newCLIError(exitUnreachable, "server_unreachable", "read response: %v", rerr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, decodeAPIError(resp, raw)
	}
	if !json.Valid(raw) {
		return nil, newCLIError(exitCommandFailed, "invalid_response", "server returned a non-JSON response (status %d)", resp.StatusCode)
	}
	return json.RawMessage(bytes.TrimSpace(raw)), nil
}

func reasonForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusGone:
		return "gone"
	case http.StatusTooManyRequests:
		return "too_many_requests"
	}
	if status >= 500 {
		return "server_error"
	}
	return "http_error"
}

func exitForStatus(status int) int {
	switch status {
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return exitUsage
	case http.StatusNotFound, http.StatusConflict, http.StatusGone, http.StatusPreconditionFailed:
		return exitNotFound
	default:
		return exitCommandFailed
	}
}

func decodeAPIError(resp *http.Response, body []byte) *cliError {
	e := &cliError{Exit: exitForStatus(resp.StatusCode), Code: resp.StatusCode, RequestID: resp.Header.Get("X-Request-Id")}
	var doc struct {
		Kind    string          `json:"kind"`
		Code    int             `json:"code"`
		Reason  string          `json:"reason"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
	}
	if err := json.Unmarshal(body, &doc); err == nil && (doc.Kind == "Status" || doc.Reason != "") {
		e.Reason = doc.Reason
		e.Message = doc.Message
		e.Details = doc.Details
		if doc.Code != 0 {
			e.Code = doc.Code
		}
	} else {
		var authErr struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &authErr); err == nil && strings.TrimSpace(authErr.Error) != "" {
			e.Message = authErr.Error
		} else {
			snippet := strings.TrimSpace(string(body))
			if len(snippet) > errorBodySnippet {
				snippet = snippet[:errorBodySnippet]
			}
			e.Message = snippet
		}
	}
	if e.Reason == "" {
		e.Reason = reasonForStatus(resp.StatusCode)
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return e
}

func decodeJSONAny(raw []byte) (any, error) {
	return jsonutil.Value(raw)
}

func writeJSONValue(out io.Writer, v any) *cliError {
	var raw []byte
	var err error
	if writerIsTerminal(out) {
		raw, err = json.MarshalIndent(v, "", "  ")
	} else {
		raw, err = json.Marshal(v)
	}
	if err != nil {
		return newCLIError(exitCommandFailed, "encode_failed", "encode JSON output: %v", err)
	}
	if _, err := out.Write(append(raw, '\n')); err != nil {
		return newCLIError(exitCommandFailed, "write_failed", "write output: %v", err)
	}
	return nil
}

func normalizeForYAML(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = normalizeForYAML(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = normalizeForYAML(item)
		}
		return out
	case json.Number:
		tag := "!!int"
		if strings.ContainsAny(t.String(), ".eE") {
			tag = "!!float"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: t.String()}
	default:
		return v
	}
}

func writeYAMLValue(out io.Writer, raw json.RawMessage) *cliError {
	v, err := decodeJSONAny(raw)
	if err != nil {
		return newCLIError(exitCommandFailed, "invalid_response", "decode JSON for YAML output: %v", err)
	}
	data, err := yaml.Marshal(normalizeForYAML(v))
	if err != nil {
		return newCLIError(exitCommandFailed, "encode_failed", "encode YAML output: %v", err)
	}
	if _, err := out.Write(data); err != nil {
		return newCLIError(exitCommandFailed, "write_failed", "write output: %v", err)
	}
	return nil
}

func emitJSONOrYAML(out io.Writer, format string, raw json.RawMessage) *cliError {
	if format == "yaml" {
		return writeYAMLValue(out, raw)
	}
	v, err := decodeJSONAny(raw)
	if err != nil {
		return newCLIError(exitCommandFailed, "invalid_response", "server returned invalid JSON: %v", err)
	}
	return writeJSONValue(out, v)
}

func resolveOutputFormat(st *cliState, def string) (string, *cliError) {
	jsonFlag := boolFlag(st, "json")
	format := ""
	if v, ok := st.flags["output"]; ok {
		format = strings.ToLower(strings.TrimSpace(v))
		if format != "yaml" && format != "json" {
			return "", contextError("usage", "invalid --output %q: must be yaml or json", v)
		}
	}
	if jsonFlag {
		if format == "yaml" {
			return "", contextError("usage", "--json conflicts with --output yaml")
		}
		return "json", nil
	}
	if format == "" {
		format = def
	}
	return format, nil
}

func rejectArgs(st *cliState, want int) *cliError {
	if len(st.args) == want {
		return nil
	}
	name := strings.Join(st.pathNames, " ")
	if want == 0 {
		return contextError("usage", "%s does not take positional arguments", name)
	}
	return contextError("usage", "%s expects %d positional argument(s), got %d", name, want, len(st.args))
}

func parseLimit(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, errors.New("must be an integer")
	}
	if n < 1 || n > 500 {
		return 0, errors.New("must be between 1 and 500")
	}
	return n, nil
}

func parseAfterSequence(raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, errors.New("must be an integer")
	}
	if n < 0 {
		return 0, errors.New("must not be negative")
	}
	return n, nil
}

func joinList(items []string) string {
	if len(items) == 0 {
		return "-"
	}
	return strings.Join(items, ",")
}

func nonNilStrings(items []string) []string {
	if items == nil {
		return []string{}
	}
	return append([]string{}, items...)
}
