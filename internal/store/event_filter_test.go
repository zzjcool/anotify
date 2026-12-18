package store

import (
	"context"
	"errors"
	"math"
	"testing"
)

func seedEventFilterTask(t *testing.T, db *DB, nsID, capID, traceID, phase string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO tasks
		(id, namespace_id, trace_id, capability_id, capability, version, digest, params, phase, created_at)
		VALUES (?, ?, ?, ?, 'filter-cap', 1, 'sha256:seed', '{}', ?, ?)`,
		NewTaskID(), nsID, traceID, capID, phase, Now())
}

func TestListEventsFilteredCategoriesTimeAndFailed(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	nsID, _ := newTestNS(t, db)
	capID := v4Cap(t, db, nsID, "filter-cap", 1)
	seedPageEvents(t, db, nsID)
	if _, err := db.InsertEvent(ctx, &Event{
		ID: "evt_filter_test_origin", NamespaceID: nsID, TraceID: "trace_c",
		Source: "github", Type: "manual.test", Origin: EventOriginTest, CreatedAt: 1010,
	}, 1010, 0); err != nil {
		t.Fatalf("seed test origin event: %v", err)
	}
	seedEventFilterTask(t, db, nsID, capID.ID, "trace_a", TaskFailed)
	seedEventFilterTask(t, db, nsID, capID.ID, "trace_b", TaskSucceeded)

	ids := func(rows []*Event) map[string]bool {
		out := map[string]bool{}
		for _, r := range rows {
			out[r.ID] = true
		}
		return out
	}
	check := func(name string, filter EventFilter, want int, require map[string]bool) {
		t.Helper()
		got, err := db.ListEventsFiltered(ctx, nsID, filter, 50)
		if err != nil {
			t.Fatalf("%s list: %v", name, err)
		}
		if len(got) != want {
			t.Fatalf("%s list = %d rows, want %d (%v)", name, len(got), want, ids(got))
		}
		gotSet := ids(got)
		for id := range require {
			if !gotSet[id] {
				t.Fatalf("%s missing required id %s (got %v)", name, id, gotSet)
			}
		}
		page, err := db.ListEventsBeforeFilteredInNamespaces(ctx, []string{nsID}, filter, math.MaxInt64, "", 50)
		if err != nil {
			t.Fatalf("%s page: %v", name, err)
		}
		if len(page) != len(got) {
			t.Fatalf("%s page len = %d, want %d", name, len(page), len(got))
		}
		for i := range got {
			if page[i].ID != got[i].ID {
				t.Fatalf("%s page[%d]=%s, list[%d]=%s", name, i, page[i].ID, i, got[i].ID)
			}
		}
	}

	check("default legacy", EventFilter{}, 8, nil)
	check("category source", EventFilter{Category: EventCategorySource}, 8, nil)
	check("category test", EventFilter{Category: EventCategoryTest}, 1, map[string]bool{"evt_filter_test_origin": true})
	check("category route", EventFilter{Category: EventCategoryRoute}, 2, map[string]bool{"evt_prune_00": true, "evt_prune_01": true})
	check("category all", EventFilter{Category: EventCategoryAll}, 11, map[string]bool{"evt_filter_test_origin": true, "evt_prune_00": true})
	check("failed source", EventFilter{Category: EventCategorySource, FailedOnly: true}, 3, map[string]bool{"evt_seed_00": true})
	check("failed all", EventFilter{Category: EventCategoryAll, FailedOnly: true}, 4, map[string]bool{"evt_prune_00": true, "evt_seed_00": true})
	check("since until", EventFilter{Category: EventCategoryAll, Since: 1005, Until: 1006}, 2, map[string]bool{"evt_seed_05": true, "evt_seed_06": true})
	check("trace all", EventFilter{Category: EventCategoryAll, TraceID: "trace_a"}, 4, map[string]bool{"evt_seed_00": true, "evt_seed_06": true})
	check("trace route", EventFilter{Category: EventCategoryRoute, TraceID: "trace_a"}, 1, map[string]bool{"evt_prune_00": true})
	check("origin test", EventFilter{Origin: EventOriginTest}, 1, map[string]bool{"evt_filter_test_origin": true})
	check("origin source keeps route", EventFilter{Origin: EventOriginSource}, 10, map[string]bool{"evt_prune_00": true, "evt_seed_00": true})

	multi, err := db.ListEventsFilteredInNamespaces(ctx, []string{nsID}, EventFilter{Category: EventCategoryAll}, 50)
	if err != nil || len(multi) != 11 {
		t.Fatalf("multi default = %d / %v, want 11", len(multi), err)
	}
	allNS, err := db.ListEventsFiltered(ctx, AllNamespaces, EventFilter{}, 10)
	if !errors.Is(err, ErrNamespaceRequired) || allNS != nil {
		t.Fatalf("AllNamespaces should reject, got %v / %v", allNS, err)
	}
	if _, err := db.ListEventsFiltered(ctx, nsID, EventFilter{Category: "bogus"}, 10); err == nil {
		t.Fatal("invalid category should reject")
	}
	if _, err := db.ListEventsFiltered(ctx, nsID, EventFilter{Origin: "bogus"}, 10); err == nil {
		t.Fatal("invalid origin should reject")
	}
}

func TestListEventsFilteredInNamespacesAcrossNamespaces(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	nsA, _ := newTestNS(t, db)
	nsB := newTestExtraNS(t, db, "filter-ns-b")
	capA := v4Cap(t, db, nsA, "filter-cap-a", 1)
	capB := v4Cap(t, db, nsB, "filter-cap-b", 1)
	insert := func(e *Event) {
		t.Helper()
		if _, err := db.InsertEvent(ctx, e, e.CreatedAt, 0); err != nil {
			t.Fatalf("insert %s: %v", e.ID, err)
		}
	}
	insert(&Event{ID: "evt_a", NamespaceID: nsA, TraceID: "tr_a", Source: "github", Type: "push", CreatedAt: 100})
	insert(&Event{ID: "evt_b", NamespaceID: nsB, TraceID: "tr_b", Source: "github", Type: "push", CreatedAt: 102})
	insert(&Event{ID: "evt_b_test", NamespaceID: nsB, TraceID: "tr_b", Source: EventTestSource,
		Origin: EventOriginTest, Type: "manual.test", CreatedAt: 103})
	if err := db.InsertPruneEvent(ctx, &Event{ID: "evt_a_route", NamespaceID: nsA, TraceID: "tr_a",
		Type: "no_target", Payload: []byte(prunePayloadNoEdge), CreatedAt: 101}); err != nil {
		t.Fatalf("insert prune: %v", err)
	}
	seedEventFilterTask(t, db, nsA, capA.ID, "tr_a", TaskFailed)
	seedEventFilterTask(t, db, nsB, capB.ID, "tr_b", TaskSucceeded)

	cases := []struct {
		name   string
		filter EventFilter
		want   []string
	}{
		{"source", EventFilter{Category: EventCategorySource}, []string{"evt_a", "evt_b"}},
		{"route", EventFilter{Category: EventCategoryRoute}, []string{"evt_a_route"}},
		{"test", EventFilter{Category: EventCategoryTest}, []string{"evt_b_test"}},
		{"all", EventFilter{Category: EventCategoryAll}, []string{"evt_a", "evt_a_route", "evt_b", "evt_b_test"}},
		{"origin source", EventFilter{Origin: EventOriginSource}, []string{"evt_a", "evt_a_route", "evt_b"}},
		{"failed", EventFilter{Category: EventCategoryAll, FailedOnly: true}, []string{"evt_a", "evt_a_route"}},
		{"window", EventFilter{Category: EventCategoryAll, Since: 101, Until: 102}, []string{"evt_a_route", "evt_b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := db.ListEventsFilteredInNamespaces(ctx, []string{nsA, nsB}, tc.filter, 50)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			gotIDs := make([]string, 0, len(got))
			for _, e := range got {
				gotIDs = append(gotIDs, e.ID)
			}
			if len(gotIDs) != len(tc.want) {
				t.Fatalf("ids = %v, want %v", gotIDs, tc.want)
			}
			for _, id := range tc.want {
				found := false
				for _, gid := range gotIDs {
					if gid == id {
						found = true
					}
				}
				if !found {
					t.Fatalf("ids = %v, missing %s (want %v)", gotIDs, id, tc.want)
				}
			}
			page, err := db.ListEventsBeforeFilteredInNamespaces(ctx, []string{nsA, nsB}, tc.filter, math.MaxInt64, "", 50)
			if err != nil {
				t.Fatalf("page: %v", err)
			}
			if len(page) != len(got) {
				t.Fatalf("page len = %d, want %d", len(page), len(got))
			}
			for i := range got {
				if page[i].ID != got[i].ID {
					t.Fatalf("page[%d] = %s, list[%d] = %s", i, page[i].ID, i, got[i].ID)
				}
			}
		})
	}
}
