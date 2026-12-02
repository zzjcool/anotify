package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

// runtimeDo 发一条请求（写方法带 `{}` + JSON 头）。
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

// fillPathParams 把 spec 路径模板填成可请求的真实路径（命名空间固定为不存在的 slug）。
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

// TestRuntimeContractNonexistentNamespace 是 #600 A 组的运行期判据：带 `{namespace}` 的每个
// operation，对「命名空间不存在」的回码必须落在自己的 responses 里，且错误体是 JSON。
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

// TestRuntimeContractListUnknownQuery 钉住 #600 C 组的统一口径：列表端点的未声明 query 参数
// 一律 400（不静默忽略并返回未过滤的全量）。
func TestRuntimeContractListUnknownQuery(t *testing.T) {
	app := newProductionAppForTest(t)
	cookie, _ := prodClockSession(t, app)

	paths := []string{
		"/v1/namespaces/default/capabilities?bogus=1",
		"/v1/namespaces/default/capabilities/probe/versions?bogus=1",
		"/v1/namespaces/default/capabilities/probe/audit?bogus=1",
		"/v1/namespaces/default/edges?bogus=1",
		"/v1/capability-templates?bogus=1",
		"/v1/namespaces/default/sources?bogus=1",
		"/v1/namespaces/default/sources/probe/audit?bogus=1",
		"/v1/namespaces/default/secrets?bogus=1",
		"/v1/namespaces/default/secrets/probe/audit?bogus=1",
		"/v1/namespaces/default/playbooks?bogus=1",
		"/v1/namespaces/default/playbooks/probe/installs?bogus=1",
		"/v1/namespaces/default/playbooks/probe/versions?bogus=1",
		"/v1/namespaces?bogus=1",
		"/v1/nodes?bogus=1",
		"/v1/namespaces/default/tasks?bogus=1",
		"/v1/namespaces/default/tasks/tsk_probe/emissions?bogus=1",
		"/v1/namespaces/default/events?bogus=1",
		"/v1/namespaces/default/deployments?bogus=1",
		"/v1/console/events?namespace=default&bogus=1",
		"/v1/orphans?namespace=default&bogus=1",
		"/v1/stats?namespace=default&bogus=1",
		"/v1/keys?bogus=1",
		"/v1/auth/sessions?bogus=1",
		"/v1/auth/passkeys?bogus=1",
		"/v1/admin/users?bogus=1",
		"/v1/admin/messages?bogus=1",
		"/v1/admin/sessions?bogus=1",
	}
	for _, path := range paths {
		rr := appDo(t, app, http.MethodGet, path, cookie)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d want 400（未声明参数被静默忽略；body=%s）", path, rr.Code, rr.Body.String())
			continue
		}
		if !strings.Contains(rr.Body.String(), "bogus") {
			t.Errorf("GET %s 的 400 没点名 %q（body=%s）", path, "bogus", rr.Body.String())
		}
	}
}

// TestEventsTraceIdAlias 钉住 #600 C 组的最低验收：`?traceId=` 与历史别名 `?trace=` 同义，
// 且写错名字不再拿到整条事件流。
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

// TestRuntimeContractUnknownMethod 是 #600 B 组的运行期判据：spec 里存在、但方法没注册的
// 请求必须回 4xx 的 JSON，绝不能被当成那个方法真的执行了（2xx）。
//
// 具体码不在此断言：`…/capabilities/yaml` 这类字面量路径同时也是一条 `{name}` 路由，
// 未声明的方法会落到它身上（400/404 都是合法答案）。405 + Allow 的精确口径由
// TestUnregisteredV1RouteIsJSONStatus 钉住。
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
	app := newProductionAppForTest(t)
	cookie, _ := prodClockSession(t, app)

	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	checked, skipped := 0, 0
	for _, specPath := range sortedKeys(declared) {
		if !strings.HasPrefix(specPath, "/v1/") {
			continue
		}
		// 裸挂载（/v1/auth/*、/v1/keys*、/v1/admin*…）由 handler 自己分派方法，这条判据
		// 覆盖不到；它们的 405 缺口另有登记（openapi_parity_test.go 的 bareMount405Exceptions）。
		if bareMountedPath(specPath) {
			skipped++
			continue
		}
		path := fillPathParams(specPath, "default")
		for _, method := range methods {
			if declared[specPath][method] {
				continue
			}
			rr := runtimeDo(app, method, path, cookie, method != http.MethodGet)
			checked++
			if rr.Code < 400 {
				t.Errorf("%s %s 未声明，却回了 %d（未声明的方法被执行了；body=%s）", method, specPath, rr.Code, rr.Body.String())
				continue
			}
			if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("%s %s 的 %d 的 Content-Type=%q want application/json（body=%s）",
					method, specPath, rr.Code, ct, rr.Body.String())
			}
			if rr.Code == http.StatusMethodNotAllowed && rr.Header().Get("Allow") == "" {
				t.Errorf("%s %s 回了 405 但没有 Allow", method, specPath)
			}
		}
	}
	if checked < 50 {
		t.Fatalf("只检查了 %d 个未声明方法（<50）：spec 解析错了？", checked)
	}
	t.Logf("错方法对账：%d 个未声明方法全部回了 4xx + JSON（%d 条裸挂载路径不在本判据内）", checked, skipped)
}

// bareMountedPath 报告 spec 路径是否落在不带方法前缀的裸 pattern 下。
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
