package server

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func TestTaskResourceEventFiltersFailedCountAndCursorBinding(t *testing.T) {
	env := newTaskResEnv(t)
	base := store.Now() - 200
	now := base + 400
	env.deps.Now = func() int64 { return now * 1000 }
	failedTrace := "trace_filter_failed"
	failedID := env.seedEvent(env.ns, failedTrace, "github", "push", `{}`, "", base)
	routeID := env.seedEvent(env.ns, failedTrace, store.EventPruneSource, "param_missing",
		`{"reason":"param_missing","detail":"missing"}`, store.EventReasonPruned, base+1)
	testTrace := "trace_filter_test"
	testID := env.seedEvent(env.ns, testTrace, "github", "manual.test", `{}`, "", base+2)
	if _, err := env.db.Exec(`UPDATE events SET origin = ? WHERE id = ?`, store.EventOriginTest, testID); err != nil {
		t.Fatalf("mark test origin: %v", err)
	}
	okTrace := "trace_filter_ok"
	okID := env.seedEvent(env.ns, okTrace, "cron", "schedule.tick", `{}`, "", base+3)
	oldID := env.seedEvent(env.ns, okTrace, "cron", "schedule.old", `{}`, "", base-7200)
	env.insertTask(seededTask{trace: failedTrace, phase: store.TaskFailed})
	env.insertTask(seededTask{trace: okTrace, phase: store.TaskSucceeded})

	eventPath := "/v1/namespaces/" + env.ns + "/events"
	uids := func(doc map[string]any) map[string]bool {
		t.Helper()
		out := map[string]bool{}
		for _, item := range trArray(t, doc, "items") {
			out[trString(t, item.(map[string]any), "metadata", "uid")] = true
		}
		return out
	}
	queryList := func(path string) map[string]any {
		t.Helper()
		return trWant(t, env.do(http.MethodGet, path, nil), http.StatusOK)
	}

	def := queryList(eventPath)
	if got := uids(def); len(got) != 3 || got[routeID] || got[testID] || !got[failedID] || !got[okID] || !got[oldID] {
		t.Fatalf("default event stream = %v, want external non-route {failed, ok, old}", got)
	}
	all := queryList(eventPath + "?category=all")
	if got := uids(all); len(got) != 5 || !got[routeID] || !got[testID] || !got[failedID] || !got[okID] || !got[oldID] {
		t.Fatalf("category=all = %v, want all 5 rows", got)
	}
	if pruned := trObject(t, findEventRow(t, def, failedID), "status")["pruned"]; pruned == nil {
		t.Fatal("default stream sees no route row, representative pruned must be present")
	}
	if pruned := trObject(t, findEventRow(t, all, failedID), "status")["pruned"]; pruned != nil {
		t.Fatalf("category=all response contains the route row, representative pruned must be nil: %v", pruned)
	}
	if pruned := trObject(t, findEventRow(t, all, routeID), "status")["pruned"]; pruned == nil {
		t.Fatal("route observation row must carry its own pruned reason")
	}
	originSource := queryList(eventPath + "?origin=source")
	if pruned := trObject(t, findEventRow(t, originSource, failedID), "status")["pruned"]; pruned != nil {
		t.Fatalf("origin=source response contains route rows, representative pruned must be nil: %v", pruned)
	}
	if findEventRow(t, originSource, routeID) == nil {
		t.Fatal("origin=source must include origin=source route observation rows")
	}
	if got := uids(queryList(eventPath + "?category=route")); len(got) != 1 || !got[routeID] {
		t.Fatalf("category=route = %v, want route row", got)
	}
	if got := uids(queryList(eventPath + "?category=test")); len(got) != 1 || !got[testID] {
		t.Fatalf("category=test = %v, want test row", got)
	}
	if got := uids(queryList(eventPath + "?category=source")); len(got) != 3 || got[routeID] || got[testID] {
		t.Fatalf("category=source = %v, want external source rows", got)
	}
	if got := uids(queryList(eventPath + "?origin=route")); len(got) != 1 || !got[routeID] {
		t.Fatalf("origin=route alias = %v, want route row", got)
	}
	if got := uids(queryList(eventPath + "?origin=all")); len(got) != 5 {
		t.Fatalf("origin=all alias = %v, want all 5 rows", got)
	}
	if got := uids(queryList(eventPath + "?kind=test")); len(got) != 1 || !got[testID] {
		t.Fatalf("kind=test alias = %v, want test row", got)
	}

	failedOnly := queryList(eventPath + "?status=failed")
	if got := uids(failedOnly); len(got) != 1 || !got[failedID] {
		t.Fatalf("status=failed default category = %v, want failed delivery row only", got)
	}
	failedAll := queryList(eventPath + "?status=failed&category=all")
	if got := uids(failedAll); len(got) != 2 || !got[failedID] || !got[routeID] {
		t.Fatalf("status=failed&category=all = %v, want failed trace rows", got)
	}
	failedRow := findEventRow(t, failedOnly, failedID)
	if got := trNumber(t, failedRow, "status", "failedCount"); got != 1 {
		t.Fatalf("failed row status.failedCount = %v, want 1", got)
	}
	okRow := findEventRow(t, queryList(eventPath+"?category=all"), okID)
	if got := trNumber(t, okRow, "status", "failedCount"); got != 0 {
		t.Fatalf("ok row status.failedCount = %v, want 0", got)
	}

	recent := queryList(eventPath + "?category=all&range=1h")
	if got := uids(recent); len(got) != 4 || got[oldID] {
		t.Fatalf("range=1h = %v, want 4 recent rows without old", got)
	}
	window := queryList(eventPath + "?category=all&since=" + strconv.FormatInt(base+1, 10) + "&until=" + strconv.FormatInt(base+2, 10))
	if got := uids(window); len(got) != 2 || !got[routeID] || !got[testID] {
		t.Fatalf("since/until window = %v, want route+test", got)
	}
	fromTo := queryList(eventPath + "?category=all&from=" + strconv.FormatInt(base+2, 10) + "&to=" + strconv.FormatInt(base+3, 10))
	if got := uids(fromTo); len(got) != 2 || !got[testID] || !got[okID] {
		t.Fatalf("from/to alias window = %v, want test+ok", got)
	}

	failedTraceView := queryList("/v1/namespaces/" + env.ns + "/traces/" + failedTrace)
	for _, item := range trArray(t, failedTraceView, "events") {
		row := item.(map[string]any)
		if got := trNumber(t, row, "status", "failedCount"); got != 1 {
			t.Fatalf("trace view failedCount = %v, want 1 for every row in trace", got)
		}
	}

	for _, q := range []string{
		"?category=bogus",
		"?status=bogus",
		"?range=bogus",
		"?since=yesterday",
		"?until=yesterday",
		"?since=100&until=99",
		"?origin=bogus",
	} {
		trReason(t, env.do(http.MethodGet, eventPath+q, nil), http.StatusBadRequest, reasonValueInvalid)
	}
	trReason(t, env.do(http.MethodGet, eventPath+"?bogus=1", nil), http.StatusBadRequest, reasonUnknownField)

	console := consoleEventsPath + "?namespace=" + env.nsSlug
	consoleAll := queryList(console + "&category=all&limit=1")
	cursor := trString(t, consoleAll, "metadata", "continue")
	if cursor == "" {
		t.Fatal("console events category=all limit=1 should return continue")
	}
	queryList(console + "&category=all&limit=1&continue=" + url.QueryEscape(cursor))
	trReason(t, env.do(http.MethodGet,
		console+"&category=route&limit=1&continue="+url.QueryEscape(cursor), nil),
		http.StatusBadRequest, reasonBadRequest)
	trReason(t, env.do(http.MethodGet,
		console+"&category=all&status=failed&limit=1&continue="+url.QueryEscape(cursor), nil),
		http.StatusBadRequest, reasonBadRequest)
	consoleFailed := queryList(console + "&status=failed&category=all")
	if got := uids(consoleFailed); len(got) != 2 || !got[failedID] || !got[routeID] {
		t.Fatalf("console status=failed&category=all = %v, want failed rows", got)
	}
	if pruned := trObject(t, findEventRow(t, consoleFailed, failedID), "status")["pruned"]; pruned != nil {
		t.Fatalf("console category=all sees route rows, representative pruned must be nil: %v", pruned)
	}
	consoleRange := queryList(console + "&category=all&range=1h&limit=1")
	rangeCursor := trString(t, consoleRange, "metadata", "continue")
	if rangeCursor == "" {
		t.Fatal("console events range=1h limit=1 should return continue")
	}
	if got := uids(queryList(console + "&category=all&range=1h&limit=1&continue=" + url.QueryEscape(rangeCursor))); len(got) != 1 {
		t.Fatalf("console range page 2 = %v, want 1 row", got)
	}
	trReason(t, env.do(http.MethodGet,
		console+"&category=all&range=24h&limit=1&continue="+url.QueryEscape(rangeCursor), nil),
		http.StatusBadRequest, reasonBadRequest)
	now += 3600
	if got := uids(queryList(console + "&category=all&range=1h&limit=1&continue=" + url.QueryEscape(rangeCursor))); len(got) != 1 {
		t.Fatalf("range cursor must keep the first-page absolute window after clock advance, got %v", got)
	}
	sinceRaw := strconv.FormatInt(base, 10)
	untilRaw := strconv.FormatInt(base+2, 10)
	windowPath := console + "&category=all&since=" + sinceRaw + "&until=" + untilRaw + "&limit=1"
	windowCursor := trString(t, queryList(windowPath), "metadata", "continue")
	if windowCursor == "" {
		t.Fatal("console events since/until limit=1 should return continue")
	}
	if got := uids(queryList(windowPath + "&continue=" + url.QueryEscape(windowCursor))); len(got) != 1 {
		t.Fatalf("console window page 2 = %v, want 1 row", got)
	}
	trReason(t, env.do(http.MethodGet,
		console+"&category=all&since="+strconv.FormatInt(base+1, 10)+"&until="+untilRaw+"&limit=1&continue="+url.QueryEscape(windowCursor), nil),
		http.StatusBadRequest, reasonBadRequest)
	trReason(t, env.do(http.MethodGet,
		console+"&category=all&since="+sinceRaw+"&until="+strconv.FormatInt(base+3, 10)+"&limit=1&continue="+url.QueryEscape(windowCursor), nil),
		http.StatusBadRequest, reasonBadRequest)
	trReason(t, env.do(http.MethodGet, console+"&category=bogus", nil), http.StatusBadRequest, reasonValueInvalid)
}
