package server

import (
	"net/http"
	"strings"
	"testing"
)

func nodeTagsBody(name string, tags any) map[string]any {
	return map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"tags": tags},
	}
}

func nodeTagCauseField(t *testing.T, doc map[string]any) string {
	t.Helper()
	details := nodeObject(t, doc, "details")
	causes := nodeSlice(t, details, "causes")
	if len(causes) == 0 {
		t.Fatalf("missing details.causes: %v", doc)
	}
	cause, ok := causes[0].(map[string]any)
	if !ok {
		t.Fatalf("causes[0] is not an object: %T", causes[0])
	}
	field, _ := cause["field"].(string)
	return field
}

func TestNodeTagsRejectedOnCreate(t *testing.T) {
	env := newNodeTestEnv(t)
	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = "tag" + strings.Repeat("a", i+1)
	}
	badTags := []any{
		[]string{""},
		[]string{"   "},
		[]string{"GPU"},
		[]string{"-gpu"},
		[]string{"bad tag"},
		[]string{strings.Repeat("a", 33)},
		[]string{"gpu", "gpu"},
		tooMany,
	}
	for i, tags := range badTags {
		name := "bad-tag-" + string(rune('a'+i))
		rr := env.do(http.MethodPost, "/v1/nodes", nodeTagsBody(name, tags))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("POST invalid tags %v: status=%d body=%s, want 400", tags, rr.Code, rr.Body.String())
		}
		doc := wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
		if field := nodeTagCauseField(t, doc); field != "spec.tags" {
			t.Fatalf("POST invalid tags %v: causes[0].field = %q, want spec.tags", tags, field)
		}
	}
	valid := []string{"build", "prod", "pool-a", "gpu", "zone-1", "demo"}
	rr := env.do(http.MethodPost, "/v1/nodes", nodeTagsBody("good-tags", valid))
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST valid tags: status=%d body=%s", rr.Code, rr.Body.String())
	}
	doc := decodeNodeDoc(t, rr)
	tags := nodeSlice(t, doc, "spec", "tags")
	if len(tags) != len(valid) {
		t.Fatalf("created tags = %v, want %v", tags, valid)
	}
}

func TestNodeTagsRejectedOnPatchAndYAML(t *testing.T) {
	env := newNodeTestEnv(t)
	rr := env.do(http.MethodPost, "/v1/nodes", nodeTagsBody("tag-node", []string{"gpu"}))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create node: status=%d body=%s", rr.Code, rr.Body.String())
	}
	rv := env.configRV("tag-node")
	rr = env.do(http.MethodPatch, "/v1/nodes/tag-node", map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "tag-node", "resourceVersion": rv},
		"spec":       map[string]any{"tags": []string{"GPU"}},
	})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PATCH invalid tags: status=%d body=%s, want 400", rr.Code, rr.Body.String())
	}
	doc := wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
	if field := nodeTagCauseField(t, doc); field != "spec.tags" {
		t.Fatalf("PATCH causes[0].field = %q, want spec.tags", field)
	}
	rr = env.do(http.MethodGet, "/v1/nodes/tag-node", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET after rejected PATCH: status=%d body=%s", rr.Code, rr.Body.String())
	}
	got := nodeSlice(t, decodeNodeDoc(t, rr), "spec", "tags")
	if len(got) != 1 || got[0] != "gpu" {
		t.Fatalf("tags changed after rejected PATCH: %v", got)
	}

	yamlText := "apiVersion: anotify/v1\n" +
		"kind: Node\n" +
		"metadata:\n" +
		"  name: tag-node\n" +
		"  resourceVersion: " + rv + "\n" +
		"spec:\n" +
		"  tags:\n" +
		"    - BAD\n"
	rr = env.do(http.MethodPut, "/v1/nodes/tag-node/yaml", map[string]any{"yaml": yamlText})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT yaml invalid tags: status=%d body=%s, want 400", rr.Code, rr.Body.String())
	}
	doc = wantStatus(t, rr, http.StatusBadRequest, reasonValueInvalid)
	if field := nodeTagCauseField(t, doc); field != "spec.tags" {
		t.Fatalf("YAML causes[0].field = %q, want spec.tags", field)
	}

	validYAML := "apiVersion: anotify/v1\n" +
		"kind: Node\n" +
		"metadata:\n" +
		"  name: tag-node\n" +
		"  resourceVersion: " + rv + "\n" +
		"spec:\n" +
		"  tags:\n" +
		"    - build\n" +
		"    - prod\n"
	rr = env.do(http.MethodPut, "/v1/nodes/tag-node/yaml", map[string]any{"yaml": validYAML})
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT yaml valid tags: status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = env.do(http.MethodGet, "/v1/nodes/tag-node", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET after yaml put: status=%d body=%s", rr.Code, rr.Body.String())
	}
	got = nodeSlice(t, decodeNodeDoc(t, rr), "spec", "tags")
	if len(got) != 2 || got[0] != "build" || got[1] != "prod" {
		t.Fatalf("tags after valid YAML put = %v, want [build prod]", got)
	}
}

func TestNodeLegacyInvalidTagsStillReadable(t *testing.T) {
	env := newNodeTestEnv(t)
	rr := env.do(http.MethodPost, "/v1/nodes", nodeTagsBody("legacy-tags", []string{"gpu"}))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create node: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if _, err := env.db.Exec(`UPDATE nodes SET tags = ? WHERE name = ?`, `["BAD","bad","bad",""]`, "legacy-tags"); err != nil {
		t.Fatalf("seed legacy invalid tags: %v", err)
	}
	rr = env.do(http.MethodGet, "/v1/nodes/legacy-tags", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET node with legacy invalid tags: status=%d body=%s, want 200", rr.Code, rr.Body.String())
	}
	if got := nodeSlice(t, decodeNodeDoc(t, rr), "spec", "tags"); len(got) != 4 {
		t.Fatalf("legacy tags echoed = %v, want 4 entries", got)
	}
	rr = env.do(http.MethodGet, "/v1/nodes", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET nodes with legacy invalid tags: status=%d body=%s, want 200", rr.Code, rr.Body.String())
	}
	rr = env.do(http.MethodGet, "/v1/nodes/legacy-tags/yaml", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET yaml with legacy invalid tags: status=%d body=%s, want 200", rr.Code, rr.Body.String())
	}
	rv := env.configRV("legacy-tags")
	rr = env.do(http.MethodPatch, "/v1/nodes/legacy-tags", map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "legacy-tags", "resourceVersion": rv},
		"spec":       map[string]any{"tags": []string{"fixed"}},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH fixing legacy tags: status=%d body=%s, want 200", rr.Code, rr.Body.String())
	}
}
