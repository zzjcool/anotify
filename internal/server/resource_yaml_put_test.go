package server

import (
	"net/http"
	"strings"
	"testing"
)

func TestYAMLPutKindMismatchSharesEnvelopeReason(t *testing.T) {
	t.Run("node", func(t *testing.T) {
		env := newNodeTestEnv(t)
		_, rv := nodeYAMLFixture(t, env, "hw")
		doc := "apiVersion: anotify/v1\nkind: Namespace\nmetadata:\n  name: hw\n  resourceVersion: " + rv + "\nspec: {}\n"
		fromYAML := wantStatus(t,
			env.do(http.MethodPut, "/v1/nodes/hw/yaml", map[string]any{"yaml": doc}),
			http.StatusBadRequest, reasonKindMismatch)
		fromJSON := wantStatus(t, env.do(http.MethodPatch, "/v1/nodes/hw", map[string]any{
			"apiVersion": "anotify/v1",
			"kind":       "Namespace",
			"metadata":   map[string]any{"resourceVersion": rv},
			"spec":       map[string]any{},
		}), http.StatusBadRequest, reasonKindMismatch)
		if a, b := nodeString(t, fromYAML, "message"), nodeString(t, fromJSON, "message"); a != b {
			t.Fatalf("kind 判据给出两种 message：yaml=%q json=%q", a, b)
		}
	})

	t.Run("namespace", func(t *testing.T) {
		env := newNamespaceTestEnv(t)
		text := nsYAMLGet(t, env, "/v1/namespaces/default/yaml", env.cookie)
		wrongKind := strings.Replace(text, "kind: Namespace", "kind: Node", 1)
		fromYAML := nsrReason(t,
			env.authed(http.MethodPut, "/v1/namespaces/default/yaml", map[string]any{"yaml": wrongKind}),
			http.StatusBadRequest, reasonKindMismatch)
		fromJSON := nsrReason(t, env.authed(http.MethodPatch, "/v1/namespaces/default", map[string]any{
			"apiVersion": "anotify/v1",
			"kind":       "Node",
			"metadata":   map[string]any{"resourceVersion": "rv1:probe:1"},
		}), http.StatusBadRequest, reasonKindMismatch)
		if a, b := nsrStr(t, fromYAML, "message"), nsrStr(t, fromJSON, "message"); a != b {
			t.Fatalf("kind 判据给出两种 message：yaml=%q json=%q", a, b)
		}
	})
}

func TestYAMLPutRejectsMetaDisplayName(t *testing.T) {
	t.Run("node", func(t *testing.T) {
		env := newNodeTestEnv(t)
		text, _ := nodeYAMLFixture(t, env, "hw")
		doc := strings.Replace(text, "metadata:\n", "metadata:\n  displayName: HACKED\n", 1)
		if doc == text {
			t.Fatalf("夹具替换失败（文档里没有 metadata: 行）")
		}
		err := wantStatus(t,
			env.do(http.MethodPut, "/v1/nodes/hw/yaml", map[string]any{"yaml": doc}),
			http.StatusBadRequest, reasonUnknownField)
		msg := nodeString(t, err, "message")
		if !strings.Contains(msg, "metadata.displayName") || !strings.Contains(msg, "允许：name, resourceVersion") {
			t.Fatalf("displayName 必须按未知字段拒绝并列出允许键，实际 %q", msg)
		}
		if strings.Contains(msg, "HACKED") {
			t.Fatalf("错误消息不得回显标量值：%q", msg)
		}
		again := decodeNodeDoc(t, env.do(http.MethodGet, "/v1/nodes/hw/yaml", nil))
		if got, _ := again["yaml"].(string); got != text {
			t.Fatalf("400 之后文档必须逐字不变（没有半成品写入）：\n--- before ---\n%s\n--- after ---\n%s", text, got)
		}
	})

	t.Run("namespace", func(t *testing.T) {
		env := newNamespaceTestEnv(t)
		const path = "/v1/namespaces/default/yaml"
		text := nsYAMLGet(t, env, path, env.cookie)
		doc := strings.Replace(text, "metadata:\n", "metadata:\n  displayName: HACKED\n", 1)
		if doc == text {
			t.Fatalf("夹具替换失败（文档里没有 metadata: 行）")
		}
		err := nsrReason(t, env.authed(http.MethodPut, path, map[string]any{"yaml": doc}),
			http.StatusBadRequest, reasonUnknownField)
		msg := nsrStr(t, err, "message")
		if !strings.Contains(msg, "metadata.displayName") || !strings.Contains(msg, "允许：name, resourceVersion") {
			t.Fatalf("displayName 必须按未知字段拒绝并列出允许键，实际 %q", msg)
		}
		if strings.Contains(msg, "HACKED") {
			t.Fatalf("错误消息不得回显标量值：%q", msg)
		}
		if again := nsYAMLGet(t, env, path, env.cookie); again != text {
			t.Fatalf("400 之后文档必须逐字不变（没有半成品写入）：\n--- before ---\n%s\n--- after ---\n%s", text, again)
		}

		cfg := nsrJSON(t, env.authed(http.MethodGet, "/v1/namespaces/default/config", nil), http.StatusOK)
		nsrJSON(t, env.authed(http.MethodPatch, "/v1/namespaces/default", map[string]any{
			"metadata": map[string]any{
				"resourceVersion": nsrStr(t, nsrObj(t, cfg, "metadata"), "resourceVersion"),
				"displayName":     "Renamed",
			},
		}), http.StatusOK)
		if after := nsYAMLGet(t, env, path, env.cookie); strings.Contains(after, "displayName") {
			t.Fatalf("Namespace 文档不投影 displayName：\n%s", after)
		}
	})
}

func TestYAMLPutEmptyHeaderMeansAbsent(t *testing.T) {
	t.Run("node", func(t *testing.T) {
		env := newNodeTestEnv(t)
		nodeYAMLFixture(t, env, "hw")
		for _, header := range []string{`apiVersion: ""` + "\nkind: Node\n", "apiVersion: anotify/v1\n" + `kind: ""` + "\n"} {
			doc := header + "metadata:\n  name: hw\n  resourceVersion: " + env.configRV("hw") + "\nspec: {}\n"
			rr := env.do(http.MethodPut, "/v1/nodes/hw/yaml", map[string]any{"yaml": doc})
			if rr.Code != http.StatusOK {
				t.Fatalf("空 apiVersion / kind 视为未声明（与 JSON 信封同一判据）= %d, want 200 (body=%s, doc=%s)",
					rr.Code, rr.Body.String(), doc)
			}
		}
	})

	t.Run("namespace", func(t *testing.T) {
		env := newNamespaceTestEnv(t)
		const path = "/v1/namespaces/default/yaml"
		for _, repl := range [][2]string{
			{"apiVersion: anotify/v1", `apiVersion: ""`},
			{"kind: Namespace", `kind: ""`},
		} {
			doc := strings.Replace(nsYAMLGet(t, env, path, env.cookie), repl[0], repl[1], 1)
			if rr := env.authed(http.MethodPut, path, map[string]any{"yaml": doc}); rr.Code != http.StatusOK {
				t.Fatalf("空 apiVersion / kind 视为未声明（与 JSON 信封同一判据）= %d, want 200 (body=%s, doc=%s)",
					rr.Code, rr.Body.String(), doc)
			}
		}
	})
}

func TestYAMLPutHeaderWhitespaceTrimmed(t *testing.T) {
	t.Run("node", func(t *testing.T) {
		env := newNodeTestEnv(t)
		nodeYAMLFixture(t, env, "hw")
		doc := "apiVersion: \" anotify/v1 \"\nkind: \" Node \"\nmetadata:\n  name: hw\n  resourceVersion: " +
			env.configRV("hw") + "\nspec: {}\n"
		rr := env.do(http.MethodPut, "/v1/nodes/hw/yaml", map[string]any{"yaml": doc})
		if rr.Code != http.StatusOK {
			t.Fatalf("apiVersion / kind 两侧空格不计 = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
		}
	})

	t.Run("namespace", func(t *testing.T) {
		env := newNamespaceTestEnv(t)
		const path = "/v1/namespaces/default/yaml"
		doc := strings.NewReplacer(
			"apiVersion: anotify/v1", `apiVersion: " anotify/v1 "`,
			"kind: Namespace", `kind: " Namespace "`,
		).Replace(nsYAMLGet(t, env, path, env.cookie))
		rr := env.authed(http.MethodPut, path, map[string]any{"yaml": doc})
		if rr.Code != http.StatusOK {
			t.Fatalf("apiVersion / kind 两侧空格不计 = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
		}
	})
}

func TestYAMLPutAPIVersionMismatchSharesEnvelopeReason(t *testing.T) {
	t.Run("node", func(t *testing.T) {
		env := newNodeTestEnv(t)
		_, rv := nodeYAMLFixture(t, env, "hw")
		doc := "apiVersion: anotify/v2\nkind: Node\nmetadata:\n  name: hw\n  resourceVersion: " + rv + "\nspec: {}\n"
		fromYAML := wantStatus(t,
			env.do(http.MethodPut, "/v1/nodes/hw/yaml", map[string]any{"yaml": doc}),
			http.StatusBadRequest, reasonBadRequest)
		fromJSON := wantStatus(t, env.do(http.MethodPatch, "/v1/nodes/hw", map[string]any{
			"apiVersion": "anotify/v2",
			"metadata":   map[string]any{"resourceVersion": rv},
			"spec":       map[string]any{},
		}), http.StatusBadRequest, reasonBadRequest)
		if a, b := nodeString(t, fromYAML, "message"), nodeString(t, fromJSON, "message"); a != b {
			t.Fatalf("apiVersion 判据给出两种 message：yaml=%q json=%q", a, b)
		}
	})

	t.Run("namespace", func(t *testing.T) {
		env := newNamespaceTestEnv(t)
		text := nsYAMLGet(t, env, "/v1/namespaces/default/yaml", env.cookie)
		badVersion := strings.Replace(text, "apiVersion: anotify/v1", "apiVersion: anotify/v2", 1)
		fromYAML := nsrReason(t,
			env.authed(http.MethodPut, "/v1/namespaces/default/yaml", map[string]any{"yaml": badVersion}),
			http.StatusBadRequest, reasonBadRequest)
		fromJSON := nsrReason(t, env.authed(http.MethodPatch, "/v1/namespaces/default", map[string]any{
			"apiVersion": "anotify/v2",
			"metadata":   map[string]any{"resourceVersion": "rv1:probe:1"},
		}), http.StatusBadRequest, reasonBadRequest)
		if a, b := nsrStr(t, fromYAML, "message"), nsrStr(t, fromJSON, "message"); a != b {
			t.Fatalf("apiVersion 判据给出两种 message：yaml=%q json=%q", a, b)
		}
	})
}
