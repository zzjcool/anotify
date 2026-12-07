package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"
)

func seedMultiNSEnv(t *testing.T, nsCount int) (*DB, []string) {
	t.Helper()
	ctx := context.Background()
	db := newTestDB(t)
	primary, _ := newTestNS(t, db)
	ids := []string{primary}
	for i := 1; i < nsCount; i++ {
		ids = append(ids, newTestExtraNS(t, db, fmt.Sprintf("multins-%02d", i)))
	}
	t.Helper()
	base := Now() - 500
	for i := 0; i < 6; i++ {
		for _, nsID := range ids {
			e := &Event{
				ID:          fmt.Sprintf("evt_%s_%02d", nsID, i),
				NamespaceID: nsID,
				TraceID:     fmt.Sprintf("tr_%02d", i%3),
				Source:      "github",
				Type:        "push",
				CreatedAt:   base + int64(i/2),
			}
			if _, err := db.InsertEvent(ctx, e, e.CreatedAt, 0); err != nil {
				t.Fatalf("insert event: %v", err)
			}
		}
	}
	return db, ids
}

func mergePerNamespace(nsIDs []string, groups map[string][]*Event) []*Event {
	out := make([]*Event, 0, len(nsIDs))
	for _, nsID := range nsIDs {
		out = append(out, groups[nsID]...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	return out
}

func eventIDs(rows []*Event) []string {
	out := make([]string, 0, len(rows))
	for _, e := range rows {
		out = append(out, e.ID)
	}
	return out
}

func TestListEventsInNamespacesMatchesPerNamespaceMerge(t *testing.T) {
	ctx := context.Background()
	db, nsIDs := seedMultiNSEnv(t, 3)

	groups := map[string][]*Event{}
	for _, nsID := range nsIDs {
		got, err := db.ListEventsWithOrigin(ctx, nsID, "", "", "", 500)
		if err != nil {
			t.Fatalf("list events %s: %v", nsID, err)
		}
		groups[nsID] = got
	}
	want := eventIDs(mergePerNamespace(nsIDs, groups))

	for _, limit := range []int{3, 18, 100} {
		got, err := db.ListEventsInNamespaces(ctx, nsIDs, "", "", "", limit)
		if err != nil {
			t.Fatalf("list events in namespaces: %v", err)
		}
		bound := limit
		if bound > len(want) {
			bound = len(want)
		}
		if len(got) != bound {
			t.Fatalf("limit=%d 回 %d 行，want %d", limit, len(got), bound)
		}
		if fmt.Sprint(eventIDs(got)) != fmt.Sprint(want[:bound]) {
			t.Fatalf("limit=%d 的行序与逐 ns 归并不一致：\n got %v\nwant %v", limit, eventIDs(got), want[:bound])
		}
	}

	all, err := db.ListEventsInNamespaces(ctx, nsIDs, "", "", "", 500)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if fmt.Sprint(eventIDs(all)) != fmt.Sprint(want) {
		t.Fatalf("全量行序不一致：\n got %v\nwant %v", eventIDs(all), want)
	}

	last := all[len(all)-1]
	if next, err := db.ListEventsBeforeInNamespaces(ctx, nsIDs, "", "", "", last.CreatedAt, last.ID, 5); err != nil {
		t.Fatalf("page: %v", err)
	} else if len(next) != 0 {
		t.Fatalf("最旧一行之后不该还有行：%v", eventIDs(next))
	}
	mid := all[6]
	next, err := db.ListEventsBeforeInNamespaces(ctx, nsIDs, "", "", "", mid.CreatedAt, mid.ID, 5)
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if fmt.Sprint(eventIDs(next)) != fmt.Sprint(want[7:12]) {
		t.Fatalf("游标页行序不一致：\n got %v\nwant %v", eventIDs(next), want[7:12])
	}

	if _, err := db.ListEventsInNamespaces(ctx, []string{AllNamespaces}, "", "", "", 10); !errors.Is(err, ErrNamespaceRequired) {
		t.Fatalf("AllNamespaces 元素应报 ErrNamespaceRequired, got %v", err)
	}
	if got, err := db.ListEventsInNamespaces(ctx, nil, "", "", "", 10); err != nil || len(got) != 0 {
		t.Fatalf("空列表 = %v / %v, want 空切片", got, err)
	}
}

func TestSummarizeTracesInNamespacesMatchesPerNamespace(t *testing.T) {
	ctx := context.Background()
	db, nsIDs := seedMultiNSEnv(t, 2)
	for _, nsID := range nsIDs {
		seedSummaryTask(t, db, nsID, v4Cap(t, db, nsID, "multins-cap", 1).ID, "multins-cap", "tr_00")
		seedSummaryPrune(t, db, nsID, "tr_01", "param_missing", "需要 n", 100)
	}

	got, err := db.SummarizeTracesInNamespaces(ctx, nsIDs, []string{"tr_00", "tr_01", "tr_02"})
	if err != nil {
		t.Fatalf("summarize in namespaces: %v", err)
	}
	for _, nsID := range nsIDs {
		want, werr := db.SummarizeTraces(ctx, nsID, []string{"tr_00", "tr_01", "tr_02"})
		if werr != nil {
			t.Fatalf("summarize %s: %v", nsID, werr)
		}
		if len(got[nsID]) != len(want) {
			t.Fatalf("%s 的跨 ns 摘要条数不一致：\n got %v\nwant %v", nsID, got[nsID], want)
		}
		for traceID, w := range want {
			g := got[nsID][traceID]
			if g.Tasks != w.Tasks || fmt.Sprint(eventIDs(g.RouteEvents)) != fmt.Sprint(eventIDs(w.RouteEvents)) {
				t.Fatalf("%s/%s 的跨 ns 摘要与逐 ns 不一致：\n got %+v\nwant %+v", nsID, traceID, g, w)
			}
		}
	}
	if len(got) != len(nsIDs) {
		t.Fatalf("跨 ns 摘要回 %d 个命名空间，want %d", len(got), len(nsIDs))
	}

	sums, err := db.SummarizeTraces(ctx, nsIDs[0], []string{"tr_missing"})
	if err != nil {
		t.Fatalf("summarize missing trace: %v", err)
	}
	if sums == nil {
		t.Fatal("SummarizeTraces 无命中时返回了 nil map（旧实现恒为空 map，调用方会以为查询失败）")
	}

	empty, err := db.SummarizeTracesInNamespaces(ctx, nsIDs, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("空 traceId 列表 = %v / %v, want 空 map", empty, err)
	}
}

func TestAuthorizeNamespacesMatchesSingleEntry(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	other := newTestExtraNS(t, db, "authz-batch-b")
	user := &User{ID: NewUserID(), Username: "u-" + NewUserID(), CreatedAt: Now()}
	if _, err := db.RegisterUser(ctx, user); err != nil {
		t.Fatalf("register user: %v", err)
	}

	if err := db.AuthorizeNamespaces(ctx, user.ID, []string{nsID, other}); err != nil {
		t.Fatalf("AuthorizeNamespaces(已存在) err = %v, want nil", err)
	}
	if err := db.AuthorizeNamespaces(ctx, user.ID, nil); err != nil {
		t.Fatalf("空列表不该报错: %v", err)
	}
	for _, tc := range []struct {
		name string
		user string
		ids  []string
		want error
	}{
		{"空 user", "", []string{nsID}, ErrAuthRequired},
		{"不存在的 user", "usr_missing", []string{nsID}, ErrAuthRequired},
		{"不存在的 ns", user.ID, []string{nsID, "ns_missing"}, ErrNamespaceNotFound},
		{"空串元素", user.ID, []string{nsID, ""}, ErrNamespaceRequired},
		{"通配元素", user.ID, []string{AllNamespaces}, ErrNamespaceRequired},
	} {
		if err := db.AuthorizeNamespaces(ctx, tc.user, tc.ids); !errors.Is(err, tc.want) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestCountTasksByPhaseByNamespaceMatchesSingleEntry(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	nsA, capA := statsAllExtraNS(t, db, "phase-batch-a")
	nsB, capB := statsAllExtraNS(t, db, "phase-batch-b")
	seedStatsAllTasks(t, db, nsA, capA, TaskPending, TaskRunning, TaskSucceeded)
	seedStatsAllTasks(t, db, nsB, capB, TaskFailed)

	got, err := db.CountTasksByPhaseByNamespace(ctx, []string{nsA, nsB})
	if err != nil {
		t.Fatalf("count by namespace: %v", err)
	}
	for _, nsID := range []string{nsA, nsB} {
		want, werr := db.CountTasksByPhase(ctx, nsID, "")
		if werr != nil {
			t.Fatalf("count %s: %v", nsID, werr)
		}
		if fmt.Sprint(got[nsID]) != fmt.Sprint(want) {
			t.Fatalf("%s 的批量相位计数与单 ns 不一致：\n got %v\nwant %v", nsID, got[nsID], want)
		}
	}
	if _, err := db.CountTasksByPhaseByNamespace(ctx, []string{AllNamespaces}); !errors.Is(err, ErrNamespaceRequired) {
		t.Fatalf("AllNamespaces 元素应报 ErrNamespaceRequired, got %v", err)
	}
}

func TestEventCrossNamespaceQueriesStayBoundedPerNamespace(t *testing.T) {
	db, nsIDs := seedMultiNSEnv(t, 10)
	if _, err := db.ExecContext(context.Background(), "ANALYZE"); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	spread := []string{nsIDs[0], nsIDs[3], nsIDs[9]}

	for _, tc := range []struct {
		name string
		ids  []string
	}{
		{"单 ns", spread[:1]},
		{"2 ns", spread[:2]},
		{"10 ns", nsIDs},
	} {
		for _, form := range []struct {
			name  string
			query func() (string, []any)
		}{
			{"list", func() (string, []any) { return eventListQuery(tc.ids, "", "", "", 51) }},
			{"page", func() (string, []any) {
				return eventPageQuery(tc.ids, "", "", "", math.MaxInt64, "", 51)
			}},
		} {
			t.Run(tc.name+"/"+form.name, func(t *testing.T) {
				q, args := form.query()
				if got := strings.Count(q, "FROM events"); got != len(tc.ids) {
					t.Fatalf("语句里 %d 段 events 查询，want %d（每 ns 一段有界子查询）:\n%s", got, len(tc.ids), q)
				}
				if got := strings.Count(q, "LIMIT ?"); got != len(tc.ids) {
					t.Fatalf("语句里 %d 个 LIMIT，want %d（每段各一个 = 读入量有界）:\n%s", got, len(tc.ids), q)
				}
				plan := strings.Join(explainQueryPlan(t, db, q, args...), "\n")
				t.Logf("%s 的计划（sqlite_stat1 已刷新，计划不许翻成 SCAN events）：\n%s", tc.name, plan)
				if got := strings.Count(plan, "SEARCH events USING INDEX idx_events_retention"); got != len(tc.ids) {
					t.Fatalf("计划里 %d 次 idx_events_retention 点查，want %d（每 ns 一次 = 不扫全表）:\n%s",
						got, len(tc.ids), plan)
				}
				if strings.Contains(plan, "SCAN events") {
					t.Fatalf("计划里有 events 全扫（会随事件量线性变慢）:\n%s", plan)
				}
				if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
					t.Fatalf("计划里有全局排序（= 把所有匹配行收进排序器）:\n%s", plan)
				}
			})
		}
	}

	ctx := context.Background()
	got, err := db.ListEventsInNamespaces(ctx, nsIDs, "", "", "", 3)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("limit=3 回 %d 行（10 ns × 6 行数据），want 3：归并后必须截到 limit", len(got))
	}
}
