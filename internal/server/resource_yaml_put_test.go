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
