package server

// #600：/v1 未匹配路径/方法、列表 query 白名单、trace 过滤的两个名字（真实装配）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// TestV1UnroutedMethodIs405 钉住 #600 的方法口径：路径存在、方法不对 → 405 + Allow；
// 路径不存在 → 404。两者都是 Status 信封 + no-store（不是纯文本、也不是站点 404 页）。
func TestV1UnroutedMethodIs405(t *testing.T) {
	app := newProductionAppForTest(t)
	// deployments/edges 的方法兜底在会话内侧：要看到 405 得带真会话。
	cookie := testSessionCookie(t, app, "issue-600-unrouted")

	cases := []struct {
		name    string
		method  string
		path    string
		cookie  *http.Cookie
		allowIn []string
	}{
		{"集合端点上的 PUT", http.MethodPut, "/v1/namespaces/default/capabilities", nil, []string{"GET", "HEAD", "POST"}},
		{"集合端点上的 DELETE", http.MethodDelete, "/v1/namespaces/default/sources", nil, []string{"GET", "HEAD", "POST"}},
		{"子路径上的 PATCH", http.MethodPatch, "/v1/namespaces/default/capabilities/analyze-pr/test", nil, []string{"POST"}},
		{"退役写入口仍是 405（deployments 的显式兜底）", http.MethodPost,
			"/v1/namespaces/default/deployments", cookie, []string{"GET", "HEAD"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rr := appDo(t, app, c.method, c.path, c.cookie)
			if rr.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s = %d want 405（body=%s）", c.method, c.path, rr.Code, rr.Body.String())
			}
			allow := rr.Header().Get("Allow")
			for _, want := range c.allowIn {
				if !strings.Contains(allow, want) {
					t.Fatalf("%s %s 的 Allow=%q 缺少 %s（客户端不知道该用哪个方法）", c.method, c.path, allow, want)
				}
			}
			assertStatusBody(t, rr, http.StatusMethodNotAllowed, reasonMethodNotAllowed)
			if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
				t.Fatalf("%s %s 的 Cache-Control=%q want no-store", c.method, c.path, cc)
			}
		})
	}

	// 路径本身不存在：404，且不是「方法不对」——不带 Allow。
	rr := appDo(t, app, http.MethodGet, "/v1/nonexistent", nil)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("GET /v1/nonexistent = %d want 404（body=%s）", rr.Code, rr.Body.String())
	}
	assertStatusBody(t, rr, http.StatusNotFound, reasonNotFound)
	if allow := rr.Header().Get("Allow"); allow != "" {
		t.Fatalf("404 不应带 Allow（会让人以为只是方法不对），得到 %q", allow)
	}
	var doc struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
		t.Fatalf("404 body 不是 JSON: %v", err)
	}
	if !strings.Contains(doc.Message, "GET /v1/nonexistent") {
		t.Fatalf("404 message=%q want 含「GET /v1/nonexistent」（客户端要能定位是哪条请求）", doc.Message)
	}
}

func assertStatusBody(t *testing.T, rr *httptest.ResponseRecorder, code int, wantReason string) {
	t.Helper()
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type=%q want application/json", ct)
	}
	var doc struct {
		Kind   string `json:"kind"`
		Status string `json:"status"`
		Code   int    `json:"code"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
		t.Fatalf("body 不是 JSON Status: %v（body=%s）", err, rr.Body.String())
	}
	if doc.Kind != kindStatus || doc.Status != "Failure" || doc.Code != code || doc.Reason != wantReason {
		t.Fatalf("body=%+v want kind=%s/status=Failure/code=%d/reason=%s",
			doc, kindStatus, code, wantReason)
	}
}

// testSessionCookie 建一个真用户 + 真会话，返回可用的 Cookie（production mux 的整机用例都这么起）。
func testSessionCookie(t *testing.T, app *App, username string) *http.Cookie {
	t.Helper()
	user := &store.User{
		ID: store.NewUserID(), Username: username, DisplayName: username,
		Role: store.RoleAdmin, CreatedAt: store.Now(),
	}
	if _, err := app.DB.RegisterUser(context.Background(), user); err != nil {
		t.Fatalf("register user: %v", err)
	}
	sess, err := app.AuthSvc.Sessions().Create(user.ID, "issue-600 query policy")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}
}

// TestListEndpointsRejectUnknownQuery：列表的 query 参数是封闭集合（#600 的 C 组）。
func TestListEndpointsRejectUnknownQuery(t *testing.T) {
	app := newProductionAppForTest(t)
	cookie := testSessionCookie(t, app, "issue-600-query")

	statusPaths := []string{
		"/v1/namespaces/default/events?bogus=1",
		"/v1/namespaces/default/events?continue=abc", // events 没有游标（§167）
		"/v1/namespaces/default/sources?bogus=1",
		"/v1/namespaces/default/capabilities?bogus=1",
		"/v1/namespaces/default/secrets?bogus=1",
		"/v1/namespaces/default/edges?bogus=1",
		"/v1/namespaces/default/deployments?bogus=1",
		"/v1/namespaces/default/tasks?phase=running",
		"/v1/namespaces/default/playbooks?bogus=1",
		"/v1/namespaces?bogus=1",
		"/v1/nodes?bogus=1",
		"/v1/console/events?namespace=default&bogus=1",
		"/v1/orphans?namespace=default&bogus=1",
		"/v1/capability-templates?bogus=1",
	}
	for _, path := range statusPaths {
		rr := appDo(t, app, http.MethodGet, path, cookie)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d want 400（body=%s）—— 未知 query 参数被静默忽略了？",
				path, rr.Code, rr.Body.String())
		}
		var doc struct {
			Kind    string `json:"kind"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
			t.Fatalf("GET %s 的 400 body 不是 JSON: %v（%s）", path, err, rr.Body.String())
		}
		if doc.Kind != "Status" || doc.Reason != reasonUnknownField {
			t.Fatalf("GET %s 的 400 body=(kind=%q,reason=%q) want Status/unknown_field（body=%s）",
				path, doc.Kind, doc.Reason, rr.Body.String())
		}
		if !strings.Contains(doc.Message, "bogus") && !strings.Contains(doc.Message, "continue") &&
			!strings.Contains(doc.Message, "phase") {
			t.Fatalf("GET %s 的 message=%q 没有指出那个未定义的参数名", path, doc.Message)
		}
	}

	for _, path := range []string{"/v1/keys?bogus=1", "/v1/auth/sessions?bogus=1", "/v1/admin/users?bogus=1"} {
		rr := appDo(t, app, http.MethodGet, path, cookie)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d want 400（body=%s）", path, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "query parameter") {
			t.Fatalf("GET %s 的 400 body=%s want 含 query parameter", path, rr.Body.String())
		}
	}

	for _, path := range []string{
		"/v1/namespaces/default/events?limit=1",
		"/v1/namespaces/default/sources?limit=1",
		"/v1/namespaces/default/capabilities?limit=1&includeBody=true",
		"/v1/namespaces/default/deployments?nodeId=nope",
		"/v1/keys?limit=1",
		"/v1/console/events?namespace=default&limit=1",
	} {
		if rr := appDo(t, app, http.MethodGet, path, cookie); rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d want 200（body=%s）—— 白名单把合法参数也拦了",
				path, rr.Code, rr.Body.String())
		}
	}
}

// TestListEventsTraceIDAlias：`traceId`（规范名）与 `trace`（弃用别名）同义（#600）。
func TestListEventsTraceIDAlias(t *testing.T) {
	env := newTaskResEnv(t)
	base := time.Now().Unix() - 600
	aUID := env.seedEvent(env.ns, "trace_alias_a", "github", "push", `{"n":1}`, "", base)
	bUID := env.seedEvent(env.ns, "trace_alias_b", "github", "push", `{"n":2}`, "", base+1)
	eventsPath := "/v1/namespaces/" + env.ns + "/events"

	ids := func(doc map[string]any) []string {
		t.Helper()
		rows := trArray(t, doc, "items")
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			obj, ok := row.(map[string]any)
			if !ok {
				t.Fatalf("items[] 不是对象：%T", row)
			}
			out = append(out, trString(t, obj, "metadata", "name"))
		}
		return out
	}

	legacy := ids(trWant(t, env.do(http.MethodGet, eventsPath+"?trace=trace_alias_a", nil), http.StatusOK))
	canonical := ids(trWant(t, env.do(http.MethodGet, eventsPath+"?traceId=trace_alias_a", nil), http.StatusOK))
	if len(canonical) != 1 || canonical[0] != aUID {
		t.Fatalf("?traceId= 的事件流 = %v，want 只有 %s（静默返回全量 = #600 的最危险一例）", canonical, aUID)
	}
	if strings.Join(canonical, ",") != strings.Join(legacy, ",") {
		t.Fatalf("?traceId= 与 ?trace= 结果不同：%v vs %v", canonical, legacy)
	}
	if canonical[0] == bUID {
		t.Fatalf("按 trace 过滤拿到了另一条 trace 的事件 %s", bUID)
	}

	rr := env.do(http.MethodGet, eventsPath+"?trace=trace_alias_a&traceId=trace_alias_b", nil)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("trace 与 traceId 矛盾时 = %d want 400（body=%s）", rr.Code, rr.Body.String())
	}

	both := ids(trWant(t, env.do(http.MethodGet,
		eventsPath+"?trace=trace_alias_b&traceId=trace_alias_b", nil), http.StatusOK))
	if len(both) != 1 || both[0] != bUID {
		t.Fatalf("trace 与 traceId 同值时 = %v，want 只有 %s", both, bUID)
	}
}
