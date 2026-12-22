package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

var apiSpecFileNames = []string{"resource.yaml", "events.yaml", "agent.yaml", "ingress.yaml", "auth.yaml"}

var maxAPIResponseBytes int64 = 64 << 20

var (
	apiSpecsOnce sync.Once
	apiSpecsDocs map[string]map[string]any
	apiSpecsErr  error
)

type apiOperationSummary struct {
	OperationID string   `json:"operationId,omitempty"`
	Method      string   `json:"method"`
	Path        string   `json:"path"`
	Summary     string   `json:"summary,omitempty"`
	Tags        []string `json:"tags"`
	SpecFile    string   `json:"specFile"`
}

type apiListResult struct {
	Total      int                   `json:"total"`
	SpecFiles  []string              `json:"specFiles"`
	Operations []apiOperationSummary `json:"operations"`
}

type apiParameterDoc struct {
	Name        string `json:"name"`
	In          string `json:"in"`
	Required    bool   `json:"required"`
	Description string `json:"description,omitempty"`
	Schema      any    `json:"schema,omitempty"`
	Example     any    `json:"example,omitempty"`
}

type apiExampleDoc struct {
	Status      string `json:"status,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	Name        string `json:"name,omitempty"`
	Value       any    `json:"value"`
}

type apiMediaDoc struct {
	ContentType string          `json:"contentType"`
	Schema      any             `json:"schema,omitempty"`
	Examples    []apiExampleDoc `json:"examples"`
}

type apiRequestBodyDoc struct {
	Required bool          `json:"required"`
	Content  []apiMediaDoc `json:"content"`
}

type apiResponseDoc struct {
	Status      string        `json:"status"`
	Description string        `json:"description,omitempty"`
	Content     []apiMediaDoc `json:"content"`
}

type apiValidationNote struct {
	Code string `json:"code"`
	Rule string `json:"rule"`
}

type apiOperationDoc struct {
	OperationID      string              `json:"operationId,omitempty"`
	Method           string              `json:"method"`
	Path             string              `json:"path"`
	SpecFile         string              `json:"specFile"`
	Tags             []string            `json:"tags"`
	Summary          string              `json:"summary,omitempty"`
	Description      string              `json:"description,omitempty"`
	Security         any                 `json:"security,omitempty"`
	Parameters       []apiParameterDoc   `json:"parameters"`
	RequestBody      *apiRequestBodyDoc  `json:"requestBody,omitempty"`
	InputSchema      any                 `json:"inputSchema,omitempty"`
	RequestExamples  []apiExampleDoc     `json:"requestExamples"`
	Responses        []apiResponseDoc    `json:"responses"`
	OutputSchema     any                 `json:"outputSchema,omitempty"`
	ResponseExamples []apiExampleDoc     `json:"responseExamples"`
	ValidationNotes  []apiValidationNote `json:"validationNotes"`
}

type apiOperationRef struct {
	Method        string
	Path          string
	OperationID   string
	SpecFile      string
	Summary       string
	Tags          []string
	Operation     map[string]any
	OperationFile string
	PathParams    []any
	PathFile      string
}

type apiIndex struct {
	docs  map[string]map[string]any
	ops   []*apiOperationRef
	byID  map[string][]*apiOperationRef
	byKey map[string]*apiOperationRef
}

type apiResolver struct {
	docs map[string]map[string]any
}

type apiHTTPConfig struct {
	client        *http.Client
	baseURL       string
	authorization string
}

func decodeAPISpecBase64(encoded string) ([]byte, error) {
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(zr)
	closeErr := zr.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return data, nil
}

func loadEmbeddedAPISpecs() (map[string]map[string]any, error) {
	apiSpecsOnce.Do(func() {
		docs := make(map[string]map[string]any, len(apiSpecFileNames))
		for _, name := range apiSpecFileNames {
			encoded, ok := embeddedAPISpecBundle[name]
			if !ok || strings.TrimSpace(encoded) == "" {
				apiSpecsErr = fmt.Errorf("embedded OpenAPI bundle missing %s", name)
				return
			}
			raw, err := decodeAPISpecBase64(encoded)
			if err != nil {
				apiSpecsErr = fmt.Errorf("embedded OpenAPI %s: %w", name, err)
				return
			}
			var doc map[string]any
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				apiSpecsErr = fmt.Errorf("embedded OpenAPI %s: %w", name, err)
				return
			}
			if len(doc) == 0 {
				apiSpecsErr = fmt.Errorf("embedded OpenAPI %s is empty", name)
				return
			}
			docs[name] = doc
		}
		apiSpecsDocs = docs
	})
	return apiSpecsDocs, apiSpecsErr
}

func asAPIMap(value any) (map[string]any, bool) {
	m, ok := value.(map[string]any)
	return m, ok
}

func asAPIList(value any) []any {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	return list
}

func apiString(value any) string {
	if value == nil {
		return ""
	}
	if s, ok := value.(string); ok {
		return s
	}
	return fmt.Sprint(value)
}

func apiBool(value any) bool {
	b, ok := value.(bool)
	return ok && b
}

func apiStringSlice(value any) []string {
	out := []string{}
	for _, item := range asAPIList(value) {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func sortedAPIKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func isAPIMethod(key string) bool {
	switch strings.ToLower(key) {
	case "get", "post", "put", "patch", "delete", "head", "options", "trace":
		return true
	}
	return false
}

func apiMethodRank(method string) int {
	switch method {
	case "GET":
		return 0
	case "POST":
		return 1
	case "PUT":
		return 2
	case "PATCH":
		return 3
	case "DELETE":
		return 4
	case "HEAD":
		return 5
	case "OPTIONS":
		return 6
	case "TRACE":
		return 7
	default:
		return 8
	}
}

func (r *apiResolver) resolveRef(currentFile, ref string) (any, string, error) {
	filePart, pointer, hasPointer := strings.Cut(ref, "#")
	targetFile := currentFile
	if filePart != "" {
		if strings.Contains(filePart, "://") || strings.HasPrefix(filePart, "/") {
			return nil, currentFile, fmt.Errorf("ref %q must be local", ref)
		}
		targetFile = strings.TrimPrefix(filePart, "./")
		if strings.Contains(targetFile, "/") || targetFile == "." || targetFile == ".." {
			return nil, currentFile, fmt.Errorf("ref %q escapes spec directory", ref)
		}
		doc, ok := r.docs[targetFile]
		if !ok {
			return nil, currentFile, fmt.Errorf("ref %q points to missing spec", ref)
		}
		node := any(doc)
		if !hasPointer || pointer == "" {
			return node, targetFile, nil
		}
		return resolveAPIPointer(node, pointer, targetFile, ref)
	}
	if !hasPointer || pointer == "" {
		return r.docs[targetFile], targetFile, nil
	}
	return resolveAPIPointer(r.docs[targetFile], pointer, targetFile, ref)
}

func resolveAPIPointer(node any, pointer, targetFile, ref string) (any, string, error) {
	for _, rawSeg := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		seg := strings.ReplaceAll(strings.ReplaceAll(rawSeg, "~1", "/"), "~0", "~")
		m, ok := node.(map[string]any)
		if !ok {
			return nil, targetFile, fmt.Errorf("ref %q traverses non-object", ref)
		}
		v, ok := m[seg]
		if !ok {
			return nil, targetFile, fmt.Errorf("ref %q missing segment %s", ref, seg)
		}
		node = v
	}
	return node, targetFile, nil
}

func (r *apiResolver) object(currentFile string, value any, depth int) (map[string]any, string, error) {
	if depth > 16 {
		return nil, currentFile, fmt.Errorf("OpenAPI ref cycle in %s", currentFile)
	}
	m, ok := asAPIMap(value)
	if !ok {
		return nil, currentFile, fmt.Errorf("OpenAPI object expected in %s", currentFile)
	}
	ref, hasRef := m["$ref"].(string)
	if !hasRef {
		return m, currentFile, nil
	}
	target, targetFile, err := r.resolveRef(currentFile, ref)
	if err != nil {
		return nil, currentFile, err
	}
	return r.object(targetFile, target, depth+1)
}

func (r *apiResolver) deep(currentFile string, value any, stack map[string]bool, depth int) (any, error) {
	if depth > 32 {
		return value, nil
	}
	switch x := value.(type) {
	case map[string]any:
		if ref, ok := x["$ref"].(string); ok {
			key := currentFile + "\x00" + ref
			if stack[key] {
				return map[string]any{"$ref": ref}, nil
			}
			target, targetFile, err := r.resolveRef(currentFile, ref)
			if err != nil {
				return nil, err
			}
			next := make(map[string]bool, len(stack)+1)
			for k, v := range stack {
				next[k] = v
			}
			next[key] = true
			return r.deep(targetFile, target, next, depth+1)
		}
		out := make(map[string]any, len(x))
		for k, v := range x {
			resolved, err := r.deep(currentFile, v, stack, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = resolved
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			resolved, err := r.deep(currentFile, v, stack, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = resolved
		}
		return out, nil
	default:
		return value, nil
	}
}

func loadAPIIndex() (*apiIndex, error) {
	docs, err := loadEmbeddedAPISpecs()
	if err != nil {
		return nil, err
	}
	resolver := &apiResolver{docs: docs}
	idx := &apiIndex{
		docs:  docs,
		byID:  map[string][]*apiOperationRef{},
		byKey: map[string]*apiOperationRef{},
	}
	for _, name := range apiSpecFileNames {
		doc := docs[name]
		paths, ok := asAPIMap(doc["paths"])
		if !ok {
			continue
		}
		for _, path := range sortedAPIKeys(paths) {
			item, itemFile, err := resolver.object(name, paths[path], 0)
			if err != nil {
				return nil, fmt.Errorf("OpenAPI %s path %s: %w", name, path, err)
			}
			pathParams := asAPIList(item["parameters"])
			for _, key := range sortedAPIKeys(item) {
				if !isAPIMethod(key) {
					continue
				}
				op, opFile, err := resolver.object(itemFile, item[key], 0)
				if err != nil {
					return nil, fmt.Errorf("OpenAPI %s %s %s: %w", name, strings.ToUpper(key), path, err)
				}
				ref := &apiOperationRef{
					Method:        strings.ToUpper(key),
					Path:          path,
					OperationID:   apiString(op["operationId"]),
					SpecFile:      name,
					Summary:       apiString(op["summary"]),
					Tags:          apiStringSlice(op["tags"]),
					Operation:     op,
					OperationFile: opFile,
					PathParams:    pathParams,
					PathFile:      itemFile,
				}
				idx.ops = append(idx.ops, ref)
				idx.byKey[ref.Method+"\x00"+ref.Path] = ref
				if ref.OperationID != "" {
					idx.byID[ref.OperationID] = append(idx.byID[ref.OperationID], ref)
				}
			}
		}
	}
	sort.Slice(idx.ops, func(i, j int) bool {
		if idx.ops[i].Path != idx.ops[j].Path {
			return idx.ops[i].Path < idx.ops[j].Path
		}
		return apiMethodRank(idx.ops[i].Method) < apiMethodRank(idx.ops[j].Method)
	})
	return idx, nil
}

func apiTemplateMatches(template, concrete string) bool {
	templateParts := strings.Split(strings.TrimPrefix(template, "/"), "/")
	concreteParts := strings.Split(strings.TrimPrefix(concrete, "/"), "/")
	if len(templateParts) != len(concreteParts) {
		return false
	}
	for i := range templateParts {
		part := templateParts[i]
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			if concreteParts[i] == "" {
				return false
			}
			continue
		}
		if part != concreteParts[i] {
			return false
		}
	}
	return true
}

func apiHasPlaceholder(path string) bool {
	rest := path
	for {
		start := strings.IndexByte(rest, '{')
		if start < 0 {
			return false
		}
		end := strings.IndexByte(rest[start:], '}')
		if end < 0 {
			return false
		}
		if end > 1 {
			return true
		}
		rest = rest[start+end:]
	}
}

func apiPathWithoutQuery(path string) string {
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		return path[:idx]
	}
	return path
}

func apiQueryConcretePath(query string) string {
	fields := strings.Fields(strings.TrimSpace(query))
	if len(fields) == 2 && strings.HasPrefix(fields[1], "/") {
		return fields[1]
	}
	if len(fields) == 1 && strings.HasPrefix(fields[0], "/") {
		return fields[0]
	}
	return ""
}

func (idx *apiIndex) resolveID(id string) (*apiOperationRef, string, error) {
	if matches := idx.byID[id]; len(matches) == 1 {
		return matches[0], "", nil
	} else if len(matches) > 1 {
		return nil, "operation_ambiguous", fmt.Errorf("operationId %q matches multiple operations", id)
	}
	var matches []*apiOperationRef
	for _, op := range idx.ops {
		if op.OperationID != "" && strings.EqualFold(op.OperationID, id) {
			matches = append(matches, op)
		}
	}
	if len(matches) == 1 {
		return matches[0], "", nil
	}
	if len(matches) > 1 {
		return nil, "operation_ambiguous", fmt.Errorf("operationId %q is ambiguous: %s", id, apiFormatCandidates(matches))
	}
	return nil, "operation_not_found", fmt.Errorf("operationId %q not found in embedded OpenAPI", id)
}

func (idx *apiIndex) resolveMethodPath(method, path string) (*apiOperationRef, string, error) {
	if ref, ok := idx.byKey[method+"\x00"+path]; ok {
		return ref, "", nil
	}
	lookup := apiPathWithoutQuery(path)
	var matches []*apiOperationRef
	for _, op := range idx.ops {
		if op.Method == method && apiTemplateMatches(op.Path, lookup) {
			matches = append(matches, op)
		}
	}
	if len(matches) == 1 {
		return matches[0], "", nil
	}
	if len(matches) > 1 {
		return nil, "operation_ambiguous", fmt.Errorf("%s %s matches multiple operations: %s", method, path, apiFormatCandidates(matches))
	}
	return nil, "operation_not_found", fmt.Errorf("operation %s %s not found in embedded OpenAPI", method, path)
}

func (idx *apiIndex) resolvePathOnly(path string) (*apiOperationRef, string, error) {
	var matches []*apiOperationRef
	for _, op := range idx.ops {
		if op.Path == path {
			matches = append(matches, op)
		}
	}
	if len(matches) == 0 {
		lookup := apiPathWithoutQuery(path)
		for _, op := range idx.ops {
			if apiTemplateMatches(op.Path, lookup) {
				matches = append(matches, op)
			}
		}
	}
	if len(matches) == 1 {
		return matches[0], "", nil
	}
	if len(matches) > 1 {
		return nil, "operation_ambiguous", fmt.Errorf("path %s is ambiguous: %s", path, apiFormatCandidates(matches))
	}
	return nil, "operation_not_found", fmt.Errorf("path %s not found in embedded OpenAPI", path)
}

func (idx *apiIndex) resolveQuery(query string) (*apiOperationRef, string, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, "invalid_operation", errors.New("operation is required")
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 2 {
		method := strings.ToUpper(fields[0])
		if isAPIMethod(method) && strings.HasPrefix(fields[1], "/") {
			return idx.resolveMethodPath(method, fields[1])
		}
	}
	if len(fields) == 1 {
		if strings.HasPrefix(fields[0], "/") {
			return idx.resolvePathOnly(fields[0])
		}
		return idx.resolveID(fields[0])
	}
	return nil, "invalid_operation", fmt.Errorf("invalid operation query %q", query)
}

func (idx *apiIndex) resolveConcrete(method, path string) (*apiOperationRef, string, error) {
	lookup := apiPathWithoutQuery(path)
	if ref, ok := idx.byKey[method+"\x00"+lookup]; ok {
		return ref, "", nil
	}
	var matches []*apiOperationRef
	for _, op := range idx.ops {
		if op.Method == method && apiTemplateMatches(op.Path, lookup) {
			matches = append(matches, op)
		}
	}
	if len(matches) == 1 {
		return matches[0], "", nil
	}
	if len(matches) > 1 {
		return nil, "operation_ambiguous", fmt.Errorf("%s %s matches multiple operations: %s", method, path, apiFormatCandidates(matches))
	}
	return nil, "operation_not_found", fmt.Errorf("operation %s %s not found in embedded OpenAPI", method, path)
}

func apiFormatCandidates(ops []*apiOperationRef) string {
	parts := make([]string, 0, len(ops))
	for _, op := range ops {
		label := op.Method + " " + op.Path
		if op.OperationID != "" {
			label += " (" + op.OperationID + ")"
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

func (idx *apiIndex) list(filter string) []apiOperationSummary {
	needle := strings.ToLower(strings.TrimSpace(filter))
	out := []apiOperationSummary{}
	for _, op := range idx.ops {
		haystack := strings.ToLower(strings.Join([]string{
			op.Method,
			op.Path,
			op.OperationID,
			op.Summary,
			op.SpecFile,
			strings.Join(op.Tags, " "),
		}, " "))
		if needle != "" && !strings.Contains(haystack, needle) {
			continue
		}
		tags := append([]string{}, op.Tags...)
		out = append(out, apiOperationSummary{
			OperationID: op.OperationID,
			Method:      op.Method,
			Path:        op.Path,
			Summary:     op.Summary,
			Tags:        tags,
			SpecFile:    op.SpecFile,
		})
	}
	return out
}

func (idx *apiIndex) describe(ref *apiOperationRef) (*apiOperationDoc, error) {
	resolver := &apiResolver{docs: idx.docs}
	doc := &apiOperationDoc{
		OperationID:      ref.OperationID,
		Method:           ref.Method,
		Path:             ref.Path,
		SpecFile:         ref.SpecFile,
		Tags:             append([]string{}, ref.Tags...),
		Summary:          ref.Summary,
		Description:      apiString(ref.Operation["description"]),
		Security:         ref.Operation["security"],
		Parameters:       []apiParameterDoc{},
		RequestExamples:  []apiExampleDoc{},
		Responses:        []apiResponseDoc{},
		ResponseExamples: []apiExampleDoc{},
		ValidationNotes:  []apiValidationNote{},
	}
	paramIndex := map[string]int{}
	for _, raw := range ref.PathParams {
		resolved, err := resolver.deep(ref.PathFile, raw, map[string]bool{}, 0)
		if err != nil {
			return nil, err
		}
		param, ok := apiParameterFrom(resolved)
		if !ok {
			continue
		}
		key := param.In + "\x00" + param.Name
		if _, exists := paramIndex[key]; exists {
			continue
		}
		paramIndex[key] = len(doc.Parameters)
		doc.Parameters = append(doc.Parameters, param)
	}
	for _, raw := range asAPIList(ref.Operation["parameters"]) {
		resolved, err := resolver.deep(ref.OperationFile, raw, map[string]bool{}, 0)
		if err != nil {
			return nil, err
		}
		param, ok := apiParameterFrom(resolved)
		if !ok {
			continue
		}
		key := param.In + "\x00" + param.Name
		if pos, exists := paramIndex[key]; exists {
			doc.Parameters[pos] = param
			continue
		}
		paramIndex[key] = len(doc.Parameters)
		doc.Parameters = append(doc.Parameters, param)
	}
	if rbRaw, exists := ref.Operation["requestBody"]; exists && rbRaw != nil {
		resolved, err := resolver.deep(ref.OperationFile, rbRaw, map[string]bool{}, 0)
		if err != nil {
			return nil, err
		}
		if rbMap, ok := asAPIMap(resolved); ok && len(rbMap) > 0 {
			content, err := apiExtractMedia(rbMap["content"], "")
			if err != nil {
				return nil, err
			}
			doc.RequestBody = &apiRequestBodyDoc{Required: apiBool(rbMap["required"]), Content: content}
			for _, media := range content {
				doc.RequestExamples = append(doc.RequestExamples, media.Examples...)
			}
			doc.InputSchema = apiPrimarySchema(content)
		}
	}
	if doc.InputSchema == nil && len(doc.Parameters) > 0 {
		properties := map[string]any{}
		required := []string{}
		for _, p := range doc.Parameters {
			schema := p.Schema
			if schema == nil {
				schema = map[string]any{"type": "string"}
			}
			properties[p.Name] = schema
			if p.Required {
				required = append(required, p.Name)
			}
		}
		input := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			input["required"] = required
		}
		doc.InputSchema = input
	}
	if responsesRaw, ok := asAPIMap(ref.Operation["responses"]); ok {
		for _, status := range sortedAPIKeys(responsesRaw) {
			resolved, err := resolver.deep(ref.OperationFile, responsesRaw[status], map[string]bool{}, 0)
			if err != nil {
				return nil, err
			}
			rm, ok := asAPIMap(resolved)
			if !ok {
				continue
			}
			content, err := apiExtractMedia(rm["content"], status)
			if err != nil {
				return nil, err
			}
			doc.Responses = append(doc.Responses, apiResponseDoc{
				Status:      status,
				Description: apiString(rm["description"]),
				Content:     content,
			})
			for _, media := range content {
				doc.ResponseExamples = append(doc.ResponseExamples, media.Examples...)
			}
		}
	}
	doc.OutputSchema = apiSelectOutputSchema(doc.Responses)
	for _, raw := range asAPIList(ref.Operation["x-anotify-validation-notes"]) {
		if m, ok := asAPIMap(raw); ok {
			doc.ValidationNotes = append(doc.ValidationNotes, apiValidationNote{
				Code: apiString(m["code"]),
				Rule: apiString(m["rule"]),
			})
		}
	}
	return doc, nil
}

func apiParameterFrom(raw any) (apiParameterDoc, bool) {
	m, ok := asAPIMap(raw)
	if !ok {
		return apiParameterDoc{}, false
	}
	name := apiString(m["name"])
	in := apiString(m["in"])
	if name == "" || in == "" {
		return apiParameterDoc{}, false
	}
	return apiParameterDoc{
		Name:        name,
		In:          in,
		Required:    apiBool(m["required"]),
		Description: apiString(m["description"]),
		Schema:      m["schema"],
		Example:     m["example"],
	}, true
}

func apiExtractMedia(raw any, status string) ([]apiMediaDoc, error) {
	content, ok := asAPIMap(raw)
	if !ok || len(content) == 0 {
		return []apiMediaDoc{}, nil
	}
	docs := []apiMediaDoc{}
	for _, contentType := range sortedAPIKeys(content) {
		mediaMap, _ := asAPIMap(content[contentType])
		examples := []apiExampleDoc{}
		if mediaMap != nil {
			if example, exists := mediaMap["example"]; exists {
				examples = append(examples, apiExampleDoc{
					Status:      status,
					ContentType: contentType,
					Name:        "example",
					Value:       example,
				})
			}
			if exampleMap, ok := asAPIMap(mediaMap["examples"]); ok {
				for _, name := range sortedAPIKeys(exampleMap) {
					value := exampleMap[name]
					if itemMap, ok := asAPIMap(value); ok {
						if v, exists := itemMap["value"]; exists {
							value = v
						}
					}
					examples = append(examples, apiExampleDoc{
						Status:      status,
						ContentType: contentType,
						Name:        name,
						Value:       value,
					})
				}
			}
		}
		var schema any
		if mediaMap != nil {
			schema = mediaMap["schema"]
		}
		docs = append(docs, apiMediaDoc{
			ContentType: contentType,
			Schema:      schema,
			Examples:    examples,
		})
	}
	return docs, nil
}

func apiPrimarySchema(content []apiMediaDoc) any {
	for _, media := range content {
		if media.ContentType == "application/json" && media.Schema != nil {
			return media.Schema
		}
	}
	for _, media := range content {
		if media.Schema != nil {
			return media.Schema
		}
	}
	return nil
}

func apiSelectOutputSchema(responses []apiResponseDoc) any {
	ordered := append([]apiResponseDoc{}, responses...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Status < ordered[j].Status
	})
	for _, status := range []string{"200", "201", "202", "204"} {
		for _, resp := range ordered {
			if resp.Status == status {
				if schema := apiPrimarySchema(resp.Content); schema != nil {
					return schema
				}
			}
		}
	}
	for _, resp := range ordered {
		if strings.HasPrefix(resp.Status, "2") {
			if schema := apiPrimarySchema(resp.Content); schema != nil {
				return schema
			}
		}
	}
	return nil
}

func apiWriteJSON(out io.Writer, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(raw))
	return err
}

func apiFail(st *cliState, out, errOut io.Writer, code int, reason, message string) int {
	if boolFlag(st, "json") {
		if err := apiWriteJSON(out, map[string]string{"reason": reason, "message": message}); err != nil {
			fmt.Fprintf(errOut, "anotifyctl api: %s\n", message)
		}
	}
	fmt.Fprintf(errOut, "anotifyctl api: %s\n", message)
	return code
}

func runAPIList(st *cliState, out, errOut io.Writer) int {
	if len(st.args) > 0 {
		return apiFail(st, out, errOut, exitUsage, "usage", "api list does not accept positional arguments")
	}
	idx, err := loadAPIIndex()
	if err != nil {
		return apiFail(st, out, errOut, exitCommandFailed, "openapi_unavailable", err.Error())
	}
	ops := idx.list(st.flags["filter"])
	if boolFlag(st, "json") {
		result := apiListResult{
			Total:      len(ops),
			SpecFiles:  append([]string{}, apiSpecFileNames...),
			Operations: ops,
		}
		if err := apiWriteJSON(out, result); err != nil {
			fmt.Fprintf(errOut, "anotifyctl api list: %v\n", err)
			return exitCommandFailed
		}
		return exitOK
	}
	for _, op := range ops {
		id := op.OperationID
		if id == "" {
			id = "-"
		}
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", op.Method, op.Path, id, op.Summary)
	}
	return exitOK
}

func runAPIDescribe(st *cliState, out, errOut io.Writer) int {
	query := st.flags["operation"]
	if len(st.args) > 1 || (len(st.args) == 1 && query != "") {
		return apiFail(st, out, errOut, exitUsage, "usage", "api describe accepts one operation")
	}
	if len(st.args) == 1 {
		query = st.args[0]
	}
	if strings.TrimSpace(query) == "" {
		return apiFail(st, out, errOut, exitUsage, "usage", "api describe requires --operation")
	}
	idx, err := loadAPIIndex()
	if err != nil {
		return apiFail(st, out, errOut, exitCommandFailed, "openapi_unavailable", err.Error())
	}
	ref, reason, err := idx.resolveQuery(query)
	if err != nil {
		code := exitNotFound
		if reason == "invalid_operation" {
			code = exitUsage
		}
		return apiFail(st, out, errOut, code, reason, err.Error())
	}
	doc, err := idx.describe(ref)
	if err != nil {
		return apiFail(st, out, errOut, exitCommandFailed, "openapi_unavailable", err.Error())
	}
	if boolFlag(st, "json") {
		if err := apiWriteJSON(out, doc); err != nil {
			fmt.Fprintf(errOut, "anotifyctl api describe: %v\n", err)
			return exitCommandFailed
		}
		return exitOK
	}
	fmt.Fprintf(out, "%s %s", doc.Method, doc.Path)
	if doc.OperationID != "" {
		fmt.Fprintf(out, " (%s)", doc.OperationID)
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "spec: %s\n", doc.SpecFile)
	if doc.Summary != "" {
		fmt.Fprintf(out, "summary: %s\n", doc.Summary)
	}
	if doc.Description != "" {
		fmt.Fprintf(out, "description:\n%s\n", doc.Description)
	}
	fmt.Fprintf(out, "parameters: %d\n", len(doc.Parameters))
	for _, p := range doc.Parameters {
		fmt.Fprintf(out, "  - %s (%s, required=%t) %s\n", p.Name, p.In, p.Required, p.Description)
	}
	if doc.InputSchema != nil {
		fmt.Fprintln(out, "input schema:")
		writeIndentedJSON(out, doc.InputSchema)
	}
	for _, ex := range doc.RequestExamples {
		fmt.Fprintf(out, "request example [%s %s]:\n", ex.ContentType, ex.Name)
		writeIndentedJSON(out, ex.Value)
	}
	fmt.Fprintf(out, "responses: %d\n", len(doc.Responses))
	for _, resp := range doc.Responses {
		fmt.Fprintf(out, "  - %s %s\n", resp.Status, resp.Description)
	}
	if doc.OutputSchema != nil {
		fmt.Fprintln(out, "output schema:")
		writeIndentedJSON(out, doc.OutputSchema)
	}
	for _, ex := range doc.ResponseExamples {
		fmt.Fprintf(out, "response example [%s %s %s]:\n", ex.Status, ex.ContentType, ex.Name)
		writeIndentedJSON(out, ex.Value)
	}
	if len(doc.ValidationNotes) > 0 {
		fmt.Fprintln(out, "validation notes:")
		for _, note := range doc.ValidationNotes {
			fmt.Fprintf(out, "  - %s: %s\n", note.Code, note.Rule)
		}
	}
	return exitOK
}

func writeIndentedJSON(out io.Writer, value any) {
	raw, err := json.MarshalIndent(value, "  ", "  ")
	if err != nil {
		fmt.Fprintf(out, "  %v\n", err)
		return
	}
	fmt.Fprintln(out, "  "+strings.ReplaceAll(string(raw), "\n", "\n  "))
}

func readAPIInput(st *cliState, stdin io.Reader) ([]byte, error) {
	raw, hasInput := st.flags["input"]
	if !hasInput {
		return nil, nil
	}
	var data []byte
	switch {
	case raw == "-":
		if stdin == nil {
			return nil, errors.New("stdin is unavailable")
		}
		b, err := io.ReadAll(stdin)
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		data = b
	case strings.HasPrefix(raw, "@"):
		path := strings.TrimPrefix(raw, "@")
		if path == "" {
			return nil, errors.New("--input @file requires a path")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read input file: %w", err)
		}
		data = b
	default:
		trimmed := strings.TrimSpace(raw)
		if json.Valid([]byte(trimmed)) {
			data = []byte(trimmed)
		} else if b, err := os.ReadFile(raw); err == nil {
			data = b
		} else if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "\"") {
			return nil, errors.New("input is not valid JSON")
		} else {
			return nil, errors.New("input is neither valid JSON nor an existing file")
		}
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("input is empty")
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("input is not valid JSON")
	}
	return trimmed, nil
}

func readCLICredential(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", errors.New("credential file unavailable")
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("credential file must be a regular file")
	}
	if info.Mode().Perm() != 0o600 {
		return "", fmt.Errorf("credential file permissions %04o must be 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("credential file unavailable")
	}
	var cred struct {
		Version    int64  `json:"version"`
		Credential string `json:"credential"`
	}
	if err := json.Unmarshal(raw, &cred); err != nil {
		return "", errors.New("credential file is invalid")
	}
	if cred.Version < 1 || strings.TrimSpace(cred.Credential) == "" || strings.ContainsAny(cred.Credential, "\r\n") {
		return "", errors.New("credential file is invalid")
	}
	return cred.Credential, nil
}

func newAPIHTTPConfig(server, credentialFile string) (*apiHTTPConfig, error) {
	if strings.HasPrefix(server, "unix://") {
		socketPath := strings.TrimPrefix(server, "unix://")
		if !strings.HasPrefix(socketPath, "/") || strings.TrimSpace(socketPath) == "" || strings.ContainsAny(socketPath, "\r\n") {
			return nil, errors.New("unix server must use unix:///absolute/path")
		}
		transport := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", socketPath)
			},
		}
		return &apiHTTPConfig{
			client:  &http.Client{Transport: transport, Timeout: 30 * time.Second},
			baseURL: "http://unix",
		}, nil
	}
	parsed, err := url.Parse(server)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("server must be http(s)://origin or unix:///absolute/path")
	}
	if parsed.User != nil {
		return nil, errors.New("server URL must not embed credentials")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("server URL must not include query or fragment")
	}
	cfg := &apiHTTPConfig{
		client:  &http.Client{Timeout: 30 * time.Second},
		baseURL: strings.TrimRight(server, "/"),
	}
	if credentialFile != "" {
		credential, err := readCLICredential(credentialFile)
		if err != nil {
			return nil, err
		}
		cfg.authorization = "Bearer " + credential
	}
	return cfg, nil
}

func (c *apiHTTPConfig) newRequest(method, path string, body []byte) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.authorization != "" {
		req.Header.Set("Authorization", c.authorization)
	}
	return req, nil
}

func runAPICall(st *cliState, stdin io.Reader, out, errOut io.Writer) int {
	operation := st.flags["operation"]
	if len(st.args) > 1 || (len(st.args) == 1 && operation != "") {
		return apiFail(st, out, errOut, exitUsage, "usage", "api call accepts one operation")
	}
	if len(st.args) == 1 {
		operation = st.args[0]
	}
	methodFlag := strings.ToUpper(strings.TrimSpace(st.flags["method"]))
	pathFlag := strings.TrimSpace(st.flags["path"])
	idx, err := loadAPIIndex()
	if err != nil {
		return apiFail(st, out, errOut, exitCommandFailed, "openapi_unavailable", err.Error())
	}
	var method, path string
	if operation != "" {
		ref, reason, resolveErr := idx.resolveQuery(operation)
		if resolveErr != nil {
			code := exitNotFound
			if reason == "invalid_operation" {
				code = exitUsage
			}
			return apiFail(st, out, errOut, code, reason, resolveErr.Error())
		}
		method = ref.Method
		if methodFlag != "" && methodFlag != ref.Method {
			return apiFail(st, out, errOut, exitUsage, "usage", fmt.Sprintf("method %s conflicts with operation %s %s", methodFlag, ref.Method, ref.Path))
		}
		if pathFlag != "" {
			if !apiTemplateMatches(ref.Path, apiPathWithoutQuery(pathFlag)) {
				return apiFail(st, out, errOut, exitUsage, "usage", fmt.Sprintf("path %s does not match operation %s %s", pathFlag, ref.Method, ref.Path))
			}
			path = pathFlag
		} else if concretePath := apiQueryConcretePath(operation); concretePath != "" {
			path = concretePath
		} else {
			path = ref.Path
		}
	} else {
		if methodFlag == "" || pathFlag == "" {
			return apiFail(st, out, errOut, exitUsage, "usage", "api call requires --operation or both --method and --path")
		}
		if !isAPIMethod(methodFlag) {
			return apiFail(st, out, errOut, exitUsage, "usage", fmt.Sprintf("unsupported HTTP method %q", methodFlag))
		}
		if _, reason, resolveErr := idx.resolveConcrete(methodFlag, pathFlag); resolveErr != nil {
			code := exitNotFound
			if reason == "operation_ambiguous" {
				code = exitNotFound
			}
			return apiFail(st, out, errOut, code, reason, resolveErr.Error())
		}
		method = methodFlag
		path = pathFlag
	}
	if path == "" || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, " \t\r\n") {
		return apiFail(st, out, errOut, exitUsage, "usage", "api path must be an absolute path without whitespace")
	}
	if apiHasPlaceholder(path) {
		return apiFail(st, out, errOut, exitUsage, "usage", "api path contains OpenAPI parameters; pass --path with concrete values")
	}
	body, err := readAPIInput(st, stdin)
	if err != nil {
		return apiFail(st, out, errOut, exitUsage, "usage", err.Error())
	}
	server, credentialFile := resolveRuntimeContext(st)
	if server == "" {
		message := "server context is required (--server, ANOTIFY_SERVER, ANOTIFY_LOCAL_SOCKET or ANOTIFY_CLI_URL)"
		if credentialFile != "" {
			message += "; credential file does not supply a server URL"
		}
		return apiFail(st, out, errOut, exitUsage, "server_context_required", message)
	}
	cfg, err := newAPIHTTPConfig(server, credentialFile)
	if err != nil {
		return apiFail(st, out, errOut, exitUsage, "credential_or_server_invalid", err.Error())
	}
	req, err := cfg.newRequest(method, path, body)
	if err != nil {
		return apiFail(st, out, errOut, exitUsage, "invalid_request", "invalid API request path")
	}
	resp, err := cfg.client.Do(req)
	if err != nil {
		message := "server unreachable"
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			message = "server unreachable: " + urlErr.Err.Error()
		}
		return apiFail(st, out, errOut, exitUnreachable, "server_unreachable", message)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return apiFail(st, out, errOut, exitCommandFailed, "response_read_failed", "failed to read server response")
	}
	if int64(len(responseBody)) > maxAPIResponseBytes {
		return apiFail(st, out, errOut, exitCommandFailed, "response_too_large", "server response exceeds size limit")
	}
	trimmed := bytes.TrimSpace(responseBody)
	jsonMode := boolFlag(st, "json")
	switch {
	case len(trimmed) == 0:
		if jsonMode {
			if err := apiWriteJSON(out, map[string]any{"status": resp.StatusCode}); err != nil {
				fmt.Fprintf(errOut, "anotifyctl api call: %v\n", err)
				return exitCommandFailed
			}
		}
	case json.Valid(trimmed):
		if jsonMode {
			fmt.Fprintln(out, string(trimmed))
		} else {
			var indented bytes.Buffer
			if err := json.Indent(&indented, trimmed, "", "  "); err == nil {
				fmt.Fprintln(out, indented.String())
			} else {
				fmt.Fprintln(out, string(trimmed))
			}
		}
	default:
		if jsonMode {
			payload := map[string]any{
				"status":      resp.StatusCode,
				"contentType": resp.Header.Get("Content-Type"),
				"body":        string(trimmed),
			}
			if err := apiWriteJSON(out, payload); err != nil {
				fmt.Fprintf(errOut, "anotifyctl api call: %v\n", err)
				return exitCommandFailed
			}
		} else {
			fmt.Fprintln(out, string(trimmed))
		}
	}
	if resp.StatusCode >= 400 {
		fmt.Fprintf(errOut, "anotifyctl api call: HTTP %d\n", resp.StatusCode)
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict {
			return exitNotFound
		}
		return exitCommandFailed
	}
	return exitOK
}
