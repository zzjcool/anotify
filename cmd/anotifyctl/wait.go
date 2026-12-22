package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultWaitTimeout = 60 * time.Second
	waitInitialDelay   = 200 * time.Millisecond
	waitMaxDelay       = 2 * time.Second
)

type waitTaskState struct {
	TaskID        string `json:"taskId"`
	Namespace     string `json:"namespace,omitempty"`
	Phase         string `json:"phase"`
	WaitingReason string `json:"waitingReason"`
	Terminal      bool   `json:"terminal"`
}

type waitResult struct {
	TimedOut bool            `json:"timedOut"`
	For      string          `json:"for,omitempty"`
	TraceID  string          `json:"traceId,omitempty"`
	Tasks    []waitTaskState `json:"tasks"`
}

type waitTaskDoc struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Status struct {
		Phase         string  `json:"phase"`
		WaitingReason *string `json:"waitingReason"`
	} `json:"status"`
}

type waitTraceDoc struct {
	Tasks []waitTaskDoc `json:"tasks"`
}

func parseWaitTimeout(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultWaitTimeout, nil
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return 0, fmt.Errorf("timeout must be positive")
		}
		return d, nil
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("timeout must be positive")
		}
		return time.Duration(secs) * time.Second, nil
	}
	return 0, fmt.Errorf("invalid timeout %q", raw)
}

func validWaitForPhase(phase string) bool {
	switch phase {
	case "completed", "succeeded", "failed", "cancelled", "abandoned":
		return true
	}
	return false
}

func terminalTaskPhase(phase string) bool {
	switch phase {
	case "succeeded", "failed", "cancelled", "abandoned":
		return true
	}
	return false
}

func waitTaskStateFromDoc(doc waitTaskDoc, fallbackID, fallbackNS string) waitTaskState {
	id := strings.TrimSpace(doc.Metadata.Name)
	if id == "" {
		id = fallbackID
	}
	ns := strings.TrimSpace(doc.Metadata.Namespace)
	if ns == "" {
		ns = fallbackNS
	}
	reason := ""
	if doc.Status.WaitingReason != nil {
		reason = *doc.Status.WaitingReason
	}
	phase := strings.TrimSpace(doc.Status.Phase)
	if phase == "" {
		phase = "unknown"
	}
	return waitTaskState{
		TaskID:        id,
		Namespace:     ns,
		Phase:         phase,
		WaitingReason: reason,
		Terminal:      terminalTaskPhase(phase),
	}
}

func waitFetchTask(ctx context.Context, client *controlClient, ns, taskID string) (waitTaskState, error) {
	path := "/v1/namespaces/" + url.PathEscape(ns) + "/tasks/" + url.PathEscape(taskID)
	status, body, err := client.do(ctx, "GET", path, nil, nil)
	if err != nil {
		return waitTaskState{}, err
	}
	if status != 200 {
		return waitTaskState{}, &controlAPIError{Status: status, Body: body}
	}
	var doc waitTaskDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return waitTaskState{}, fmt.Errorf("decode task response: %w", err)
	}
	return waitTaskStateFromDoc(doc, taskID, ns), nil
}

func waitFetchTraceTasks(ctx context.Context, client *controlClient, ns, traceID string) ([]waitTaskState, error) {
	path := "/v1/namespaces/" + url.PathEscape(ns) + "/traces/" + url.PathEscape(traceID)
	status, body, err := client.do(ctx, "GET", path, nil, nil)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, &controlAPIError{Status: status, Body: body}
	}
	var doc waitTraceDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode trace response: %w", err)
	}
	states := make([]waitTaskState, 0, len(doc.Tasks))
	for _, task := range doc.Tasks {
		states = append(states, waitTaskStateFromDoc(task, "", ns))
	}
	return states, nil
}

func waitContextExpired(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func waitSleep(ctx context.Context, delay *time.Duration) bool {
	d := *delay
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		if d > remaining {
			d = remaining
		}
	}
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	}
	*delay = *delay * 3 / 2
	if *delay > waitMaxDelay {
		*delay = waitMaxDelay
	}
	return true
}

func waitForTaskIDs(ctx context.Context, client *controlClient, ns string, ids []string, forPhase string) (waitResult, error) {
	res := waitResult{For: forPhase, Tasks: make([]waitTaskState, 0, len(ids))}
	if len(ids) == 0 {
		return res, nil
	}
	seen := map[string]bool{}
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return res, nil
	}
	states := make([]waitTaskState, len(unique))
	pending := make([]bool, len(unique))
	for i, id := range unique {
		states[i] = waitTaskState{TaskID: id, Namespace: ns, Phase: "unknown"}
		pending[i] = true
	}
	delay := waitInitialDelay
	for {
		allDone := true
		for i := range unique {
			if !pending[i] {
				continue
			}
			state, err := waitFetchTask(ctx, client, ns, unique[i])
			if err != nil {
				if waitContextExpired(ctx, err) {
					res.Tasks = states
					res.TimedOut = true
					return res, nil
				}
				res.Tasks = states
				return res, err
			}
			states[i] = state
			if state.Terminal {
				pending[i] = false
			} else {
				allDone = false
			}
		}
		if allDone {
			res.Tasks = states
			return res, nil
		}
		if !waitSleep(ctx, &delay) {
			res.Tasks = states
			res.TimedOut = true
			return res, nil
		}
	}
}

func waitForTrace(ctx context.Context, client *controlClient, ns, traceID string) (waitResult, error) {
	res := waitResult{TraceID: traceID, Tasks: []waitTaskState{}}
	delay := waitInitialDelay
	for {
		states, err := waitFetchTraceTasks(ctx, client, ns, traceID)
		if err != nil {
			if waitContextExpired(ctx, err) {
				res.TimedOut = true
				return res, nil
			}
			return res, err
		}
		res.Tasks = states
		allTerminal := true
		for _, state := range states {
			if !state.Terminal {
				allTerminal = false
				break
			}
		}
		if allTerminal {
			return res, nil
		}
		if !waitSleep(ctx, &delay) {
			res.TimedOut = true
			return res, nil
		}
	}
}

func waitExitCode(res waitResult, forPhase string, trace bool) int {
	if res.TimedOut {
		return exitWaitTimeout
	}
	if trace {
		for _, state := range res.Tasks {
			if state.Phase != "succeeded" {
				if state.Phase == "failed" || state.Phase == "cancelled" || state.Phase == "abandoned" {
					return exitTaskFailed
				}
				return exitCommandFailed
			}
		}
		return exitOK
	}
	if forPhase == "" {
		forPhase = "completed"
	}
	for _, state := range res.Tasks {
		matched := state.Phase == forPhase || (forPhase == "completed" && state.Phase == "succeeded")
		if matched {
			continue
		}
		if state.Phase == "failed" || state.Phase == "cancelled" || state.Phase == "abandoned" {
			return exitTaskFailed
		}
		return exitCommandFailed
	}
	return exitOK
}

func emitWaitResult(out, errOut io.Writer, st *cliState, res waitResult) {
	if boolFlag(st, "json") {
		raw, err := json.Marshal(res)
		if err != nil {
			fmt.Fprintf(errOut, "anotifyctl wait: %v\n", err)
			return
		}
		writeSuccessOutput(out, st, raw)
		return
	}
	shown := 0
	for _, state := range res.Tasks {
		if res.TimedOut && state.Terminal {
			continue
		}
		fmt.Fprintf(out, "%s phase=%s waitingReason=%s terminal=%t\n", state.TaskID, state.Phase, state.WaitingReason, state.Terminal)
		shown++
	}
	if res.TraceID != "" {
		fmt.Fprintf(out, "traceId=%s timedOut=%t\n", res.TraceID, res.TimedOut)
	}
	if res.TimedOut {
		if shown == 0 {
			fmt.Fprintln(errOut, "anotifyctl wait: timed out before any task state was available")
		} else {
			fmt.Fprintln(errOut, "anotifyctl wait: timed out with unfinished tasks")
		}
	}
}

func runWaitCommand(st *cliState, out, errOut io.Writer) (bool, int) {
	key := strings.Join(st.pathNames, " ")
	if key != "wait task" && key != "wait trace" {
		return false, 0
	}
	ns, err := resolveWriteNamespace(st)
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	if len(st.args) != 1 || strings.TrimSpace(st.args[0]) == "" {
		fmt.Fprintf(errOut, "anotifyctl %s: exactly one target ID is required\n", key)
		return true, exitUsage
	}
	targetID := strings.TrimSpace(st.args[0])
	timeout, err := parseWaitTimeout(st.flags["timeout"])
	if err != nil {
		fmt.Fprintf(errOut, "anotifyctl %s: %v\n", key, err)
		return true, exitUsage
	}
	forPhase := "completed"
	if key == "wait task" {
		if raw := strings.TrimSpace(st.flags["for"]); raw != "" {
			if !validWaitForPhase(raw) {
				fmt.Fprintf(errOut, "anotifyctl wait task: invalid --for phase %q\n", raw)
				return true, exitUsage
			}
			forPhase = raw
		}
	}
	client, ok := openWriteClient(st, key, out, errOut)
	if !ok {
		return true, exitUsage
	}
	defer client.close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if key == "wait task" {
		res, err := waitForTaskIDs(ctx, client, ns, []string{targetID}, forPhase)
		if err != nil {
			return true, handleControlError(st, out, errOut, key, err)
		}
		emitWaitResult(out, errOut, st, res)
		return true, waitExitCode(res, forPhase, false)
	}
	res, err := waitForTrace(ctx, client, ns, targetID)
	if err != nil {
		return true, handleControlError(st, out, errOut, key, err)
	}
	emitWaitResult(out, errOut, st, res)
	return true, waitExitCode(res, "", true)
}
