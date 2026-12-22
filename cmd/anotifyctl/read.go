package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
)

var taskPhases = []string{"pending", "running", "succeeded", "failed", "cancelled", "abandoned"}

var waitingReasonOrder = []string{
	"waiting_for_slot",
	"retry_backoff",
	"waiting_for_config",
	"not_deployed",
	"no_eligible_node",
	"waiting_for_predecessor",
}

var stuckWaitingReasons = map[string]bool{
	"waiting_for_config": true,
	"not_deployed":       true,
	"no_eligible_node":   true,
}

func validTaskPhase(phase string) bool {
	for _, p := range taskPhases {
		if p == phase {
			return true
		}
	}
	return false
}

func localScopes() []string {
	return []string{scopeConsoleRead, scopeConsoleWrite, scopeAdmin}
}

func nodeSAScopes() []string {
	return []string{scopeConsoleRead, scopeConsoleWrite}
}

type whoamiInfo struct {
	Server           string   `json:"server"`
	CredentialSource string   `json:"credentialSource"`
	CredentialFile   string   `json:"credentialFile,omitempty"`
	PrincipalKind    string   `json:"principalKind"`
	User             string   `json:"user,omitempty"`
	Node             string   `json:"node,omitempty"`
	Account          string   `json:"account,omitempty"`
	Scopes           []string `json:"scopes"`
	AvailableScopes  []string `json:"availableScopes"`
	Namespaces       []string `json:"namespaces"`
}

func listNamespaceNames(ctx context.Context, client *apiClient) ([]string, *cliError) {
	raw, cerr := client.doJSON(ctx, http.MethodGet, "/v1/namespaces", nil)
	if cerr != nil {
		return nil, cerr
	}
	var doc struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, newCLIError(exitCommandFailed, "invalid_response", "decode namespace list: %v", err)
	}
	names := make([]string, 0, len(doc.Items))
	for _, item := range doc.Items {
		if item.Metadata.Name != "" {
			names = append(names, item.Metadata.Name)
		}
	}
	return names, nil
}

func printWhoami(out io.Writer, info whoamiInfo) {
	fmt.Fprintf(out, "server: %s\n", info.Server)
	fmt.Fprintf(out, "credentialSource: %s\n", info.CredentialSource)
	if info.CredentialFile != "" {
		fmt.Fprintf(out, "credentialFile: %s\n", info.CredentialFile)
	}
	fmt.Fprintf(out, "principalKind: %s\n", info.PrincipalKind)
	if info.User != "" {
		fmt.Fprintf(out, "user: %s\n", info.User)
	}
	if info.Node != "" {
		fmt.Fprintf(out, "node: %s\n", info.Node)
	}
	if info.Account != "" {
		fmt.Fprintf(out, "account: %s\n", info.Account)
	}
	fmt.Fprintf(out, "scopes: %s\n", joinList(info.Scopes))
	fmt.Fprintf(out, "availableScopes: %s\n", joinList(info.AvailableScopes))
	fmt.Fprintf(out, "namespaces: %s\n", joinList(info.Namespaces))
}

func runWhoami(st *cliState, out, errOut io.Writer) int {
	if cerr := rejectArgs(st, 0); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	ctx := context.Background()
	info := whoamiInfo{
		Server:           cctx.Server,
		CredentialSource: cctx.CredentialSource,
		CredentialFile:   cctx.CredentialFile,
		Scopes:           []string{},
		AvailableScopes:  []string{},
		Namespaces:       []string{},
	}
	switch cctx.CredentialSource {
	case credentialSourceLocal:
		raw, cerr := client.doJSON(ctx, http.MethodGet, "/v1/auth/me", nil)
		if cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		var me struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		}
		if err := json.Unmarshal(raw, &me); err != nil {
			return emitError(out, errOut, st, newCLIError(exitCommandFailed, "invalid_response", "decode /v1/auth/me: %v", err))
		}
		info.PrincipalKind = principalKindLocal
		info.User = me.Username
		if info.User == "" {
			info.User = me.ID
		}
		info.Scopes = localScopes()
		info.AvailableScopes = localScopes()
		namespaces, cerr := listNamespaceNames(ctx, client)
		if cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		info.Namespaces = namespaces
	case credentialSourceNodeSA:
		info.PrincipalKind = principalKindNodeSA
		info.Node = cctx.NodeName
		info.Account = cctx.AccountName
		raw, cerr := client.doJSON(ctx, http.MethodGet, "/v1/nodes/"+url.PathEscape(cctx.NodeName)+"/cli-access", nil)
		if cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		var access struct {
			Spec struct {
				Scopes     []string `json:"scopes"`
				Namespaces []string `json:"namespaces"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(raw, &access); err != nil {
			return emitError(out, errOut, st, newCLIError(exitCommandFailed, "invalid_response", "decode node cli-access: %v", err))
		}
		info.Scopes = nonNilStrings(access.Spec.Scopes)
		info.Namespaces = nonNilStrings(access.Spec.Namespaces)
		info.AvailableScopes = nodeSAScopes()
	}
	if boolFlag(st, "json") {
		if cerr := writeJSONValue(out, info); cerr != nil {
			return emitCLIError(out, errOut, true, cerr)
		}
		return exitOK
	}
	printWhoami(out, info)
	return exitOK
}

type contextInfo struct {
	Server           string `json:"server"`
	ServerKind       string `json:"serverKind"`
	CredentialSource string `json:"credentialSource"`
	CredentialFile   string `json:"credentialFile,omitempty"`
	PrincipalKind    string `json:"principalKind"`
	Node             string `json:"node,omitempty"`
	Account          string `json:"account,omitempty"`
	Namespace        string `json:"namespace,omitempty"`
	NamespaceSource  string `json:"namespaceSource,omitempty"`
}

func runContext(st *cliState, out, errOut io.Writer) int {
	if cerr := rejectArgs(st, 0); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	info := contextInfo{
		Server:           cctx.Server,
		ServerKind:       cctx.ServerKind,
		CredentialSource: cctx.CredentialSource,
		CredentialFile:   cctx.CredentialFile,
		Namespace:        cctx.Namespace,
		NamespaceSource:  cctx.NamespaceSource,
	}
	if cctx.CredentialSource == credentialSourceLocal {
		info.PrincipalKind = principalKindLocal
	} else {
		info.PrincipalKind = principalKindNodeSA
		info.Node = cctx.NodeName
		info.Account = cctx.AccountName
	}
	if boolFlag(st, "json") {
		if cerr := writeJSONValue(out, info); cerr != nil {
			return emitCLIError(out, errOut, true, cerr)
		}
		return exitOK
	}
	fmt.Fprintf(out, "server: %s\n", info.Server)
	fmt.Fprintf(out, "serverKind: %s\n", info.ServerKind)
	fmt.Fprintf(out, "credentialSource: %s\n", info.CredentialSource)
	if info.CredentialFile != "" {
		fmt.Fprintf(out, "credentialFile: %s\n", info.CredentialFile)
	}
	fmt.Fprintf(out, "principalKind: %s\n", info.PrincipalKind)
	if info.Node != "" {
		fmt.Fprintf(out, "node: %s\n", info.Node)
	}
	if info.Account != "" {
		fmt.Fprintf(out, "account: %s\n", info.Account)
	}
	if info.Namespace != "" {
		fmt.Fprintf(out, "namespace: %s\n", info.Namespace)
		fmt.Fprintf(out, "namespaceSource: %s\n", info.NamespaceSource)
	} else {
		fmt.Fprintln(out, "namespace: -")
	}
	return exitOK
}

type resourceKind struct {
	Name       string
	Namespaced bool
	DetailPath func(ns, name string) string
	ListPath   func(ns string) string
	YAMLPath   func(ns, name string) string
}

func resourcePath(parts ...string) string {
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return "/" + strings.Join(parts, "/")
}

func resourceKinds() map[string]resourceKind {
	namespacedDetail := func(collection string) func(ns, name string) string {
		return func(ns, name string) string {
			return resourcePath("v1", "namespaces", ns, collection, name)
		}
	}
	namespacedList := func(collection string) func(ns string) string {
		return func(ns string) string {
			return resourcePath("v1", "namespaces", ns, collection)
		}
	}
	namespacedYAML := func(collection string) func(ns, name string) string {
		return func(ns, name string) string {
			return resourcePath("v1", "namespaces", ns, collection, name, "yaml")
		}
	}
	clusterDetail := func(collection string) func(ns, name string) string {
		return func(_, name string) string {
			return resourcePath("v1", collection, name)
		}
	}
	clusterList := func(collection string) func(ns string) string {
		return func(string) string {
			return resourcePath("v1", collection)
		}
	}
	clusterYAML := func(collection string) func(ns, name string) string {
		return func(_, name string) string {
			return resourcePath("v1", collection, name, "yaml")
		}
	}
	return map[string]resourceKind{
		"namespace":    {Name: "namespace", DetailPath: clusterDetail("namespaces"), ListPath: clusterList("namespaces"), YAMLPath: clusterYAML("namespaces")},
		"namespaces":   {Name: "namespace", DetailPath: clusterDetail("namespaces"), ListPath: clusterList("namespaces"), YAMLPath: clusterYAML("namespaces")},
		"node":         {Name: "node", DetailPath: clusterDetail("nodes"), ListPath: clusterList("nodes"), YAMLPath: clusterYAML("nodes")},
		"nodes":        {Name: "node", DetailPath: clusterDetail("nodes"), ListPath: clusterList("nodes"), YAMLPath: clusterYAML("nodes")},
		"capability":   {Name: "capability", Namespaced: true, DetailPath: namespacedDetail("capabilities"), ListPath: namespacedList("capabilities"), YAMLPath: namespacedYAML("capabilities")},
		"capabilities": {Name: "capability", Namespaced: true, DetailPath: namespacedDetail("capabilities"), ListPath: namespacedList("capabilities"), YAMLPath: namespacedYAML("capabilities")},
		"source":       {Name: "source", Namespaced: true, DetailPath: namespacedDetail("sources"), ListPath: namespacedList("sources"), YAMLPath: namespacedYAML("sources")},
		"sources":      {Name: "source", Namespaced: true, DetailPath: namespacedDetail("sources"), ListPath: namespacedList("sources"), YAMLPath: namespacedYAML("sources")},
		"playbook":     {Name: "playbook", Namespaced: true, DetailPath: namespacedDetail("playbooks"), ListPath: namespacedList("playbooks")},
		"playbooks":    {Name: "playbook", Namespaced: true, DetailPath: namespacedDetail("playbooks"), ListPath: namespacedList("playbooks")},
		"secret":       {Name: "secret", Namespaced: true, DetailPath: namespacedDetail("secrets"), ListPath: namespacedList("secrets")},
		"secrets":      {Name: "secret", Namespaced: true, DetailPath: namespacedDetail("secrets"), ListPath: namespacedList("secrets")},
		"task":         {Name: "task", Namespaced: true, DetailPath: namespacedDetail("tasks"), ListPath: namespacedList("tasks")},
		"tasks":        {Name: "task", Namespaced: true, DetailPath: namespacedDetail("tasks"), ListPath: namespacedList("tasks")},
		"trace":        {Name: "trace", Namespaced: true, DetailPath: namespacedDetail("traces")},
		"traces":       {Name: "trace", Namespaced: true, DetailPath: namespacedDetail("traces")},
		"event":        {Name: "event", Namespaced: true, ListPath: namespacedList("events")},
		"events":       {Name: "event", Namespaced: true, ListPath: namespacedList("events")},
	}
}

func parseResourceTarget(raw string) (string, string, *cliError) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", contextError("usage", "target is required: <kind> or <kind>/<name>")
	}
	kindPart, name, hasName := strings.Cut(raw, "/")
	spec, ok := resourceKinds()[kindPart]
	if !ok {
		return "", "", contextError("usage", "unknown resource kind %q", kindPart)
	}
	if !hasName {
		return spec.Name, "", nil
	}
	name = strings.TrimSpace(name)
	if name == "" || strings.Contains(name, "/") {
		return "", "", contextError("usage", "invalid resource target %q: expected <kind>/<name>", raw)
	}
	return spec.Name, name, nil
}

func resourceSpec(canonical string) resourceKind {
	for _, spec := range resourceKinds() {
		if spec.Name == canonical {
			return spec
		}
	}
	return resourceKind{}
}

func runGet(st *cliState, out, errOut io.Writer) int {
	if len(st.args) != 1 {
		return emitError(out, errOut, st, contextError("usage", "get expects exactly one target: <kind> or <kind>/<name>"))
	}
	kind, name, cerr := parseResourceTarget(st.args[0])
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	format, cerr := resolveOutputFormat(st, "yaml")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	spec := resourceSpec(kind)
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns := cctx.Namespace
	if spec.Namespaced {
		ns, cerr = requireNamespace(cctx)
		if cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	ctx := context.Background()
	if name == "" {
		if spec.ListPath == nil {
			return emitError(out, errOut, st, contextError("usage", "listing %s is not supported; use get %s/<id>", kind, kind))
		}
		raw, cerr := client.doJSON(ctx, http.MethodGet, spec.ListPath(ns), nil)
		if cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		if cerr := emitJSONOrYAML(out, format, raw); cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		return exitOK
	}
	if spec.DetailPath == nil {
		return emitError(out, errOut, st, contextError("usage", "get %s/<id> is not supported by the server read surface; use events ls --namespace <ns> or trace <trc_id>", kind))
	}
	if format == "yaml" && spec.YAMLPath != nil {
		raw, cerr := client.doJSON(ctx, http.MethodGet, spec.YAMLPath(ns, name), nil)
		if cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		var doc struct {
			YAML string `json:"yaml"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return emitError(out, errOut, st, newCLIError(exitCommandFailed, "invalid_response", "decode yaml document: %v", err))
		}
		if strings.TrimSpace(doc.YAML) == "" {
			return emitError(out, errOut, st, newCLIError(exitCommandFailed, "invalid_response", "server returned an empty yaml document"))
		}
		text := doc.YAML
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		fmt.Fprint(out, text)
		return exitOK
	}
	raw, cerr := client.doJSON(ctx, http.MethodGet, spec.DetailPath(ns, name), nil)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := emitJSONOrYAML(out, format, raw); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return exitOK
}

type taskItemDoc struct {
	Metadata struct {
		Name              string `json:"name"`
		Namespace         string `json:"namespace"`
		CreationTimestamp string `json:"creationTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Capability *struct {
			Name string `json:"name"`
		} `json:"capability"`
	} `json:"spec"`
	Status struct {
		Phase         string  `json:"phase"`
		WaitingReason *string `json:"waitingReason"`
		NodeName      *string `json:"nodeName"`
		Result        struct {
			Summary   string `json:"summary"`
			Artifacts []struct {
				Path   string `json:"path"`
				SHA256 string `json:"sha256"`
			} `json:"artifacts"`
		} `json:"result"`
	} `json:"status"`
}

type taskListDoc struct {
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []taskItemDoc `json:"items"`
}

type statusCounts struct {
	Failed  int `json:"failed"`
	Stuck   int `json:"stuck"`
	Waiting int `json:"waiting"`
}

type attentionItem struct {
	Category      string `json:"category"`
	TaskID        string `json:"taskId"`
	Phase         string `json:"phase"`
	WaitingReason string `json:"waitingReason"`
	Capability    string `json:"capability,omitempty"`
	NodeName      string `json:"nodeName,omitempty"`
	NextStep      string `json:"nextStep"`
}

type statusSummary struct {
	Namespace      string          `json:"namespace"`
	Counts         statusCounts    `json:"counts"`
	WaitingReasons map[string]int  `json:"waitingReasons"`
	Attention      []attentionItem `json:"attention"`
	Truncated      bool            `json:"truncated,omitempty"`
}

func nextStepFor(ns, taskID, category, reason, capability string) string {
	if category == "failed" {
		return "inspect logs: anotifyctl logs " + taskID + " -n " + ns + "; rerun: anotifyctl tasks rerun " + taskID + " -n " + ns
	}
	if category == "stuck" {
		switch reason {
		case "not_deployed":
			target := capability
			if target == "" {
				target = "<capability>"
			}
			return "deploy the capability: anotifyctl capabilities deploy --namespace " + ns + " --capability " + target + " --yes"
		case "no_eligible_node":
			return "check node availability and drain state: anotifyctl get nodes"
		case "waiting_for_config":
			return "apply the node config revision and wait for reconciliation: anotifyctl get nodes"
		}
		return "inspect the task: anotifyctl tasks get " + taskID + " -n " + ns
	}
	switch reason {
	case "waiting_for_slot":
		return "waiting for a node slot or capability concurrency budget; poll: anotifyctl tasks get " + taskID + " -n " + ns
	case "retry_backoff":
		return "previous attempt failed and is backing off before retry; poll: anotifyctl tasks get " + taskID + " -n " + ns
	case "waiting_for_predecessor":
		return "waiting for the previous trace on the same concurrency key to finish; poll: anotifyctl tasks get " + taskID + " -n " + ns
	}
	return "poll: anotifyctl tasks get " + taskID + " -n " + ns
}

func buildStatusSummary(ns string, doc taskListDoc) statusSummary {
	summary := statusSummary{
		Namespace:      ns,
		WaitingReasons: map[string]int{},
		Attention:      []attentionItem{},
		Truncated:      doc.Metadata.Continue != "",
	}
	for _, reason := range waitingReasonOrder {
		summary.WaitingReasons[reason] = 0
	}
	for _, item := range doc.Items {
		phase := item.Status.Phase
		reason := ""
		if item.Status.WaitingReason != nil {
			reason = *item.Status.WaitingReason
		}
		node := ""
		if item.Status.NodeName != nil {
			node = *item.Status.NodeName
		}
		capability := ""
		if item.Spec.Capability != nil {
			capability = item.Spec.Capability.Name
		}
		switch phase {
		case "failed":
			summary.Counts.Failed++
			summary.Attention = append(summary.Attention, attentionItem{
				Category:      "failed",
				TaskID:        item.Metadata.Name,
				Phase:         phase,
				WaitingReason: reason,
				Capability:    capability,
				NodeName:      node,
				NextStep:      nextStepFor(ns, item.Metadata.Name, "failed", reason, capability),
			})
		case "pending":
			if _, ok := summary.WaitingReasons[reason]; ok {
				summary.WaitingReasons[reason]++
			}
			category := "waiting"
			if stuckWaitingReasons[reason] {
				category = "stuck"
				summary.Counts.Stuck++
			} else {
				summary.Counts.Waiting++
			}
			summary.Attention = append(summary.Attention, attentionItem{
				Category:      category,
				TaskID:        item.Metadata.Name,
				Phase:         phase,
				WaitingReason: reason,
				Capability:    capability,
				NodeName:      node,
				NextStep:      nextStepFor(ns, item.Metadata.Name, category, reason, capability),
			})
		}
	}
	return summary
}

func printStatusSummary(out io.Writer, summary statusSummary) {
	fmt.Fprintf(out, "namespace: %s\n", summary.Namespace)
	fmt.Fprintf(out, "failed: %d  stuck: %d  waiting: %d\n", summary.Counts.Failed, summary.Counts.Stuck, summary.Counts.Waiting)
	for _, reason := range waitingReasonOrder {
		if summary.WaitingReasons[reason] > 0 {
			fmt.Fprintf(out, "waitingReason %s: %d\n", reason, summary.WaitingReasons[reason])
		}
	}
	if summary.Truncated {
		fmt.Fprintln(out, "truncated: true")
	}
	if len(summary.Attention) == 0 {
		fmt.Fprintln(out, "no tasks need attention")
		return
	}
	for _, item := range summary.Attention {
		fmt.Fprintf(out, "[%s] %s phase=%s waitingReason=%s next=%s\n", item.Category, item.TaskID, item.Phase, item.WaitingReason, item.NextStep)
	}
}

func runStatus(st *cliState, out, errOut io.Writer) int {
	if cerr := rejectArgs(st, 0); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	format, cerr := resolveOutputFormat(st, "")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns, cerr := requireNamespace(cctx)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	raw, cerr := client.doJSON(context.Background(), http.MethodGet, resourcePath("v1", "namespaces", ns, "tasks"), url.Values{"limit": {"200"}})
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	var doc taskListDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return emitError(out, errOut, st, newCLIError(exitCommandFailed, "invalid_response", "decode task list: %v", err))
	}
	summary := buildStatusSummary(ns, doc)
	if format == "" {
		printStatusSummary(out, summary)
		return exitOK
	}
	if format == "yaml" {
		encoded, merr := json.Marshal(summary)
		if merr != nil {
			return emitError(out, errOut, st, newCLIError(exitCommandFailed, "encode_failed", "encode status summary: %v", merr))
		}
		if cerr := writeYAMLValue(out, encoded); cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		return exitOK
	}
	if cerr := writeJSONValue(out, summary); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return exitOK
}

func printTaskList(out io.Writer, raw json.RawMessage) *cliError {
	var doc taskListDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return newCLIError(exitCommandFailed, "invalid_response", "decode task list: %v", err)
	}
	if len(doc.Items) == 0 {
		fmt.Fprintln(out, "no tasks")
		return nil
	}
	for _, item := range doc.Items {
		waiting := "-"
		if item.Status.WaitingReason != nil && *item.Status.WaitingReason != "" {
			waiting = *item.Status.WaitingReason
		}
		node := "-"
		if item.Status.NodeName != nil && *item.Status.NodeName != "" {
			node = *item.Status.NodeName
		}
		capability := "-"
		if item.Spec.Capability != nil && item.Spec.Capability.Name != "" {
			capability = item.Spec.Capability.Name
		}
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n", item.Metadata.Name, item.Status.Phase, capability, waiting, node)
	}
	return nil
}

func parseTaskFilter(st *cliState, query url.Values) *cliError {
	if v, ok := st.flags["phase"]; ok {
		phase := strings.TrimSpace(v)
		if !validTaskPhase(phase) {
			return contextError("usage", "invalid --phase %q: must be one of %s", v, strings.Join(taskPhases, ", "))
		}
		query.Set("status", phase)
	}
	if v, ok := st.flags["limit"]; ok {
		limit, err := parseLimit(v)
		if err != nil {
			return contextError("usage", "invalid --limit %q: %v", v, err)
		}
		query.Set("limit", strconv.Itoa(limit))
	}
	return nil
}

func runTasksLS(st *cliState, out, errOut io.Writer) int {
	if cerr := rejectArgs(st, 0); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	format, cerr := resolveOutputFormat(st, "")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	query := url.Values{}
	if cerr := parseTaskFilter(st, query); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns, cerr := requireNamespace(cctx)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	raw, cerr := client.doJSON(context.Background(), http.MethodGet, resourcePath("v1", "namespaces", ns, "tasks"), query)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if format == "" {
		if cerr := printTaskList(out, raw); cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		return exitOK
	}
	if cerr := emitJSONOrYAML(out, format, raw); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return exitOK
}

func runTasksGet(st *cliState, out, errOut io.Writer) int {
	if len(st.args) != 1 {
		return emitError(out, errOut, st, contextError("usage", "tasks get expects exactly one task ID"))
	}
	taskID := strings.TrimSpace(st.args[0])
	if !strings.HasPrefix(taskID, "tsk_") || len(taskID) <= len("tsk_") {
		return emitError(out, errOut, st, contextError("usage", "task ID %q must be a full tsk_ ID", st.args[0]))
	}
	format, cerr := resolveOutputFormat(st, "yaml")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns, cerr := requireNamespace(cctx)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	raw, cerr := client.doJSON(context.Background(), http.MethodGet, resourcePath("v1", "namespaces", ns, "tasks", taskID), nil)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := emitJSONOrYAML(out, format, raw); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return exitOK
}

func runTrace(st *cliState, out, errOut io.Writer) int {
	if len(st.args) != 1 {
		return emitError(out, errOut, st, contextError("usage", "trace expects exactly one trace ID"))
	}
	traceID := strings.TrimSpace(st.args[0])
	if !strings.HasPrefix(traceID, "trc_") || len(traceID) <= len("trc_") {
		return emitError(out, errOut, st, contextError("usage", "trace ID %q must be a full trc_ ID", st.args[0]))
	}
	format, cerr := resolveOutputFormat(st, "yaml")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns, cerr := requireNamespace(cctx)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	raw, cerr := client.doJSON(context.Background(), http.MethodGet, resourcePath("v1", "namespaces", ns, "traces", traceID), nil)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := emitJSONOrYAML(out, format, raw); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return exitOK
}

func runOutcome(st *cliState, out, errOut io.Writer) int {
	if len(st.args) != 1 {
		return emitError(out, errOut, st, contextError("usage", "outcome expects exactly one task or trace ID"))
	}
	id := strings.TrimSpace(st.args[0])
	var collection string
	switch {
	case strings.HasPrefix(id, "tsk_") && len(id) > len("tsk_"):
		collection = "tasks"
	case strings.HasPrefix(id, "trc_") && len(id) > len("trc_"):
		collection = "traces"
	default:
		return emitError(out, errOut, st, contextError("usage", "outcome expects a full task (tsk_) or trace (trc_) ID, got %q", st.args[0]))
	}
	format, cerr := resolveOutputFormat(st, "yaml")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns, cerr := requireNamespace(cctx)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	raw, cerr := client.doJSON(context.Background(), http.MethodGet, resourcePath("v1", "namespaces", ns, collection, id, "outcome"), nil)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := emitJSONOrYAML(out, format, raw); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return exitOK
}

type artifactRef struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type artifactsDoc struct {
	Namespace string        `json:"namespace"`
	TaskID    string        `json:"taskId"`
	Artifacts []artifactRef `json:"artifacts"`
}

func runArtifacts(st *cliState, out, errOut io.Writer) int {
	if cerr := rejectArgs(st, 0); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	format, cerr := resolveOutputFormat(st, "yaml")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	taskID := strings.TrimSpace(st.flags["task"])
	if !strings.HasPrefix(taskID, "tsk_") || len(taskID) <= len("tsk_") {
		return emitError(out, errOut, st, contextError("usage", "--task must be a full tsk_ ID"))
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns, cerr := requireNamespace(cctx)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	raw, cerr := client.doJSON(context.Background(), http.MethodGet, resourcePath("v1", "namespaces", ns, "tasks", taskID), nil)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	var task struct {
		Status struct {
			Result struct {
				Artifacts []artifactRef `json:"artifacts"`
			} `json:"result"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &task); err != nil {
		return emitError(out, errOut, st, newCLIError(exitCommandFailed, "invalid_response", "decode task: %v", err))
	}
	doc := artifactsDoc{Namespace: ns, TaskID: taskID, Artifacts: task.Status.Result.Artifacts}
	if doc.Artifacts == nil {
		doc.Artifacts = []artifactRef{}
	}
	encoded, merr := json.Marshal(doc)
	if merr != nil {
		return emitError(out, errOut, st, newCLIError(exitCommandFailed, "encode_failed", "encode artifacts: %v", merr))
	}
	if cerr := emitJSONOrYAML(out, format, encoded); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return exitOK
}

func filterEventType(raw json.RawMessage, want string, maxItems int) (json.RawMessage, *cliError) {
	var doc struct {
		APIVersion string            `json:"apiVersion"`
		Kind       string            `json:"kind"`
		Metadata   json.RawMessage   `json:"metadata"`
		Items      []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, newCLIError(exitCommandFailed, "invalid_response", "decode event list: %v", err)
	}
	kept := make([]json.RawMessage, 0, len(doc.Items))
	for _, item := range doc.Items {
		var probe struct {
			Spec struct {
				EventType string `json:"eventType"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(item, &probe); err != nil {
			return nil, newCLIError(exitCommandFailed, "invalid_response", "decode event item: %v", err)
		}
		if probe.Spec.EventType == want {
			kept = append(kept, item)
		}
	}
	if maxItems > 0 && len(kept) > maxItems {
		kept = kept[:maxItems]
	}
	meta := doc.Metadata
	if len(meta) == 0 {
		meta = json.RawMessage(`{}`)
	}
	encoded, err := json.Marshal(struct {
		APIVersion string            `json:"apiVersion"`
		Kind       string            `json:"kind"`
		Metadata   json.RawMessage   `json:"metadata"`
		Items      []json.RawMessage `json:"items"`
	}{APIVersion: doc.APIVersion, Kind: doc.Kind, Metadata: meta, Items: kept})
	if err != nil {
		return nil, newCLIError(exitCommandFailed, "encode_failed", "encode event list: %v", err)
	}
	return encoded, nil
}

func printEventList(out io.Writer, raw json.RawMessage) *cliError {
	var doc struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Spec struct {
				EventType string `json:"eventType"`
				TraceUID  string `json:"traceUID"`
				Origin    string `json:"origin"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return newCLIError(exitCommandFailed, "invalid_response", "decode event list: %v", err)
	}
	if len(doc.Items) == 0 {
		fmt.Fprintln(out, "no events")
		return nil
	}
	for _, item := range doc.Items {
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n", item.Metadata.Name, item.Spec.EventType, item.Spec.TraceUID, item.Spec.Origin, item.Metadata.CreationTimestamp)
	}
	return nil
}

func runEventsLS(st *cliState, out, errOut io.Writer) int {
	if cerr := rejectArgs(st, 0); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	format, cerr := resolveOutputFormat(st, "")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	userLimit := 0
	hasLimit := false
	if v, ok := st.flags["limit"]; ok {
		limit, err := parseLimit(v)
		if err != nil {
			return emitError(out, errOut, st, contextError("usage", "invalid --limit %q: %v", v, err))
		}
		userLimit = limit
		hasLimit = true
	}
	typeFilter := strings.TrimSpace(st.flags["type"])
	query := url.Values{}
	if typeFilter != "" {
		query.Set("limit", "500")
	} else if hasLimit {
		query.Set("limit", strconv.Itoa(userLimit))
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns, cerr := requireNamespace(cctx)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	raw, cerr := client.doJSON(context.Background(), http.MethodGet, resourcePath("v1", "namespaces", ns, "events"), query)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if typeFilter != "" {
		raw, cerr = filterEventType(raw, typeFilter, userLimit)
		if cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
	}
	if format == "" {
		if cerr := printEventList(out, raw); cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		return exitOK
	}
	if cerr := emitJSONOrYAML(out, format, raw); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	return exitOK
}

type logLineDoc struct {
	Sequence int    `json:"sequence"`
	Stream   string `json:"stream"`
	Text     string `json:"text"`
	At       string `json:"at"`
}

type logEventDoc struct {
	TaskID     string       `json:"taskId"`
	Attempt    int          `json:"attempt"`
	Lines      []logLineDoc `json:"lines"`
	Truncated  bool         `json:"truncated"`
	Snapshot   bool         `json:"snapshot"`
	SnapshotAt string       `json:"snapshotAt"`
	Phase      string       `json:"phase"`
	Reason     string       `json:"reason"`
	Message    string       `json:"message"`
}

func writeSSEEventJSON(out io.Writer, name, data string) *cliError {
	if !json.Valid([]byte(data)) {
		return newCLIError(exitCommandFailed, "invalid_response", "invalid SSE data frame for event %q", name)
	}
	raw, err := json.Marshal(struct {
		Event string          `json:"event"`
		Data  json.RawMessage `json:"data"`
	}{Event: name, Data: json.RawMessage(data)})
	if err != nil {
		return newCLIError(exitCommandFailed, "encode_failed", "encode SSE frame: %v", err)
	}
	fmt.Fprintln(out, string(raw))
	return nil
}

func exitForLogStreamReason(reason string) int {
	if reason == "no_local_archive" {
		return exitNotFound
	}
	return exitCommandFailed
}

func readLogStream(ctx context.Context, resp *http.Response, out, errOut io.Writer, jsonMode bool) int {
	reader := bufio.NewReader(resp.Body)
	eventName := ""
	var dataLines []string
	dispatch := func() (bool, int) {
		if eventName == "" && len(dataLines) == 0 {
			return false, exitOK
		}
		name := eventName
		if name == "" {
			name = "message"
		}
		data := strings.Join(dataLines, "\n")
		eventName = ""
		dataLines = dataLines[:0]
		switch name {
		case "logs", "snapshot":
			var ev logEventDoc
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return true, emitCLIError(out, errOut, jsonMode, newCLIError(exitCommandFailed, "invalid_response", "decode %s frame: %v", name, err))
			}
			if jsonMode {
				if cerr := writeSSEEventJSON(out, name, data); cerr != nil {
					return true, emitCLIError(out, errOut, true, cerr)
				}
			} else {
				for _, line := range ev.Lines {
					fmt.Fprintln(out, line.Text)
				}
				if name == "snapshot" {
					fmt.Fprintf(errOut, "anotifyctl: snapshot frame from tail snapshot (attempt %d, %d lines)\n", ev.Attempt, len(ev.Lines))
				}
			}
			return false, exitOK
		case "end":
			if jsonMode {
				if cerr := writeSSEEventJSON(out, name, data); cerr != nil {
					return true, emitCLIError(out, errOut, true, cerr)
				}
			}
			var ev logEventDoc
			if err := json.Unmarshal([]byte(data), &ev); err == nil && !jsonMode {
				fmt.Fprintf(errOut, "anotifyctl: log stream ended (phase=%s)\n", ev.Phase)
			}
			return true, exitOK
		case "error":
			var ev logEventDoc
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				return true, emitCLIError(out, errOut, jsonMode, newCLIError(exitCommandFailed, "invalid_response", "decode error frame: %v", err))
			}
			msg := ev.Message
			if msg == "" {
				msg = "log stream failed"
			}
			return true, emitCLIError(out, errOut, jsonMode, &cliError{Exit: exitForLogStreamReason(ev.Reason), Reason: ev.Reason, Message: msg})
		}
		return false, exitOK
	}
	for {
		rawLine, rerr := reader.ReadString('\n')
		if rawLine == "" && rerr != nil {
			if rerr == io.EOF {
				if eventName != "" || len(dataLines) > 0 {
					if ended, rc := dispatch(); ended {
						return rc
					}
				}
				if ctx.Err() != nil {
					return emitCLIError(out, errOut, jsonMode, newCLIError(exitInterrupted, "interrupted", "interrupted"))
				}
				return emitCLIError(out, errOut, jsonMode, newCLIError(exitUnreachable, "server_unreachable", "log stream ended before an end event"))
			}
			if ctx.Err() != nil || errors.Is(rerr, context.Canceled) {
				return emitCLIError(out, errOut, jsonMode, newCLIError(exitInterrupted, "interrupted", "interrupted"))
			}
			return emitCLIError(out, errOut, jsonMode, newCLIError(exitUnreachable, "server_unreachable", "read log stream: %v", rerr))
		}
		line := strings.TrimRight(rawLine, "\r\n")
		switch {
		case line == "":
			if ended, rc := dispatch(); ended {
				return rc
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataBuf := strings.TrimPrefix(line, "data:")
			dataLines = append(dataLines, strings.TrimPrefix(dataBuf, " "))
		}
	}
}

func runLogs(st *cliState, out, errOut io.Writer) int {
	if len(st.args) != 1 {
		return emitError(out, errOut, st, contextError("usage", "logs expects exactly one task ID"))
	}
	taskID := strings.TrimSpace(st.args[0])
	if !strings.HasPrefix(taskID, "tsk_") || len(taskID) <= len("tsk_") {
		return emitError(out, errOut, st, contextError("usage", "task ID %q must be a full tsk_ ID", st.args[0]))
	}
	follow := boolFlag(st, "follow")
	afterSequence := 0
	hasAfter := false
	if v, ok := st.flags["after-sequence"]; ok {
		n, err := parseAfterSequence(v)
		if err != nil {
			return emitError(out, errOut, st, contextError("usage", "invalid --after-sequence %q: %v", v, err))
		}
		afterSequence = n
		hasAfter = true
	}
	if hasAfter && !follow {
		return emitError(out, errOut, st, contextError("usage", "--after-sequence requires --follow"))
	}
	format, cerr := resolveOutputFormat(st, "")
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	cctx, cerr := resolveClientContext(st)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	ns, cerr := requireNamespace(cctx)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if cerr := checkRuntimeCompatibility(cctx); cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	client := newAPIClient(cctx)
	if follow {
		query := url.Values{}
		if hasAfter {
			query.Set("afterSequence", strconv.Itoa(afterSequence))
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		req, cerr := client.newRequest(ctx, http.MethodGet, resourcePath("v1", "namespaces", ns, "tasks", taskID, "logs", "stream"), query)
		if cerr != nil {
			return emitCLIError(out, errOut, format == "json", cerr)
		}
		req.Header.Set("Accept", "text/event-stream")
		resp, err := client.stream.Do(req)
		if err != nil {
			return emitCLIError(out, errOut, format == "json", transportError(err))
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
			if rerr != nil {
				return emitCLIError(out, errOut, format == "json", newCLIError(exitUnreachable, "server_unreachable", "read response: %v", rerr))
			}
			return emitCLIError(out, errOut, format == "json", decodeAPIError(resp, body))
		}
		return readLogStream(ctx, resp, out, errOut, format == "json")
	}
	raw, cerr := client.doJSON(context.Background(), http.MethodGet, resourcePath("v1", "namespaces", ns, "tasks", taskID, "logs"), nil)
	if cerr != nil {
		return emitError(out, errOut, st, cerr)
	}
	if format == "json" {
		if cerr := emitJSONOrYAML(out, "json", raw); cerr != nil {
			return emitError(out, errOut, st, cerr)
		}
		return exitOK
	}
	var doc logEventDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return emitError(out, errOut, st, newCLIError(exitCommandFailed, "invalid_response", "decode task logs: %v", err))
	}
	for _, line := range doc.Lines {
		fmt.Fprintln(out, line.Text)
	}
	if doc.Snapshot {
		fmt.Fprintf(errOut, "anotifyctl: logs are from a tail snapshot (snapshotAt=%s)\n", doc.SnapshotAt)
	}
	if doc.Truncated {
		fmt.Fprintln(errOut, "anotifyctl: logs were truncated")
	}
	return exitOK
}
