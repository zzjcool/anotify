package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestUnregisteredV1RouteIsJSONStatus 钉住 #576 / #600 的 /v1 兜底口径：**不得**漏进静态兜底。
//
// 路径不存在 → 404；路径存在但方法没注册 → 405 + `Allow`（客户端据此知道剩下的方法）。
// 两者都必须是带 no-store 的 Status 信封 —— 按 spec 解析的客户端不该在这一层碰到
// text/plain 或站点 HTML。
func TestUnregisteredV1RouteIsJSONStatus(t *testing.T) {
	app := newProductionAppForTest(t)

	cases := []struct {
		name      string
		method    string
		path      string
		want      int
		wantAllow []string
	}{
		{name: "未注册的 GET 路径", method: http.MethodGet, path: "/v1/nonexistent", want: http.StatusNotFound},
		{name: "未注册的深层路径", method: http.MethodGet, path: "/v1/namespaces/default/nope", want: http.StatusNotFound},
		{name: "已退役端点上的 POST", method: http.MethodPost, path: "/v1/orphans", want: http.StatusMethodNotAllowed, wantAllow: []string{http.MethodGet}},
		{name: "集合只有 GET/POST", method: http.MethodPut, path: "/v1/namespaces/default/capabilities", want: http.StatusMethodNotAllowed, wantAllow: []string{http.MethodGet, http.MethodPost}},
		{name: "集合没有 DELETE", method: http.MethodDelete, path: "/v1/namespaces/default/sources", want: http.StatusMethodNotAllowed, wantAllow: []string{http.MethodGet, http.MethodPost}},
		{name: "动作端点只有 POST", method: http.MethodPatch, path: "/v1/namespaces/default/capabilities/analyze-pr/test", want: http.StatusMethodNotAllowed, wantAllow: []string{http.MethodPost}},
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
			if doc.Reason != reasonNotFound && doc.Reason != reasonMethodNotAllowed {
				t.Errorf("%s %s 的 reason=%q want %q/%q", c.method, c.path, doc.Reason, reasonNotFound, reasonMethodNotAllowed)
			}
			if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
				t.Errorf("%s %s 的 Cache-Control=%q want no-store", c.method, c.path, cc)
			}
			allow := rr.Header().Get("Allow")
			if c.wantAllow == nil {
				if allow != "" {
					t.Errorf("%s %s 是 404，不该带 Allow（得到 %q）", c.method, c.path, allow)
				}
				return
			}
			for _, method := range c.wantAllow {
				if !strings.Contains(allow, method) {
					t.Errorf("%s %s 的 Allow=%q，缺少 %s", c.method, c.path, allow, method)
				}
			}
		})
	}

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
