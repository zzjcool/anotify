package server

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/zzjcool/anotify/internal/jsonutil"
	"github.com/zzjcool/anotify/internal/store"
)

type taskOutcomeSummaryPart struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

type taskOutcomeSummary struct {
	Kind        string                   `json:"kind"`
	Value       string                   `json:"value"`
	Reason      string                   `json:"reason"`
	Phase       string                   `json:"phase"`
	Artifacts   int                      `json:"artifacts"`
	Attempt     *int                     `json:"attempt"`
	MaxAttempts *int                     `json:"maxAttempts"`
	RootCount   int                      `json:"rootCount"`
	Parts       []taskOutcomeSummaryPart `json:"parts"`
}

type taskOutcomeLink struct {
	URL    string `json:"url"`
	Kind   string `json:"kind"`
	Number string `json:"number"`
}

type taskOutcomeArtifact struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	TaskID    string `json:"taskId"`
	Namespace string `json:"namespace"`
	Href      string `json:"href"`
}

type taskOutcomePrunedItem struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
	Target string `json:"target"`
}

type taskOutcomeCounts struct {
	Total     int `json:"total"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Running   int `json:"running"`
	Pending   int `json:"pending"`
	Stopped   int `json:"stopped"`
}

type taskOutcomeAttention struct {
	TaskID     string             `json:"taskId"`
	Namespace  string             `json:"namespace"`
	Capability string             `json:"capability"`
	Phase      string             `json:"phase"`
	Kind       string             `json:"kind"`
	Tone       string             `json:"tone"`
	Summary    taskOutcomeSummary `json:"summary"`
	ReasonCode string             `json:"reasonCode"`
	RawOutcome string             `json:"rawOutcome"`
}

type taskOutcomeCore struct {
	Kind               string                  `json:"kind"`
	Tone               string                  `json:"tone"`
	Summary            taskOutcomeSummary      `json:"summary"`
	Detail             string                  `json:"detail"`
	Findings           string                  `json:"findings"`
	Error              string                  `json:"error"`
	ResultSummary      string                  `json:"resultSummary"`
	RawOutcome         string                  `json:"rawOutcome"`
	ReasonCode         string                  `json:"reasonCode"`
	Links              []taskOutcomeLink       `json:"links"`
	Artifacts          []taskOutcomeArtifact   `json:"artifacts"`
	ArtifactsCount     int                     `json:"artifactsCount"`
	PrunedCount        int                     `json:"prunedCount"`
	PrunedReasons      []string                `json:"prunedReasons"`
	PrunedItems        []taskOutcomePrunedItem `json:"prunedItems"`
	TaskID             string                  `json:"taskId"`
	Namespace          string                  `json:"namespace"`
	Capability         string                  `json:"capability"`
	Phase              string                  `json:"phase"`
	TraceUID           string                  `json:"traceUID"`
	Attempt            *int                    `json:"attempt"`
	MaxAttempts        *int                    `json:"maxAttempts"`
	DurationMs         *int64                  `json:"durationMs"`
	Counts             taskOutcomeCounts       `json:"counts"`
	EventsCount        int                     `json:"eventsCount"`
	Source             string                  `json:"source"`
	EventType          string                  `json:"eventType"`
	Origin             string                  `json:"origin"`
	Attention          []taskOutcomeAttention  `json:"attention"`
	RootCount          int                     `json:"rootCount"`
	NeedsHuman         bool                    `json:"needsHuman"`
	Unknown            bool                    `json:"unknown"`
	PrimaryTaskID      string                  `json:"primaryTaskId"`
	IsTaskOutcome      bool                    `json:"isTaskOutcome"`
	RootTaskID         string                  `json:"rootTaskId"`
	RootTaskCapability string                  `json:"rootTaskCapability"`
	RootTaskPhase      string                  `json:"rootTaskPhase"`
}

type taskOutcomeRoot struct {
	taskOutcomeCore
}

type taskOutcomeDoc struct {
	taskOutcomeCore
	Roots []taskOutcomeRoot `json:"roots"`
}

type outcomeArtifactFact struct {
	path   string
	sha256 string
}

type outcomeFact struct {
	Name          string
	Namespace     string
	Capability    string
	Phase         string
	ParamsRaw     []byte
	OutcomeValue  string
	Findings      string
	ResultSummary string
	ErrorReason   string
	ErrorMessage  string
	Artifacts     []outcomeArtifactFact
	Attempt       *int
	MaxAttempts   *int
	WaitingReason string
	StartedAt     *int64
	FinishedAt    *int64
	ParentTaskID  string
	TraceUID      string
	Repo          string
	PRNumber      string
	IssueNumber   string
}

type outcomeTrigger struct {
	source    string
	eventType string
	origin    string
}

type outcomePair struct {
	f outcomeFact
	o taskOutcomeDoc
}

var outcomeHumanValues = map[string]struct{}{
	"merge_escalate": {},
	"escalate":       {},
	"stuck":          {},
	"interrupted":    {},
	"not_green":      {},
	"conflict":       {},
}

var outcomeFailedValues = map[string]struct{}{
	"failure": {},
	"invalid": {},
}

var outcomeSuccessValues = map[string]struct{}{
	"approved": {},
	"clean":    {},
	"valid":    {},
	"covered":  {},
	"closed":   {},
	"noop":     {},
	"released": {},
}

var outcomeRankedKinds = []string{"needs_human", "failed", "running", "pending", "unknown", "stopped", "success"}

var outcomeURLRe = regexp.MustCompile("(?i)https?://[^\\s\\p{Zs}\"'`<>)\\]}，。；：！？、（）【】「」『』《》〈〉…”’]+")

const outcomeURLTrailingCut = ".,;:!?)]}\"'。，；：！？…”’"

var outcomeRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var outcomeDigitsRe = regexp.MustCompile(`^#?(\d+)$`)
var outcomePullRe = regexp.MustCompile(`/pull/\d+`)
var outcomeIssueRe = regexp.MustCompile(`/issues/\d+`)
var outcomeRefRe = regexp.MustCompile(`/(?:pull|issues)/(\d+)`)

func outcomeKindTone(kind string) string {
	switch kind {
	case "success":
		return "success"
	case "failed":
		return "error"
	case "needs_human", "pruned", "pending", "multi":
		return "warn"
	case "running":
		return "info"
	}
	return "neutral"
}

func newOutcomeSummary(kind string) taskOutcomeSummary {
	return taskOutcomeSummary{Kind: kind, Parts: []taskOutcomeSummaryPart{}}
}

func outcomeFailedSummary(value, reason string) taskOutcomeSummary {
	s := newOutcomeSummary("failed")
	if reason == "" {
		s.Kind = "failed_no_reason"
	}
	s.Value = value
	s.Reason = reason
	return s
}

func outcomeText(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}

func outcomeLongText(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s := outcomeLongText(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "; ")
	case map[string]any:
		raw, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		return string(raw)
	}
	return ""
}

func outcomeParamDigits(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	var s string
	switch x := v.(type) {
	case string:
		s = strings.TrimSpace(x)
	case json.Number:
		s = x.String()
	case float64:
		s = strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			s = "true"
		} else {
			s = "false"
		}
	default:
		return "", false
	}
	m := outcomeDigitsRe.FindStringSubmatch(s)
	if m == nil {
		return "", false
	}
	return m[1], true
}

func outcomeDecodeParams(raw []byte) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}
	}
	v, err := jsonutil.Value(trimmed)
	if err != nil {
		return map[string]any{}
	}
	out, ok := v.(map[string]any)
	if !ok || out == nil {
		return map[string]any{}
	}
	return out
}

type outcomeURLSet struct {
	order []string
	seen  map[string]struct{}
}

func newOutcomeURLSet() *outcomeURLSet {
	return &outcomeURLSet{seen: map[string]struct{}{}}
}

func (s *outcomeURLSet) add(u string) {
	if u == "" {
		return
	}
	if _, ok := s.seen[u]; ok {
		return
	}
	s.seen[u] = struct{}{}
	s.order = append(s.order, u)
}

func outcomeURLsIn(text string, set *outcomeURLSet) {
	for _, match := range outcomeURLRe.FindAllString(text, -1) {
		u := strings.TrimRight(match, outcomeURLTrailingCut)
		set.add(u)
	}
}

func outcomeScanJSONValue(dec *json.Decoder, depth int, set *outcomeURLSet) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, isDelim := tok.(json.Delim)
	if isDelim {
		switch delim {
		case '{':
			for dec.More() {
				if _, err := dec.Token(); err != nil {
					return err
				}
				if err := outcomeScanJSONValue(dec, depth+1, set); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return err
			}
			return nil
		case '[':
			for dec.More() {
				if err := outcomeScanJSONValue(dec, depth+1, set); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return err
			}
			return nil
		}
		return nil
	}
	if text, ok := tok.(string); ok && depth <= 6 {
		outcomeURLsIn(text, set)
	}
	return nil
}

func outcomeCollectParamURLs(raw []byte, set *outcomeURLSet) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := outcomeScanJSONValue(dec, 0, set); err != nil {
		return
	}
}

func outcomeArtifactHref(namespace, taskID, sha256 string) string {
	if namespace == "" || taskID == "" || sha256 == "" {
		return ""
	}
	return "/v1/namespaces/" + url.PathEscape(namespace) + "/tasks/" + url.PathEscape(taskID) + "/artifacts/" + url.PathEscape(sha256)
}

func outcomeLinkOf(rawURL string) taskOutcomeLink {
	kind := "link"
	if outcomePullRe.MatchString(rawURL) {
		kind = "pr"
	} else if outcomeIssueRe.MatchString(rawURL) {
		kind = "issue"
	}
	number := ""
	if m := outcomeRefRe.FindStringSubmatch(rawURL); m != nil {
		number = m[1]
	}
	return taskOutcomeLink{URL: rawURL, Kind: kind, Number: number}
}

func outcomePositiveUnix(sec *int64) *int64 {
	if sec == nil || *sec <= 0 {
		return nil
	}
	v := *sec
	return &v
}

func outcomeDurationMs(facts []outcomeFact, now int64) *int64 {
	startSet := false
	var start int64
	endSet := false
	var end int64
	active := false
	for _, f := range facts {
		if f.StartedAt != nil {
			if !startSet || *f.StartedAt < start {
				start = *f.StartedAt
				startSet = true
			}
		}
		if f.FinishedAt != nil {
			if !endSet || *f.FinishedAt > end {
				end = *f.FinishedAt
				endSet = true
			}
		}
		if f.FinishedAt == nil && (f.Phase == "running" || f.Phase == "pending") {
			active = true
		}
	}
	if !startSet {
		return nil
	}
	if active && now > end {
		end = now
		endSet = true
	}
	if !endSet || end < start {
		return nil
	}
	ms := (end - start) * 1000
	return &ms
}

func outcomeAttemptOf(t *store.Task, attemptIndex int) *int {
	if t.Attempt > 0 {
		v := t.Attempt
		return &v
	}
	if attemptIndex > 0 {
		v := attemptIndex
		return &v
	}
	return nil
}

func outcomeFactOf(t *store.Task, namespace string, attemptIndex int) outcomeFact {
	if t == nil {
		return outcomeFact{Namespace: namespace, ParamsRaw: []byte("{}")}
	}
	paramsRaw := bytes.TrimSpace(t.Params)
	if len(paramsRaw) == 0 {
		paramsRaw = []byte("{}")
	}
	params := outcomeDecodeParams(paramsRaw)
	f := outcomeFact{
		Name:          t.ID,
		Namespace:     namespace,
		Capability:    t.Capability,
		Phase:         strings.ToLower(strings.TrimSpace(t.Phase)),
		ParamsRaw:     paramsRaw,
		OutcomeValue:  outcomeText(params["outcome"]),
		Findings:      outcomeLongText(params["findings"]),
		ResultSummary: strings.TrimSpace(t.Summary),
		WaitingReason: strings.TrimSpace(t.WaitingReason),
		StartedAt:     outcomePositiveUnix(t.StartedAt),
		FinishedAt:    outcomePositiveUnix(t.FinishedAt),
		TraceUID:      t.TraceID,
		Attempt:       outcomeAttemptOf(t, attemptIndex),
	}
	if t.ParentTaskID != nil {
		f.ParentTaskID = strings.TrimSpace(*t.ParentTaskID)
	}
	if t.MaxAttempts > 0 {
		v := t.MaxAttempts
		f.MaxAttempts = &v
	}
	if e := taskResultErrorOf(t); e != nil {
		f.ErrorReason = e.Reason
		f.ErrorMessage = strings.TrimSpace(e.Message)
	}
	for _, a := range t.Artifacts {
		if a.Path == "" && a.SHA256 == "" {
			continue
		}
		f.Artifacts = append(f.Artifacts, outcomeArtifactFact{path: a.Path, sha256: a.SHA256})
	}
	f.Repo = outcomeText(params["repo"])
	if digits, ok := outcomeParamDigits(params["pr"]); ok {
		f.PRNumber = digits
	}
	if digits, ok := outcomeParamDigits(params["issue"]); ok {
		f.IssueNumber = digits
	}
	return f
}

func outcomeKindAndSummary(f outcomeFact, artifactsCount int) (string, taskOutcomeSummary) {
	value := f.OutcomeValue
	switch {
	case f.Phase == "pending":
		s := newOutcomeSummary("pending_plain")
		if f.WaitingReason != "" {
			s = newOutcomeSummary("pending")
			s.Reason = f.WaitingReason
		}
		return "pending", s
	case f.Phase == "running":
		s := newOutcomeSummary("running_plain")
		if f.Attempt != nil && f.MaxAttempts != nil {
			s = newOutcomeSummary("running")
			s.Attempt = f.Attempt
			s.MaxAttempts = f.MaxAttempts
		}
		return "running", s
	case f.Phase == "cancelled" || f.Phase == "abandoned":
		s := newOutcomeSummary("stopped")
		s.Phase = f.Phase
		return "stopped", s
	case value != "":
		if _, ok := outcomeHumanValues[value]; ok {
			s := newOutcomeSummary("value")
			s.Value = value
			return "needs_human", s
		}
		if _, ok := outcomeFailedValues[value]; ok {
			return "failed", outcomeFailedSummary(value, f.ErrorReason)
		}
		if _, ok := outcomeSuccessValues[value]; ok {
			if f.Phase == "failed" {
				return "failed", outcomeFailedSummary(value, f.ErrorReason)
			}
			s := newOutcomeSummary("value")
			s.Value = value
			return "success", s
		}
		return "unknown", newOutcomeSummary("unknown")
	case f.Phase == "succeeded":
		if artifactsCount > 0 {
			s := newOutcomeSummary("success_artifacts")
			s.Artifacts = artifactsCount
			return "success", s
		}
		return "success", newOutcomeSummary("success")
	case f.Phase == "failed":
		return "failed", outcomeFailedSummary("", f.ErrorReason)
	default:
		return "unknown", newOutcomeSummary("unknown")
	}
}

func outcomeFromFacts(f outcomeFact, now int64) taskOutcomeDoc {
	urls := newOutcomeURLSet()
	outcomeCollectParamURLs(f.ParamsRaw, urls)
	outcomeURLsIn(f.Findings, urls)
	outcomeURLsIn(f.ResultSummary, urls)
	outcomeURLsIn(f.ErrorMessage, urls)
	if outcomeRepoRe.MatchString(f.Repo) {
		if f.PRNumber != "" {
			urls.add("https://github.com/" + f.Repo + "/pull/" + f.PRNumber)
		}
		if f.IssueNumber != "" {
			urls.add("https://github.com/" + f.Repo + "/issues/" + f.IssueNumber)
		}
	}
	links := make([]taskOutcomeLink, 0, len(urls.order))
	for _, u := range urls.order {
		links = append(links, outcomeLinkOf(u))
	}
	artifacts := make([]taskOutcomeArtifact, 0, len(f.Artifacts))
	for _, a := range f.Artifacts {
		artifacts = append(artifacts, taskOutcomeArtifact{
			Path:      a.path,
			SHA256:    a.sha256,
			TaskID:    f.Name,
			Namespace: f.Namespace,
			Href:      outcomeArtifactHref(f.Namespace, f.Name, a.sha256),
		})
	}
	kind, summary := outcomeKindAndSummary(f, len(artifacts))
	counts := taskOutcomeCounts{Total: 1}
	switch f.Phase {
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
	doc := taskOutcomeDoc{
		taskOutcomeCore: taskOutcomeCore{
			Kind:           kind,
			Tone:           outcomeKindTone(kind),
			Summary:        summary,
			Detail:         outcomeFirstNonEmpty(f.Findings, f.ErrorMessage, f.ResultSummary),
			Findings:       f.Findings,
			Error:          f.ErrorMessage,
			ResultSummary:  f.ResultSummary,
			RawOutcome:     f.OutcomeValue,
			ReasonCode:     f.ErrorReason,
			Links:          links,
			Artifacts:      artifacts,
			ArtifactsCount: len(artifacts),
			PrunedReasons:  []string{},
			PrunedItems:    []taskOutcomePrunedItem{},
			TaskID:         f.Name,
			Namespace:      f.Namespace,
			Capability:     f.Capability,
			Phase:          f.Phase,
			TraceUID:       f.TraceUID,
			Attempt:        f.Attempt,
			MaxAttempts:    f.MaxAttempts,
			DurationMs:     outcomeDurationMs([]outcomeFact{f}, now),
			Counts:         counts,
			Attention:      []taskOutcomeAttention{},
			RootCount:      1,
			NeedsHuman:     kind == "needs_human",
			Unknown:        kind == "unknown",
			PrimaryTaskID:  f.Name,
			IsTaskOutcome:  true,
		},
		Roots: []taskOutcomeRoot{},
	}
	return doc
}

func outcomeFirstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func outcomePickKind(list []taskOutcomeDoc, kind string) int {
	for i, x := range list {
		if x.Kind == kind {
			return i
		}
	}
	return -1
}

func outcomeAggregate(entries []outcomePair, now int64, traceUID, namespace string) taskOutcomeDoc {
	list := make([]taskOutcomeDoc, 0, len(entries))
	facts := make([]outcomeFact, 0, len(entries))
	for _, e := range entries {
		list = append(list, e.o)
		facts = append(facts, e.f)
	}
	primaryIdx := 0
	for _, want := range []string{"needs_human", "failed", "running", "pending", "unknown", "stopped"} {
		if idx := outcomePickKind(list, want); idx >= 0 {
			primaryIdx = idx
			break
		}
	}
	primary := list[primaryIdx]
	kind := primary.Kind
	summary := primary.Summary
	if kind == "success" {
		_, successValue := outcomeSuccessValues[primary.RawOutcome]
		if !(primary.RawOutcome != "" && successValue) {
			artifactCount := 0
			for _, x := range list {
				artifactCount += x.ArtifactsCount
			}
			if artifactCount > 0 {
				s := newOutcomeSummary("success_artifacts")
				s.Artifacts = artifactCount
				summary = s
			} else {
				summary = newOutcomeSummary("success")
			}
		}
	}
	counts := taskOutcomeCounts{Total: len(list)}
	for _, x := range list {
		counts.Succeeded += x.Counts.Succeeded
		counts.Failed += x.Counts.Failed
		counts.Running += x.Counts.Running
		counts.Pending += x.Counts.Pending
		counts.Stopped += x.Counts.Stopped
	}
	links := make([]taskOutcomeLink, 0)
	seenLinks := map[string]struct{}{}
	artifacts := make([]taskOutcomeArtifact, 0)
	seenArtifacts := map[string]struct{}{}
	for _, x := range list {
		for _, link := range x.Links {
			if _, ok := seenLinks[link.URL]; ok {
				continue
			}
			seenLinks[link.URL] = struct{}{}
			links = append(links, link)
		}
		for _, a := range x.Artifacts {
			key := a.Namespace + "/" + a.TaskID + "/" + a.SHA256 + "/" + a.Path
			if _, ok := seenArtifacts[key]; ok {
				continue
			}
			seenArtifacts[key] = struct{}{}
			artifacts = append(artifacts, a)
		}
	}
	firstText := func(pick func(taskOutcomeDoc) string) string {
		if v := pick(primary); v != "" {
			return v
		}
		for _, x := range list {
			if v := pick(x); v != "" {
				return v
			}
		}
		return ""
	}
	findings := firstText(func(x taskOutcomeDoc) string { return x.Findings })
	errorMessage := firstText(func(x taskOutcomeDoc) string { return x.Error })
	resultSummary := firstText(func(x taskOutcomeDoc) string { return x.ResultSummary })
	reasonCode := outcomeFirstNonEmpty(primary.ReasonCode, firstText(func(x taskOutcomeDoc) string { return x.ReasonCode }))
	attention := make([]taskOutcomeAttention, 0)
	for _, wanted := range []string{"needs_human", "failed", "unknown"} {
		for _, x := range list {
			if x.Kind != wanted {
				continue
			}
			attention = append(attention, taskOutcomeAttention{
				TaskID:     x.TaskID,
				Namespace:  x.Namespace,
				Capability: x.Capability,
				Phase:      x.Phase,
				Kind:       x.Kind,
				Tone:       x.Tone,
				Summary:    x.Summary,
				ReasonCode: x.ReasonCode,
				RawOutcome: x.RawOutcome,
			})
		}
	}
	attempt := primary.Attempt
	maxAttempts := primary.MaxAttempts
	if attempt == nil {
		hasAttempt := false
		var maxAttempt int
		for _, x := range list {
			if x.Attempt == nil {
				continue
			}
			if !hasAttempt || *x.Attempt > maxAttempt {
				maxAttempt = *x.Attempt
				hasAttempt = true
			}
		}
		if hasAttempt {
			v := maxAttempt
			attempt = &v
			hasMax := false
			var maxValue int
			for _, x := range list {
				if x.MaxAttempts == nil {
					continue
				}
				if !hasMax || *x.MaxAttempts > maxValue {
					maxValue = *x.MaxAttempts
					hasMax = true
				}
			}
			if hasMax {
				mv := maxValue
				maxAttempts = &mv
			} else {
				maxAttempts = nil
			}
		}
	}
	taskID := primary.TaskID
	namespaceOut := outcomeFirstNonEmpty(primary.Namespace, firstText(func(x taskOutcomeDoc) string { return x.Namespace }))
	traceUIDOut := traceUID
	if traceUIDOut == "" {
		traceUIDOut = firstText(func(x taskOutcomeDoc) string { return x.TraceUID })
	}
	return taskOutcomeDoc{
		taskOutcomeCore: taskOutcomeCore{
			Kind:           kind,
			Tone:           outcomeKindTone(kind),
			Summary:        summary,
			Detail:         outcomeFirstNonEmpty(findings, errorMessage, resultSummary),
			Findings:       findings,
			Error:          errorMessage,
			ResultSummary:  resultSummary,
			RawOutcome:     primary.RawOutcome,
			ReasonCode:     reasonCode,
			Links:          links,
			Artifacts:      artifacts,
			ArtifactsCount: len(artifacts),
			PrunedReasons:  []string{},
			PrunedItems:    []taskOutcomePrunedItem{},
			TaskID:         taskID,
			Namespace:      namespaceOut,
			Capability:     primary.Capability,
			Phase:          primary.Phase,
			TraceUID:       traceUIDOut,
			Attempt:        attempt,
			MaxAttempts:    maxAttempts,
			DurationMs:     outcomeDurationMs(facts, now),
			Counts:         counts,
			Attention:      attention,
			RootCount:      1,
			NeedsHuman:     kind == "needs_human",
			Unknown:        kind == "unknown",
			PrimaryTaskID:  taskID,
			IsTaskOutcome:  false,
		},
		Roots: []taskOutcomeRoot{},
	}
}

func outcomePrunedItems(events []*store.Event) []taskOutcomePrunedItem {
	items := make([]taskOutcomePrunedItem, 0)
	for _, e := range events {
		if !eventIsPruneFact(e) {
			continue
		}
		fact := eventPruneFactOf(e)
		if fact == nil {
			continue
		}
		var payload map[string]any
		if len(bytes.TrimSpace(e.Payload)) > 0 {
			if v, err := jsonutil.Value(e.Payload); err == nil {
				if m, ok := v.(map[string]any); ok {
					payload = m
				}
			}
		}
		target := outcomeText(payload["to"])
		if target == "" {
			target = outcomeText(payload["capability"])
		}
		item := taskOutcomePrunedItem{
			Code:   strings.TrimSpace(fact.Reason),
			Detail: strings.TrimSpace(fact.Detail),
			Target: target,
		}
		if item.Code == "" && item.Detail == "" {
			continue
		}
		items = append(items, item)
	}
	return items
}

func outcomeTriggerOf(events []*store.Event) outcomeTrigger {
	for _, e := range events {
		if e == nil {
			continue
		}
		source := e.Source
		if source == "" || source == store.EventPruneSource {
			continue
		}
		return outcomeTrigger{
			source:    source,
			eventType: outcomeFirstNonEmpty(strings.TrimSpace(e.Type), strings.TrimSpace(e.Reason)),
			origin:    eventOriginOf(e),
		}
	}
	return outcomeTrigger{}
}

func finishTraceOutcome(doc *taskOutcomeDoc, traceUID, namespace string, eventsCount int, trigger outcomeTrigger, prunedItems []taskOutcomePrunedItem) {
	if traceUID != "" {
		doc.TraceUID = traceUID
	}
	if namespace != "" {
		doc.Namespace = namespace
	}
	doc.EventsCount = eventsCount
	doc.Source = trigger.source
	doc.EventType = trigger.eventType
	doc.Origin = trigger.origin
	doc.PrunedItems = prunedItems
	doc.PrunedCount = len(prunedItems)
	reasons := make([]string, 0, len(prunedItems))
	for _, p := range prunedItems {
		if p.Code != "" {
			reasons = append(reasons, p.Code)
		}
	}
	doc.PrunedReasons = reasons
	needsHuman := doc.Kind == "needs_human"
	for _, r := range doc.Roots {
		if r.NeedsHuman {
			needsHuman = true
		}
	}
	unknown := doc.Kind == "unknown"
	for _, r := range doc.Roots {
		if r.Unknown {
			unknown = true
		}
	}
	doc.NeedsHuman = needsHuman
	doc.Unknown = unknown
}

func outcomeRootIndexOf(facts []outcomeFact, byName map[string]int, idx int) int {
	cur := idx
	seen := map[int]struct{}{}
	for {
		f := facts[cur]
		parent := f.ParentTaskID
		if parent == "" {
			return cur
		}
		parentIdx, ok := byName[parent]
		if !ok {
			return cur
		}
		if _, loop := seen[cur]; loop {
			return cur
		}
		seen[cur] = struct{}{}
		cur = parentIdx
	}
}

func outcomeForTrace(tasks []*store.Task, events []*store.Event, namespace, traceUID string, attemptIndexes map[string]int, now int64) taskOutcomeDoc {
	facts := make([]outcomeFact, 0, len(tasks))
	for _, t := range tasks {
		if t == nil {
			continue
		}
		facts = append(facts, outcomeFactOf(t, namespace, attemptIndexes[t.ID]))
	}
	prunedItems := outcomePrunedItems(events)
	trigger := outcomeTriggerOf(events)
	eventsCount := len(events)
	resolvedTraceUID := traceUID
	if resolvedTraceUID == "" {
		for _, f := range facts {
			if f.TraceUID != "" {
				resolvedTraceUID = f.TraceUID
				break
			}
		}
	}
	resolvedNamespace := namespace
	if resolvedNamespace == "" {
		for _, f := range facts {
			if f.Namespace != "" {
				resolvedNamespace = f.Namespace
				break
			}
		}
	}
	if len(facts) == 0 {
		base := taskOutcomeDoc{
			taskOutcomeCore: taskOutcomeCore{
				Links:         []taskOutcomeLink{},
				Artifacts:     []taskOutcomeArtifact{},
				PrunedReasons: []string{},
				PrunedItems:   []taskOutcomePrunedItem{},
				Attention:     []taskOutcomeAttention{},
				Summary:       newOutcomeSummary("unknown"),
			},
			Roots: []taskOutcomeRoot{},
		}
		if len(prunedItems) > 0 {
			first := prunedItems[0]
			base.Kind = "pruned"
			base.Tone = outcomeKindTone("pruned")
			if first.Code != "" {
				s := newOutcomeSummary("pruned")
				s.Reason = first.Code
				base.Summary = s
			} else {
				base.Summary = newOutcomeSummary("pruned_no_reason")
			}
			base.Detail = first.Detail
			base.ReasonCode = first.Code
		} else {
			base.Kind = "unknown"
			base.Tone = outcomeKindTone("unknown")
			base.Summary = newOutcomeSummary("unknown")
			base.Detail = ""
			base.ReasonCode = ""
		}
		finishTraceOutcome(&base, resolvedTraceUID, resolvedNamespace, eventsCount, trigger, prunedItems)
		return base
	}
	per := make([]taskOutcomeDoc, 0, len(facts))
	for _, f := range facts {
		per = append(per, outcomeFromFacts(f, now))
	}
	byName := make(map[string]int, len(facts))
	for i, f := range facts {
		if f.Name != "" {
			byName[f.Name] = i
		}
	}
	var groups [][]outcomePair
	groupIndex := map[int]int{}
	rootFacts := make([]outcomeFact, 0)
	for i := range facts {
		r := outcomeRootIndexOf(facts, byName, i)
		gi, ok := groupIndex[r]
		if !ok {
			gi = len(groups)
			groupIndex[r] = gi
			groups = append(groups, nil)
			rootFacts = append(rootFacts, facts[r])
		}
		groups[gi] = append(groups[gi], outcomePair{f: facts[i], o: per[i]})
	}
	rootEntries := make([]taskOutcomeDoc, 0, len(groups))
	for gi, entries := range groups {
		rootFact := rootFacts[gi]
		sorted := make([]outcomePair, len(entries))
		copy(sorted, entries)
		isRoot := func(p outcomePair) int {
			if p.f.Name != "" && p.f.Name == rootFact.Name {
				return 0
			}
			return 1
		}
		for i := 1; i < len(sorted); i++ {
			for j := i; j > 0 && isRoot(sorted[j]) < isRoot(sorted[j-1]); j-- {
				sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
			}
		}
		rootOutcome := outcomeAggregate(sorted, now, resolvedTraceUID, resolvedNamespace)
		rootOutcome.RootTaskID = outcomeFirstNonEmpty(rootFact.Name, rootOutcome.TaskID)
		rootOutcome.RootTaskCapability = rootFact.Capability
		rootOutcome.RootTaskPhase = rootFact.Phase
		rootEntries = append(rootEntries, rootOutcome)
	}
	if len(rootEntries) == 1 {
		only := rootEntries[0]
		only.Roots = []taskOutcomeRoot{}
		only.RootCount = 1
		finishTraceOutcome(&only, resolvedTraceUID, resolvedNamespace, eventsCount, trigger, prunedItems)
		return only
	}
	kinds := make([]string, 0, len(rootEntries))
	kindCounts := map[string]int{}
	for _, entry := range rootEntries {
		if _, ok := kindCounts[entry.Kind]; !ok {
			kinds = append(kinds, entry.Kind)
		}
		kindCounts[entry.Kind]++
	}
	parts := make([]taskOutcomeSummaryPart, 0, len(kinds))
	for _, k := range kinds {
		parts = append(parts, taskOutcomeSummaryPart{Kind: k, Count: kindCounts[k]})
	}
	topKind := "unknown"
	for _, k := range outcomeRankedKinds {
		if kindCounts[k] > 0 {
			topKind = k
			break
		}
	}
	overall := outcomeAggregate(perPairs(facts, per), now, resolvedTraceUID, resolvedNamespace)
	overall.Kind = "multi"
	switch topKind {
	case "failed":
		overall.Tone = "error"
	case "success":
		overall.Tone = "success"
	default:
		overall.Tone = "warn"
	}
	summary := newOutcomeSummary("multi")
	summary.RootCount = len(rootEntries)
	summary.Parts = parts
	overall.Summary = summary
	roots := make([]taskOutcomeRoot, 0, len(rootEntries))
	for _, entry := range rootEntries {
		roots = append(roots, taskOutcomeRoot{taskOutcomeCore: entry.taskOutcomeCore})
	}
	overall.Roots = roots
	overall.RootCount = len(rootEntries)
	finishTraceOutcome(&overall, resolvedTraceUID, resolvedNamespace, eventsCount, trigger, prunedItems)
	return overall
}

func perPairs(facts []outcomeFact, per []taskOutcomeDoc) []outcomePair {
	out := make([]outcomePair, 0, len(facts))
	for i := range facts {
		out = append(out, outcomePair{f: facts[i], o: per[i]})
	}
	return out
}

func outcomeForTask(t *store.Task, namespace string, attemptIndex int, now int64) taskOutcomeDoc {
	return outcomeFromFacts(outcomeFactOf(t, namespace, attemptIndex), now)
}
