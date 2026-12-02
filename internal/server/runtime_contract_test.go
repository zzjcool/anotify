package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func runtimeDo(app *App, method, path string, cookie *http.Cookie, body bool) *httptest.ResponseRecorder {
	var req *http.Request
	if body {
		req = httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	app.Handler.ServeHTTP(rr, req)
	return rr
}

func fillPathParams(path, missingNS string) string {
	values := map[string]string{
		"namespace": missingNS, "ns": missingNS,
		"name": "probe", "slug": "probe", "id": "probe", "taskId": "tsk_probe",
		"eventId": "evt_probe", "traceId": "trace_probe", "version": "1",
		"release": "1", "installId": "ins_probe", "sha256": strings.Repeat("0", 64),
		"digest": "sha256:" + strings.Repeat("0", 64), "token": "probe-token",
		"slot": "0",
	}
	for key, value := range values {
		path = strings.ReplaceAll(path, "{"+key+"}", value)
	}
	return path
}

// TestRuntimeContractNonexistentNamespace：带 `{namespace}` 的 operation 对不存在的命名空间必须回声明集合里的码（#600 A 组）。
func TestRuntimeContractNonexistentNamespace(t *testing.T) {
	docs, problems := loadSpecDocs()
	fatalIfProblems(t, "载入五份 spec", problems)
	ops, problems := collectSpecOps(docs)
	fatalIfProblems(t, "解析 operation", problems)
	details, problems := collectSpecDetails(docs)
	fatalIfProblems(t, "解析参数/响应码", problems)

	app := newProductionAppForTest(t)
	cookie, _ := prodClockSession(t, app)

	const missingNS = "no-such-ns-600"
	checked := 0
	for _, op := range ops {
		if !strings.Contains(op.Path, "{namespace}") {
			continue
		}
		detail := details[op.Key()]
		declared := make(map[int]bool, len(detail.Responses))
		for _, code := range detail.Responses {
			n, err := strconv.Atoi(code)
			if err != nil {
				t.Fatalf("%s 声明了非数字回码 %q", op.Key(), code)
			}
			declared[n] = true
		}
		rr := runtimeDo(app, op.Method, fillPathParams(op.Path, missingNS), cookie, detail.HasBody)
		checked++
		if !declared[rr.Code] {
			t.Errorf("%s 对不存在的命名空间回了 %d，spec 未声明（声明=%v；body=%s）",
				op.Key(), rr.Code, detail.Responses, rr.Body.String())
			continue
		}
		if rr.Code >= 400 {
			if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("%s 的错误回码 %d 的 Content-Type=%q want application/json（body=%s）",
					op.Key(), rr.Code, ct, rr.Body.String())
			}
		}
	}
	if checked < 40 {
		t.Fatalf("只检查了 %d 个带命名空间的 operation（<40）：路径过滤写错了？", checked)
	}
	t.Logf("运行期对账：%d 个带命名空间的 operation 全部回了声明集合里的码", checked)
}

var listSpecPathExtras = []string{"/v1/stats", "/v1/orphans", "/v1/namespaces/{namespace}/tasks/{taskId}/emissions"}

// listSpecPaths 从 spec 派生列表端点（`List` 形状 + 保留域读模型）：手抄清单会过期（#600）。
func listSpecPaths(docs specDocs) ([]string, []string) {
	var problems []string
	found := map[string]bool{}
	for _, file := range specFileNames {
		doc := docs[file]
		paths, _ := doc["paths"].(map[string]any)
		for _, rawPath := range sortedKeys(paths) {
			item, ok := paths[rawPath].(map[string]any)
			if !ok {
				continue
			}
			if ref, ok := item["$ref"].(string); ok {
				node, _, err := docs.resolveRefFrom(file, ref)
				if err != nil {
					problems = append(problems, fmt.Sprintf("%s: path %q 的 pathItem $ref 解析失败：%v", file, rawPath, err))
					continue
				}
				item, _ = node.(map[string]any)
			}
			op, ok := item["get"].(map[string]any)
			if !ok || !strings.HasSuffix(listResponseSchema(op), "List") {
				continue
			}
			found[rawPath] = true
		}
	}
	for _, path := range listSpecPathExtras {
		found[path] = true
	}
	getPaths := map[string]bool{}
	for _, path := range specGETPaths(docs) {
		getPaths[path] = true
	}
	paths := sortedKeys(found)
	for _, path := range paths {
		if !getPaths[path] {
			problems = append(problems, fmt.Sprintf("列表端点 %q 不在 spec 的 GET operation 里（派生逻辑坏了）", path))
		}
	}
	return paths, problems
}

func specGETPaths(docs specDocs) []string {
	ops, _ := collectSpecOps(docs)
	var out []string
	for _, op := range ops {
		if op.Method == http.MethodGet {
			out = append(out, op.Path)
		}
	}
	return out
}

func listResponseSchema(op map[string]any) string {
	responses, _ := op["responses"].(map[string]any)
	ok, _ := responses["200"].(map[string]any)
	content, _ := ok["content"].(map[string]any)
	body, _ := content["application/json"].(map[string]any)
	schema, _ := body["schema"].(map[string]any)
	ref, _ := schema["$ref"].(string)
	if ref == "" {
		return ""
	}
	return ref[strings.LastIndex(ref, "/")+1:]
}

func undefinedQueryParam(body, name string) bool {
	var doc struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	msg := body
	if json.Unmarshal([]byte(body), &doc) == nil {
		msg = doc.Message
		if msg == "" {
			msg = doc.Error
		}
	}
	return strings.Contains(msg, fmt.Sprintf("query parameter %q is not defined", name))
}

// TestRuntimeContractListQueryParams 双向对账白名单：声明了的必须被接受、没声明的必须 400 并点名；
// 400 还必须出现在该 operation 的 responses 里——只写在 info.description 里等于把分支藏起来（#600）。
func TestRuntimeContractListQueryParams(t *testing.T) {
	docs, problems := loadSpecDocs()
	fatalIfProblems(t, "载入五份 spec", problems)
	details, problems := collectSpecDetails(docs)
	fatalIfProblems(t, "解析参数/响应码", problems)
	paths, problems := listSpecPaths(docs)
	fatalIfProblems(t, "派生列表端点", problems)

	candidates := map[string]bool{"bogus": true, "": true}
	for _, detail := range details {
		for _, name := range detail.QueryParams {
			candidates[name] = true
		}
	}

	app := newProductionAppForTest(t)
	cookie, _ := prodClockSession(t, app)

	accepted, rejected := 0, 0
	for _, specPath := range paths {
		detail, ok := details["GET "+specPath]
		if !ok {
			t.Fatalf("GET %s 不在 spec 里（列表端点派生算错了）", specPath)
		}
		declared := map[string]bool{}
		for _, name := range detail.QueryParams {
			declared[name] = true
		}
		// 未声明参数 → 400 是运行期行为，per-operation responses 必须自己声明它。
		if !slices.Contains(detail.Responses, "400") {
			t.Errorf("GET %s 对未声明参数回 400，但 responses 没声明 400（声明=%v）", specPath, detail.Responses)
		}
		real := fillPathParams(specPath, "default")
		base := ""
		if declared["namespace"] {
			base = "namespace=default&"
		}
		probe := func(name, value string) *httptest.ResponseRecorder {
			query := base
			if name == "namespace" {
				query = ""
			}
			return appDo(t, app, http.MethodGet, real+"?"+query+url.QueryEscape(name)+"="+url.QueryEscape(value), cookie)
		}

		for _, name := range detail.QueryParams {
			rr := probe(name, "1")
			accepted++
			if undefinedQueryParam(rr.Body.String(), name) {
				t.Errorf("GET %s?%s=1 被判成未声明参数（spec 声明了它）：%s", real, name, rr.Body.String())
			}
		}
		for _, name := range sortedKeys(candidates) {
			if declared[name] {
				continue
			}
			rr := probe(name, "1")
			rejected++
			if rr.Code != http.StatusBadRequest {
				t.Errorf("GET %s?%s=1 = %d want 400（spec 没声明该参数，实现却接受了；body=%s）",
					real, name, rr.Code, rr.Body.String())
				continue
			}
			if !undefinedQueryParam(rr.Body.String(), name) {
				t.Errorf("GET %s?%s=1 的 400 不是「未声明参数」（body=%s）", real, name, rr.Body.String())
			}
		}
	}
	if len(paths) < 25 || accepted < 40 || rejected < 300 {
		t.Fatalf("对账规模不对：%d 个列表端点 / %d 个声明参数 / %d 个未声明参数（期望 ≥25 / ≥40 / ≥300）",
			len(paths), accepted, rejected)
	}
	for _, path := range []string{"/v1/namespaces", "/v1/auth/sessions", "/v1/namespaces/default/capabilities"} {
		rr := appDo(t, app, http.MethodGet, path+"?=1&bogus=2", cookie)
		if rr.Code != http.StatusBadRequest || !undefinedQueryParam(rr.Body.String(), "") {
			t.Errorf("GET %s?=1&bogus=2 = %d（body=%s）want 400 且点名空名参数", path, rr.Code, rr.Body.String())
		}
	}
	t.Logf("列表参数对账：%d 个端点，%d 个声明参数被接受，%d 个未声明参数被 400 点名", len(paths), accepted, rejected)
}

func specPathRegexp(template string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(template); {
		if template[i] == '{' {
			end := strings.IndexByte(template[i:], '}')
			if end < 0 {
				b.WriteString(regexp.QuoteMeta(template[i:]))
				break
			}
			b.WriteString("[^/]+")
			i += end + 1
			continue
		}
		b.WriteString(regexp.QuoteMeta(string(template[i])))
		i++
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

// expectedAllow：命中模板的方法并集 + 隐式 HEAD，排序同 ServeMux 的 405（#600）。
func expectedAllow(methods map[string]bool) string {
	allow := make([]string, 0, len(methods)+1)
	for method := range methods {
		allow = append(allow, method)
	}
	if methods[http.MethodGet] {
		allow = append(allow, http.MethodHead)
	}
	sort.Strings(allow)
	return strings.Join(allow, ", ")
}

// TestRuntimeContractUnknownMethod：方法没注册必须 405 + 精确 `Allow`，从命中模板算（#600 B 组）。
func TestRuntimeContractUnknownMethod(t *testing.T) {
	docs, problems := loadSpecDocs()
	fatalIfProblems(t, "载入五份 spec", problems)
	ops, problems := collectSpecOps(docs)
	fatalIfProblems(t, "解析 operation", problems)

	declared := map[string]map[string]bool{}
	for _, op := range ops {
		if declared[op.Path] == nil {
			declared[op.Path] = map[string]bool{}
		}
		declared[op.Path][op.Method] = true
	}
	matchers := make(map[string]*regexp.Regexp, len(declared))
	for template := range declared {
		matchers[template] = specPathRegexp(template)
	}

	app := newProductionAppForTest(t)
	cookie, _ := prodClockSession(t, app)

	methods := []string{http.MethodDelete, http.MethodGet, http.MethodPatch, http.MethodPost, http.MethodPut}
	checked, skipped := 0, 0
	for _, specPath := range sortedKeys(declared) {
		// 裸挂载（/v1/auth/*、/v1/keys*、/v1/admin*）由 handler 自己分派方法，另有登记表。
		if !strings.HasPrefix(specPath, "/v1/") || bareMountedPath(specPath) {
			skipped++
			continue
		}
		concrete := fillPathParams(specPath, "default")
		viaPath := map[string]bool{}
		matched := make([]string, 0, 1)
		for _, template := range sortedKeys(matchers) {
			if !matchers[template].MatchString(concrete) {
				continue
			}
			matched = append(matched, template)
			for method := range declared[template] {
				viaPath[method] = true
			}
		}
		wantAllow := expectedAllow(viaPath)
		for _, method := range methods {
			if declared[specPath][method] {
				continue
			}
			if viaPath[method] {
				// 另一条模板声明了它：请求由那条路由接住（可能 200/400/404），不是兜底的事。
				skipped++
				continue
			}
			rr := runtimeDo(app, method, concrete, cookie, method != http.MethodGet)
			checked++
			if rr.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d want 405（路径存在、方法未注册；body=%s）",
					method, concrete, rr.Code, rr.Body.String())
				continue
			}
			if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("%s %s 的 Content-Type=%q want application/json（body=%s）",
					method, concrete, ct, rr.Body.String())
			}
			if allow := rr.Header().Get("Allow"); allow != wantAllow {
				t.Errorf("%s %s 的 Allow=%q want %q（命中模板：%v）",
					method, concrete, allow, wantAllow, matched)
			}
		}
	}
	if checked < 80 {
		t.Fatalf("只检查了 %d 个未声明方法（<80）：spec 解析/路径过滤写错了？", checked)
	}
	t.Logf("错方法对账：%d 个未声明方法全部 405 + 精确 Allow（%d 条跳过：裸挂载/被别的模板接住）", checked, skipped)
}

// TestNodeEndpointsHeadNotRejected：两条 node 下载端点的 `GET ` pattern 接住隐式 `HEAD`，
// handler 内再判一次方法会让 HEAD 拿到 `Allow: GET` 的 405，与兜底 / 裸 pattern 的
// `GET, HEAD` 自相矛盾（#600 review）。无令牌时 handler 真的跑起来 = 401，不是 405。
func TestNodeEndpointsHeadNotRejected(t *testing.T) {
	app := newProductionAppForTest(t)
	for _, path := range []string{
		"/v1/node/binary",
		"/v1/node/capabilities/sha256:" + strings.Repeat("0", 64),
	} {
		rr := runtimeDo(app, http.MethodHead, path, nil, false)
		if rr.Code == http.StatusMethodNotAllowed {
			t.Errorf("HEAD %s = 405（Allow=%q）：GET 的隐式 HEAD 必须被真正服务", path, rr.Header().Get("Allow"))
			continue
		}
		if allow := rr.Header().Get("Allow"); allow != "" {
			t.Errorf("HEAD %s 带了 Allow=%q：405 兜底不该命中这条请求", path, allow)
		}
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("HEAD %s = %d want 401（没带节点令牌）", path, rr.Code)
		}
	}
}

func TestEventsTraceIdAlias(t *testing.T) {
	env := newTaskResEnv(t)
	traceA, traceB := "trace_600_a", "trace_600_b"
	env.seedEvent(env.ns, traceA, "src-600", "issues.opened", "{}", "", store.Now())
	env.seedEvent(env.ns, traceB, "src-600", "issues.opened", "{}", "", store.Now())

	path := "/v1/namespaces/" + env.ns + "/events"
	collect := func(do func() *httptest.ResponseRecorder) []string {
		t.Helper()
		doc := trWant(t, do(), http.StatusOK)
		rows := trArray(t, doc, "items")
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			obj, ok := row.(map[string]any)
			if !ok {
				t.Fatalf("items[] 不是对象: %T", row)
			}
			out = append(out, trString(t, obj, "spec", "traceUID"))
		}
		return out
	}
	byCanonical := collect(func() *httptest.ResponseRecorder {
		return env.do(http.MethodGet, path+"?traceId="+traceA, nil)
	})
	byAlias := collect(func() *httptest.ResponseRecorder {
		return env.do(http.MethodGet, path+"?trace="+traceA, nil)
	})
	if fmt.Sprint(byCanonical) != fmt.Sprint(byAlias) {
		t.Fatalf("?traceId= 回 %v，?trace= 回 %v（同一过滤条件必须同一结果）", byCanonical, byAlias)
	}
	byBoth := collect(func() *httptest.ResponseRecorder {
		return env.do(http.MethodGet, path+"?traceId="+traceA+"&trace="+traceB, nil)
	})
	if fmt.Sprint(byBoth) != fmt.Sprint(byCanonical) {
		t.Fatalf("?traceId=%s&trace=%s 回 %v want %v（两者同时给必须以 traceId 为准）",
			traceA, traceB, byBoth, byCanonical)
	}
	if len(byCanonical) == 0 {
		t.Fatal("按 trace 过滤回了空列表：过滤没生效（种子事件没进流？）")
	}
	for _, got := range byCanonical {
		if got != traceA {
			t.Fatalf("?traceId=%s 回了别的 trace %q", traceA, got)
		}
	}

	missing := collect(func() *httptest.ResponseRecorder {
		return env.do(http.MethodGet, path+"?traceId=trace_600_missing", nil)
	})
	if len(missing) != 0 {
		t.Fatalf("不存在的 trace 回了 %v，want 空列表（静默返回全量的回归）", missing)
	}

	if rr := env.do(http.MethodGet, path+"?continue=abc", nil); rr.Code == http.StatusOK {
		t.Fatalf("events?continue=abc = 200，未声明参数被静默忽略（body=%s）", rr.Body.String())
	}
}

func bareMountedPath(path string) bool {
	for _, entry := range bareMountSpec() {
		pattern := entry.Pattern
		if pattern == apiFallbackPattern || !strings.HasPrefix(pattern, "/v1/") {
			continue
		}
		if path == strings.TrimSuffix(pattern, "/") || strings.HasPrefix(path, pattern) {
			return true
		}
	}
	return false
}
