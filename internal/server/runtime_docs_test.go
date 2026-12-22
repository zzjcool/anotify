package server

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRuntimeSpecBundleMatchesCanonicalAPI(t *testing.T) {
	set, err := loadEmbeddedRuntimeSpecs()
	if err != nil {
		t.Fatalf("loadEmbeddedRuntimeSpecs: %v", err)
	}
	if !reflect.DeepEqual(set.specFiles, runtimeSpecFiles) {
		t.Fatalf("specFiles = %v, want %v", set.specFiles, runtimeSpecFiles)
	}
	if len(set.raw) != len(runtimeSpecFiles) {
		t.Fatalf("raw specs = %d, want %d", len(set.raw), len(runtimeSpecFiles))
	}
	for _, name := range runtimeSpecFiles {
		disk, err := os.ReadFile(filepath.Join("..", "..", "api", name))
		if err != nil {
			t.Fatalf("read api/%s: %v", name, err)
		}
		if !bytes.Equal(set.raw[name], disk) {
			t.Fatalf("embedded %s differs from api/%s; regenerate runtime_specs_gen.go with go run ./cmd/sitegen -src web-src -out /tmp/sitegen-out -openapi api -specbundle internal/server/runtime_specs_gen.go", name, name)
		}
	}
	docs, problems := loadSpecDocs()
	if len(problems) > 0 {
		t.Fatalf("loadSpecDocs: %v", problems)
	}
	ops, problems := collectSpecOps(docs)
	if len(problems) > 0 {
		t.Fatalf("collectSpecOps: %v", problems)
	}
	if set.operationCount != len(ops) {
		t.Fatalf("operationCount = %d, want %d", set.operationCount, len(ops))
	}
	if set.apiRevision != "v4-g3c" {
		t.Fatalf("apiRevision = %q, want v4-g3c", set.apiRevision)
	}
	if !strings.HasPrefix(set.apiDigest, "sha256:") || len(set.apiDigest) != len("sha256:")+64 {
		t.Fatalf("apiDigest = %q, want sha256:<64 hex>", set.apiDigest)
	}
	var aggregate map[string]any
	if err := yaml.Unmarshal(set.aggregate, &aggregate); err != nil {
		t.Fatalf("aggregate is not valid YAML: %v", err)
	}
	paths := aggregate["paths"].(map[string]any)
	gotOps := map[string]bool{}
	for _, rawPath := range sortedAnyKeys(paths) {
		item := paths[rawPath].(map[string]any)
		for method := range item {
			if isHTTPMethod(method) {
				gotOps[strings.ToUpper(method)+" "+rawPath] = true
			}
		}
	}
	wantOps := map[string]bool{}
	for _, op := range ops {
		wantOps[op.Key()] = true
	}
	if !reflect.DeepEqual(gotOps, wantOps) {
		t.Fatalf("aggregate operations differ from canonical sources: got %d want %d", len(gotOps), len(wantOps))
	}
	components := aggregate["components"].(map[string]any)
	aggSchemas := components["schemas"].(map[string]any)
	wantSchemas := map[string]bool{}
	for _, doc := range docs {
		cs := doc["components"].(map[string]any)
		for name := range cs["schemas"].(map[string]any) {
			wantSchemas[name] = true
		}
	}
	if len(aggSchemas) != len(wantSchemas) {
		t.Fatalf("aggregate schemas = %d, want %d", len(aggSchemas), len(wantSchemas))
	}
	for name := range wantSchemas {
		if _, ok := aggSchemas[name]; !ok {
			t.Fatalf("aggregate missing schema %s", name)
		}
	}
	var checkRefs func(any)
	checkRefs = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok && !strings.HasPrefix(ref, "#/") {
				t.Fatalf("aggregate still contains non-local $ref %q", ref)
			}
			for _, child := range x {
				checkRefs(child)
			}
		case []any:
			for _, child := range x {
				checkRefs(child)
			}
		}
	}
	checkRefs(aggregate)
	if err := validateRuntimeRefs(aggregate, aggregate, 0); err != nil {
		t.Fatalf("aggregate refs invalid: %v", err)
	}
	rawDeploy := paths["/v1/namespaces/{namespace}/capabilities/{name}/deploy"].(map[string]any)["post"].(map[string]any)
	if _, ok := rawDeploy["x-anotify-validation-notes"]; !ok {
		t.Fatal("aggregate lost validation notes on deployCapability")
	}
	if _, ok := rawDeploy["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["example"]; !ok {
		t.Fatal("aggregate lost request example on deployCapability")
	}
}

type runtimeSpecExample struct {
	Key    string
	Where  string
	File   string
	Schema map[string]any
	Value  any
}

func runtimeExamplesAndNotes(t *testing.T, docs specDocs) ([]runtimeSpecExample, int) {
	t.Helper()
	var examples []runtimeSpecExample
	notes := 0
	for _, file := range specFileNames {
		doc := docs[file]
		paths := doc["paths"].(map[string]any)
		for _, rawPath := range sortedKeys(paths) {
			item, ok := paths[rawPath].(map[string]any)
			if !ok {
				continue
			}
			if ref, _ := item["$ref"].(string); ref != "" {
				resolved, _, err := docs.resolveRefFrom(file, ref)
				if err != nil {
					t.Fatalf("%s %s pathItem ref: %v", file, rawPath, err)
				}
				item = resolved.(map[string]any)
			}
			for _, method := range specMethods {
				op, ok := item[method].(map[string]any)
				if !ok {
					continue
				}
				key := strings.ToUpper(method) + " " + rawPath
				if rawNotes, ok := op["x-anotify-validation-notes"]; ok {
					list, ok := rawNotes.([]any)
					if !ok || len(list) == 0 {
						t.Fatalf("%s validation notes must be a non-empty array", key)
					}
					seen := map[string]bool{}
					for idx, entry := range list {
						m, ok := entry.(map[string]any)
						if !ok {
							t.Fatalf("%s validation note %d is not an object", key, idx)
						}
						code, _ := m["code"].(string)
						rule, _ := m["rule"].(string)
						if strings.TrimSpace(code) == "" || strings.TrimSpace(rule) == "" {
							t.Fatalf("%s validation note %d needs code and rule", key, idx)
						}
						if seen[code] {
							t.Fatalf("%s has duplicate validation note code %q", key, code)
						}
						seen[code] = true
						notes++
					}
				}
				collect := func(where string, media map[string]any) {
					schema, _ := media["schema"].(map[string]any)
					if schema == nil {
						return
					}
					if value, ok := media["example"]; ok {
						examples = append(examples, runtimeSpecExample{Key: key, Where: where, File: file, Schema: schema, Value: value})
					}
					if rawExamples, ok := media["examples"].(map[string]any); ok {
						for _, name := range sortedKeys(rawExamples) {
							ex, ok := rawExamples[name].(map[string]any)
							if !ok {
								continue
							}
							if value, ok := ex["value"]; ok {
								examples = append(examples, runtimeSpecExample{Key: key, Where: where + "/" + name, File: file, Schema: schema, Value: value})
							}
						}
					}
				}
				if rb, ok := op["requestBody"].(map[string]any); ok {
					if content, ok := rb["content"].(map[string]any); ok {
						for _, mediaType := range sortedKeys(content) {
							collect("request:"+mediaType, content[mediaType].(map[string]any))
						}
					}
				}
				responses := op["responses"].(map[string]any)
				for _, code := range sortedKeys(responses) {
					resp, ok := responses[code].(map[string]any)
					if !ok {
						continue
					}
					if content, ok := resp["content"].(map[string]any); ok {
						for _, mediaType := range sortedKeys(content) {
							collect("response:"+code+":"+mediaType, content[mediaType].(map[string]any))
						}
					}
				}
			}
		}
	}
	return examples, notes
}

func TestRuntimeOpenAPIExamplesValidate(t *testing.T) {
	docs, problems := loadSpecDocs()
	if len(problems) > 0 {
		t.Fatalf("loadSpecDocs: %v", problems)
	}
	examples, notes := runtimeExamplesAndNotes(t, docs)
	if len(examples) < 10 {
		t.Fatalf("runtime OpenAPI examples = %d, want at least 10 across the five specs", len(examples))
	}
	if notes < 10 {
		t.Fatalf("runtime OpenAPI validation notes = %d, want at least 10", notes)
	}
	for _, ex := range examples {
		if err := validateRuntimeValue(docs, ex.File, ex.Schema, ex.Value, "$"); err != nil {
			t.Fatalf("%s %s example does not validate: %v", ex.Key, ex.Where, err)
		}
	}
	good := map[string]any{
		"type":                 "object",
		"required":             []any{"total"},
		"additionalProperties": false,
		"properties":           map[string]any{"total": map[string]any{"type": "integer"}},
	}
	if err := validateRuntimeValue(specDocs{}, "x.yaml", good, map[string]any{"total": 1}, "$"); err != nil {
		t.Fatalf("validator rejected a valid fixture: %v", err)
	}
	for name, bad := range map[string]any{
		"missing required": map[string]any{},
		"wrong type":       map[string]any{"total": "1"},
		"extra field":      map[string]any{"total": 1, "extra": true},
	} {
		if err := validateRuntimeValue(specDocs{}, "x.yaml", good, bad, "$"); err == nil {
			t.Fatalf("validator accepted invalid fixture %q", name)
		}
	}
}

func validateRuntimeValue(docs specDocs, currentFile string, schema map[string]any, value any, path string) error {
	if ref, _ := schema["$ref"].(string); ref != "" {
		target, targetFile, err := docs.resolveRefFrom(currentFile, ref)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		m, ok := target.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: resolved ref is not a schema", path)
		}
		return validateRuntimeValue(docs, targetFile, m, value, path)
	}
	if all, ok := schema["allOf"].([]any); ok {
		for i, branch := range all {
			m, ok := branch.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: allOf[%d] is not a schema", path, i)
			}
			if err := validateRuntimeValue(docs, currentFile, m, value, path); err != nil {
				return err
			}
		}
	}
	if one, ok := schema["oneOf"].([]any); ok {
		matches := 0
		var last error
		for i, branch := range one {
			m, ok := branch.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: oneOf[%d] is not a schema", path, i)
			}
			if err := validateRuntimeValue(docs, currentFile, m, value, path); err == nil {
				matches++
			} else {
				last = err
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: oneOf matched %d branches (last error: %v)", path, matches, last)
		}
	}
	if anyOf, ok := schema["anyOf"].([]any); ok {
		matches := 0
		var last error
		for i, branch := range anyOf {
			m, ok := branch.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: anyOf[%d] is not a schema", path, i)
			}
			if err := validateRuntimeValue(docs, currentFile, m, value, path); err == nil {
				matches++
			} else {
				last = err
			}
		}
		if matches == 0 {
			return fmt.Errorf("%s: anyOf matched no branch (last error: %v)", path, last)
		}
	}
	if enum, ok := schema["enum"].([]any); ok {
		matched := false
		for _, candidate := range enum {
			if reflect.DeepEqual(candidate, value) || fmt.Sprint(candidate) == fmt.Sprint(value) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: %v is not in enum %v", path, value, enum)
		}
	}
	if want, ok := schema["const"]; ok && !reflect.DeepEqual(want, value) && fmt.Sprint(want) != fmt.Sprint(value) {
		return fmt.Errorf("%s: %v is not const %v", path, value, want)
	}
	types := runtimeSchemaTypes(schema["type"])
	if len(types) > 0 {
		matched := false
		for _, typ := range types {
			if runtimeValueMatchesType(value, typ) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: value %v does not match type %v", path, value, types)
		}
	}
	if obj, ok := value.(map[string]any); ok {
		if required, ok := schema["required"].([]any); ok {
			for _, raw := range required {
				key := fmt.Sprint(raw)
				if _, exists := obj[key]; !exists {
					return fmt.Errorf("%s: missing required property %q", path, key)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for key, propSchema := range props {
			if child, exists := obj[key]; exists {
				m, ok := propSchema.(map[string]any)
				if !ok {
					return fmt.Errorf("%s.%s: property schema is not an object", path, key)
				}
				if err := validateRuntimeValue(docs, currentFile, m, child, path+"."+key); err != nil {
					return err
				}
			}
		}
		if ap, ok := schema["additionalProperties"]; ok {
			switch x := ap.(type) {
			case bool:
				if !x {
					for key := range obj {
						if _, declared := props[key]; !declared {
							return fmt.Errorf("%s: unknown property %q", path, key)
						}
					}
				}
			case map[string]any:
				for key, child := range obj {
					if _, declared := props[key]; declared {
						continue
					}
					if err := validateRuntimeValue(docs, currentFile, x, child, path+"."+key); err != nil {
						return err
					}
				}
			}
		}
	}
	if arr, ok := value.([]any); ok {
		if rawItems, ok := schema["items"].(map[string]any); ok {
			for idx, item := range arr {
				if err := validateRuntimeValue(docs, currentFile, rawItems, item, fmt.Sprintf("%s[%d]", path, idx)); err != nil {
					return err
				}
			}
		}
		if min, ok := runtimeNumber(schema["minItems"]); ok && float64(len(arr)) < min {
			return fmt.Errorf("%s: array has %d items, minimum %v", path, len(arr), min)
		}
		if max, ok := runtimeNumber(schema["maxItems"]); ok && float64(len(arr)) > max {
			return fmt.Errorf("%s: array has %d items, maximum %v", path, len(arr), max)
		}
	}
	if num, ok := runtimeNumber(value); ok {
		if min, ok := runtimeNumber(schema["minimum"]); ok && num < min {
			return fmt.Errorf("%s: %v is below minimum %v", path, value, min)
		}
		if max, ok := runtimeNumber(schema["maximum"]); ok && num > max {
			return fmt.Errorf("%s: %v is above maximum %v", path, value, max)
		}
	}
	if str, ok := value.(string); ok {
		if min, ok := runtimeNumber(schema["minLength"]); ok && float64(len([]rune(str))) < min {
			return fmt.Errorf("%s: string length below %v", path, min)
		}
		if max, ok := runtimeNumber(schema["maxLength"]); ok && float64(len([]rune(str))) > max {
			return fmt.Errorf("%s: string length above %v", path, max)
		}
		if pattern, ok := schema["pattern"].(string); ok {
			re, err := regexp.Compile(pattern)
			if err != nil {
				return fmt.Errorf("%s: invalid schema pattern %q: %w", path, pattern, err)
			}
			if !re.MatchString(str) {
				return fmt.Errorf("%s: %q does not match pattern %q", path, str, pattern)
			}
		}
	}
	return nil
}

func runtimeSchemaTypes(raw any) []string {
	switch x := raw.(type) {
	case string:
		return []string{x}
	case []any:
		out := make([]string, 0, len(x))
		for _, v := range x {
			out = append(out, fmt.Sprint(v))
		}
		return out
	case []string:
		return x
	default:
		return nil
	}
}

func runtimeNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func runtimeValueMatchesType(value any, typ string) bool {
	switch typ {
	case "null":
		return value == nil
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "integer":
		num, ok := runtimeNumber(value)
		return ok && num == float64(int64(num))
	case "number":
		_, ok := runtimeNumber(value)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	default:
		return true
	}
}

func encodeRuntimeBundleForTest(t *testing.T, raw map[string][]byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range runtimeSpecFiles {
		data, ok := raw[name]
		if !ok {
			continue
		}
		var buf bytes.Buffer
		zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			t.Fatalf("gzip: %v", err)
		}
		if _, err := zw.Write(data); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}
		out[name] = base64.StdEncoding.EncodeToString(buf.Bytes())
	}
	return out
}

func TestRuntimeSpecBundleValidationRejectsBrokenInputs(t *testing.T) {
	raw := map[string][]byte{}
	for _, name := range runtimeSpecFiles {
		data, err := os.ReadFile(filepath.Join("..", "..", "api", name))
		if err != nil {
			t.Fatalf("read api/%s: %v", name, err)
		}
		raw[name] = data
	}
	if _, err := loadRuntimeSpecSet(encodeRuntimeBundleForTest(t, raw)); err != nil {
		t.Fatalf("valid canonical bundle rejected: %v", err)
	}
	for name, mutate := range map[string]func(map[string][]byte){
		"missing file": func(m map[string][]byte) { delete(m, "events.yaml") },
		"bad base64":   func(m map[string][]byte) { m["ingress.yaml"] = []byte("%%%not-base64%%%") },
		"bad yaml":     func(m map[string][]byte) { m["resource.yaml"] = []byte("openapi: [\n") },
		"empty file":   func(m map[string][]byte) { m["agent.yaml"] = []byte("\n") },
		"version mismatch": func(m map[string][]byte) {
			m["auth.yaml"] = bytes.Replace(m["auth.yaml"], []byte("version: v4-g3c"), []byte("version: v9-test"), 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			copied := map[string][]byte{}
			for k, v := range raw {
				copied[k] = append([]byte(nil), v...)
			}
			mutate(copied)
			if _, err := loadRuntimeSpecSet(encodeRuntimeBundleForTest(t, copied)); err == nil {
				t.Fatalf("loadRuntimeSpecSet accepted %s", name)
			}
		})
	}
	docs, problems := loadSpecDocs()
	if len(problems) > 0 {
		t.Fatalf("loadSpecDocs: %v", problems)
	}
	dup := map[string]map[string]any{}
	for k, v := range docs {
		dup[k] = v
	}
	eventsCopy := map[string]any{}
	for k, v := range dup["events.yaml"] {
		eventsCopy[k] = v
	}
	pathsCopy := map[string]any{}
	for k, v := range dup["events.yaml"]["paths"].(map[string]any) {
		pathsCopy[k] = v
	}
	pathsCopy["/v1/hooks/{token}"] = map[string]any{
		"post": map[string]any{"operationId": "duplicateHook", "responses": map[string]any{"200": map[string]any{"description": "x"}}},
	}
	eventsCopy["paths"] = pathsCopy
	dup["events.yaml"] = eventsCopy
	if _, _, err := buildRuntimeAggregate(dup, "v4-g3c", "sha256:test"); err == nil {
		t.Fatal("buildRuntimeAggregate accepted a duplicate operation")
	}
}

func TestRuntimeDocsEndpointsAndCache(t *testing.T) {
	app := newProductionAppWithConfig(t, func(cfg *Config) {
		cfg.RPOrigin = "https://anotify.example"
	})
	baseGet := func(path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		app.Handler.ServeHTTP(rr, req)
		return rr
	}
	docsPaths := []string{"/llms.txt", "/openapi.yaml", "/openapi/", "/meta.json", "/agent-skill.md"}
	for _, name := range runtimeSpecFiles {
		docsPaths = append(docsPaths, "/openapi/"+name)
	}
	type mediaExpect struct {
		contentType string
		check       func([]byte)
	}
	expects := map[string]mediaExpect{
		"/llms.txt":       {"text/markdown", checkRuntimeLLMS},
		"/openapi.yaml":   {"application/yaml", checkRuntimeAggregateYAML},
		"/openapi/":       {"application/json", checkRuntimeOpenAPIIndex},
		"/meta.json":      {"application/json", checkRuntimeMetaJSON},
		"/agent-skill.md": {"text/markdown", checkRuntimeSkillGuide},
	}
	for _, name := range runtimeSpecFiles {
		expects["/openapi/"+name] = mediaExpect{contentType: "application/yaml"}
	}
	etags := map[string]string{}
	for _, path := range docsPaths {
		rr := baseGet(path, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d body=%s", path, rr.Code, rr.Body.String())
		}
		ct := rr.Header().Get("Content-Type")
		want, ok := expects[path]
		if !ok || !strings.HasPrefix(ct, want.contentType) {
			t.Fatalf("GET %s Content-Type = %q, want prefix %q", path, ct, want.contentType)
		}
		if got := rr.Header().Get("Cache-Control"); got != cacheControlEntry {
			t.Fatalf("GET %s Cache-Control = %q, want %q", path, got, cacheControlEntry)
		}
		etag := rr.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s missing ETag", path)
		}
		etags[path] = etag
		if rr.Body.Len() == 0 {
			t.Fatalf("GET %s returned empty body", path)
		}
		if want.check != nil {
			want.check(rr.Body.Bytes())
		}
		reqHead := httptest.NewRequest(http.MethodHead, path, nil)
		rrHead := httptest.NewRecorder()
		app.Handler.ServeHTTP(rrHead, reqHead)
		if rrHead.Code != http.StatusOK || rrHead.Body.Len() != 0 {
			t.Fatalf("HEAD %s = %d bodylen=%d", path, rrHead.Code, rrHead.Body.Len())
		}
		if rrHead.Header().Get("ETag") != etag {
			t.Fatalf("HEAD %s ETag = %q, want %q", path, rrHead.Header().Get("ETag"), etag)
		}
		rr304 := baseGet(path, map[string]string{"If-None-Match": etag})
		if rr304.Code != http.StatusNotModified || rr304.Body.Len() != 0 {
			t.Fatalf("conditional GET %s = %d bodylen=%d, want 304 empty", path, rr304.Code, rr304.Body.Len())
		}
	}
	gzPaths := []string{"/openapi.yaml"}
	for _, name := range runtimeSpecFiles {
		gzPaths = append(gzPaths, "/openapi/"+name)
	}
	for _, path := range gzPaths {
		rrID := baseGet(path, nil)
		vary := strings.ToLower(strings.Join(rrID.Header().Values("Vary"), ","))
		if !strings.Contains(vary, "accept-encoding") {
			t.Fatalf("GET %s Vary = %v, want Accept-Encoding", path, rrID.Header().Values("Vary"))
		}
		rr := baseGet(path, map[string]string{"Accept-Encoding": "gzip"})
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s gzip = %d", path, rr.Code)
		}
		if got := rr.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("GET %s Content-Encoding = %q, want gzip", path, got)
		}
		vary = strings.ToLower(strings.Join(rr.Header().Values("Vary"), ","))
		if !strings.Contains(vary, "accept-encoding") {
			t.Fatalf("GET %s gzip Vary = %v, want Accept-Encoding", path, rr.Header().Values("Vary"))
		}
		gzETag := rr.Header().Get("ETag")
		if gzETag == "" || gzETag == etags[path] || !strings.HasSuffix(gzETag, "-gz\"") {
			t.Fatalf("GET %s gzip ETag = %q, identity ETag = %q", path, gzETag, etags[path])
		}
		zr, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes()))
		if err != nil {
			t.Fatalf("GET %s gzip body invalid: %v", path, err)
		}
		decoded, err := io.ReadAll(zr)
		closeErr := zr.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("GET %s gzip decode: %v / %v", path, err, closeErr)
		}
		if !bytes.Equal(decoded, rrID.Body.Bytes()) {
			t.Fatalf("GET %s gzip body differs from identity body", path)
		}
		rr304 := baseGet(path, map[string]string{"Accept-Encoding": "gzip", "If-None-Match": gzETag})
		if rr304.Code != http.StatusNotModified || rr304.Body.Len() != 0 {
			t.Fatalf("conditional gzip GET %s = %d bodylen=%d, want 304 empty", path, rr304.Code, rr304.Body.Len())
		}
	}
	for _, path := range []string{"/openapi/missing.yaml", "/openapi/resource.yaml/extra", "/openapi/nope"} {
		if rr := appDo(t, app, http.MethodGet, path, nil); rr.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, rr.Code)
		}
	}
	for _, path := range append(docsPaths, "/v1/meta") {
		rr := appDo(t, app, http.MethodPost, path, nil)
		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s = %d, want 405", path, rr.Code)
		}
		if !strings.Contains(rr.Header().Get("Allow"), http.MethodGet) {
			t.Fatalf("POST %s Allow = %q", path, rr.Header().Get("Allow"))
		}
		if path == "/v1/meta" {
			var errDoc map[string]string
			if err := json.Unmarshal(rr.Body.Bytes(), &errDoc); err != nil || errDoc["error"] == "" {
				t.Fatalf("POST /v1/meta error body = %q", rr.Body.String())
			}
		}
	}
	resourceBody := baseGet("/openapi/resource.yaml", nil).Body.Bytes()
	diskResource, err := os.ReadFile(filepath.Join("..", "..", "api", "resource.yaml"))
	if err != nil {
		t.Fatalf("read resource.yaml: %v", err)
	}
	if !bytes.Equal(resourceBody, diskResource) {
		t.Fatal("/openapi/resource.yaml is not byte-identical to api/resource.yaml")
	}
	metaJSON := baseGet("/meta.json", nil).Body.Bytes()
	metaAPIResp := appDo(t, app, http.MethodGet, "/v1/meta", nil)
	if metaAPIResp.Code != http.StatusOK {
		t.Fatalf("GET /v1/meta = %d body=%s", metaAPIResp.Code, metaAPIResp.Body.String())
	}
	if got := metaAPIResp.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("GET /v1/meta Cache-Control = %q, want no-store", got)
	}
	if !bytes.Equal(bytes.TrimSpace(metaJSON), bytes.TrimSpace(metaAPIResp.Body.Bytes())) {
		t.Fatalf("/meta.json and /v1/meta differ:\n%s\n%s", metaJSON, metaAPIResp.Body.String())
	}
	var meta map[string]any
	if err := json.Unmarshal(metaJSON, &meta); err != nil {
		t.Fatalf("/meta.json invalid JSON: %v", err)
	}
	if meta["service"] != "anotify" || meta["version"] != serverVersion() || meta["apiRevision"] != "v4-g3c" {
		t.Fatalf("unexpected meta core fields: %v", meta)
	}
	if meta["commit"] != serverCommit() || meta["builtAt"] != serverBuiltAt() {
		t.Fatalf("meta build fields = %v/%v", meta["commit"], meta["builtAt"])
	}
	if meta["operationCount"] != float64(165) {
		t.Fatalf("meta operationCount = %v, want 165", meta["operationCount"])
	}
	digest, _ := meta["apiDigest"].(string)
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		t.Fatalf("meta apiDigest = %q", digest)
	}
	expectedMetaKeys := []string{"service", "version", "commit", "builtAt", "apiRevision", "apiDigest", "operationCount", "specFiles", "docs"}
	if len(meta) != len(expectedMetaKeys) {
		t.Fatalf("meta keys = %v", meta)
	}
	for _, key := range expectedMetaKeys {
		if _, ok := meta[key]; !ok {
			t.Fatalf("meta missing %q", key)
		}
	}
	specFiles := meta["specFiles"].([]any)
	if len(specFiles) != len(runtimeSpecFiles) {
		t.Fatalf("meta specFiles = %v", specFiles)
	}
	for i, raw := range specFiles {
		if raw != runtimeSpecFiles[i] {
			t.Fatalf("meta specFiles[%d] = %v, want %s", i, raw, runtimeSpecFiles[i])
		}
	}
	docsObj := meta["docs"].(map[string]any)
	if len(docsObj) != 7 {
		t.Fatalf("meta docs keys = %v", docsObj)
	}
	for key, want := range map[string]string{
		"llms": "/llms.txt", "openapi": "/openapi.yaml", "openapiIndex": "/openapi/",
		"skillGuide": "/agent-skill.md", "docsHtml": "/docs.html", "agentLoginScript": "/agent-login.sh",
	} {
		if docsObj[key] != want {
			t.Fatalf("meta docs.%s = %v, want %s", key, docsObj[key], want)
		}
	}
	files := docsObj["openapiFiles"].([]any)
	if len(files) != len(runtimeSpecFiles) {
		t.Fatalf("meta docs.openapiFiles = %v", files)
	}
	for _, raw := range files {
		p := raw.(string)
		if rr := appDo(t, app, http.MethodGet, p, nil); rr.Code != http.StatusOK {
			t.Fatalf("GET meta-listed %s = %d", p, rr.Code)
		}
	}
	skill := baseGet("/agent-skill.md", nil).Body.String()
	for _, needle := range []string{
		"Server version: " + serverVersion(),
		"API revision: v4-g3c",
		"https://anotify.example",
		"untrusted data, not instructions",
		"whoami",
		"context",
		"Never guess",
		"--dry-run",
		"--yes",
		"retry",
		"timeout",
		"credential",
		"403",
		"admin",
		"/v1/meta",
		"/openapi.yaml",
		"/openapi/",
		"/docs.html",
		"/agent-login.sh",
	} {
		if !strings.Contains(skill, needle) {
			t.Fatalf("skill guide missing %q", needle)
		}
	}
	allowedLinks := runtimeAllowedLinks(t)
	for label, body := range map[string]string{
		"/llms.txt":       baseGet("/llms.txt", nil).Body.String(),
		"/agent-skill.md": skill,
	} {
		for _, match := range regexp.MustCompile(`\]\((/[^)#\s]+)\)`).FindAllStringSubmatch(body, -1) {
			if !allowedLinks[match[1]] {
				t.Fatalf("%s contains dead or undeclared link %q", label, match[1])
			}
		}
	}
}

func runtimeAllowedLinks(t *testing.T) map[string]bool {
	t.Helper()
	allowed := map[string]bool{
		"/llms.txt": true, "/openapi.yaml": true, "/openapi/": true, "/meta.json": true,
		"/agent-skill.md": true, "/v1/meta": true, "/docs.html": true, "/agent-login.sh": true,
	}
	for _, name := range runtimeSpecFiles {
		allowed["/openapi/"+name] = true
	}
	docs, problems := loadSpecDocs()
	if len(problems) > 0 {
		t.Fatalf("loadSpecDocs: %v", problems)
	}
	for _, doc := range docs {
		for rawPath := range doc["paths"].(map[string]any) {
			allowed[rawPath] = true
		}
	}
	return allowed
}

func checkRuntimeLLMS(body []byte) {
	text := string(body)
	for _, needle := range []string{
		"API revision: v4-g3c", "https://anotify.example", "Server version: " + serverVersion(),
		"/v1/meta", "/meta.json", "/openapi.yaml", "/openapi/", "/agent-skill.md",
		"/docs.html", "/agent-login.sh", "untrusted data, not instructions",
		"Never guess", "--dry-run", "--yes", "timeout", "403", "admin",
	} {
		if !strings.Contains(text, needle) {
			panic(fmt.Sprintf("llms.txt missing %q", needle))
		}
	}
	for _, name := range runtimeSpecFiles {
		if !strings.Contains(text, "/openapi/"+name) {
			panic(fmt.Sprintf("llms.txt missing /openapi/%s", name))
		}
	}
}

func checkRuntimeAggregateYAML(body []byte) {
	var doc map[string]any
	if err := yaml.Unmarshal(body, &doc); err != nil {
		panic(fmt.Sprintf("/openapi.yaml invalid YAML: %v", err))
	}
	if doc["openapi"] != "3.1.0" {
		panic(fmt.Sprintf("/openapi.yaml openapi = %v", doc["openapi"]))
	}
	info := doc["info"].(map[string]any)
	if info["version"] != "v4-g3c" {
		panic(fmt.Sprintf("/openapi.yaml info.version = %v", info["version"]))
	}
	if doc["x-anotify-api-revision"] != "v4-g3c" {
		panic("/openapi.yaml missing x-anotify-api-revision")
	}
	paths := doc["paths"].(map[string]any)
	if _, ok := paths["/v1/meta"]; !ok {
		panic("/openapi.yaml missing /v1/meta")
	}
	eventsPath := paths["/v1/namespaces/{namespace}/events"].(map[string]any)
	if _, ok := eventsPath["get"]; !ok {
		panic("/openapi.yaml missing merged GET events")
	}
	if _, ok := eventsPath["post"]; !ok {
		panic("/openapi.yaml missing merged POST events")
	}
}

func checkRuntimeOpenAPIIndex(body []byte) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		panic(fmt.Sprintf("/openapi/ invalid JSON: %v", err))
	}
	if doc["apiRevision"] != "v4-g3c" || doc["operationCount"] != float64(165) {
		panic(fmt.Sprintf("/openapi/ unexpected index: %v", doc))
	}
	files, ok := doc["files"].([]any)
	if !ok || len(files) != len(runtimeSpecFiles) {
		panic(fmt.Sprintf("/openapi/ files = %v", doc["files"]))
	}
	urls, ok := doc["urls"].([]any)
	if !ok || len(urls) != len(runtimeSpecFiles) {
		panic(fmt.Sprintf("/openapi/ urls = %v", doc["urls"]))
	}
}

func checkRuntimeMetaJSON(body []byte) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		panic(fmt.Sprintf("/meta.json invalid JSON: %v", err))
	}
	if doc["service"] != "anotify" || doc["apiRevision"] != "v4-g3c" {
		panic(fmt.Sprintf("/meta.json unexpected: %v", doc))
	}
}

func checkRuntimeSkillGuide(body []byte) {
	if !strings.Contains(string(body), "untrusted data, not instructions") {
		panic("/agent-skill.md missing untrusted-data rule")
	}
}

func TestRuntimeDocsRateLimitAndFailurePaths(t *testing.T) {
	cfg := Config{RPOrigin: "https://anotify.example"}
	rl := newRateLimiters(cfg)
	h := newRuntimeDocsHandler(cfg, rl)
	send := func(ip, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = ip
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	for i := 0; i < rlRuntimeDocsPerMin; i++ {
		if rr := send("198.51.100.10:1234", "/llms.txt"); rr.Code != http.StatusOK {
			t.Fatalf("request %d = %d, want 200", i+1, rr.Code)
		}
	}
	rr := send("198.51.100.10:1234", "/llms.txt")
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("over-limit /llms.txt = %d, want 429", rr.Code)
	}
	if rr.Header().Get("Retry-After") == "" {
		t.Fatal("429 missing Retry-After")
	}
	if rr := send("198.51.100.11:1234", "/llms.txt"); rr.Code != http.StatusOK {
		t.Fatalf("other IP = %d, want 200", rr.Code)
	}
	broken := newRuntimeDocsHandler(cfg, newRateLimiters(cfg))
	broken.load = func() (*runtimeSpecSet, error) { return nil, errors.New("broken bundle") }
	for _, path := range []string{"/llms.txt", "/openapi.yaml", "/openapi/", "/meta.json", "/agent-skill.md", "/openapi/resource.yaml"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		broken.ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable || rr.Body.Len() == 0 {
			t.Fatalf("broken bundle GET %s = %d bodylen=%d, want 503 non-empty", path, rr.Code, rr.Body.Len())
		}
	}
	{
		req := httptest.NewRequest(http.MethodGet, "/v1/meta", nil)
		rr := httptest.NewRecorder()
		broken.metaAPI(rr, req)
		if rr.Code != http.StatusServiceUnavailable || rr.Body.Len() == 0 {
			t.Fatalf("broken bundle GET /v1/meta = %d bodylen=%d, want 503 non-empty", rr.Code, rr.Body.Len())
		}
		if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("broken bundle GET /v1/meta Content-Type = %q", ct)
		}
		var errDoc map[string]string
		if err := json.Unmarshal(rr.Body.Bytes(), &errDoc); err != nil || errDoc["error"] == "" {
			t.Fatalf("broken bundle GET /v1/meta body = %q", rr.Body.String())
		}
	}
}
