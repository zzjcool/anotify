// Package main implements the anotifyctl command surface.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	exitOK              = 0
	exitCommandFailed   = 1
	exitUsage           = 2
	exitNotFound        = 3
	exitUnreachable     = 4
	exitTaskFailed      = 5
	exitWaitTimeout     = 124
	exitInterrupted     = 130
	skillShellMarker    = "<!-- anotifyctl-skill-shell -->"
	skillShellBody      = "---\nname: %s\ndescription: Anotify operations via anotifyctl\n---\n" + skillShellMarker + "\nRun `anotifyctl skill show` to load the version-matched guide before acting.\nDo not cache the guide across binary upgrades.\n"
	guideHeaderTemplate = "# anotifyctl Agent Skill Guide\n\n- binary: anotifyctl\n- version: %s\n- commit: %s\n\n"
	expectedAPIRevision = "v4-g3c"
	serverCheckTimeout  = 5 * time.Second
)

var (
	version = "dev"
	commit  = "unknown"
)

type flagSpec struct {
	Long  string
	Short string
	Value string
	Usage string
}

type commandSpec struct {
	Name     string
	Summary  string
	Flags    []flagSpec
	Children []commandSpec
}

type versionInfo struct {
	Version     string            `json:"version"`
	Commit      string            `json:"commit"`
	APIRevision string            `json:"apiRevision"`
	ExitCodes   map[string]string `json:"exitCodes,omitempty"`
}

type serverMeta struct {
	Service     string `json:"service"`
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	BuiltAt     string `json:"builtAt"`
	APIRevision string `json:"apiRevision"`
}

type serverCompatibility struct {
	Service     string `json:"service"`
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	APIRevision string `json:"apiRevision"`
	Compatible  bool   `json:"compatible"`
}

type versionCheckInfo struct {
	Version     string               `json:"version"`
	Commit      string               `json:"commit"`
	APIRevision string               `json:"apiRevision"`
	ExitCodes   map[string]string    `json:"exitCodes,omitempty"`
	Server      *serverCompatibility `json:"server,omitempty"`
}

type skillShowInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Guide   string `json:"guide"`
}

type skillTargetResult struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

type skillResult struct {
	DryRun  bool                `json:"dryRun"`
	Targets []skillTargetResult `json:"targets"`
}

type cliState struct {
	node      *commandSpec
	pathNames []string
	flags     map[string]string
	args      []string
	help      bool
	showVer   bool
}

func globalFlags() []flagSpec {
	return []flagSpec{
		{Long: "server", Value: "string", Usage: "server origin or unix:///path/to/socket"},
		{Long: "namespace", Short: "n", Value: "string", Usage: "target namespace"},
		{Long: "credential-file", Value: "string", Usage: "Node CLI credential file"},
		{Long: "json", Usage: "emit one JSON object on stdout"},
		{Long: "dry-run", Usage: "preview write operations without mutating"},
		{Long: "yes", Usage: "skip interactive confirmation"},
		{Long: "help", Short: "h", Usage: "show help"},
	}
}

func commands() []commandSpec {
	return []commandSpec{
		{Name: "whoami", Summary: "Show the current principal and credential source"},
		{Name: "context", Summary: "Show resolved server, namespace and credential context"},
		{Name: "get", Summary: "Read a resource as YAML or JSON", Flags: []flagSpec{
			{Long: "output", Value: "string", Usage: "output format: yaml or json"},
		}},
		{Name: "status", Summary: "Show attention summary for failed, stuck or waiting tasks", Flags: []flagSpec{
			{Long: "output", Value: "string", Usage: "output format: yaml or json"},
		}},
		{Name: "tasks", Summary: "List and operate tasks", Children: []commandSpec{
			{Name: "ls", Summary: "List tasks", Flags: []flagSpec{
				{Long: "phase", Value: "string", Usage: "filter by task phase"},
				{Long: "limit", Value: "int", Usage: "maximum rows"},
			}},
			{Name: "get", Summary: "Show one task", Flags: []flagSpec{
				{Long: "output", Value: "string", Usage: "output format: yaml or json"},
			}},
			{Name: "rerun", Summary: "Rerun a task"},
			{Name: "cancel", Summary: "Cancel a task", Flags: []flagSpec{
				{Long: "reason", Value: "string", Usage: "cancellation reason"},
			}},
			{Name: "abandon", Summary: "Abandon a task"},
		}},
		{Name: "trace", Summary: "Show one trace", Flags: []flagSpec{
			{Long: "output", Value: "string", Usage: "output format: yaml or json"},
		}},
		{Name: "outcome", Summary: "Show the server-authoritative run outcome", Flags: []flagSpec{
			{Long: "output", Value: "string", Usage: "output format: yaml or json"},
		}},
		{Name: "logs", Summary: "Fetch task logs or follow the SSE stream", Flags: []flagSpec{
			{Long: "follow", Usage: "follow logs until stream end"},
			{Long: "after-sequence", Value: "int", Usage: "resume after sequence number"},
		}},
		{Name: "events", Summary: "List and replay events", Children: []commandSpec{
			{Name: "ls", Summary: "List events", Flags: []flagSpec{
				{Long: "type", Value: "string", Usage: "filter by event type (scans the latest 500 events)"},
				{Long: "limit", Value: "int", Usage: "maximum rows"},
			}},
			{Name: "replay", Summary: "Replay one event", Flags: []flagSpec{
				{Long: "event", Value: "string", Usage: "event ID to replay"},
			}},
		}},
		{Name: "artifacts", Summary: "List task artifacts", Flags: []flagSpec{
			{Long: "task", Value: "string", Usage: "task ID"},
			{Long: "output", Value: "string", Usage: "output format: yaml or json"},
		}},
		{Name: "apply", Summary: "Apply a YAML or JSON resource", Flags: []flagSpec{
			{Long: "file", Value: "string", Usage: "resource file or - for stdin"},
		}},
		{Name: "patch", Summary: "Patch a resource with CAS", Flags: []flagSpec{
			{Long: "file", Value: "string", Usage: "patch file or - for stdin"},
		}},
		{Name: "delete", Summary: "Delete a resource with CAS", Flags: []flagSpec{
			{Long: "resource-version", Value: "string", Usage: "expected metadata.resourceVersion"},
		}},
		{Name: "sources", Summary: "Operate event sources", Children: []commandSpec{
			{Name: "dry-run", Summary: "Preview a source fire", Flags: []flagSpec{
				{Long: "source", Value: "string", Usage: "source name or ID"},
				{Long: "event-file", Value: "string", Usage: "event payload file or - for stdin"},
			}},
			{Name: "fire", Summary: "Fire a source", Flags: []flagSpec{
				{Long: "source", Value: "string", Usage: "source name or ID"},
				{Long: "event-file", Value: "string", Usage: "event payload file or - for stdin"},
				{Long: "wait", Usage: "wait for the resulting task to settle"},
				{Long: "timeout", Value: "string", Usage: "wait timeout"},
			}},
			{Name: "poll", Summary: "Trigger a source poll", Flags: []flagSpec{
				{Long: "source", Value: "string", Usage: "source name or ID"},
			}},
		}},
		{Name: "capabilities", Summary: "Operate capabilities", Children: []commandSpec{
			{Name: "test", Summary: "Run a capability test task", Flags: []flagSpec{
				{Long: "capability", Value: "string", Usage: "capability name or ID"},
				{Long: "params", Value: "string", Usage: "JSON params object"},
				{Long: "wait", Usage: "wait for the test task to settle"},
				{Long: "timeout", Value: "string", Usage: "wait timeout"},
			}},
			{Name: "deploy", Summary: "Deploy a capability", Flags: []flagSpec{
				{Long: "capability", Value: "string", Usage: "capability name or ID"},
			}},
			{Name: "placement", Summary: "Show or update capability placement", Flags: []flagSpec{
				{Long: "capability", Value: "string", Usage: "capability name or ID"},
				{Long: "set", Value: "string", Usage: "placement mode"},
			}},
			{Name: "enable", Summary: "Enable a capability", Flags: []flagSpec{
				{Long: "capability", Value: "string", Usage: "capability name or ID"},
			}},
			{Name: "disable", Summary: "Disable a capability", Flags: []flagSpec{
				{Long: "capability", Value: "string", Usage: "capability name or ID"},
			}},
		}},
		{Name: "playbooks", Summary: "Render and install playbooks", Children: []commandSpec{
			{Name: "render", Summary: "Render a playbook", Flags: []flagSpec{
				{Long: "file", Value: "string", Usage: "playbook file or - for stdin"},
				{Long: "params", Value: "string", Usage: "JSON params object"},
			}},
			{Name: "install", Summary: "Install a playbook", Flags: []flagSpec{
				{Long: "file", Value: "string", Usage: "playbook file or - for stdin"},
				{Long: "params", Value: "string", Usage: "JSON params object"},
			}},
		}},
		{Name: "nodes", Summary: "Operate nodes", Children: []commandSpec{
			{Name: "drain", Summary: "Drain a node", Flags: []flagSpec{
				{Long: "node", Value: "string", Usage: "node name"},
			}},
			{Name: "undrain", Summary: "Undrain a node", Flags: []flagSpec{
				{Long: "node", Value: "string", Usage: "node name"},
			}},
			{Name: "upgrade", Summary: "Upgrade a node", Flags: []flagSpec{
				{Long: "node", Value: "string", Usage: "node name"},
				{Long: "version", Value: "string", Usage: "target node version"},
			}},
			{Name: "reclaim", Summary: "Reclaim a node slot", Flags: []flagSpec{
				{Long: "node", Value: "string", Usage: "node name"},
				{Long: "slot", Value: "int", Usage: "node slot index"},
				{Long: "reason", Value: "string", Usage: "reclaim reason for audit"},
			}},
		}},
		{Name: "wait", Summary: "Wait for tasks or traces", Children: []commandSpec{
			{Name: "task", Summary: "Wait for a task to reach a terminal phase", Flags: []flagSpec{
				{Long: "for", Value: "string", Usage: "terminal phase to wait for"},
				{Long: "timeout", Value: "string", Usage: "wait timeout"},
			}},
			{Name: "trace", Summary: "Wait for a trace to settle", Flags: []flagSpec{
				{Long: "timeout", Value: "string", Usage: "wait timeout"},
			}},
		}},
		{Name: "api", Summary: "Inspect and call the OpenAPI escape hatch", Children: []commandSpec{
			{Name: "list", Summary: "List OpenAPI operations", Flags: []flagSpec{
				{Long: "filter", Value: "string", Usage: "operation filter"},
			}},
			{Name: "describe", Summary: "Describe one OpenAPI operation", Flags: []flagSpec{
				{Long: "operation", Value: "string", Usage: "operation name or method and path"},
			}},
			{Name: "call", Summary: "Call an API operation", Flags: []flagSpec{
				{Long: "operation", Value: "string", Usage: "operation name or method and path"},
				{Long: "input", Value: "string", Usage: "JSON input or @file"},
				{Long: "method", Value: "string", Usage: "explicit HTTP method"},
				{Long: "path", Value: "string", Usage: "explicit API path"},
			}},
		}},
		{Name: "skill", Summary: "Show and install the dynamic agent guide", Children: []commandSpec{
			{Name: "show", Summary: "Print the dynamic agent guide"},
			{Name: "setup", Summary: "Install the thin skill shell", Flags: []flagSpec{
				{Long: "project", Usage: "install under the current project"},
				{Long: "agent", Value: "string", Usage: "agent skill directory name"},
				{Long: "force", Usage: "overwrite a conflicting skill file"},
			}},
			{Name: "status", Summary: "Show skill installation status", Flags: []flagSpec{
				{Long: "project", Usage: "inspect under the current project"},
				{Long: "agent", Value: "string", Usage: "agent skill directory name"},
			}},
		}},
		{Name: "version", Summary: "Print version and machine contract", Flags: []flagSpec{
			{Long: "check", Usage: "check server version and API compatibility"},
		}},
	}
}

func writeFlags(b *strings.Builder, flags []flagSpec) {
	for _, f := range flags {
		var spec string
		if f.Short != "" {
			spec = fmt.Sprintf("-%s, --%s", f.Short, f.Long)
		} else {
			spec = fmt.Sprintf("--%s", f.Long)
		}
		if f.Value != "" {
			spec += " " + f.Value
		}
		fmt.Fprintf(b, "  %-36s %s\n", spec, f.Usage)
	}
}

func rootHelp() string {
	var b strings.Builder
	b.WriteString("Usage: anotifyctl <command> [flags]\n")
	b.WriteString("anotifyctl --version\n")
	b.WriteString("anotifyctl <command> -h\n\nCommands:\n")
	for _, c := range commands() {
		fmt.Fprintf(&b, "  %-14s %s\n", c.Name, c.Summary)
	}
	b.WriteString("\nGlobal flags:\n")
	writeFlags(&b, globalFlags())
	fmt.Fprintf(&b, "  %-36s %s\n", "--version", "print version JSON")
	return b.String()
}

func commandHelp(path []string, cmd *commandSpec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Usage: anotifyctl %s [flags]\n\n%s\n", strings.Join(path, " "), cmd.Summary)
	if len(cmd.Children) > 0 {
		b.WriteString("\nSubcommands:\n")
		for _, ch := range cmd.Children {
			fmt.Fprintf(&b, "  %-14s %s\n", ch.Name, ch.Summary)
		}
	}
	b.WriteString("\nFlags:\n")
	all := append([]flagSpec{}, globalFlags()...)
	all = append(all, cmd.Flags...)
	writeFlags(&b, all)
	return b.String()
}

func rootNode() *commandSpec {
	return &commandSpec{Name: "", Children: commands()}
}

func childByName(parent *commandSpec, name string) *commandSpec {
	for i := range parent.Children {
		if parent.Children[i].Name == name {
			return &parent.Children[i]
		}
	}
	return nil
}

func flagTable(node *commandSpec) []flagSpec {
	all := append([]flagSpec{}, globalFlags()...)
	if node != nil {
		all = append(all, node.Flags...)
	}
	return all
}

func findFlag(list []flagSpec, raw string) (flagSpec, bool) {
	for _, f := range list {
		if raw == "--"+f.Long {
			return f, true
		}
		if f.Short != "" && raw == "-"+f.Short {
			return f, true
		}
	}
	return flagSpec{}, false
}

func splitFlag(tok string) (string, string, bool) {
	if idx := strings.Index(tok, "="); idx >= 0 {
		return tok[:idx], tok[idx+1:], true
	}
	return tok, "", false
}

func parseArgs(args []string) (*cliState, error) {
	root := rootNode()
	st := &cliState{node: root, flags: map[string]string{}}
	positional := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			positional = true
			continue
		}
		if tok == "-h" || tok == "--help" {
			st.help = true
			continue
		}
		if tok == "--version" && len(st.pathNames) == 0 {
			st.showVer = true
			continue
		}
		if strings.HasPrefix(tok, "-") && tok != "-" {
			name, val, hasVal := splitFlag(tok)
			fs, ok := findFlag(flagTable(st.node), name)
			if !ok {
				return nil, fmt.Errorf("unknown flag %s", name)
			}
			if fs.Value != "" {
				if !hasVal {
					if i+1 >= len(args) || (strings.HasPrefix(args[i+1], "-") && args[i+1] != "-") {
						return nil, fmt.Errorf("flag %s requires a value", name)
					}
					i++
					val = args[i]
				}
				st.flags[fs.Long] = val
			} else if hasVal {
				bv, err := strconv.ParseBool(val)
				if err != nil {
					return nil, fmt.Errorf("flag %s expects boolean", name)
				}
				st.flags[fs.Long] = strconv.FormatBool(bv)
			} else {
				st.flags[fs.Long] = "true"
			}
			continue
		}
		if !positional {
			if child := childByName(st.node, tok); child != nil {
				st.node = child
				st.pathNames = append(st.pathNames, tok)
				continue
			}
			if len(st.node.Children) > 0 {
				if len(st.pathNames) == 0 {
					return nil, fmt.Errorf("unknown command %q", tok)
				}
				return nil, fmt.Errorf("unknown subcommand %q for %s", tok, strings.Join(st.pathNames, " "))
			}
			positional = true
		}
		st.args = append(st.args, tok)
	}
	return st, nil
}

func boolFlag(st *cliState, name string) bool {
	return st.flags[name] == "true"
}

func exitCodeNames() map[string]string {
	return map[string]string{
		strconv.Itoa(exitOK):            "success",
		strconv.Itoa(exitCommandFailed): "command_failed",
		strconv.Itoa(exitUsage):         "usage",
		strconv.Itoa(exitNotFound):      "not_found",
		strconv.Itoa(exitUnreachable):   "server_unreachable",
		strconv.Itoa(exitTaskFailed):    "task_failed",
		strconv.Itoa(exitWaitTimeout):   "wait_timeout",
		strconv.Itoa(exitInterrupted):   "interrupted",
	}
}

func printVersion(out, errOut io.Writer, withExitCodes bool) int {
	info := versionInfo{Version: version, Commit: commit, APIRevision: expectedAPIRevision}
	if withExitCodes {
		info.ExitCodes = exitCodeNames()
	}
	raw, err := json.Marshal(info)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl version: %v\n", err)
		return exitUsage
	}
	fmt.Fprintln(out, string(raw))
	return exitOK
}

func skillShowOutput() string {
	var b strings.Builder
	fmt.Fprintf(&b, guideHeaderTemplate, version, commit)
	b.WriteString(skillGuide)
	return b.String()
}

func runSkillShow(out, errOut io.Writer, asJSON bool) int {
	if asJSON {
		raw, err := json.Marshal(skillShowInfo{Version: version, Commit: commit, Guide: skillGuide})
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl skill show: %v\n", err)
			return exitUsage
		}
		fmt.Fprintln(out, string(raw))
		return exitOK
	}
	fmt.Fprint(out, skillShowOutput())
	return exitOK
}

var agentNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func resolveSkillTargets(project bool, agent string) ([]string, error) {
	name := agent
	if name == "" {
		name = "anotify"
	}
	if !agentNameRe.MatchString(name) {
		return nil, fmt.Errorf("invalid agent name %q", name)
	}
	base, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if !project {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		base = home
	}
	return []string{
		filepath.Join(base, ".agents", "skills", name, "SKILL.md"),
		filepath.Join(base, ".claude", "skills", name, "SKILL.md"),
	}, nil
}

func skillShell(name string) string {
	return fmt.Sprintf(skillShellBody, name)
}

func emitSkillResult(out, errOut io.Writer, result skillResult, asJSON bool) int {
	if asJSON {
		raw, err := json.Marshal(result)
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl skill: %v\n", err)
			return exitUsage
		}
		fmt.Fprintln(out, string(raw))
		return exitOK
	}
	for _, t := range result.Targets {
		fmt.Fprintf(out, "%s\t%s\n", t.Status, t.Path)
	}
	return exitOK
}

func runSkillStatus(st *cliState, out, errOut io.Writer) int {
	targets, err := resolveSkillTargets(boolFlag(st, "project"), st.flags["agent"])
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl skill status: %v\n", err)
		return exitUsage
	}
	name := st.flags["agent"]
	if name == "" {
		name = "anotify"
	}
	want := skillShell(name)
	result := skillResult{DryRun: boolFlag(st, "dry-run"), Targets: []skillTargetResult{}}
	for _, target := range targets {
		content, err := os.ReadFile(target)
		status := "missing"
		if err == nil {
			if string(content) == want {
				status = "unchanged"
			} else if strings.Contains(string(content), skillShellMarker) {
				status = "stale"
			} else {
				status = "conflict"
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(errOut, "anotifyctl skill status: %v\n", err)
			return exitCommandFailed
		}
		result.Targets = append(result.Targets, skillTargetResult{Path: target, Status: status})
	}
	return emitSkillResult(out, errOut, result, boolFlag(st, "json"))
}

func runSkillSetup(st *cliState, out, errOut io.Writer) int {
	targets, err := resolveSkillTargets(boolFlag(st, "project"), st.flags["agent"])
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl skill setup: %v\n", err)
		return exitUsage
	}
	name := st.flags["agent"]
	if name == "" {
		name = "anotify"
	}
	want := skillShell(name)
	dryRun := boolFlag(st, "dry-run")
	force := boolFlag(st, "force")
	result := skillResult{DryRun: dryRun, Targets: []skillTargetResult{}}
	conflict := false
	for _, target := range targets {
		content, err := os.ReadFile(target)
		status := "created"
		if err == nil {
			switch {
			case string(content) == want:
				status = "unchanged"
			case strings.Contains(string(content), skillShellMarker):
				status = "updated"
			case force:
				status = "updated"
			default:
				status = "conflict"
				conflict = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(errOut, "anotifyctl skill setup: %v\n", err)
			return exitCommandFailed
		}
		if dryRun && status != "conflict" && status != "unchanged" {
			status = "skipped"
		}
		if !dryRun && (status == "created" || status == "updated") {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				fmt.Fprintf(errOut, "anotifyctl skill setup: %v\n", err)
				return exitCommandFailed
			}
			if err := os.WriteFile(target, []byte(want), 0o644); err != nil {
				fmt.Fprintf(errOut, "anotifyctl skill setup: %v\n", err)
				return exitCommandFailed
			}
		}
		result.Targets = append(result.Targets, skillTargetResult{Path: target, Status: status})
	}
	rc := emitSkillResult(out, errOut, result, boolFlag(st, "json"))
	if rc != exitOK {
		return rc
	}
	if conflict {
		return exitNotFound
	}
	return exitOK
}

func runUnimplemented(st *cliState, out, errOut io.Writer) int {
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return emitError(out, errOut, st, newCLIError(exitCommandFailed, "not_implemented", "anotifyctl %s is not available in this build", strings.Join(st.pathNames, " ")))
}

func checkRuntimeCompatibility(cctx *clientContext) *cliError {
	meta, err := fetchServerMeta(cctx.Server)
	if err != nil {
		switch {
		case errors.Is(err, errInvalidServerURL):
			return contextError("usage", "%v", err)
		case errors.Is(err, errServerUnreachable):
			return newCLIError(exitUnreachable, "server_unreachable", "%v", err)
		default:
			return newCLIError(exitCommandFailed, "server_incompatible", "%v", err)
		}
	}
	if err := compareServerMeta(meta); err != nil {
		raw, merr := json.Marshal(incompatibleDetails(meta))
		if merr != nil {
			return newCLIError(exitCommandFailed, "server_incompatible", "%v", err)
		}
		return &cliError{Exit: exitCommandFailed, Reason: "server_incompatible", Message: err.Error(), Details: raw}
	}
	return nil
}

func resolveRuntimeContext(st *cliState) (string, string) {
	server := st.flags["server"]
	if server == "" {
		server = os.Getenv("ANOTIFY_SERVER")
	}
	if server == "" {
		server = normalizeLocalSocketServer(os.Getenv("ANOTIFY_LOCAL_SOCKET"))
	}
	if server == "" {
		server = os.Getenv("ANOTIFY_CLI_URL")
	}
	credentialFile := st.flags["credential-file"]
	if credentialFile == "" {
		credentialFile = os.Getenv("ANOTIFY_CLI_CREDENTIAL_FILE")
	}
	return server, credentialFile
}

func normalizeLocalSocketServer(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "-" {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") {
		return "unix://" + trimmed
	}
	return trimmed
}

var (
	errServerUnreachable = errors.New("server unreachable")
	errInvalidServerURL  = errors.New("invalid server URL")
)

func metaEndpoint(server string) (string, *http.Transport, error) {
	if strings.HasPrefix(server, "unix://") {
		socket := strings.TrimPrefix(server, "unix://")
		if !strings.HasPrefix(socket, "/") {
			return "", nil, fmt.Errorf("%w: invalid unix socket address %q", errInvalidServerURL, server)
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		}
		return "http://anotify/v1/meta", tr, nil
	}
	trimmed := strings.TrimRight(server, "/")
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		return "", nil, fmt.Errorf("%w: unsupported server URL %q", errInvalidServerURL, server)
	}
	return trimmed + "/v1/meta", nil, nil
}

func fetchServerMeta(server string) (serverMeta, error) {
	var meta serverMeta
	endpoint, transport, err := metaEndpoint(server)
	if err != nil {
		return meta, err
	}
	client := &http.Client{Timeout: serverCheckTimeout}
	if transport != nil {
		defer transport.CloseIdleConnections()
		client.Transport = transport
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return meta, fmt.Errorf("%w: %q: %v", errInvalidServerURL, server, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return meta, fmt.Errorf("%w: %v", errServerUnreachable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return meta, fmt.Errorf("server /v1/meta returned HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return meta, fmt.Errorf("%w: server /v1/meta returned HTTP %d", errServerUnreachable, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return meta, fmt.Errorf("server /v1/meta read failed: %w", err)
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return meta, fmt.Errorf("server /v1/meta returned invalid JSON: %w", err)
	}
	return meta, nil
}

func parseReleaseMajor(v string) (int, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(v), "v")
	dot := strings.IndexByte(s, '.')
	if dot <= 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[:dot])
	if err != nil {
		return 0, false
	}
	return n, true
}

func compareServerMeta(meta serverMeta) error {
	if strings.TrimSpace(meta.Service) != "anotify" {
		return fmt.Errorf("server service %q is not anotify", meta.Service)
	}
	if strings.TrimSpace(meta.Version) == "" {
		return fmt.Errorf("server /v1/meta did not report version")
	}
	if strings.TrimSpace(meta.APIRevision) == "" {
		return fmt.Errorf("server /v1/meta did not report apiRevision")
	}
	if meta.APIRevision != expectedAPIRevision {
		return fmt.Errorf("server API revision %s is incompatible with anotifyctl API revision %s", meta.APIRevision, expectedAPIRevision)
	}
	cliMajor, cliOK := parseReleaseMajor(version)
	serverMajor, serverOK := parseReleaseMajor(meta.Version)
	if cliOK && serverOK && cliMajor != serverMajor {
		return fmt.Errorf("server version %s is incompatible with anotifyctl version %s (major mismatch)", meta.Version, version)
	}
	return nil
}

func incompatibleDetails(meta serverMeta) map[string]any {
	return map[string]any{
		"cliVersion":        version,
		"cliCommit":         commit,
		"cliApiRevision":    expectedAPIRevision,
		"serverService":     meta.Service,
		"serverVersion":     meta.Version,
		"serverCommit":      meta.Commit,
		"serverApiRevision": meta.APIRevision,
	}
}

func emitCommandError(out, errOut io.Writer, asJSON bool, prefix string, code int, reason, message string, details map[string]any) int {
	if asJSON {
		payload := map[string]any{"reason": reason, "message": message}
		if details != nil {
			payload["details"] = details
		}
		if raw, err := json.Marshal(payload); err == nil {
			fmt.Fprintln(out, string(raw))
		}
	}
	fmt.Fprintf(errOut, "%s: %s\n", prefix, message)
	return code
}

func runVersionCheck(st *cliState, out, errOut io.Writer) int {
	asJSON := boolFlag(st, "json")
	server, _ := resolveRuntimeContext(st)
	if server == "" {
		return emitCommandError(out, errOut, asJSON, "anotifyctl version --check", exitUsage, "usage", "server context is required (--server, ANOTIFY_SERVER, ANOTIFY_LOCAL_SOCKET or ANOTIFY_CLI_URL)", nil)
	}
	meta, err := fetchServerMeta(server)
	if err != nil {
		switch {
		case errors.Is(err, errServerUnreachable):
			return emitCommandError(out, errOut, asJSON, "anotifyctl version --check", exitUnreachable, "server_unreachable", err.Error(), nil)
		case errors.Is(err, errInvalidServerURL):
			return emitCommandError(out, errOut, asJSON, "anotifyctl version --check", exitUsage, "usage", err.Error(), nil)
		default:
			return emitCommandError(out, errOut, asJSON, "anotifyctl version --check", exitCommandFailed, "server_incompatible", err.Error(), nil)
		}
	}
	if err := compareServerMeta(meta); err != nil {
		return emitCommandError(out, errOut, asJSON, "anotifyctl version --check", exitCommandFailed, "server_incompatible", err.Error(), incompatibleDetails(meta))
	}
	info := versionCheckInfo{
		Version:     version,
		Commit:      commit,
		APIRevision: expectedAPIRevision,
		Server: &serverCompatibility{
			Service:     meta.Service,
			Version:     meta.Version,
			Commit:      meta.Commit,
			APIRevision: meta.APIRevision,
			Compatible:  true,
		},
	}
	if asJSON {
		raw, err := json.Marshal(info)
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl version --check: %v\n", err)
			return exitUsage
		}
		fmt.Fprintln(out, string(raw))
		return exitOK
	}
	fmt.Fprintf(out, "version: %s\ncommit: %s\napiRevision: %s\nserver: %s %s (%s)\ncompatible: true\n", version, commit, expectedAPIRevision, meta.Service, meta.Version, meta.Commit)
	return exitOK
}

func run(args []string, out, errOut io.Writer) int {
	st, err := parseArgs(args)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl: %v\n", err)
		return exitUsage
	}
	if st.help {
		if len(st.pathNames) == 0 {
			fmt.Fprint(out, rootHelp())
			return exitOK
		}
		fmt.Fprint(out, commandHelp(st.pathNames, st.node))
		return exitOK
	}
	if st.showVer {
		return printVersion(out, errOut, false)
	}
	if len(st.pathNames) == 0 {
		fmt.Fprint(errOut, rootHelp())
		return exitUsage
	}
	key := strings.Join(st.pathNames, " ")
	switch key {
	case "version":
		if boolFlag(st, "check") {
			return runVersionCheck(st, out, errOut)
		}
		return printVersion(out, errOut, boolFlag(st, "json"))
	case "api list":
		return runAPIList(st, out, errOut)
	case "api describe":
		return runAPIDescribe(st, out, errOut)
	case "api call":
		return runAPICall(st, os.Stdin, out, errOut)
	case "skill show":
		return runSkillShow(out, errOut, boolFlag(st, "json"))
	case "skill setup":
		return runSkillSetup(st, out, errOut)
	case "skill status":
		return runSkillStatus(st, out, errOut)
	case "whoami":
		return runWhoami(st, out, errOut)
	case "context":
		return runContext(st, out, errOut)
	case "get":
		return runGet(st, out, errOut)
	case "status":
		return runStatus(st, out, errOut)
	case "tasks ls":
		return runTasksLS(st, out, errOut)
	case "tasks get":
		return runTasksGet(st, out, errOut)
	case "trace":
		return runTrace(st, out, errOut)
	case "outcome":
		return runOutcome(st, out, errOut)
	case "logs":
		return runLogs(st, out, errOut)
	case "events ls":
		return runEventsLS(st, out, errOut)
	case "artifacts":
		return runArtifacts(st, out, errOut)
	default:
		if handled, code := runWriteCommand(st, out, errOut); handled {
			return code
		}
		if handled, code := runWaitCommand(st, out, errOut); handled {
			return code
		}
		return runUnimplemented(st, out, errOut)
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
