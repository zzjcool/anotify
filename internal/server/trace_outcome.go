package server

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/zzjcool/anotify/internal/store"
)

type outcomeSummaryDoc struct {
	Code string            `json:"code"`
	Vars map[string]string `json:"vars,omitempty"`
}

type outcomeLinkDoc struct {
	URL  string `json:"url"`
	Kind string `json:"kind"`
}

type outcomeArtifactDoc struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	TaskID    string `json:"taskId"`
	Namespace string `json:"namespace"`
}

type outcomeAttentionDoc struct {
	TaskID     string `json:"taskId"`
	Namespace  string `json:"namespace"`
	Capability string `json:"capability"`
	Phase      string `json:"phase"`
	Kind       string `json:"kind"`
	ReasonCode string `json:"reasonCode"`
	RawOutcome string `json:"rawOutcome"`
}

type outcomeCountsDoc struct {
	Total     int `json:"total"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Running   int `json:"running"`
	Pending   int `json:"pending"`
	Stopped   int `json:"stopped"`
}

type outcomePruneItemDoc struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
	Target string `json:"target"`
}

type outcomeCoreDoc struct {
	Kind          string                `json:"kind"`
	Summary       outcomeSummaryDoc     `json:"summary"`
	ReasonCode    string                `json:"reasonCode"`
	RawOutcome    string                `json:"rawOutcome"`
	Phase         string                `json:"phase"`
	TaskID        string                `json:"taskId"`
	PrimaryTaskID string                `json:"primaryTaskId"`
	Namespace     string                `json:"namespace"`
	Capability    string                `json:"capability"`
	TraceUID      string                `json:"traceUID"`
	Attempt       *int                  `json:"attempt"`
	MaxAttempts   *int                  `json:"maxAttempts"`
	DurationMs    *int64                `json:"durationMs"`
	Findings      string                `json:"findings"`
	Error         string                `json:"error"`
	ResultSummary string                `json:"resultSummary"`
	Links         []outcomeLinkDoc      `json:"links"`
	Artifacts     []outcomeArtifactDoc  `json:"artifacts"`
	Attention     []outcomeAttentionDoc `json:"attention"`
	RootCount     int                   `json:"rootCount"`
	Counts        outcomeCountsDoc      `json:"counts"`
	EventsCount   int                   `json:"eventsCount"`
	PrunedCount   int                   `json:"prunedCount"`
	PrunedItems   []outcomePruneItemDoc `json:"prunedItems"`
	PrunedReasons []string              `json:"prunedReasons"`
	Source        string                `json:"source"`
	EventType     string                `json:"eventType"`
	Origin        string                `json:"origin"`
	WaitingReason string                `json:"waitingReason"`
	NeedsHuman    bool                  `json:"needsHuman"`
	Unknown       bool                  `json:"unknown"`
}

type traceOutcomeDoc struct {
	outcomeCoreDoc
	Roots []traceOutcomeRootDoc `json:"roots"`
}

type traceOutcomeRootDoc struct {
	outcomeCoreDoc
	Roots              json.RawMessage `json:"roots"`
	RootTaskID         string          `json:"rootTaskId"`
	RootTaskCapability string          `json:"rootTaskCapability"`
	RootTaskPhase      string          `json:"rootTaskPhase"`
}

type traceOutcomeInput struct {
	Namespace      string
	TraceID        string
	Tasks          []*store.Task
	Events         []*store.Event
	AttemptIndexes map[string]int
	NowMs          int64
}

type outcomeTaskFact struct {
	taskID        string
	namespace     string
	capability    string
	traceUID      string
	phase         string
	params        map[string]any
	outcomeValue  string
	findings      string
	resultSummary string
	errorReason   string
	errorMessage  string
	artifacts     []outcomeArtifactDoc
	links         []outcomeLinkDoc
	attempt       *int
	maxAttempts   *int
	waitingReason string
	startedAt     *int64
	finishedAt    *int64
	parentTaskID  string
}

type outcomeEntry struct {
	fact outcomeTaskFact
	out  outcomeCoreDoc
}

type outcomeRootEntry struct {
	core     outcomeCoreDoc
	rootFact outcomeTaskFact
}

var (
	outcomeURLRE         = regexp.MustCompile("(?i)https?://[^\\s\"'`<>)\\]}，。；：！？、（）【】「」『』《》〈〉…”’]+")
	outcomeTrailPunctRE  = regexp.MustCompile("[.,;:!?)\\]}\"'。，；：！？…”’]+$")
	outcomePRURLRE       = regexp.MustCompile(`/pull/\d+`)
	outcomeIssueURLRE    = regexp.MustCompile(`/issues/\d+`)
	outcomeRepoRE        = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	outcomeIssueNumRE    = regexp.MustCompile(`^#?(\d+)$`)
	outcomeHumanValues   = map[string]bool{"merge_escalate": true, "escalate": true, "stuck": true, "interrupted": true, "not_green": true, "conflict": true}
	outcomeFailedValues  = map[string]bool{"failure": true, "invalid": true}
	outcomeSuccessValues = map[string]bool{"approved": true, "clean": true, "valid": true, "covered": true, "closed": true, "noop": true, "released": true}
)

func outcomeText(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return strings.TrimSpace(v.String())
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return ""
	}
}

func outcomeLongText(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return strings.TrimSpace(v.String())
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			if s := outcomeLongText(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "; ")
	case map[string]any:
		raw, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(raw)
	default:
		return ""
	}
}

type outcomeLinkCollector struct {
	items []outcomeLinkDoc
	seen  map[string]bool
}

func newOutcomeLinkCollector() *outcomeLinkCollector {
	return &outcomeLinkCollector{seen: map[string]bool{}}
}

func (c *outcomeLinkCollector) addURL(raw string) {
	url := strings.TrimSpace(raw)
	if url == "" || c.seen[url] {
		return
	}
	kind := "link"
	if outcomePRURLRE.MatchString(url) {
		kind = "pr"
	} else if outcomeIssueURLRE.MatchString(url) {
		kind = "issue"
	}
	c.seen[url] = true
	c.items = append(c.items, outcomeLinkDoc{URL: url, Kind: kind})
}

func (c *outcomeLinkCollector) addFromText(text string) {
	if text == "" {
		return
	}
	for _, match := range outcomeURLRE.FindAllString(text, -1) {
		c.addURL(outcomeTrailPunctRE.ReplaceAllString(match, ""))
	}
}

func (c *outcomeLinkCollector) addRepoLinks(params map[string]any) {
	repo := outcomeText(params["repo"])
	if repo == "" || !outcomeRepoRE.MatchString(repo) {
		return
	}
	for _, spec := range []struct{ kind, key string }{{"pull", "pr"}, {"issues", "issue"}} {
		raw, ok := params[spec.key]
		if !ok || raw == nil {
			continue
		}
		match := outcomeIssueNumRE.FindStringSubmatch(strings.TrimSpace(outcomeText(raw)))
		if match == nil {
			continue
		}
		c.addURL("https://github.com/" + repo + "/" + spec.kind + "/" + match[1])
	}
}

func walkJSONStrings(raw []byte, visit func(string)) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var walk func() bool
	walk = func() bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			if s, ok := tok.(string); ok {
				visit(s)
			}
			return true
		}
		switch delim {
		case '{':
			for dec.More() {
				if _, err := dec.Token(); err != nil {
					return false
				}
				if !walk() {
					return false
				}
			}
			_, err := dec.Token()
			return err == nil
		case '[':
			for dec.More() {
				if !walk() {
					return false
				}
			}
			_, err := dec.Token()
			return err == nil
		}
		return true
	}
	walk()
}

func outcomePtrInt(v int) *int {
	if v <= 0 {
		return nil
	}
	n := v
	return &n
}

func outcomeTaskFactOf(t *store.Task, nsDisplay, traceID string, attemptIndex int) outcomeTaskFact {
	fact := outcomeTaskFact{
		taskID:        t.ID,
		namespace:     nsDisplay,
		capability:    t.Capability,
		traceUID:      traceID,
		phase:         strings.ToLower(strings.TrimSpace(t.Phase)),
		params:        map[string]any{},
		attempt:       outcomePtrInt(t.Attempt),
		maxAttempts:   outcomePtrInt(t.MaxAttempts),
		waitingReason: strings.TrimSpace(t.WaitingReason),
		startedAt:     t.StartedAt,
		finishedAt:    t.FinishedAt,
	}
	if fact.attempt == nil && attemptIndex > 0 {
		n := attemptIndex
		fact.attempt = &n
	}
	if t.ParentTaskID != nil {
		fact.parentTaskID = strings.TrimSpace(*t.ParentTaskID)
	}
	if len(bytes.TrimSpace(t.Params)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(t.Params))
		dec.UseNumber()
		var decoded any
		if err := dec.Decode(&decoded); err == nil {
			if m, ok := decoded.(map[string]any); ok {
				fact.params = m
			}
		}
	}
	fact.outcomeValue = outcomeText(fact.params["outcome"])
	fact.findings = outcomeLongText(fact.params["findings"])
	fact.resultSummary = strings.TrimSpace(t.Summary)
	if resultErr := taskResultErrorOf(t); resultErr != nil {
		fact.errorReason = strings.TrimSpace(resultErr.Reason)
		fact.errorMessage = outcomeLongText(resultErr.Message)
	}
	for _, artifact := range t.Artifacts {
		path := strings.TrimSpace(artifact.Path)
		sum := strings.TrimSpace(artifact.SHA256)
		if path == "" && sum == "" {
			continue
		}
		fact.artifacts = append(fact.artifacts, outcomeArtifactDoc{
			Path: path, SHA256: sum, TaskID: t.ID, Namespace: nsDisplay,
		})
	}
	if fact.artifacts == nil {
		fact.artifacts = []outcomeArtifactDoc{}
	}
	links := newOutcomeLinkCollector()
	if len(bytes.TrimSpace(t.Params)) > 0 {
		walkJSONStrings(t.Params, links.addFromText)
	}
	links.addFromText(fact.findings)
	links.addFromText(fact.resultSummary)
	links.addFromText(fact.errorMessage)
	links.addRepoLinks(fact.params)
	fact.links = links.items
	if fact.links == nil {
		fact.links = []outcomeLinkDoc{}
	}
	return fact
}

func outcomeSummaryForTask(kind string, fact outcomeTaskFact, artifactsCount int) outcomeSummaryDoc {
	switch kind {
	case "pending":
		if fact.waitingReason != "" {
			return outcomeSummaryDoc{Code: "pending", Vars: map[string]string{"reason": fact.waitingReason}}
		}
		return outcomeSummaryDoc{Code: "pending_plain"}
	case "running":
		if fact.attempt != nil && fact.maxAttempts != nil {
			return outcomeSummaryDoc{Code: "running", Vars: map[string]string{
				"a": strconv.Itoa(*fact.attempt),
				"m": strconv.Itoa(*fact.maxAttempts),
			}}
		}
		return outcomeSummaryDoc{Code: "running_plain"}
	case "stopped":
		return outcomeSummaryDoc{Code: "stopped", Vars: map[string]string{"phase": fact.phase}}
	case "needs_human":
		return outcomeSummaryDoc{Code: "needs_human"}
	case "failed":
		if fact.errorReason != "" {
			return outcomeSummaryDoc{Code: "failed", Vars: map[string]string{"reasonCode": fact.errorReason}}
		}
		return outcomeSummaryDoc{Code: "failed"}
	case "success":
		if fact.outcomeValue == "" && artifactsCount > 0 {
			return outcomeSummaryDoc{Code: "success_artifacts", Vars: map[string]string{"n": strconv.Itoa(artifactsCount)}}
		}
		return outcomeSummaryDoc{Code: "success"}
	default:
		return outcomeSummaryDoc{Code: "unknown"}
	}
}

func outcomeCountsForPhase(phase string) outcomeCountsDoc {
	counts := outcomeCountsDoc{Total: 1}
	switch phase {
	case "succeeded":
		counts.Succeeded = 1
	case "failed":
		counts.Failed = 1
	case "running":
		counts.Running = 1
	case "pending":
		counts.Pending = 1
	case "cancelled", "abandoned":
		counts.Stopped = 1
	}
	return counts
}

func outcomeFromTaskFact(fact outcomeTaskFact, nowMs int64) outcomeCoreDoc {
	kind := "unknown"
	switch {
	case fact.phase == "pending":
		kind = "pending"
	case fact.phase == "running":
		kind = "running"
	case fact.phase == "cancelled" || fact.phase == "abandoned":
		kind = "stopped"
	case fact.outcomeValue != "":
		switch {
		case outcomeHumanValues[fact.outcomeValue]:
			kind = "needs_human"
		case outcomeFailedValues[fact.outcomeValue]:
			kind = "failed"
		case outcomeSuccessValues[fact.outcomeValue]:
			if fact.phase == "failed" {
				kind = "failed"
			} else {
				kind = "success"
			}
		default:
			kind = "unknown"
		}
	case fact.phase == "succeeded":
		kind = "success"
	case fact.phase == "failed":
		kind = "failed"
	}
	facts := []outcomeTaskFact{fact}
	return outcomeCoreDoc{
		Kind:          kind,
		Summary:       outcomeSummaryForTask(kind, fact, len(fact.artifacts)),
		ReasonCode:    fact.errorReason,
		RawOutcome:    fact.outcomeValue,
		Phase:         fact.phase,
		TaskID:        fact.taskID,
		PrimaryTaskID: fact.taskID,
		Namespace:     fact.namespace,
		Capability:    fact.capability,
		TraceUID:      fact.traceUID,
		Attempt:       fact.attempt,
		MaxAttempts:   fact.maxAttempts,
		DurationMs:    outcomeDurationMs(facts, nowMs),
		Findings:      fact.findings,
		Error:         fact.errorMessage,
		ResultSummary: fact.resultSummary,
		Links:         fact.links,
		Artifacts:     fact.artifacts,
		Attention:     []outcomeAttentionDoc{},
		RootCount:     1,
		Counts:        outcomeCountsForPhase(fact.phase),
		EventsCount:   0,
		PrunedCount:   0,
		PrunedItems:   []outcomePruneItemDoc{},
		PrunedReasons: []string{},
		Source:        "",
		EventType:     "",
		Origin:        "",
		WaitingReason: fact.waitingReason,
		NeedsHuman:    kind == "needs_human",
		Unknown:       kind == "unknown",
	}
}

func outcomeDurationMs(facts []outcomeTaskFact, nowMs int64) *int64 {
	start := int64(0)
	hasStart := false
	end := int64(0)
	hasEnd := false
	active := false
	for _, fact := range facts {
		if fact.startedAt != nil {
			s := *fact.startedAt * 1000
			if !hasStart || s < start {
				start = s
				hasStart = true
			}
		}
		if fact.finishedAt != nil {
			e := *fact.finishedAt * 1000
			if !hasEnd || e > end {
				end = e
				hasEnd = true
			}
		}
		if fact.finishedAt == nil && (fact.phase == "running" || fact.phase == "pending") {
			active = true
		}
	}
	if !hasStart {
		return nil
	}
	if active && nowMs > end {
		end = nowMs
		hasEnd = true
	}
	if !hasEnd || end < start {
		return nil
	}
	duration := end - start
	return &duration
}

func outcomeAggregate(entries []outcomeEntry, nowMs int64) outcomeCoreDoc {
	primary := entries[0].out
	for _, wanted := range []string{"needs_human", "failed", "running", "pending", "unknown", "stopped"} {
		found := false
		for _, entry := range entries {
			if entry.out.Kind == wanted {
				primary = entry.out
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	kind := primary.Kind
	summary := primary.Summary
	if kind == "success" && !outcomeSuccessValues[primary.RawOutcome] {
		totalArtifacts := 0
		for _, entry := range entries {
			totalArtifacts += len(entry.out.Artifacts)
		}
		if totalArtifacts > 0 {
			summary = outcomeSummaryDoc{Code: "success_artifacts", Vars: map[string]string{"n": strconv.Itoa(totalArtifacts)}}
		} else {
			summary = outcomeSummaryDoc{Code: "success"}
		}
	}
	counts := outcomeCountsDoc{}
	for _, entry := range entries {
		counts.Total += entry.out.Counts.Total
		counts.Succeeded += entry.out.Counts.Succeeded
		counts.Failed += entry.out.Counts.Failed
		counts.Running += entry.out.Counts.Running
		counts.Pending += entry.out.Counts.Pending
		counts.Stopped += entry.out.Counts.Stopped
	}
	linkCollector := newOutcomeLinkCollector()
	artifactSeen := map[string]bool{}
	artifacts := []outcomeArtifactDoc{}
	for _, entry := range entries {
		for _, link := range entry.out.Links {
			linkCollector.addURL(link.URL)
		}
		for _, artifact := range entry.out.Artifacts {
			key := artifact.Namespace + "/" + artifact.TaskID + "/" + artifact.SHA256 + "/" + artifact.Path
			if artifactSeen[key] {
				continue
			}
			artifactSeen[key] = true
			artifacts = append(artifacts, artifact)
		}
	}
	if linkCollector.items == nil {
		linkCollector.items = []outcomeLinkDoc{}
	}
	firstText := func(primaryValue string, getter func(outcomeCoreDoc) string) string {
		if primaryValue != "" {
			return primaryValue
		}
		for _, entry := range entries {
			if v := getter(entry.out); v != "" {
				return v
			}
		}
		return ""
	}
	findings := firstText(primary.Findings, func(o outcomeCoreDoc) string { return o.Findings })
	errorMessage := firstText(primary.Error, func(o outcomeCoreDoc) string { return o.Error })
	resultSummary := firstText(primary.ResultSummary, func(o outcomeCoreDoc) string { return o.ResultSummary })
	reasonCode := primary.ReasonCode
	if reasonCode == "" {
		for _, entry := range entries {
			if entry.out.ReasonCode != "" {
				reasonCode = entry.out.ReasonCode
				break
			}
		}
	}
	attention := []outcomeAttentionDoc{}
	for _, wanted := range []string{"needs_human", "failed", "unknown"} {
		for _, entry := range entries {
			if entry.out.Kind != wanted {
				continue
			}
			attention = append(attention, outcomeAttentionDoc{
				TaskID:     entry.out.TaskID,
				Namespace:  entry.out.Namespace,
				Capability: entry.out.Capability,
				Phase:      entry.out.Phase,
				Kind:       entry.out.Kind,
				ReasonCode: entry.out.ReasonCode,
				RawOutcome: entry.out.RawOutcome,
			})
		}
	}
	attempt := primary.Attempt
	maxAttempts := primary.MaxAttempts
	if attempt == nil {
		foundAttempt := false
		bestAttempt := 0
		for _, entry := range entries {
			if entry.out.Attempt != nil && (!foundAttempt || *entry.out.Attempt > bestAttempt) {
				bestAttempt = *entry.out.Attempt
				foundAttempt = true
			}
		}
		if foundAttempt {
			a := bestAttempt
			attempt = &a
			foundMax := false
			bestMax := 0
			for _, entry := range entries {
				if entry.out.MaxAttempts != nil && (!foundMax || *entry.out.MaxAttempts > bestMax) {
					bestMax = *entry.out.MaxAttempts
					foundMax = true
				}
			}
			if foundMax {
				m := bestMax
				maxAttempts = &m
			} else {
				maxAttempts = nil
			}
		}
	}
	taskID := primary.TaskID
	namespace := primary.Namespace
	if namespace == "" {
		for _, entry := range entries {
			if entry.out.Namespace != "" {
				namespace = entry.out.Namespace
				break
			}
		}
	}
	waitingReason := primary.WaitingReason
	if waitingReason == "" {
		for _, entry := range entries {
			if entry.out.WaitingReason != "" {
				waitingReason = entry.out.WaitingReason
				break
			}
		}
	}
	facts := make([]outcomeTaskFact, 0, len(entries))
	for _, entry := range entries {
		facts = append(facts, entry.fact)
	}
	return outcomeCoreDoc{
		Kind:          kind,
		Summary:       summary,
		ReasonCode:    reasonCode,
		RawOutcome:    primary.RawOutcome,
		Phase:         primary.Phase,
		TaskID:        taskID,
		PrimaryTaskID: taskID,
		Namespace:     namespace,
		Capability:    primary.Capability,
		TraceUID:      primary.TraceUID,
		Attempt:       attempt,
		MaxAttempts:   maxAttempts,
		DurationMs:    outcomeDurationMs(facts, nowMs),
		Findings:      findings,
		Error:         errorMessage,
		ResultSummary: resultSummary,
		Links:         linkCollector.items,
		Artifacts:     artifacts,
		Attention:     attention,
		RootCount:     1,
		Counts:        counts,
		EventsCount:   0,
		PrunedCount:   0,
		PrunedItems:   []outcomePruneItemDoc{},
		PrunedReasons: []string{},
		Source:        "",
		EventType:     "",
		Origin:        "",
		WaitingReason: waitingReason,
		NeedsHuman:    kind == "needs_human",
		Unknown:       kind == "unknown",
	}
}

func outcomePruneTarget(payload json.RawMessage) string {
	if len(bytes.TrimSpace(payload)) == 0 {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return ""
	}
	m, ok := decoded.(map[string]any)
	if !ok {
		return ""
	}
	if to := outcomeText(m["to"]); to != "" {
		return to
	}
	return outcomeText(m["capability"])
}

func outcomePrunedItems(events []*store.Event) []outcomePruneItemDoc {
	items := []outcomePruneItemDoc{}
	for _, event := range events {
		if !eventIsPruneFact(event) {
			continue
		}
		fact := eventPruneFactOf(event)
		if fact == nil {
			continue
		}
		code := strings.TrimSpace(fact.Reason)
		detail := strings.TrimSpace(fact.Detail)
		if code == "" && detail == "" {
			continue
		}
		items = append(items, outcomePruneItemDoc{Code: code, Detail: detail, Target: outcomePruneTarget(event.Payload)})
	}
	return items
}

func outcomePrunedReasons(items []outcomePruneItemDoc) []string {
	reasons := make([]string, 0, len(items))
	for _, item := range items {
		if item.Code != "" {
			reasons = append(reasons, item.Code)
		}
	}
	return reasons
}

func outcomeTriggerFrom(events []*store.Event) (string, string, string) {
	for _, event := range events {
		if event == nil || event.Source == "" || event.Source == store.EventPruneSource {
			continue
		}
		eventType := strings.TrimSpace(event.Type)
		if eventType == "" {
			eventType = strings.TrimSpace(event.Reason)
		}
		return event.Source, eventType, eventOriginOf(event)
	}
	return "", "", ""
}

func outcomeRootIndex(facts []outcomeTaskFact, byName map[string]int, index int) int {
	current := index
	seen := map[int]bool{}
	for {
		parent := facts[current].parentTaskID
		if parent == "" {
			return current
		}
		next, ok := byName[parent]
		if !ok || seen[current] {
			return current
		}
		seen[current] = true
		current = next
	}
}

func buildTraceOutcome(input traceOutcomeInput) traceOutcomeDoc {
	namespace := strings.TrimSpace(input.Namespace)
	traceID := strings.TrimSpace(input.TraceID)
	entries := make([]outcomeEntry, 0, len(input.Tasks))
	facts := make([]outcomeTaskFact, 0, len(input.Tasks))
	for _, task := range input.Tasks {
		if task == nil {
			continue
		}
		attemptIndex := 0
		if input.AttemptIndexes != nil {
			attemptIndex = input.AttemptIndexes[task.ID]
		}
		fact := outcomeTaskFactOf(task, namespace, traceID, attemptIndex)
		facts = append(facts, fact)
		entries = append(entries, outcomeEntry{fact: fact, out: outcomeFromTaskFact(fact, input.NowMs)})
	}
	prunedItems := outcomePrunedItems(input.Events)
	prunedReasons := outcomePrunedReasons(prunedItems)
	source, eventType, origin := outcomeTriggerFrom(input.Events)
	eventsCount := len(input.Events)
	finish := func(doc traceOutcomeDoc) traceOutcomeDoc {
		doc.TraceUID = traceID
		doc.Namespace = namespace
		doc.EventsCount = eventsCount
		doc.Source = source
		doc.EventType = eventType
		doc.Origin = origin
		doc.PrunedItems = prunedItems
		doc.PrunedCount = len(prunedItems)
		doc.PrunedReasons = prunedReasons
		if doc.Links == nil {
			doc.Links = []outcomeLinkDoc{}
		}
		if doc.Artifacts == nil {
			doc.Artifacts = []outcomeArtifactDoc{}
		}
		if doc.Attention == nil {
			doc.Attention = []outcomeAttentionDoc{}
		}
		if doc.Roots == nil {
			doc.Roots = []traceOutcomeRootDoc{}
		}
		if doc.PrunedItems == nil {
			doc.PrunedItems = []outcomePruneItemDoc{}
		}
		if doc.PrunedReasons == nil {
			doc.PrunedReasons = []string{}
		}
		doc.NeedsHuman = doc.Kind == "needs_human"
		doc.Unknown = doc.Kind == "unknown"
		for _, root := range doc.Roots {
			if root.NeedsHuman {
				doc.NeedsHuman = true
			}
			if root.Unknown {
				doc.Unknown = true
			}
		}
		return doc
	}
	if len(entries) == 0 {
		base := outcomeCoreDoc{
			Kind:          "unknown",
			Summary:       outcomeSummaryDoc{Code: "unknown"},
			Links:         []outcomeLinkDoc{},
			Artifacts:     []outcomeArtifactDoc{},
			Attention:     []outcomeAttentionDoc{},
			RootCount:     0,
			Counts:        outcomeCountsDoc{},
			PrunedItems:   []outcomePruneItemDoc{},
			PrunedReasons: []string{},
		}
		if len(prunedItems) > 0 {
			first := prunedItems[0]
			base.Kind = "pruned"
			base.ReasonCode = first.Code
			if first.Code != "" {
				base.Summary = outcomeSummaryDoc{Code: "pruned", Vars: map[string]string{"reason": first.Code}}
			} else {
				base.Summary = outcomeSummaryDoc{Code: "pruned_no_reason"}
			}
		}
		return finish(traceOutcomeDoc{outcomeCoreDoc: base, Roots: []traceOutcomeRootDoc{}})
	}
	byName := map[string]int{}
	for i, fact := range facts {
		if fact.taskID != "" {
			byName[fact.taskID] = i
		}
	}
	groupOrder := []int{}
	groups := map[int][]int{}
	for i := range facts {
		root := outcomeRootIndex(facts, byName, i)
		if _, exists := groups[root]; !exists {
			groupOrder = append(groupOrder, root)
		}
		groups[root] = append(groups[root], i)
	}
	rootEntries := make([]outcomeRootEntry, 0, len(groupOrder))
	for _, rootIndex := range groupOrder {
		indices := groups[rootIndex]
		groupEntries := make([]outcomeEntry, 0, len(indices))
		for _, idx := range indices {
			groupEntries = append(groupEntries, entries[idx])
		}
		rootName := facts[rootIndex].taskID
		sort.SliceStable(groupEntries, func(i, j int) bool {
			iRoot := rootName != "" && groupEntries[i].fact.taskID == rootName
			jRoot := rootName != "" && groupEntries[j].fact.taskID == rootName
			if iRoot == jRoot {
				return false
			}
			return iRoot
		})
		core := outcomeAggregate(groupEntries, input.NowMs)
		rootEntries = append(rootEntries, outcomeRootEntry{core: core, rootFact: facts[rootIndex]})
	}
	if len(rootEntries) == 1 {
		only := rootEntries[0].core
		return finish(traceOutcomeDoc{outcomeCoreDoc: only, Roots: []traceOutcomeRootDoc{}})
	}
	overall := outcomeAggregate(entries, input.NowMs)
	overall.Kind = "multi"
	overall.Summary = outcomeSummaryDoc{Code: "multi", Vars: map[string]string{"n": strconv.Itoa(len(rootEntries))}}
	roots := make([]traceOutcomeRootDoc, 0, len(rootEntries))
	for _, rootEntry := range rootEntries {
		roots = append(roots, traceOutcomeRootDoc{
			outcomeCoreDoc:     rootEntry.core,
			Roots:              json.RawMessage(`[]`),
			RootTaskID:         rootEntry.rootFact.taskID,
			RootTaskCapability: rootEntry.rootFact.capability,
			RootTaskPhase:      rootEntry.rootFact.phase,
		})
	}
	overall.RootCount = len(rootEntries)
	return finish(traceOutcomeDoc{outcomeCoreDoc: overall, Roots: roots})
}
