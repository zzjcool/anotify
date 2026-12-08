package server

import (
	"bytes"
	"context"
	"encoding/json"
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
	DB       *store.DB
	User     *store.User
	Now      func() int64
	Session  func(http.Handler) http.Handler
	Hub      *ws.Hub
	Spool    *resultspool.Store
	SecondNS string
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
		DB:      db,
		Router:  router,
		Sources: source.New(db, router),
		Hub:     hub,
		Spool:   opts.Spool,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:     now,
		Session: session,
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

	resourceFixtureMemoryDBMax      = 18
	resourceFixtureHandClockMax     = 5
	resourceFixtureSessionBypassMax = 7
)

var (
	resourceFixtureHandClock     = regexp.MustCompile(`Now:\s+func\(`)
	resourceFixtureSessionBypass = regexp.MustCompile(`Session:\s+func\(`)
)

func TestResourceFixtureRatchet(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}

	var memoryDB, handClock, sessionBypass int
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, "_test.go") || name == resourceFixtureFile {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		src := string(raw)
		if strings.Contains(src, resourceFixtureMemoryDBPattern) {
			memoryDB++
			if resourceFixtureHandClock.MatchString(src) {
				t.Errorf("%s: 裸内存库 + 自定时钟是 #340 的失效组合——请改用 newResourceEnv", name)
			}
		}
		handClock += len(resourceFixtureHandClock.FindAllString(src, -1))
		sessionBypass += len(resourceFixtureSessionBypass.FindAllString(src, -1))
	}

	for _, c := range []struct {
		name          string
		got, max      int
		fixtureAdvice string
	}{
		{`store.Open(":memory:")`, memoryDB, resourceFixtureMemoryDBMax,
			"需要隔离库就用 newResourceEnv（默认 t.TempDir() 文件库）"},
		{"Now: func(", handClock, resourceFixtureHandClockMax,
			"时钟一律取 nowMilli（生产毫秒口径，#340）"},
		{"Session: func(", sessionBypass, resourceFixtureSessionBypassMax,
			"绕过会话就写 Session: stubUserSession(id)，让偏离在调用点可见"},
	} {
		if c.got > c.max {
			t.Errorf("%s 共 %d 处，超过基线 %d：%s", c.name, c.got, c.max, c.fixtureAdvice)
		}
		if c.got < c.max {
			t.Errorf("%s 降到 %d（基线 %d）：已改善请下调 resourceFixture*Max，基线过期就是下一次回归的挡箭牌",
				c.name, c.got, c.max)
		}
	}
}
