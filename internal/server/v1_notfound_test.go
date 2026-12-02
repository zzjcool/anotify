package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestUnregisteredV1RouteIsJSONStatus 钉住 #576 / #600 的 /v1 兜底口径：404 / 405 + `Allow`（逐字比对）。
func TestUnregisteredV1RouteIsJSONStatus(t *testing.T) {
	app := newProductionAppForTest(t)

	cases := []struct {
		name      string
		method    string
		path      string
		want      int
		wantAllow string
	}{
		{name: "未注册的 GET 路径", method: http.MethodGet, path: "/v1/nonexistent", want: http.StatusNotFound},
		{name: "未注册的深层路径", method: http.MethodGet, path: "/v1/namespaces/default/nope", want: http.StatusNotFound},
		{name: "未注册路径上的 HEAD", method: http.MethodHead, path: "/v1/namespaces/default/nope", want: http.StatusNotFound},
		{name: "已退役端点上的 POST", method: http.MethodPost, path: "/v1/orphans", want: http.StatusMethodNotAllowed, wantAllow: "GET, HEAD"},
		{name: "集合只有 GET/POST", method: http.MethodPut, path: "/v1/namespaces/default/capabilities", want: http.StatusMethodNotAllowed, wantAllow: "GET, HEAD, POST"},
		{name: "集合没有 DELETE", method: http.MethodDelete, path: "/v1/namespaces/default/sources", want: http.StatusMethodNotAllowed, wantAllow: "GET, HEAD, POST"},
		{name: "动作端点只有 POST", method: http.MethodPatch, path: "/v1/namespaces/default/capabilities/analyze-pr/test", want: http.StatusMethodNotAllowed, wantAllow: "POST"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rr := appDo(t, app, c.method, c.path, nil)
			if rr.Code != c.want {
				t.Fatalf("%s %s = %d want %d（body=%s）", c.method, c.path, rr.Code, c.want, rr.Body.String())
			}
			if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("%s %s 的 Content-Type=%q want application/json（站点 404 页漏进了 API 空间）",
					c.method, c.path, ct)
			}
			var doc struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
				Status     string `json:"status"`
				Code       int    `json:"code"`
				Reason     string `json:"reason"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
				t.Fatalf("%s %s body 不是 JSON Status: %v（body=%s）", c.method, c.path, err, rr.Body.String())
			}
			if doc.Kind != "Status" || doc.Status != "Failure" || doc.Reason == "" {
				t.Fatalf("%s %s body = %+v，want kind=Status/status=Failure/非空 reason", c.method, c.path, doc)
			}
			if doc.Code != rr.Code {
				t.Errorf("%s %s 的 status.code=%d 与 HTTP 码 %d 不一致", c.method, c.path, doc.Code, rr.Code)
			}
			wantReason := reasonNotFound
			if c.want == http.StatusMethodNotAllowed {
				wantReason = reasonMethodNotAllowed
			}
			if doc.Reason != wantReason {
				t.Errorf("%s %s 的 reason=%q want %q", c.method, c.path, doc.Reason, wantReason)
			}
			if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
				t.Errorf("%s %s 的 Cache-Control=%q want no-store", c.method, c.path, cc)
			}
			if allow := rr.Header().Get("Allow"); allow != c.wantAllow {
				t.Errorf("%s %s 的 Allow=%q want %q", c.method, c.path, allow, c.wantAllow)
			}
		})
	}

	// /v1/admin 是裸挂载，405 走本域 `{"error"}` 形状；「路径存在、方法未注册 → 405」同样成立（#600）。
	cookie, _ := prodClockSession(t, app)
	t.Run("admin 只读端点的方法守卫", func(t *testing.T) {
		for _, path := range []string{"/v1/admin", "/v1/admin/stats", "/v1/admin/users", "/v1/admin/messages", "/v1/admin/sessions"} {
			rr := appDo(t, app, http.MethodPost, path, cookie)
			if rr.Code != http.StatusMethodNotAllowed {
				t.Fatalf("POST %s = %d want 405（body=%s）", path, rr.Code, rr.Body.String())
			}
			if allow := rr.Header().Get("Allow"); allow != "GET, HEAD" {
				t.Errorf("POST %s 的 Allow=%q want %q", path, allow, "GET, HEAD")
			}
			if !strings.Contains(rr.Body.String(), `"error"`) {
				t.Errorf("POST %s 的 405 body 不是本域错误形状：%s", path, rr.Body.String())
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				if got := appDo(t, app, method, path, cookie).Code; got != http.StatusOK {
					t.Errorf("%s %s = %d want 200（Allow 里写了却拒的方法，或方法守卫把 canonical 方法也拦了）",
						method, path, got)
				}
			}
		}
	})

	rr := appDo(t, app, http.MethodPost, "/v1/admin/users/probe", cookie)
	if rr.Code != http.StatusMethodNotAllowed || rr.Header().Get("Allow") != "GET, HEAD, PATCH" {
		t.Errorf("POST /v1/admin/users/{id} = %d Allow=%q want 405 + \"GET, HEAD, PATCH\"（body=%s）",
			rr.Code, rr.Header().Get("Allow"), rr.Body.String())
	}
	if got := appDo(t, app, http.MethodHead, "/v1/admin/users/probe", cookie).Code; got == http.StatusMethodNotAllowed {
		t.Errorf("HEAD /v1/admin/users/{id} = 405，want 非 405（HEAD 已写进 Allow）")
	}

	// 全局 `/v1/` 兜底在会话中间件之外：匿名与已登录必须看到同一份 405 + `Allow`（否则状态码之差就是方法注册面的探针；路径集合本身在 spec 里公开，#600 review）。
	t.Run("匿名与已登录看到同一份 405", func(t *testing.T) {
		const path = "/v1/namespaces/default/capabilities"
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			anon := appDo(t, app, method, path, nil)
			authed := appDo(t, app, method, path, cookie)
			if anon.Code != http.StatusMethodNotAllowed || authed.Code != anon.Code {
				t.Fatalf("%s %s 匿名=%d 已登录=%d want 405/405（body=%s）",
					method, path, anon.Code, authed.Code, anon.Body.String())
			}
			if a, b := anon.Header().Get("Allow"), authed.Header().Get("Allow"); a != b {
				t.Errorf("%s %s 的 Allow 匿名=%q 已登录=%q（两套答案会泄漏方法注册面）", method, path, a, b)
			}
		}
	})

	t.Run("已注册端点仍走自己的 handler", func(t *testing.T) {
		rr := appDo(t, app, http.MethodGet, "/health", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /health = %d want 200（/v1/ 兜底遮蔽了别的路由？body=%s）", rr.Code, rr.Body.String())
		}
		rr = appDo(t, app, http.MethodGet, "/v1/namespaces", nil)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("GET /v1/namespaces 未登录 = %d want 401（body=%s）", rr.Code, rr.Body.String())
		}
	})
}
