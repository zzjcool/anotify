package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

func TestAuthorizedNamespaceIDsScopeRules(t *testing.T) {
	env := newTaskResEnv(t)
	ctx := auth.WithUserID(context.Background(), taskResUserID)
	slugA := nsSlugByID(t, env.db, env.ns)

	ids, allScopes, err := env.deps.authorizedNamespaceIDs(ctx, slugA)
	if err != nil || allScopes {
		t.Fatalf("单 ns: ids=%v all=%v err=%v", ids, allScopes, err)
	}
	if len(ids) != 1 || ids[0] != env.ns {
		t.Fatalf("slug 解析出 %v, want [%s]", ids, env.ns)
	}

	ids, allScopes, err = env.deps.authorizedNamespaceIDs(ctx, env.ns2)
	if err != nil || allScopes || len(ids) != 1 || ids[0] != env.ns2 {
		t.Fatalf("id 解析出 ids=%v all=%v err=%v, want [%s]", ids, allScopes, err, env.ns2)
	}

	ids, allScopes, err = env.deps.authorizedNamespaceIDs(ctx, store.AllNamespaces)
	if err != nil || !allScopes {
		t.Fatalf("`*`: ids=%v all=%v err=%v", ids, allScopes, err)
	}
	listed, err := env.db.ListNamespaces(context.Background())
	if err != nil {
		t.Fatalf("list namespaces: %v", err)
	}
	want := make([]string, 0, len(listed))
	for _, ns := range listed {
		want = append(want, ns.ID)
	}
	sort.Strings(want)
	sort.Strings(ids)
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("`*` 展开成 %v, want %v（既不能漏也不能多）", ids, want)
	}

	assertAPIError := func(err error, code int) {
		t.Helper()
		var ae *apiError
		if !errors.As(err, &ae) || ae.Code != code {
			t.Fatalf("err = %v, want apiError %d", err, code)
		}
	}
	_, allScopes, err = env.deps.authorizedNamespaceIDs(ctx, "")
	assertAPIError(err, http.StatusBadRequest)
	if allScopes {
		t.Fatalf("缺 ns 不应回 all=true")
	}

	_, _, err = env.deps.authorizedNamespaceIDs(ctx, "no-such-ns")
	if !errors.Is(err, store.ErrNamespaceNotFound) {
		t.Fatalf("不存在的 ns err = %v, want ErrNamespaceNotFound", err)
	}

	_, _, err = env.deps.authorizedNamespaceIDs(context.Background(), store.AllNamespaces)
	if !errors.Is(err, store.ErrAuthRequired) {
		t.Fatalf("未登录 `*` err = %v, want ErrAuthRequired", err)
	}

	ghost := auth.WithUserID(context.Background(), "usr_not_in_db")
	ids, _, err = env.deps.authorizedNamespaceIDs(ghost, store.AllNamespaces)
	if !errors.Is(err, store.ErrAuthRequired) {
		t.Fatalf("无权限用户 `*` err = %v, want ErrAuthRequired（不许静默跳过该 ns）", err)
	}
	if len(ids) != 0 {
		t.Fatalf("无权限用户拿到 %v，失败必须关闭而不是返回部分列表", ids)
	}
}

func TestCrossNamespaceReadsRejectGhostUser(t *testing.T) {
	env := newTaskResEnv(t)
	ghost := &serverDeps{
		DB:  env.db,
		Hub: env.deps.Hub,
		Log: env.deps.Log,
		Now: env.deps.Now,
		Session: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserID(r.Context(), "usr_not_in_db")))
			})
		},
	}
	mux := http.NewServeMux()
	newRetainedReadAPI(ghost).register(mux)
	newTaskAPI(ghost).register(mux)

	for _, path := range []string{
		"/v1/stats?namespace=*",
		"/v1/orphans?namespace=*",
		consoleEventsPath + "?namespace=*",
	} {
		trReason(t, retainedDo(t, mux, path), http.StatusUnauthorized, reasonUnauthorized)
	}
}

func TestCrossNamespaceReadsAgreeOnAuthorizedIDs(t *testing.T) {
	env, mux := newRetainedReadMux(t)
	base := store.Now() - 100
	env.seedEvent(env.ns, "tr_shared_a", "github", "push", `{"n":1}`, "", base)
	env.seedEvent(env.ns, "tr_shared_a", "github", "push", `{"n":2}`, "", base+1)
	env.seedEvent(env.ns2, "tr_shared_b", "github", "push", `{"n":3}`, "", base+2)

	old := store.Now() - 2*3600
	capB := env.seedCapability(env.ns2, "shared-cap", 1, "sha256:sharedb")
	env.insertTask(seededTask{createdAt: old})
	env.insertTask(seededTask{
		ns: env.ns2, capID: capB, capName: "shared-cap", version: 1, digest: "sha256:sharedb", createdAt: old,
	})

	slugA := nsSlugByID(t, env.db, env.ns)
	slugB := nsSlugByID(t, env.db, env.ns2)
	ctx := auth.WithUserID(context.Background(), taskResUserID)

	ids, allScopes, err := env.deps.authorizedNamespaceIDs(ctx, store.AllNamespaces)
	if err != nil || !allScopes {
		t.Fatalf("`*`: ids=%v all=%v err=%v", ids, allScopes, err)
	}
	sort.Strings(ids)
	want := []string{env.ns, env.ns2}
	sort.Strings(want)
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("`*` 展开成 %v, want %v", ids, want)
	}

	statsSum := 0.0
	for _, path := range []string{"/v1/stats?namespace=" + slugA, "/v1/stats?namespace=" + slugB} {
		statsSum += trNumber(t, trWant(t, retainedDo(t, mux, path), http.StatusOK), "total")
	}
	statsAll := trWant(t, retainedDo(t, mux, "/v1/stats?namespace=*"), http.StatusOK)
	if got := trNumber(t, statsAll, "total"); got != statsSum || statsSum != 3 {
		t.Fatalf("stats `*` total = %v, 单 ns 之和 = %v（want 3）", got, statsSum)
	}

	orphanSum := 0.0
	for _, path := range []string{"/v1/orphans?namespace=" + slugA, "/v1/orphans?namespace=" + slugB} {
		orphanSum += trNumber(t, trWant(t, retainedDo(t, mux, path), http.StatusOK), "count")
	}
	orphansAll := trWant(t, retainedDo(t, mux, "/v1/orphans?namespace=*"), http.StatusOK)
	if got := trNumber(t, orphansAll, "count"); got != orphanSum || orphanSum != 2 {
		t.Fatalf("orphans `*` count = %v, 单 ns 之和 = %v（want 2）", got, orphanSum)
	}

	eventSum := 0
	for _, path := range []string{
		consoleEventsPath + "?namespace=" + slugA + "&limit=50",
		consoleEventsPath + "?namespace=" + slugB + "&limit=50",
	} {
		eventSum += len(trArray(t, trWant(t, retainedDo(t, env.mux, path), http.StatusOK), "items"))
	}
	eventsAll := trArray(t, trWant(t,
		retainedDo(t, env.mux, consoleEventsPath+"?namespace=*&limit=50"), http.StatusOK), "items")
	if len(eventsAll) != eventSum || eventSum != 3 {
		t.Fatalf("console events `*` = %d 条, 单 ns 之和 = %d（want 3）", len(eventsAll), eventSum)
	}
}

func TestAuthorizeNamespaceOnlyInNamespaceScope(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") || path == "namespace_scope.go" {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if strings.Contains(string(src), "AuthorizeNamespace(") {
			t.Fatalf("%s 自己调了 AuthorizeNamespace(...)：跨 ns 汇总与单个 ns 都必须走 "+
				"namespace_scope.go 的收口（#921）", path)
		}
	}
}
