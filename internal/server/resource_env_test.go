package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/lease"
	"github.com/zzjcool/anotify/internal/resultspool"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/source"
	"github.com/zzjcool/anotify/internal/store"
	"github.com/zzjcool/anotify/internal/ws"
)

type resourceEnv struct {
	t        testing.TB
	DB       *store.DB
	Deps     *serverDeps
	Mux      *http.ServeMux
	Hub      *ws.Hub
	User     *store.User
	NS       *store.Namespace
	Second   *store.Namespace
	Cookie   *http.Cookie
	Sessions *auth.SessionManager
}

type resourceEnvOpts struct {
	DB           *store.DB
	User         *store.User
	Now          func() int64
	Session      func(http.Handler) http.Handler
	Hub          *ws.Hub
	Spool        *resultspool.Store
	Poller       *source.Poller
	Sweeper      *lease.Sweeper
	Backpressure func(http.Handler) http.Handler
	SecondNS     string
}

func newResourceEnv(t testing.TB, opts resourceEnvOpts) *resourceEnv {
	t.Helper()
	ctx := context.Background()

	db := opts.DB
	if db == nil {
		opened, err := store.Open(filepath.Join(t.TempDir(), "anotify.db"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = opened.Close() })
		db = opened
	}

	user := opts.User
	if user == nil {
		user = &store.User{
			ID:          store.NewUserID(),
			Username:    "resource-env",
			DisplayName: "资源夹具",
			Role:        store.RoleAdmin,
			CreatedAt:   store.Now(),
		}
	}
	ns, err := db.RegisterUser(ctx, user)
	if err != nil {
		t.Fatalf("register user %q: %v", user.ID, err)
	}

	router := route.New(db)
	hub := opts.Hub
	if hub == nil {
		hub = ws.NewHub(db, router)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sources := source.New(db, router)
	poller := opts.Poller
	if poller == nil {
		poller = source.NewPoller(db, sources, log)
	}
	sweeper := opts.Sweeper
	if sweeper == nil {
		sweeper = lease.NewSweeper(db, log)
	}
	backpressure := opts.Backpressure
	if backpressure == nil {
		backpressure = newBackpressureGuard(db, backpressureOptions{}).Wrap
	}
	sessions := auth.NewSessionManager(db, 0, false)
	env := &resourceEnv{
		t: t, DB: db, Mux: http.NewServeMux(), Hub: hub, User: user, NS: ns, Sessions: sessions,
	}

	session := opts.Session
	if session == nil {
		session = sessions.Middleware
		sess, err := sessions.Create(user.ID, "resource fixture")
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		env.Cookie = &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}
	}

	now := opts.Now
	if now == nil {
		now = nowMilli
	}
	env.Deps = &serverDeps{
		DB:           db,
		Router:       router,
		Sources:      sources,
		Poller:       poller,
		Hub:          hub,
		Sweeper:      sweeper,
		Backpressure: backpressure,
		Spool:        opts.Spool,
		Log:          log,
		Now:          now,
		Session:      session,
	}

	if opts.SecondNS != "" {
		second, err := db.CreateNamespace(ctx, opts.SecondNS, opts.SecondNS)
		if err != nil {
			t.Fatalf("create second namespace %q: %v", opts.SecondNS, err)
		}
		env.Second = second
	}
	return env
}

func stubUserSession(userID string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUserID(r.Context(), userID)))
		})
	}
}

func (e *resourceEnv) request(method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader io.Reader
	switch v := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(v)
	case []byte:
		reader = bytes.NewReader(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			e.t.Fatalf("encode body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	e.Mux.ServeHTTP(rr, req)
	return rr
}

func (e *resourceEnv) do(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.request(method, path, body, e.Cookie)
}

func (e *resourceEnv) anon(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.request(method, path, body, nil)
}

const (
	resourceFixtureFile            = "resource_env_test.go"
	resourceFixtureMemoryDBPattern = `store.Open(":memory:")`

	resourceFixtureMemoryDBMax      = 20
	resourceFixtureHandClockMax     = 5
	resourceFixtureSessionBypassMax = 7
)

var (
	resourceFixtureHandClock     = regexp.MustCompile(`Now:\s+func\(`)
	resourceFixtureSessionBypass = regexp.MustCompile(`Session:\s+func\(`)
)

type resourceFixtureTally struct {
	memoryDB      int
	handClock     int
	sessionBypass int
}

var resourceFixtureBaseline = resourceFixtureTally{
	memoryDB:      resourceFixtureMemoryDBMax,
	handClock:     resourceFixtureHandClockMax,
	sessionBypass: resourceFixtureSessionBypassMax,
}

func (c resourceFixtureTally) compared(max resourceFixtureTally) []string {
	var out []string
	for _, row := range []struct {
		name          string
		got, max      int
		fixtureAdvice string
	}{
		{resourceFixtureMemoryDBPattern, c.memoryDB, max.memoryDB,
			"需要隔离库就用 newResourceEnv（默认 t.TempDir() 文件库）"},
		{"Now: func(", c.handClock, max.handClock,
			"时钟一律取 nowMilli（生产毫秒口径，#340）"},
		{"Session: func(", c.sessionBypass, max.sessionBypass,
			"绕过会话就写 Session: stubUserSession(id)，让偏离在调用点可见"},
	} {
		if row.got > row.max {
			out = append(out, fmt.Sprintf("%s 共 %d 处，超过基线 %d：%s", row.name, row.got, row.max, row.fixtureAdvice))
		}
		if row.got < row.max {
			out = append(out, fmt.Sprintf("%s 降到 %d（基线 %d）：已改善请下调 resourceFixture*Max，基线过期就是下一次回归的挡箭牌",
				row.name, row.got, row.max))
		}
	}
	return out
}

func scanResourceFixtures(dir string) (resourceFixtureTally, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return resourceFixtureTally{}, nil, err
	}

	var tally resourceFixtureTally
	var mixed []string
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, "_test.go") || name == resourceFixtureFile {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return tally, mixed, err
		}
		src := string(raw)
		occurrences := strings.Count(src, resourceFixtureMemoryDBPattern)
		tally.memoryDB += occurrences
		tally.handClock += len(resourceFixtureHandClock.FindAllString(src, -1))
		tally.sessionBypass += len(resourceFixtureSessionBypass.FindAllString(src, -1))
		if occurrences > 0 && resourceFixtureHandClock.MatchString(src) {
			mixed = append(mixed, fmt.Sprintf("%s: 裸内存库 + 自定时钟是 #340 的失效组合——请改用 newResourceEnv", name))
		}
	}
	return tally, mixed, nil
}

func TestResourceFixtureRatchet(t *testing.T) {
	tally, mixed, err := scanResourceFixtures(".")
	if err != nil {
		t.Fatalf("scan package dir: %v", err)
	}
	for _, msg := range mixed {
		t.Error(msg)
	}
	for _, msg := range tally.compared(resourceFixtureBaseline) {
		t.Error(msg)
	}
}

func TestResourceFixtureRatchetSelfTest(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  resourceFixtureTally
		mixed bool
		over  bool
	}{
		{
			name: "clean",
			files: map[string]string{
				"clean_test.go": "package server\n\nfunc TestClean(t *testing.T) { _, _ = store.Open(t.TempDir() + \"/a.db\") }\n",
			},
		},
		{
			name: "memory-twice-one-file",
			files: map[string]string{
				"twice_test.go": "package server\n\na, _ := store.Open(\":memory:\")\nb, _ := store.Open(\":memory:\")\n",
			},
			want: resourceFixtureTally{memoryDB: 2},
			over: true,
		},
		{
			name: "hand-clock",
			files: map[string]string{
				"clock_test.go": "package server\n\nd := &serverDeps{Now: func() int64 { return 0 }}\n",
			},
			want: resourceFixtureTally{handClock: 1},
			over: true,
		},
		{
			name: "session-bypass",
			files: map[string]string{
				"bypass_test.go": "package server\n\nd := &serverDeps{Session: func(h http.Handler) http.Handler { return h }}\n",
			},
			want: resourceFixtureTally{sessionBypass: 1},
			over: true,
		},
		{
			name: "memory-plus-hand-clock",
			files: map[string]string{
				"mixed_test.go": "package server\n\ndb, _ := store.Open(\":memory:\")\nd := &serverDeps{Now: func() int64 { return 0 }}\n",
			},
			want:  resourceFixtureTally{memoryDB: 1, handClock: 1},
			mixed: true,
			over:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, src := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			tally, mixed, err := scanResourceFixtures(dir)
			if err != nil {
				t.Fatalf("scan %s: %v", dir, err)
			}
			if tally != tc.want {
				t.Fatalf("计数 = %+v, want %+v（单位是出现次数，不是文件数）", tally, tc.want)
			}
			if got := len(mixed) > 0; got != tc.mixed {
				t.Fatalf("裸内存库 + 自定时钟命中 = %v, want %v（%v）", got, tc.mixed, mixed)
			}
			if red := len(tally.compared(resourceFixtureTally{})) > 0; red != tc.over {
				t.Fatalf("超基线判红 = %v, want %v", red, tc.over)
			}
			if red := len(tally.compared(resourceFixtureBaseline)) > 0; !red {
				t.Fatalf("低于基线必须红（%+v vs %+v）", tally, resourceFixtureBaseline)
			}
		})
	}
}
