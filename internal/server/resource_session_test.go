package server

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestResourceWriteRoutesRequireLogin(t *testing.T) {
	env := newResourceEnv(t, resourceEnvOpts{SecondNS: "session-probe"})
	newNamespaceAPI(env.Deps).register(env.Mux)
	newNodeAPI(env.Deps).register(env.Mux)
	newCapabilityAPI(env.Deps).register(env.Mux)
	newPlaybookAPI(env.Deps).register(env.Mux)
	newSourceAPI(env.Deps).register(env.Mux)
	newTaskAPI(env.Deps).register(env.Mux)
	newSecretAPI(env.Deps).register(env.Mux)

	ns := "/v1/namespaces/" + env.NS.Slug
	cases := []struct {
		name, method, path string
		body               any
	}{
		{"namespace.create", http.MethodPost, "/v1/namespaces", map[string]any{"name": "session-probe"}},
		{"node.create", http.MethodPost, "/v1/nodes", map[string]any{
			"apiVersion": "anotify/v1", "kind": "Node", "metadata": map[string]any{"name": "session-probe"},
		}},
		{"capability.create", http.MethodPost, ns + "/capabilities", map[string]any{
			"apiVersion": "anotify/v1", "kind": "Capability", "metadata": map[string]any{"name": "session-probe"},
		}},
		{"playbook.create", http.MethodPost, ns + "/playbooks", map[string]any{}},
		{"source.create", http.MethodPost, ns + "/sources", map[string]any{}},
		{"task.cancel", http.MethodPost, ns + "/tasks/tsk_session_probe/cancel", map[string]any{}},
		{"secret.put", http.MethodPut, ns + "/secrets/session-probe", map[string]any{"value": "probe"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			anon := env.anon(tc.method, tc.path, tc.body)
			if anon.Code != http.StatusUnauthorized {
				t.Fatalf("未登录 %s %s = %d, want 401（该写端点没有过会话中间件）body=%s",
					tc.method, tc.path, anon.Code, anon.Body.String())
			}
			var authErr struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(anon.Body.Bytes(), &authErr); err != nil || authErr.Error == "" {
				t.Fatalf("401 必须来自会话中间件（auth 错误体）: err=%v body=%s", err, anon.Body.String())
			}

			authed := env.do(tc.method, tc.path, tc.body)
			if authed.Code == http.StatusUnauthorized {
				t.Fatalf("已登录 %s %s 仍是 401（夹具会话没进上下文？）", tc.method, tc.path)
			}
			var doc map[string]any
			if err := json.Unmarshal(authed.Body.Bytes(), &doc); err != nil {
				t.Fatalf("已登录 %s %s = %d 不是 JSON（路由没注册？）body=%s",
					tc.method, tc.path, authed.Code, authed.Body.String())
			}
		})
	}
}
