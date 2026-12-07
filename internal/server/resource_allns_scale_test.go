package server

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
	"github.com/zzjcool/anotify/internal/ws"
)

type allNSScaleEnv struct {
	mux    *http.ServeMux
	cookie *http.Cookie
}

func newAllNSScaleEnv(t *testing.T, nsCount int) (*allNSScaleEnv, *listStmtCounters) {
	t.Helper()
	ctx := context.Background()
	counters := &listStmtCounters{}
	name := fmt.Sprintf("sqlite-allns-counting-%d", listCountingDriverSeq.Add(1))
	sql.Register(name, &listCountingDriver{c: counters})
	db, err := store.OpenWithDriver(filepath.Join(t.TempDir(), "test.db"), name)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	user := &store.User{ID: store.NewUserID(), Username: "allns-" + store.NewUserID(), CreatedAt: store.Now()}
	primary, err := db.RegisterUser(ctx, user)
	if err != nil {
		t.Fatalf("register user: %v", err)
	}
	nsIDs := []string{primary.ID}
	for i := 1; i < nsCount; i++ {
		ns, cerr := db.CreateNamespace(ctx, fmt.Sprintf("allns-%02d", i), fmt.Sprintf("all ns %02d", i))
		if cerr != nil {
			t.Fatalf("create namespace %d: %v", i, cerr)
		}
		nsIDs = append(nsIDs, ns.ID)
	}
	for _, nsID := range nsIDs {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO events (id, namespace_id, trace_id, source, type, payload, reason, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			store.NewEventID(), nsID, "tr_"+store.NewEventID(), "github", "push", "{}",
			store.EventReasonIngested, store.Now()); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}

	sm := auth.NewSessionManager(db, 0, false)
	sess, err := sm.Create(user.ID, "all ns scale")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	deps := &serverDeps{
		DB:      db,
		Hub:     ws.NewHub(db, nil),
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:     func() int64 { return store.Now() * 1000 },
		Session: sm.Middleware,
		display: &nsDisplay{},
	}
	mux := http.NewServeMux()
	newNamespaceAPI(deps).register(mux)
	newTaskAPI(deps).register(mux)
	newRetainedReadAPI(deps).register(mux)
	return &allNSScaleEnv{
		mux:    mux,
		cookie: &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token},
	}, counters
}

func (e *allNSScaleEnv) getWithSession(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(e.cookie)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec
}

func TestAllNamespacesReadsStatementCountIgnoresNamespaceCount(t *testing.T) {
	paths := []string{"/v1/namespaces", consoleEventsPath + "?namespace=*&limit=50", "/v1/stats?namespace=*"}
	measure := func(nsCount int) map[string]int64 {
		env, counters := newAllNSScaleEnv(t, nsCount)
		out := map[string]int64{}
		for _, path := range paths {
			if rec := env.getWithSession(t, path); rec.Code != http.StatusOK {
				t.Fatalf("%d ns %s: status=%d body=%s", nsCount, path, rec.Code, rec.Body.String())
			}
			counters.reset()
			env.getWithSession(t, path)
			out[path] = counters.statements()
		}
		return out
	}

	small := measure(2)
	big := measure(10)
	for _, path := range paths {
		if big[path] > small[path] {
			t.Fatalf("%s 的语句数随命名空间数增长：2 ns = %d 条，10 ns = %d 条（#963 的 O(1) 判据）",
				path, small[path], big[path])
		}
		t.Logf("%s: 2 ns = %d 条，10 ns = %d 条", path, small[path], big[path])
	}
}
