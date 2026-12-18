package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"gopkg.in/yaml.v3"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/source"
	"github.com/zzjcool/anotify/internal/store"
	"github.com/zzjcool/anotify/internal/ws"
)

// capTestEnv 是 Capability 资源域的真环境：真 store（临时目录里的真 sqlite 文件）+
// 真 route/source/ws 装配 + 真会话中间件。
//
// 为什么不用 stub：这里要验的就是「信封四键 / CAS 令牌 / status 派生 / 版本族排序」这些
// 与 store 事实强耦合的行为；把 store 换成 stub 等于把被测对象替换掉，测出来的只是
// handler 的分支形状。deploy 端点也走真 ws.Hub（没有节点会话 → sent=false，这正是
// 「离线排队不是失败」的真实语义）。
type capTestEnv struct {
	db     *store.DB
	deps   *serverDeps
	mux    http.Handler
	cookie *http.Cookie
	// nsA / nsB 是 store 里的真实命名空间 id（事实表引用它）；
	// slugA / slugB 是 URL 与 metadata.namespace 上的对外名字（v4 路径用 slug）。
	nsA   string
	nsB   string
	slugA string
	slugB string
}

func newCapTestEnv(t *testing.T) *capTestEnv {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return newCapTestEnvOnDB(t, db)
}

func newCapTestEnvOnDB(t testing.TB, db *store.DB) *capTestEnv {
	t.Helper()
	ctx := context.Background()

	user := &store.User{
		ID:          store.NewUserID(),
		Username:    "cap-tester",
		DisplayName: "能力测试用户",
		Role:        store.RoleAdmin,
		CreatedAt:   store.Now(),
	}
	defaultNS, err := db.RegisterUser(ctx, user)
	if err != nil {
		t.Fatalf("register user: %v", err)
	}
	secondNS, err := db.CreateNamespace(ctx, "second-ns", "第二个命名空间")
	if err != nil {
		t.Fatalf("create namespace: %v", err)
	}

	sm := auth.NewSessionManager(db, 0, false)
	sess, err := sm.Create(user.ID, "cap · test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	router := route.New(db)
	deps := &serverDeps{
		DB:      db,
		Router:  router,
		Sources: source.New(db, router),
		Hub:     ws.NewHub(db, router),
		Log:     slog.Default(),
		Now:     nowMilli,
		Session: sm.Middleware,
	}
	mux := http.NewServeMux()
	newCapabilityAPI(deps).register(mux)

	return &capTestEnv{
		db:     db,
		deps:   deps,
		mux:    mux,
		cookie: &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token},
		nsA:    defaultNS.ID,
		nsB:    secondNS.ID,
		slugA:  defaultNS.Slug,
		slugB:  secondNS.Slug,
	}
}

// do 发一个带会话 cookie 的请求（body 非 nil 时按 JSON 编码）。
func (e *capTestEnv) do(t testing.TB, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	switch v := body.(type) {
	case nil:
	case string:
		buf.WriteString(v)
	default:
		if err := json.NewEncoder(&buf).Encode(v); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(e.cookie)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec
}

// capPath 拼能力路径（name / suffix 为空时省略对应段）。
func (e *capTestEnv) capPath(ns, name, suffix string) string {
	path := "/v1/namespaces/" + ns + "/capabilities"
	if name != "" {
		path += "/" + name
	}
	if suffix != "" {
		path += "/" + suffix
	}
	return path
}

// capabilityBody 造一份合法的 Capability 写请求体（脚本正文由 script 指定）。
func capabilityBody(name string, version int, script string) map[string]any {
	meta := map[string]any{"name": name}
	if version > 0 {
		meta["version"] = version
	}
	return map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "Capability",
		"metadata":   meta,
		"spec": map[string]any{
			"params": map[string]any{},
			"next":   []string{},
			"run": map[string]any{
				"entrypoint": "run.sh",
				"files":      map[string]string{"run.sh": script},
			},
			"requires":    map[string]any{},
			"lifecycle":   map[string]any{},
			"concurrency": map[string]any{},
		},
	}
}

// ---------- 通用断言工具 ----------

func decodeCapJSON(t testing.TB, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	return out
}

func capObject(t testing.TB, v any, what string) map[string]any {
	t.Helper()
	obj, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 不是对象: %#v", what, v)
	}
	return obj
}

func capArray(t testing.TB, v any, what string) []any {
	t.Helper()
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("%s 不是数组: %#v", what, v)
	}
	return arr
}

func capString(t testing.TB, m map[string]any, key string) string {
	t.Helper()
	s, ok := m[key].(string)
	if !ok {
		t.Fatalf("%s 不是字符串: %#v", key, m[key])
	}
	return s
}

func capNumber(t testing.TB, m map[string]any, key string) int {
	t.Helper()
	f, ok := m[key].(float64)
	if !ok {
		t.Fatalf("%s 不是数字: %#v", key, m[key])
	}
	return int(f)
}

// assertCapabilityEnvelope 校验四键齐全 + status 非 null + 元数据形状。
func assertCapabilityEnvelope(t *testing.T, doc map[string]any, wantName string) map[string]any {
	t.Helper()
	for _, key := range []string{"apiVersion", "kind", "metadata", "spec", "status"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("信封缺键 %q: %#v", key, doc)
		}
	}
	if got := capString(t, doc, "apiVersion"); got != "anotify/v1" {
		t.Fatalf("apiVersion = %q", got)
	}
	if got := capString(t, doc, "kind"); got != "Capability" {
		t.Fatalf("kind = %q", got)
	}
	if doc["status"] == nil {
		t.Fatalf("status 不能是 null（无事实给 {}）")
	}
	status := capObject(t, doc["status"], "status")
	if doc["spec"] == nil {
		t.Fatalf("spec 不能是 null")
	}
	meta := capObject(t, doc["metadata"], "metadata")
	if wantName != "" && capString(t, meta, "name") != wantName {
		t.Fatalf("metadata.name = %q, want %q", meta["name"], wantName)
	}
	if _, ok := meta["resourceVersion"].(string); !ok {
		t.Fatalf("metadata.resourceVersion 缺失或不是字符串: %#v", meta)
	}
	if !regexp.MustCompile(`^rv1:`).MatchString(meta["resourceVersion"].(string)) {
		t.Fatalf("metadata.resourceVersion 不是 rv1: 令牌: %q", meta["resourceVersion"])
	}
	if capString(t, meta, "uid") == "" {
		t.Fatalf("metadata.uid 为空")
	}
	// 四类 condition 恒存在，且 reason 落在封闭集合里（capability.md §2.4）。
	conditions := capArray(t, status["conditions"], "status.conditions")
	if len(conditions) != 4 {
		t.Fatalf("conditions 应有 4 条，实际 %d: %#v", len(conditions), conditions)
	}
	wantTypes := []string{"Implemented", "NodesAvailable", "DownstreamResolved", "Deployed"}
	for i, want := range wantTypes {
		condition := capObject(t, conditions[i], "condition")
		if got := capString(t, condition, "type"); got != want {
			t.Fatalf("conditions[%d].type = %q, want %q", i, got, want)
		}
		if got := capString(t, condition, "status"); got != "True" && got != "False" {
			t.Fatalf("conditions[%d].status = %q（只允许 True/False 字符串）", i, got)
		}
		if got := capString(t, condition, "reason"); got == "" {
			t.Fatalf("conditions[%d].reason 为空", i)
		}
	}
	if _, ok := status["ready"].(bool); !ok {
		t.Fatalf("status.ready 不是 bool: %#v", status["ready"])
	}
	capArray(t, status["nodes"], "status.nodes")
	if _, ok := status["resolved"].(map[string]any); !ok {
		t.Fatalf("status.resolved 不是对象: %#v", status["resolved"])
	}
	if _, ok := status["observed"].(map[string]any); !ok {
		t.Fatalf("status.observed 不是对象: %#v", status["observed"])
	}
	return meta
}

// bumpResourceVersion 把 `rv1:<uid>:<rev>` 的修订号改大（构造「旧令牌」）。
func bumpResourceVersion(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ":")
	if len(parts) != 3 {
		t.Fatalf("resourceVersion 形状不对: %q", token)
	}
	rev, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		t.Fatalf("resourceVersion 修订号不是整数: %q", token)
	}
	return fmt.Sprintf("rv1:%s:%d", parts[1], rev+7)
}

func (e *capTestEnv) createCapability(t testing.TB, ns, name, script string) map[string]any {
	t.Helper()
	rec := e.do(t, http.MethodPost, e.capPath(ns, "", ""), capabilityBody(name, 0, script))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %s: status=%d body=%s", name, rec.Code, rec.Body.String())
	}
	return decodeCapJSON(t, rec)
}

// ---------- 1) 创建 + GET 单对象信封 ----------

func TestCapabilityResourceCreateAndGet(t *testing.T) {
	env := newCapTestEnv(t)

	created := env.createCapability(t, env.nsA, "review", "#!/bin/sh\necho review\n")
	meta := assertCapabilityEnvelope(t, created, "review")
	if got := capNumber(t, meta, "version"); got != 1 {
		t.Fatalf("首个版本应是 1，实际 %d", got)
	}
	if got := capString(t, meta, "namespace"); got != env.slugA {
		t.Fatalf("metadata.namespace = %q, want 路径身份（slug）%q", got, env.slugA)
	}

	// 默认可读面不含脚本正文（spec.run.files 是空 map，不是 null）。
	spec := capObject(t, created["spec"], "spec")
	run := capObject(t, spec["run"], "spec.run")
	files := capObject(t, run["files"], "spec.run.files")
	if len(files) != 0 {
		t.Fatalf("默认响应不应回脚本正文，实际 files=%#v", files)
	}

	rec := env.do(t, http.MethodGet, env.capPath(env.nsA, "review", ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET 单对象: status=%d body=%s", rec.Code, rec.Body.String())
	}
	got := decodeCapJSON(t, rec)
	gotMeta := assertCapabilityEnvelope(t, got, "review")
	if capString(t, gotMeta, "uid") != capString(t, meta, "uid") {
		t.Fatalf("GET 与 POST 的 uid 不一致")
	}

	// includeBody=true 才回整份正文。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "review", "")+"?includeBody=true", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET includeBody: status=%d body=%s", rec.Code, rec.Body.String())
	}
	bodySpec := capObject(t, decodeCapJSON(t, rec)["spec"], "spec")
	bodyFiles := capObject(t, capObject(t, bodySpec["run"], "run")["files"], "files")
	if len(bodyFiles) != 1 || !strings.Contains(bodyFiles["run.sh"].(string), "echo review") {
		t.Fatalf("includeBody=true 应回脚本正文，实际 %#v", bodyFiles)
	}

	// includeBody 的取值语义与 Playbook 域共用同一份判据（m9）：
	// false / 0 / 缺省 → 摘要；1（v3 前端写法）与 true 等价 → 全文。
	for _, q := range []string{"?includeBody=false", "?includeBody=0", ""} {
		rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "review", "")+q, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET%s: status=%d body=%s", q, rec.Code, rec.Body.String())
		}
		summarySpec := capObject(t, decodeCapJSON(t, rec)["spec"], "spec")
		summaryFiles := capObject(t, capObject(t, summarySpec["run"], "run")["files"], "files")
		if len(summaryFiles) != 0 {
			t.Fatalf("includeBody%s 必须回摘要（files={}），实际 %#v", q, summaryFiles)
		}
	}
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "review", "")+"?includeBody=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET includeBody=1: status=%d body=%s", rec.Code, rec.Body.String())
	}
	aliasSpec := capObject(t, decodeCapJSON(t, rec)["spec"], "spec")
	aliasFiles := capObject(t, capObject(t, aliasSpec["run"], "run")["files"], "files")
	if len(aliasFiles) != 1 {
		t.Fatalf("includeBody=1 应与 true 等价（回正文），实际 %#v", aliasFiles)
	}

	// 不存在的 name → 404。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "missing-one", ""), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET 不存在: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestCapabilityResourceRetryWarning(t *testing.T) {
	env := newCapTestEnv(t)

	assertWarning := func(t *testing.T, doc map[string]any, want int, what string) string {
		t.Helper()
		raw, ok := doc["warnings"]
		if want == 0 {
			if ok {
				t.Fatalf("%s 不应有写入期提示，实际 %#v", what, raw)
			}
			return ""
		}
		warnings := capArray(t, raw, what+" warnings")
		if len(warnings) != want {
			t.Fatalf("%s 应当 %d 条写入期提示，实际 %d 条: %#v", what, want, len(warnings), warnings)
		}
		msg, _ := warnings[0].(string)
		return msg
	}

	doc := capabilityBody("retryable", 0, "#!/bin/sh\necho retryable\n")
	doc["spec"].(map[string]any)["lifecycle"] = map[string]any{
		"idempotent": false, "maxAttempts": 3, "timeoutSec": 60,
	}
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), doc)
	if rec.Code != http.StatusCreated {
		t.Fatalf("非幂等 + maxAttempts:3 必须能写入（提示不是拒绝）: status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := decodeCapJSON(t, rec)
	createdMeta := assertCapabilityEnvelope(t, created, "retryable")
	msg := assertWarning(t, created, 1, "POST 201")
	if !strings.Contains(msg, "maxAttempts: 1") {
		t.Fatalf("提示必须给出「不该重跑就写 maxAttempts: 1」的出路，实际: %q", msg)
	}
	if !strings.Contains(msg, "idempotent=false") {
		t.Fatalf("提示必须点名触发条件，实际: %q", msg)
	}

	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "retryable", ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertWarning(t, decodeCapJSON(t, rec), 0, "GET 200") // 读路径不带：写入期提示不是对象上的持久状态

	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "retryable", ""), map[string]any{ // 只改 displayName，正文没变
		"metadata": map[string]any{
			"displayName":     "可重跑",
			"resourceVersion": capString(t, createdMeta, "resourceVersion"),
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH: status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertWarning(t, decodeCapJSON(t, rec), 1, "PATCH 200") // 第二处赋值：PATCH 回执也要带

	yamlDoc := capYAMLDoc("yaml-retryable", 0, "#!/bin/sh\necho yaml-retryable\n") +
		"  lifecycle: {idempotent: false, maxAttempts: 3, timeoutSec: 60}\n"
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "", "yaml"), yamlBody(yamlDoc))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /yaml: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := assertWarning(t, decodeCapJSON(t, rec), 1, "POST /yaml 201"); got != msg { // 同一个 createCore
		t.Fatalf("两条写入口的提示必须同一条：\nJSON: %q\nYAML: %q", msg, got)
	}

	for _, tc := range []struct { // 绝不重跑 / 幂等 → 201 且没有 warnings 键
		name      string
		lifecycle map[string]any
	}{
		{"once", map[string]any{"idempotent": false, "maxAttempts": 1, "timeoutSec": 60}},
		{"safe", map[string]any{"idempotent": true, "maxAttempts": 3, "timeoutSec": 60}},
	} {
		body := capabilityBody(tc.name, 0, "#!/bin/sh\necho "+tc.name+"\n")
		body["spec"].(map[string]any)["lifecycle"] = tc.lifecycle
		rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s: status=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
		assertWarning(t, decodeCapJSON(t, rec), 0, "create "+tc.name)
	}
}

// ---------- 2) versions 列表：降序 + 完整信封 + kind ----------

func TestCapabilityResourceVersionsDescending(t *testing.T) {
	env := newCapTestEnv(t)

	// 省略 version = 内容寻址：同 name 不同正文 → 长出新版本（v2）。
	env.createCapability(t, env.nsA, "fixer", "#!/bin/sh\necho v1\n")
	second := env.createCapability(t, env.nsA, "fixer", "#!/bin/sh\necho v2\n")
	if got := capNumber(t, capObject(t, second["metadata"], "metadata"), "version"); got != 2 {
		t.Fatalf("内容寻址应分配 v2，实际 %d", got)
	}

	// 再提交一次 v1 的正文：内容寻址 = 复用已有行（foldKey 命中），不产生 v3。
	reused := env.createCapability(t, env.nsA, "fixer", "#!/bin/sh\necho v1\n")
	if got := capNumber(t, capObject(t, reused["metadata"], "metadata"), "version"); got != 1 {
		t.Fatalf("同内容重复创建应复用 v1（内容寻址），实际 %d", got)
	}

	rec := env.do(t, http.MethodGet, env.capPath(env.nsA, "fixer", "versions"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET versions: status=%d body=%s", rec.Code, rec.Body.String())
	}
	list := decodeCapJSON(t, rec)
	if got := capString(t, list, "kind"); got != "CapabilityList" {
		t.Fatalf("versions 列表 kind = %q, want CapabilityList", got)
	}
	items := capArray(t, list["items"], "items")
	if len(items) != 2 {
		t.Fatalf("versions 应有 2 项，实际 %d", len(items))
	}
	prev := 0
	for i, item := range items {
		doc := capObject(t, item, "item")
		meta := assertCapabilityEnvelope(t, doc, "fixer")
		version := capNumber(t, meta, "version")
		if i == 0 {
			if version != 2 {
				t.Fatalf("versions 应降序（新→旧），首项 version=%d", version)
			}
			prev = version
			continue
		}
		if version >= prev {
			t.Fatalf("versions 未降序: %d 之后是 %d", prev, version)
		}
		prev = version
	}

	// 单版本端点回同一个信封。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "fixer", "versions/1"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET versions/1: status=%d body=%s", rec.Code, rec.Body.String())
	}
	single := decodeCapJSON(t, rec)
	if got := capNumber(t, capObject(t, single["metadata"], "metadata"), "version"); got != 1 {
		t.Fatalf("versions/1 的 metadata.version = %d", got)
	}
	if got := capString(t, single, "kind"); got != "Capability" {
		t.Fatalf("单版本 kind = %q", got)
	}

	// 不存在的版本号 → 404。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "fixer", "versions/9"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET versions/9: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 列表端点：name 升序 + 同名内 version 降序（版本族）。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "", ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET list: status=%d body=%s", rec.Code, rec.Body.String())
	}
	list = decodeCapJSON(t, rec)
	if got := capString(t, list, "kind"); got != "CapabilityList" {
		t.Fatalf("列表 kind = %q", got)
	}
	listItems := capArray(t, list["items"], "items")
	if len(listItems) != 2 {
		t.Fatalf("List 应包含两个版本行（版本对象各自独立），实际 %d 项", len(listItems))
	}
	versions := make([]int, 0, len(listItems))
	for _, item := range listItems {
		doc := capObject(t, item, "item")
		meta := assertCapabilityEnvelope(t, doc, "fixer")
		versions = append(versions, capNumber(t, meta, "version"))
	}
	if versions[0] != 2 || versions[1] != 1 {
		t.Fatalf("List 同名内应 version 降序，实际 %v", versions)
	}
}

func TestCapabilityResourceReadsLatestOfThreeVersions(t *testing.T) {
	env := newCapTestEnv(t)

	for _, script := range []string{"#!/bin/sh\necho v1\n", "#!/bin/sh\necho v2\n", "#!/bin/sh\necho v3\n"} {
		env.createCapability(t, env.nsA, "triple", script)
	}
	env.createCapability(t, env.nsA, "neighbour", "#!/bin/sh\necho neighbour\n")

	rec := env.do(t, http.MethodGet, env.capPath(env.nsA, "triple", ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET 单对象: status=%d body=%s", rec.Code, rec.Body.String())
	}
	meta := assertCapabilityEnvelope(t, decodeCapJSON(t, rec), "triple")
	if got := capNumber(t, meta, "version"); got != 3 {
		t.Fatalf("GET 单对象应回最高版本 3，实际 %d", got)
	}

	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "triple", "yaml"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET yaml: status=%d body=%s", rec.Code, rec.Body.String())
	}
	text := capString(t, decodeCapJSON(t, rec), "yaml")
	if !strings.Contains(text, "echo v3") {
		t.Fatalf("yaml 应是 v3 正文，实际 %q", text)
	}
	if strings.Contains(text, "echo v1") || strings.Contains(text, "echo v2") {
		t.Fatalf("yaml 混进了旧版本正文: %q", text)
	}

	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "triple", "versions"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET versions: status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := capArray(t, decodeCapJSON(t, rec)["items"], "items")
	if len(items) != 3 {
		t.Fatalf("versions 应只含 triple 的 3 个版本，实际 %d", len(items))
	}
	for i, want := range []int{3, 2, 1} {
		item := capObject(t, items[i], "item")
		itemMeta := assertCapabilityEnvelope(t, item, "triple")
		if got := capNumber(t, itemMeta, "version"); got != want {
			t.Fatalf("versions[%d].version = %d, want %d", i, got, want)
		}
	}
}

// ---------- 3) PATCH 的 CAS 与不可变面 ----------

func TestCapabilityResourcePatchCAS(t *testing.T) {
	env := newCapTestEnv(t)
	created := env.createCapability(t, env.nsA, "router", "#!/bin/sh\necho router\n")
	token := capString(t, capObject(t, created["metadata"], "metadata"), "resourceVersion")

	// 缺 metadata.resourceVersion → 400 resource_version_required。
	rec := env.do(t, http.MethodPatch, env.capPath(env.nsA, "router", ""), map[string]any{
		"metadata": map[string]any{"displayName": "路由"},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PATCH 缺令牌: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "resource_version_required" {
		t.Fatalf("reason = %q, want resource_version_required", got)
	}

	// 旧令牌 → 409，且 details.current.resourceVersion 非空。
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "router", ""), map[string]any{
		"metadata": map[string]any{"displayName": "路由", "resourceVersion": bumpResourceVersion(t, token)},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("PATCH 旧令牌: status=%d body=%s", rec.Code, rec.Body.String())
	}
	conflict := decodeCapJSON(t, rec)
	if got := capString(t, conflict, "reason"); got != "resource_version_conflict" {
		t.Fatalf("reason = %q, want resource_version_conflict", got)
	}
	current := capObject(t, capObject(t, conflict["details"], "details")["current"], "details.current")
	if capString(t, current, "resourceVersion") == "" {
		t.Fatalf("409 必须带 details.current.resourceVersion")
	}

	// 正确令牌 + spec.next → 200，next 落地且令牌推进。
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "router", ""), map[string]any{
		"metadata": map[string]any{"displayName": "路由", "resourceVersion": token},
		"spec":     map[string]any{"next": []string{"review", "notify@2"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 正确令牌: status=%d body=%s", rec.Code, rec.Body.String())
	}
	patched := decodeCapJSON(t, rec)
	patchedMeta := assertCapabilityEnvelope(t, patched, "router")
	if got := capString(t, patchedMeta, "displayName"); got != "路由" {
		t.Fatalf("displayName = %q", got)
	}
	next := capArray(t, capObject(t, patched["spec"], "spec")["next"], "spec.next")
	if len(next) != 2 || next[0] != "review" || next[1] != "notify@2" {
		t.Fatalf("spec.next = %#v", next)
	}
	if capString(t, patchedMeta, "resourceVersion") == token {
		t.Fatalf("写成功后 resourceVersion 必须推进")
	}
	// 下游解析不到 → DownstreamResolved 必须是 False + NotFound（派生是真的，不是写死的）。
	for _, item := range capArray(t, capObject(t, patched["status"], "status")["conditions"], "conditions") {
		condition := capObject(t, item, "condition")
		if condition["type"] == "DownstreamResolved" {
			if condition["status"] != "False" || condition["reason"] != "NotFound" {
				t.Fatalf("DownstreamResolved 应为 False/NotFound: %#v", condition)
			}
		}
	}

	// 显式把 displayName 置空（"省略" 与 "置空" 必须能区分）。
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "router", ""), map[string]any{
		"metadata": map[string]any{"displayName": "", "resourceVersion": capString(t, patchedMeta, "resourceVersion")},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 清空 displayName: status=%d body=%s", rec.Code, rec.Body.String())
	}
	cleared := assertCapabilityEnvelope(t, decodeCapJSON(t, rec), "router")
	if cleared["displayName"] != nil && cleared["displayName"] != "" {
		t.Fatalf("displayName 应被清空，实际 %#v", cleared["displayName"])
	}

	// 改内容（run）不走 PATCH：内容不可变，必须开新版本。
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "router", ""), map[string]any{
		"metadata": map[string]any{"resourceVersion": capString(t, patchedMeta, "resourceVersion")},
		"spec":     map[string]any{"run": map[string]any{"entrypoint": "run.sh", "files": map[string]string{"run.sh": "#!/bin/sh\necho changed\n"}}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PATCH 改内容: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "immutable_field" {
		t.Fatalf("reason = %q, want immutable_field", got)
	}
}

// ---------- 4) DELETE 的 CAS ----------

func TestCapabilityResourceDeleteCAS(t *testing.T) {
	env := newCapTestEnv(t)
	created := env.createCapability(t, env.nsA, "doomed", "#!/bin/sh\necho doomed\n")
	token := capString(t, capObject(t, created["metadata"], "metadata"), "resourceVersion")

	// 缺 ?resourceVersion= → 400。
	rec := env.do(t, http.MethodDelete, env.capPath(env.nsA, "doomed", ""), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("DELETE 缺令牌: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "resource_version_required" {
		t.Fatalf("reason = %q, want resource_version_required", got)
	}

	// 旧令牌 → 409 + details.current。
	rec = env.do(t, http.MethodDelete,
		env.capPath(env.nsA, "doomed", "")+"?resourceVersion="+bumpResourceVersion(t, token), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("DELETE 旧令牌: status=%d body=%s", rec.Code, rec.Body.String())
	}
	conflict := decodeCapJSON(t, rec)
	current := capObject(t, capObject(t, conflict["details"], "details")["current"], "details.current")
	if capString(t, current, "resourceVersion") == "" {
		t.Fatalf("DELETE 409 必须带 details.current.resourceVersion")
	}

	// 正确令牌 → 204，随后 GET 404。
	rec = env.do(t, http.MethodDelete,
		env.capPath(env.nsA, "doomed", "")+"?resourceVersion="+token, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE 正确令牌: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "doomed", ""), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("删除后 GET: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 删完之后再删一次 → 404（不存在与 CAS 失败分开）。
	rec = env.do(t, http.MethodDelete,
		env.capPath(env.nsA, "doomed", "")+"?resourceVersion="+token, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("重复 DELETE: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// ---------- 5) 跨命名空间隔离 ----------

func TestCapabilityResourceNamespaceIsolation(t *testing.T) {
	env := newCapTestEnv(t)

	env.createCapability(t, env.nsA, "only-in-a", "#!/bin/sh\necho a\n")
	env.createCapability(t, env.nsB, "only-in-b", "#!/bin/sh\necho b\n")

	rec := env.do(t, http.MethodGet, env.capPath(env.nsA, "", ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("nsA 列表: status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := capArray(t, decodeCapJSON(t, rec)["items"], "items")
	if len(items) != 1 {
		t.Fatalf("nsA 应只看到自己的 1 个能力，实际 %d", len(items))
	}
	meta := capObject(t, capObject(t, items[0], "item")["metadata"], "metadata")
	if got := capString(t, meta, "name"); got != "only-in-a" {
		t.Fatalf("nsA 列表里出现了别 ns 的能力: %q", got)
	}
	if got := capString(t, meta, "namespace"); got != env.slugA {
		t.Fatalf("metadata.namespace = %q, want 路径身份（slug）%q", got, env.slugA)
	}

	// 从 nsB 看不到 nsA 的能力（404，不泄露存在性）。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsB, "only-in-a", ""), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("跨 ns GET: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// versions 子资源同样隔离。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsB, "only-in-a", "versions"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("跨 ns versions: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// body 里显式写别的 namespace → 400 namespace_mismatch。
	body := capabilityBody("cross", 0, "#!/bin/sh\necho cross\n")
	body["metadata"].(map[string]any)["namespace"] = env.nsB
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("跨 ns 写入: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "namespace_mismatch" {
		t.Fatalf("reason = %q, want namespace_mismatch", got)
	}
}

// ---------- 6) 写请求的形状校验 ----------

func TestCapabilityResourceWriteValidation(t *testing.T) {
	env := newCapTestEnv(t)

	// 带 status → 400 status_not_writable。
	body := capabilityBody("with-status", 0, "#!/bin/sh\necho s\n")
	body["status"] = map[string]any{"ready": true}
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("带 status: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "status_not_writable" {
		t.Fatalf("reason = %q, want status_not_writable", got)
	}

	// 未知顶层字段 → 400 unknown_field。
	body = capabilityBody("with-unknown", 0, "#!/bin/sh\necho u\n")
	body["labels"] = map[string]any{"a": "b"}
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未知顶层字段: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "unknown_field" {
		t.Fatalf("reason = %q, want unknown_field", got)
	}

	// spec 里未知字段 → 400（spec 是封闭集合）。
	body = capabilityBody("with-unknown-spec", 0, "#!/bin/sh\necho u\n")
	body["spec"].(map[string]any)["nope"] = 1
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("spec 未知字段: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "unknown_field" {
		t.Fatalf("reason = %q, want unknown_field", got)
	}

	// 入口没有 shebang → 400 entrypoint_no_shebang（capability.md §6.1 的机器码）。
	body = capabilityBody("no-shebang", 0, "echo hi\n")
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("无 shebang: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "entrypoint_no_shebang" {
		t.Fatalf("reason = %q, want entrypoint_no_shebang", got)
	}

	// 缺 metadata.name → 400。
	body = capabilityBody("ignored", 0, "#!/bin/sh\necho n\n")
	delete(body["metadata"].(map[string]any), "name")
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 name: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// ---------- 7) deploy：不存在的目标节点不回 5xx ----------

func TestCapabilityResourceDeployUnknownNode(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "deployable", "#!/bin/sh\necho deploy\n")

	// 不传 nodes：按现有候选策略（这里没有任何节点 → 诚实的空结果）。
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "deployable", "deploy"), map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy 无候选: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeCapJSON(t, rec)
	if got := capNumber(t, resp, "version"); got != 1 {
		t.Fatalf("deploy 应回解析到的版本 1，实际 %d", got)
	}
	if deployed := capArray(t, resp["deployed"], "deployed"); len(deployed) != 0 {
		t.Fatalf("没有节点时 deployed 应是 []，实际 %#v", resp["deployed"])
	}

	// 显式给一个不存在的节点：store 拒绝（不存在 ≠ 未授权），但**不能**是 5xx。
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "deployable", "deploy"),
		map[string]any{"nodes": []string{"nd_does_not_exist"}})
	if rec.Code >= 500 {
		t.Fatalf("deploy 到不存在节点不能是 5xx: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deploy 到不存在节点应 404，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	// 未知字段 → 400（动作 body 也严格）。
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "deployable", "deploy"),
		map[string]any{"nodeIds": []string{"nd_x"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("deploy 未知字段: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 不存在的能力 → 404。
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "nope", "deploy"), map[string]any{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deploy 不存在能力: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// ---------- 7b) deploy 到真实（离线）节点：写事实、不回推、status 如实投影 ----------

func TestCapabilityResourceDeployToOfflineNode(t *testing.T) {
	env := newCapTestEnv(t)
	ctx := context.Background()
	env.createCapability(t, env.nsA, "deploy-target", "#!/bin/sh\necho deploy\n")

	// 节点离线（零值 = offline），申报 "*" 命名空间 → 授权通过、但不可执行。
	if _, err := env.db.CreateNode(ctx, &store.Node{Name: "anode-1", DeclaredNamespaces: []string{"*"}}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	node, err := env.db.GetNodeByName(ctx, "anode-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	grantNodeNamespaces(t, env.db, node.ID, "*")

	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-target", "deploy"),
		map[string]any{"nodes": []string{node.ID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy 到离线节点: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeCapJSON(t, rec)
	deployed := capArray(t, resp["deployed"], "deployed")
	if len(deployed) != 1 {
		t.Fatalf("deployed 应有 1 项，实际 %d: %s", len(deployed), rec.Body.String())
	}
	outcome := capObject(t, deployed[0], "deployed[0]")
	if got := capString(t, outcome, "node"); got != node.ID {
		t.Fatalf("deployed[0].node = %q, want %q", got, node.ID)
	}
	if got := capString(t, outcome, "state"); got != store.DeploymentPending {
		t.Fatalf("deployed[0].state = %q, want pending", got)
	}
	if sent, _ := outcome["sent"].(bool); sent {
		t.Fatalf("离线节点不应 sent=true")
	}
	if capString(t, outcome, "requestId") == "" {
		t.Fatalf("deployed[0].requestId 为空")
	}

	// status 如实投影：这台节点还没持有该 digest（pending → missing），
	// 且 NodesAvailable 的 reason 是封闭集合里的 NodeOffline。
	GET := env.do(t, http.MethodGet, env.capPath(env.nsA, "deploy-target", ""), nil)
	if GET.Code != http.StatusOK {
		t.Fatalf("GET after deploy: status=%d body=%s", GET.Code, GET.Body.String())
	}
	status := capObject(t, decodeCapJSON(t, GET)["status"], "status")
	nodes := capArray(t, status["nodes"], "status.nodes")
	if len(nodes) != 1 {
		t.Fatalf("status.nodes 应有 1 项，实际 %d: %#v", len(nodes), nodes)
	}
	nodeState := capObject(t, nodes[0], "status.nodes[0]")
	if got := capString(t, nodeState, "name"); got != "anode-1" {
		t.Fatalf("status.nodes[0].name = %q, want anode-1（节点名，不是 id）", got)
	}
	if got := capString(t, nodeState, "state"); got != "missing" {
		t.Fatalf("status.nodes[0].state = %q, want missing", got)
	}
	nodesAvailable := capObject(t, capArray(t, status["conditions"], "conditions")[1], "conditions[1]")
	if nodesAvailable["type"] != "NodesAvailable" || nodesAvailable["status"] != "False" {
		t.Fatalf("NodesAvailable 应为 False: %#v", nodesAvailable)
	}
	if got := capString(t, nodesAvailable, "reason"); got != "NodeOffline" {
		t.Fatalf("NodesAvailable.reason = %q, want NodeOffline", got)
	}
}

// ---------- 7c) deploy 的 nodes 是**节点名**（#336：名字被当 id → 404） ----------

// deployNode 建一台节点（status 空 = 离线零值）并回读权威行。
func (e *capTestEnv) deployNode(t *testing.T, name, status string, declared []string) *store.Node {
	t.Helper()
	ctx := context.Background()
	if declared == nil {
		declared = []string{"*"}
	}
	if _, err := e.db.CreateNode(ctx, &store.Node{Name: name, Status: status, DeclaredNamespaces: declared}); err != nil {
		t.Fatalf("create node %q: %v", name, err)
	}
	node, err := e.db.GetNodeByName(ctx, name)
	if err != nil {
		t.Fatalf("get node %q: %v", name, err)
	}
	grantNodeNamespaces(t, e.db, node.ID, declared...)
	return node
}

// deployOutcomeNodes 取 deployed[].node 的集合（store 按 node_id 排序，顺序不是语义）。
func deployOutcomeNodes(t *testing.T, resp map[string]any) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, item := range capArray(t, resp["deployed"], "deployed") {
		out[capString(t, capObject(t, item, "deployed[]"), "node")] = true
	}
	return out
}

// TestCapabilityDeployNodesAcceptsName 钉住契约 CapabilityDeployRequest.nodes = 目标节点名。
//
// 修前：handler 把 body.Nodes 原样交给 hub，hub 按 **nodeID** 查库 → 传名字必 404
// （`nodes:["node-v4-real"]` → not_found）。id 也接受（历史调用方/调试直接拿 id）。
func TestCapabilityDeployNodesAcceptsName(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "deploy-by-name", "#!/bin/sh\necho hi\n")
	// 离线（零值状态）：授权通过但不可执行 → 部署仍要落 pending 事实。
	byName := env.deployNode(t, "node-v4-real", "", nil)
	byID := env.deployNode(t, "node-v4-other", "", nil)

	// ① 名字（契约面）：修前这里 404。
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-by-name", "deploy"),
		map[string]any{"nodes": []string{"node-v4-real"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy 按名字: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeCapJSON(t, rec)
	if got := deployOutcomeNodes(t, resp); len(got) != 1 || !got[byName.ID] {
		t.Fatalf("deploy 按名字落到 %v，want 只 %s（名字必须解析成 id 再落事实）", got, byName.ID)
	}
	outcome := capObject(t, capArray(t, resp["deployed"], "deployed")[0], "deployed[0]")
	if got := capString(t, outcome, "state"); got != store.DeploymentPending {
		t.Fatalf("deployed[0].state = %q, want pending", got)
	}
	if sent, _ := outcome["sent"].(bool); sent {
		t.Fatalf("离线节点不应 sent=true")
	}

	// ② id 仍然接受（同一台节点换个写法不该变成第二行）。
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-by-name", "deploy"),
		map[string]any{"nodes": []string{byID.ID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy 按 id: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := deployOutcomeNodes(t, decodeCapJSON(t, rec)); len(got) != 1 || !got[byID.ID] {
		t.Fatalf("deploy 按 id 落到 %v，want 只 %s", got, byID.ID)
	}

	// ③ 名字 + id 混合 + 重复（同一台按名字与 id 各给一次）：去重后两台，不多不少。
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-by-name", "deploy"),
		map[string]any{"nodes": []string{"node-v4-real", byID.ID, "node-v4-real", byName.ID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy 名字+id 混合: status=%d body=%s", rec.Code, rec.Body.String())
	}
	got := deployOutcomeNodes(t, decodeCapJSON(t, rec))
	if len(got) != 2 || !got[byName.ID] || !got[byID.ID] {
		t.Fatalf("名字+id 混合去重后 = %v，want 恰好两台 %s / %s", got, byName.ID, byID.ID)
	}
	if rows, err := env.db.ListDeployments(context.Background(), env.nsA, store.DeploymentFilter{}); err != nil {
		t.Fatalf("list deployments: %v", err)
	} else if len(rows) != 2 {
		t.Fatalf("deployments 行数 = %d，want 2（同一台不重复落行）", len(rows))
	}

	// ④ 省略（空数组）= 不指定目标 = 走候选策略：两台都离线 → 没有候选，不是 404。
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-by-name", "deploy"),
		map[string]any{"nodes": []string{}})
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy 省略 nodes: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := deployOutcomeNodes(t, decodeCapJSON(t, rec)); len(got) != 0 {
		t.Fatalf("没有可执行候选时 deployed 应是 []，实际 %v", got)
	}
}

// TestCapabilityDeployNodesUnknownIs404 未知条目一律 404（`not_found`），且整批 0 写。
func TestCapabilityDeployNodesUnknownIs404(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "deploy-unknown", "#!/bin/sh\necho u\n")
	env.deployNode(t, "node-known", "", nil)

	for _, entry := range []string{"node-does-not-exist", "nd_does_not_exist", ""} {
		rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-unknown", "deploy"),
			map[string]any{"nodes": []string{entry}})
		if rec.Code != http.StatusNotFound {
			t.Fatalf("nodes=[%q]: status=%d body=%s，want 404", entry, rec.Code, rec.Body.String())
		}
		if reason := capString(t, decodeCapJSON(t, rec), "reason"); reason != reasonNotFound {
			t.Fatalf("nodes=[%q]: reason=%q，want %q", entry, reason, reasonNotFound)
		}
	}

	// 一个合法名字 + 一个未知名字：整批拒绝，不得半批落库（否则调用方分不清哪台生效了）。
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-unknown", "deploy"),
		map[string]any{"nodes": []string{"node-known", "node-typo"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("合法名+未知名: status=%d body=%s，want 404", rec.Code, rec.Body.String())
	}
	rows, err := env.db.ListDeployments(context.Background(), env.nsA, store.DeploymentFilter{})
	if err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("整批 404 时不得写任何部署行，实际 %d 行", len(rows))
	}
}

// TestCapabilityDeployNodesCrossNamespaceIs403 节点存在但无权访问本 ns：403（不是 404）。
func TestCapabilityDeployNodesCrossNamespaceIs403(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "deploy-foreign", "#!/bin/sh\necho f\n")
	// 只申报第二个 ns：对本 ns 未授权（申报与授权交叉是权限判据）。
	env.deployNode(t, "node-foreign", "", []string{env.slugB})

	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-foreign", "deploy"),
		map[string]any{"nodes": []string{"node-foreign"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨 ns deploy: status=%d body=%s，want 403", rec.Code, rec.Body.String())
	}
	if reason := capString(t, decodeCapJSON(t, rec), "reason"); reason != reasonForbidden {
		t.Fatalf("跨 ns deploy: reason=%q，want %q", reason, reasonForbidden)
	}
	rows, err := env.db.ListDeployments(context.Background(), env.nsA, store.DeploymentFilter{})
	if err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("未授权时不得写部署行，实际 %d 行", len(rows))
	}
}

// TestCapabilityDeployNodesOmittedUsesDeployCandidates 省略 nodes = 全部已授权且**在线**节点。
//
// 这里钉的是**部署**判据（store.DeployCandidateNodes），不是派发判据（EligibleNodes）：
// 首次部署时 deployments 还没有这份 digest，拿派发判据当候选 ⇒ 候选恒空 ⇒
// 控制台「没有候选节点」、deploy 回 200 但 deployed: []（真实故障，能力永远停在 NotDeployed）。
func TestCapabilityDeployNodesOmittedUsesDeployCandidates(t *testing.T) {
	env := newCapTestEnv(t)
	ctx := context.Background()
	env.createCapability(t, env.nsA, "deploy-all", "#!/bin/sh\necho all\n")

	// 在线节点：真 WS 会话（「在线」按活连接算；DB 的 status 列只是记账）。
	node := &store.Node{Name: "node-online", Status: store.NodeStatusOnline, DeclaredNamespaces: []string{"*"}}
	token, err := env.db.CreateNode(ctx, node)
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	grantNodeNamespaces(t, env.db, node.ID, "*")
	srv := newHubServer(t, env.deps.Hub)
	conn := srv.dial(t)
	hello := &protocol.HelloFrame{Type: protocol.FrameHello, Name: node.Name, Token: token, Namespaces: []string{"*"}}
	data, err := protocol.Encode(hello)
	if err != nil {
		t.Fatalf("encode hello: %v", err)
	}
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := conn.Write(wctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !env.deps.Hub.Online(node.ID) {
		if time.Now().After(deadline) {
			t.Fatal("节点会话未注册（Hub.Online=false）")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 另一台已授权、但没有任何会话：不属于「在线」默认集合。
	offline := env.deployNode(t, "node-offline", "", nil)

	// ① 首次部署（这份能力还从没部署过）：省略 nodes 也必须选中在线的那台。
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "deploy-all", "deploy"), map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy 省略 nodes: status=%d body=%s", rec.Code, rec.Body.String())
	}
	got := deployOutcomeNodes(t, decodeCapJSON(t, rec))
	if len(got) != 1 || !got[node.ID] {
		t.Fatalf("省略 nodes 的候选 = %v，want 只 %s（没有会话的 %s 不参与）", got, node.ID, offline.ID)
	}
	// 部署事实真的落了行（pending：等节点 ack）——不是「200 但什么都没干」。
	capRow, err := env.db.GetCapability(ctx, env.nsA, "deploy-all", 1)
	if err != nil {
		t.Fatalf("get capability: %v", err)
	}
	dp, err := env.db.GetDeploymentByNodeCapability(ctx, env.nsA, node.ID, capRow.ID)
	if err != nil {
		t.Fatalf("首次部署必须写出 deployment 行：%v", err)
	}
	if dp.State != store.DeploymentPending {
		t.Fatalf("新部署行应是 pending，实际 %q", dp.State)
	}

	// ② status.deployCandidates 是部署弹窗的数据源：在线那台 true，离线那台也列出来但 false。
	doc := decodeCapJSON(t, env.do(t, http.MethodGet, env.capPath(env.nsA, "deploy-all", ""), nil))
	status, ok := doc["status"].(map[string]any)
	if !ok {
		t.Fatalf("status 不是对象：%#v", doc["status"])
	}
	flags := map[string]bool{}
	for _, raw := range capArray(t, status["deployCandidates"], "status.deployCandidates") {
		item, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("candidate 不是对象：%T", raw)
		}
		name := capString(t, item, "name")
		flag, ok := item["online"].(bool)
		if !ok {
			t.Fatalf("candidate.online 必须是 boolean：%#v", item)
		}
		flags[name] = flag
	}
	if flag, ok := flags[node.Name]; !ok || !flag {
		t.Fatalf("在线节点必须是 online=true 的候选，实际 %v", flags)
	}
	if flag, ok := flags[offline.Name]; !ok || flag {
		t.Fatalf("离线节点也要列在候选里（online=false），实际 %v", flags)
	}
}

func TestCapabilityResourceEdgesAndTemplates(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "downstream", "#!/bin/sh\necho d\n")
	upstream := env.createCapability(t, env.nsA, "upstream", "#!/bin/sh\necho u\n")

	// next 只能通过 PATCH 写（内容不可变面之外的可变字段）。
	token := capString(t, capObject(t, upstream["metadata"], "metadata"), "resourceVersion")
	rec := env.do(t, http.MethodPatch, env.capPath(env.nsA, "upstream", ""), map[string]any{
		"metadata": map[string]any{"resourceVersion": token},
		"spec":     map[string]any{"next": []string{"downstream"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH next: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = env.do(t, http.MethodGet, "/v1/namespaces/"+env.nsA+"/edges", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET edges: status=%d body=%s", rec.Code, rec.Body.String())
	}
	items := capArray(t, decodeCapJSON(t, rec)["items"], "items")
	found := false
	for _, item := range items {
		edge := capObject(t, item, "edge")
		if capString(t, edge, "from") == "upstream" && capString(t, edge, "to") == "downstream" {
			if got := capString(t, edge, "kind"); got != "capability" {
				t.Fatalf("能力边 kind = %q, want capability", got)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("edges 里没有 upstream→downstream 的能力边: %#v", items)
	}

	rec = env.do(t, http.MethodGet, "/v1/capability-templates", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET capability-templates: status=%d body=%s", rec.Code, rec.Body.String())
	}
	templates := capArray(t, decodeCapJSON(t, rec)["templates"], "templates")
	if len(templates) == 0 {
		t.Fatalf("内置模板不应为空")
	}
}

func TestCapabilityResourceRequiresSession(t *testing.T) {
	env := newCapTestEnv(t)
	req := httptest.NewRequest(http.MethodGet, env.capPath(env.nsA, "", ""), nil)
	rec := httptest.NewRecorder()
	env.mux.ServeHTTP(rec, req) // 不带 cookie
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		// noStore 在 session 外层：即使 401 也必须声明不可缓存。
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

func TestCapabilityResourceEmptyLists(t *testing.T) {
	env := newCapTestEnv(t)
	rec := env.do(t, http.MethodGet, env.capPath(env.nsA, "", ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("空列表: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("空列表必须是 []，实际 body=%s", rec.Body.String())
	}
	rec = env.do(t, http.MethodGet, "/v1/namespaces/"+env.nsA+"/edges", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("空 edges: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("空 edges 必须是 []，实际 body=%s", rec.Body.String())
	}
}

// ---------- 7d) status.nodes 的三态：deployed / stale / missing（#362） ----------
//
// 判据来自 deployments × capability_versions，**按能力名**取（同一能力的每一版都有
// 自己的部署行）。修前按当前版本行的 id 查，于是：
//   - 升级到 v3 后，指向 v1/v2 的部署行完全看不见 → nodes[] 里那台节点凭空消失，
//     stale 永远派生不出来（契约 capability.md §2.4 要求 deployed/stale/missing 三态）；
//   - 反过来，当前版本只部署在 node-a 时，node-b 的旧部署也不可见。

// createCapabilityVersion 建一个**显式版本**的能力（同名多版共存）。
func (e *capTestEnv) createCapabilityVersion(t *testing.T, ns, name string, version int, script string) map[string]any {
	t.Helper()
	rec := e.do(t, http.MethodPost, e.capPath(ns, "", ""), capabilityBody(name, version, script))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %s@%d: status=%d body=%s", name, version, rec.Code, rec.Body.String())
	}
	return decodeCapJSON(t, rec)
}

// deployVersion 走真 deploy 动作把某版本部署到指定节点（离线也能落 pending 事实）。
func (e *capTestEnv) deployVersion(t *testing.T, ns, name string, version int, nodeNames ...string) {
	t.Helper()
	rec := e.do(t, http.MethodPost, e.capPath(ns, name, "deploy"),
		map[string]any{"version": version, "nodes": nodeNames})
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy %s@%d → %v: status=%d body=%s", name, version, nodeNames, rec.Code, rec.Body.String())
	}
}

// markDeploymentApplied 把「某节点 × 某版本」的部署行打成节点已确认（applied）。
//
// 测试里没有真实节点会话，applied 只能由这里造；它就是「节点确认应用了这份 digest」
// 这件事的唯一事实来源，status 派生只读它。
func (e *capTestEnv) markDeploymentApplied(t *testing.T, ns, name string, version int, nodeNames ...string) {
	t.Helper()
	e.markDeploymentResult(t, ns, name, version, store.DeploymentApplied, "", nodeNames...)
}

// markDeploymentResult 是上面那条的通用版（failed 也走它）。
func (e *capTestEnv) markDeploymentResult(t *testing.T, ns, name string, version int, state, reason string, nodeNames ...string) {
	t.Helper()
	ctx := context.Background()
	capRow, err := e.db.GetCapability(ctx, ns, name, version)
	if err != nil {
		t.Fatalf("get capability %s@%d: %v", name, version, err)
	}
	for _, nodeName := range nodeNames {
		node, err := e.db.GetNodeByName(ctx, nodeName)
		if err != nil {
			t.Fatalf("get node %s: %v", nodeName, err)
		}
		dp, err := e.db.GetDeploymentByNodeCapability(ctx, ns, node.ID, capRow.ID)
		if err != nil {
			t.Fatalf("get deployment %s/%s@%d: %v", nodeName, name, version, err)
		}
		if err := e.db.MarkDeployResult(ctx, ns, dp.ID, state, reason); err != nil {
			t.Fatalf("mark deployment %s/%s@%d %s: %v", nodeName, name, version, state, err)
		}
	}
}

// capabilityStatus 取 GET 单对象（裸 name = 最新版）里的 status。
func (e *capTestEnv) capabilityStatus(t *testing.T, ns, name string) map[string]any {
	t.Helper()
	rec := e.do(t, http.MethodGet, e.capPath(ns, name, ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status=%d body=%s", name, rec.Code, rec.Body.String())
	}
	return capObject(t, decodeCapJSON(t, rec)["status"], "status")
}

// capNodeStates 把 status.nodes 折成 name → state（顺序不是语义，节点名才是）。
func capNodeStates(t *testing.T, status map[string]any) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, item := range capArray(t, status["nodes"], "status.nodes") {
		node := capObject(t, item, "status.nodes[]")
		name := capString(t, node, "name")
		if _, dup := out[name]; dup {
			t.Fatalf("status.nodes 里节点 %q 出现了不止一行（每台节点只能有一行）", name)
		}
		out[name] = capString(t, node, "state")
	}
	return out
}

func capConditionOf(t *testing.T, status map[string]any, typ string) map[string]any {
	t.Helper()
	for _, item := range capArray(t, status["conditions"], "status.conditions") {
		c := capObject(t, item, "condition")
		if capString(t, c, "type") == typ {
			return c
		}
	}
	t.Fatalf("conditions 里没有 %s: %#v", typ, status["conditions"])
	return nil
}

// TestCapabilityStatusNodesStaleAfterUpgrade 升级后旧版本的部署要如实投影成 stale。
//
// 修前：按当前版本行的 id 查部署 → node-a（持有 v1）与 node-b（持有 v2）都不在
// v3 的 nodes[] 里，两台节点凭空消失，Deployed 也无从说起。
func TestCapabilityStatusNodesStaleAfterUpgrade(t *testing.T) {
	env := newCapTestEnv(t)
	env.deployNode(t, "node-a", "", nil)
	env.deployNode(t, "node-b", "", nil)
	env.createCapabilityVersion(t, env.nsA, "upgraded", 1, "#!/bin/sh\necho v1\n")
	env.createCapabilityVersion(t, env.nsA, "upgraded", 2, "#!/bin/sh\necho v2\n")
	env.createCapabilityVersion(t, env.nsA, "upgraded", 3, "#!/bin/sh\necho v3\n")

	// node-a 上跑的是 v1、node-b 上是 v2（都已确认 applied）。
	env.deployVersion(t, env.nsA, "upgraded", 1, "node-a")
	env.markDeploymentApplied(t, env.nsA, "upgraded", 1, "node-a")
	env.deployVersion(t, env.nsA, "upgraded", 2, "node-b")
	env.markDeploymentApplied(t, env.nsA, "upgraded", 2, "node-b")

	// 当前行是 v3：两台都持有旧 digest → 都是 stale，且一台都不能少。
	status := env.capabilityStatus(t, env.nsA, "upgraded")
	if got := capNumber(t, status, "version"); got != 3 {
		t.Fatalf("GET 裸 name 应解析到最新版 3，实际 %d", got)
	}
	nodes := capNodeStates(t, status)
	if len(nodes) != 2 || nodes["node-a"] != "stale" || nodes["node-b"] != "stale" {
		t.Fatalf("status.nodes = %#v, want {node-a: stale, node-b: stale}", nodes)
	}
	deployed := capConditionOf(t, status, "Deployed")
	if deployed["status"] != "False" || capString(t, deployed, "reason") != "NotDeployed" {
		t.Fatalf("没有节点持有当前 digest 时 Deployed 必须是 False/NotDeployed: %#v", deployed)
	}
	if msg := capString(t, deployed, "message"); !strings.Contains(msg, "2 台节点持有旧 digest") {
		t.Fatalf("Deployed.message = %q，应说明有两台节点持有旧 digest", msg)
	}

	// v3 部署到 node-a，但节点还没确认 → 它手里仍是 v1，仍按 stale 报。
	env.deployVersion(t, env.nsA, "upgraded", 3, "node-a")
	nodes = capNodeStates(t, env.capabilityStatus(t, env.nsA, "upgraded"))
	if nodes["node-a"] != "stale" || nodes["node-b"] != "stale" {
		t.Fatalf("v3 只写了 pending 时 nodes = %#v, want 两台都还是 stale", nodes)
	}

	// 节点确认应用 v3 → deployed（同一台节点还挂着的 v1 applied 行不能把它压回 stale）。
	env.markDeploymentApplied(t, env.nsA, "upgraded", 3, "node-a")
	status = env.capabilityStatus(t, env.nsA, "upgraded")
	nodes = capNodeStates(t, status)
	if len(nodes) != 2 || nodes["node-a"] != "deployed" || nodes["node-b"] != "stale" {
		t.Fatalf("status.nodes = %#v, want {node-a: deployed, node-b: stale}", nodes)
	}
	deployed = capConditionOf(t, status, "Deployed")
	if deployed["status"] != "True" || capString(t, deployed, "reason") != "Valid" {
		t.Fatalf("有节点持有当前 digest 时 Deployed 必须是 True/Valid: %#v", deployed)
	}
}

// TestCapabilityStatusNodesPendingAndFailedAreMissing pending / failed 都不是「持有当前
// digest」→ missing（Deployed 同步保持 False/NotDeployed，且不谎称有旧 digest）。
func TestCapabilityStatusNodesPendingAndFailedAreMissing(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapabilityVersion(t, env.nsA, "pending-cap", 1, "#!/bin/sh\necho p\n")
	env.deployNode(t, "node-pending", "", nil)
	env.deployNode(t, "node-failed", "", nil)

	env.deployVersion(t, env.nsA, "pending-cap", 1, "node-pending")
	env.deployVersion(t, env.nsA, "pending-cap", 1, "node-failed")
	env.markDeploymentResult(t, env.nsA, "pending-cap", 1, store.DeploymentFailed, "script_failed", "node-failed")

	status := env.capabilityStatus(t, env.nsA, "pending-cap")
	nodes := capNodeStates(t, status)
	if len(nodes) != 2 || nodes["node-pending"] != "missing" || nodes["node-failed"] != "missing" {
		t.Fatalf("status.nodes = %#v, want 两台都 missing（pending/failed 都不算持有）", nodes)
	}
	deployed := capConditionOf(t, status, "Deployed")
	if deployed["status"] != "False" || capString(t, deployed, "reason") != "NotDeployed" {
		t.Fatalf("Deployed = %#v, want False/NotDeployed", deployed)
	}
	if msg := capString(t, deployed, "message"); strings.Contains(msg, "旧 digest") {
		t.Fatalf("Deployed.message = %q，没有旧 digest 事实时不能这么说", msg)
	}
}

// TestCapabilityStatusNodesEmptyWhenNeverDeployed 没有任何部署事实时 nodes 是 `[]`
// （不是 null）+ Deployed False/NotDeployed。
func TestCapabilityStatusNodesEmptyWhenNeverDeployed(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapabilityVersion(t, env.nsA, "undeployed", 1, "#!/bin/sh\necho u\n")
	env.deployNode(t, "node-idle", "", nil)

	status := env.capabilityStatus(t, env.nsA, "undeployed")
	if nodes := capArray(t, status["nodes"], "status.nodes"); len(nodes) != 0 {
		t.Fatalf("从没部署过时 status.nodes 应是 []，实际 %#v", nodes)
	}
	deployed := capConditionOf(t, status, "Deployed")
	if deployed["status"] != "False" || capString(t, deployed, "reason") != "NotDeployed" {
		t.Fatalf("Deployed = %#v, want False/NotDeployed", deployed)
	}
}

// TestCapabilityResourceYAMLFullSpec 钉住三条契约边界（CONTRACT-capability-yaml §1.1）：
//
//	① 序列化的是**完整** spec（`run.files` 全文）—— 默认读面剥正文的纪律不适用于这个端点；
//	② 取该 name 的**最高版本**；
//	③ `metadata` 不含 namespace（包内禁止 namespace，保证这份文本可整份贴回 playbook 包）。
//
// 另钉错误语义与 `get` 对齐：不存在 / 跨命名空间都是 404（不泄露存在性），未登录 401。
func TestCapabilityResourceYAMLFullSpec(t *testing.T) {
	env := newCapTestEnv(t)

	env.createCapability(t, env.nsA, "raw-yaml", "#!/bin/sh\necho v1-only\n")
	second := env.createCapability(t, env.nsA, "raw-yaml", "#!/bin/sh\necho v2-marker\n")
	wantVersion := capNumber(t, capObject(t, second["metadata"], "metadata"), "version")

	rec := env.do(t, http.MethodGet, env.capPath(env.nsA, "raw-yaml", "yaml"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /yaml: status=%d body=%s", rec.Code, rec.Body.String())
	}
	text := capString(t, decodeCapJSON(t, rec), "yaml")

	// 「可整份贴回 playbook 包」的第一条判据：它是合法 YAML 文档，且带完整的文档头。
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("/yaml 的正文必须是合法 YAML 文档：%v\n%s", err, text)
	}
	if doc["apiVersion"] != "anotify/v1" || doc["kind"] != "Capability" {
		t.Fatalf("文档头不对：apiVersion=%v kind=%v", doc["apiVersion"], doc["kind"])
	}
	meta := capObject(t, doc["metadata"], "metadata")
	if meta["name"] != "raw-yaml" {
		t.Fatalf("metadata.name = %v, want raw-yaml", meta["name"])
	}
	if got, ok := meta["version"].(int); !ok || got != wantVersion {
		t.Fatalf("metadata.version = %v（%T），want 最高版本 %d", meta["version"], meta["version"], wantVersion)
	}
	if _, ok := meta["namespace"]; ok {
		t.Fatalf("metadata 不能写 namespace（playbook 包内禁止）：%v", meta)
	}

	spec := capObject(t, doc["spec"], "spec")
	// 六个顶层键都在（Normalize 已补齐默认值）——缺一个就说明有人把读投影塞进来了。
	for _, key := range []string{"params", "next", "run", "requires", "lifecycle", "concurrency"} {
		if _, ok := spec[key]; !ok {
			t.Fatalf("spec 缺 %q —— /yaml 必须是完整 spec，不是默认读面的投影：%v", key, spec)
		}
	}
	run := capObject(t, spec["run"], "spec.run")
	if run["entrypoint"] != "run.sh" {
		t.Fatalf("spec.run.entrypoint = %v, want run.sh", run["entrypoint"])
	}
	files := capObject(t, run["files"], "spec.run.files")
	script, _ := files["run.sh"].(string)
	if !strings.Contains(script, "echo v2-marker") {
		t.Fatalf("spec.run.files 必须是最高版本的脚本正文，实际 %q", script)
	}
	if strings.Contains(script, "v1-only") {
		t.Fatalf("/yaml 取了旧版本正文：%q", script)
	}
	// 归一化默认值也在（否则贴回去的 digest 与库里不一致）。
	if n, ok := capObject(t, spec["lifecycle"], "lifecycle")["maxAttempts"].(int); !ok || n != 3 {
		t.Fatalf("lifecycle.maxAttempts 应被 Normalize 补成 3，实际 %v", spec["lifecycle"])
	}
	if n, ok := capObject(t, spec["lifecycle"], "lifecycle")["resultTtlSec"].(int); !ok || n != artifact.DefaultResultTTLSec {
		t.Fatalf("lifecycle.resultTtlSec 应被 Normalize 补成 %d，实际 %v", artifact.DefaultResultTTLSec, spec["lifecycle"])
	}
	if n, ok := capObject(t, spec["concurrency"], "concurrency")["maxPerNode"].(int); !ok || n != 1 {
		t.Fatalf("concurrency.maxPerNode 应被 Normalize 补成 1，实际 %v", spec["concurrency"])
	}
	// status 是读时派生的，不是定义：不写进 YAML。
	if _, ok := doc["status"]; ok {
		t.Fatalf("YAML 文档里不该有 status（它是读时派生的）：%v", doc["status"])
	}

	// 404：不存在与「不属于本命名空间」是同一条回答（与 get 一致，不泄露存在性）。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "missing-yaml", "yaml"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /yaml 不存在: status=%d body=%s", rec.Code, rec.Body.String())
	}
	env.createCapability(t, env.nsB, "only-in-b", "#!/bin/sh\necho b\n")
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "only-in-b", "yaml"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("跨 ns 读 /yaml: status=%d body=%s（与 get 一致：404 而不是 403，不能泄露存在性）",
			rec.Code, rec.Body.String())
	}
	if reason := capString(t, decodeCapJSON(t, rec), "reason"); reason != reasonNotFound {
		t.Fatalf("跨 ns /yaml 的 reason = %q, want %q（与 get 同码）", reason, reasonNotFound)
	}

	// 401：不带 cookie（noStore 在 session 外层：即使 401 也声明不可缓存）。
	req := httptest.NewRequest(http.MethodGet, env.capPath(env.nsA, "raw-yaml", "yaml"), nil)
	anon := httptest.NewRecorder()
	env.mux.ServeHTTP(anon, req)
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("未登录 GET /yaml: status=%d body=%s", anon.Code, anon.Body.String())
	}
	if got := anon.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("未登录 GET /yaml 的 Cache-Control = %q, want no-store", got)
	}
}

// nodeRejectionUnknownField 是节点对未知字段包体的**实际回执**（cmd/anode/internal/capability
// 的 Error() 形态，由那边的 TestDeployUnknownFieldAckPinsWireReason 钉住）：上一轮这里自造了
// 裸 `unknown_field: …`，与线上形状不符，前缀判于是永远不中、验收 1 落空（#722 返工点）。
const nodeRejectionUnknownField = `bad_artifact（HTTP 200）：unknown_field: json: unknown field "concurrency"`

// TestCapabilityStatusNodesReasonForRejectedDeployment 节点拒收包体时 nodes[] 必须说出为什么（#722）。
func TestCapabilityStatusNodesReasonForRejectedDeployment(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapabilityVersion(t, env.nsA, "rejected-cap", 1, "#!/bin/sh\necho r\n")
	env.deployNode(t, "node-old", "", nil)
	env.deployNode(t, "node-fieldpath", "", nil)
	env.deployNode(t, "node-broken", "", nil)
	env.deployNode(t, "node-ok", "", nil)

	env.deployVersion(t, env.nsA, "rejected-cap", 1, "node-old")
	env.deployVersion(t, env.nsA, "rejected-cap", 1, "node-fieldpath")
	env.deployVersion(t, env.nsA, "rejected-cap", 1, "node-broken")
	env.deployVersion(t, env.nsA, "rejected-cap", 1, "node-ok")
	env.markDeploymentResult(t, env.nsA, "rejected-cap", 1, store.DeploymentFailed,
		nodeRejectionUnknownField, "node-old")
	// unknown_field_path 是 fieldPath 不在封闭集合（作者错），不是节点旧：不能归一成 node_too_old。
	pathReject := `bad_artifact（HTTP 200）：unknown_field_path: fieldPath "status.foo" 不在封闭集合里`
	env.markDeploymentResult(t, env.nsA, "rejected-cap", 1, store.DeploymentFailed,
		pathReject, "node-fieldpath")
	env.markDeploymentResult(t, env.nsA, "rejected-cap", 1, store.DeploymentFailed,
		"digest_mismatch（HTTP 200）：请求 sha256:aa，响应 sha256:bb", "node-broken")
	env.markDeploymentApplied(t, env.nsA, "rejected-cap", 1, "node-ok")

	status := env.capabilityStatus(t, env.nsA, "rejected-cap")
	reasons := map[string]string{}
	for _, item := range capArray(t, status["nodes"], "status.nodes") {
		node := capObject(t, item, "status.nodes[]")
		name := capString(t, node, "name")
		if raw, ok := node["reason"]; ok {
			text, isString := raw.(string)
			if !isString {
				t.Fatalf("status.nodes[] %s 的 reason 不是字符串: %#v", name, raw)
			}
			reasons[name] = text
		}
	}
	if got := reasons["node-old"]; got != "node_too_old" {
		t.Fatalf("老节点拒收 unknown_field 时 reason = %q，want node_too_old（不能只留一句 missing）", got)
	}
	if got := reasons["node-fieldpath"]; got != pathReject {
		t.Fatalf("unknown_field_path 是作者错，不能算节点旧：reason = %q", got)
	}
	if want := "digest_mismatch（HTTP 200）：请求 sha256:aa，响应 sha256:bb"; reasons["node-broken"] != want {
		t.Fatalf("非字段类拒收要原样给出：reason = %q", reasons["node-broken"])
	}
	if got, ok := reasons["node-ok"]; ok {
		t.Fatalf("部署成功的节点不该带 reason，得到 %q", got)
	}
}

func TestCapabilityStatusNodeReasons(t *testing.T) {
	env := newCapTestEnv(t)
	ctx := context.Background()
	body := capabilityBody("node-reasons", 0, "#!/bin/sh\necho ok\n")
	body["spec"].(map[string]any)["requires"] = map[string]any{
		"commands": []string{"git"},
		"values":   []string{"vars.SRC"},
	}
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status=%d body=%s", rec.Code, rec.Body.String())
	}
	capRow, err := env.db.GetCapability(ctx, env.nsA, "node-reasons", 1)
	if err != nil {
		t.Fatalf("get capability: %v", err)
	}
	env.deployNode(t, "node-offline", "", []string{"*"})
	env.deployNode(t, "node-unauth", store.NodeStatusOnline, []string{"other-ns"})
	cfgNode := env.deployNode(t, "node-config", store.NodeStatusOnline, []string{"*"})
	cfg, err := env.db.GetNodeConfig(ctx, cfgNode.ID)
	if err != nil {
		t.Fatalf("get node config: %v", err)
	}
	cfg.Vars = map[string]string{"K": "v"}
	if err := env.db.PutNodeConfig(ctx, cfg); err != nil {
		t.Fatalf("put node config: %v", err)
	}
	env.deployNode(t, "node-notdeployed", store.NodeStatusOnline, []string{"*"})
	cmdNode := env.deployNode(t, "node-cmd", store.NodeStatusOnline, []string{"*"})
	env.deployVersion(t, env.nsA, "node-reasons", 1, "node-cmd")
	env.markDeploymentApplied(t, env.nsA, "node-reasons", 1, "node-cmd")
	if err := env.db.MergeDeclaredCapability(ctx, cmdNode.ID, store.DeclaredCapability{
		Name: capRow.Name, Version: capRow.Version, Digest: capRow.Digest,
		Commands: []protocol.HelloCommand{{Name: "git", Found: false}},
	}); err != nil {
		t.Fatalf("merge declared: %v", err)
	}
	valNode := env.deployNode(t, "node-value", store.NodeStatusOnline, []string{"*"})
	env.deployVersion(t, env.nsA, "node-reasons", 1, "node-value")
	env.markDeploymentApplied(t, env.nsA, "node-reasons", 1, "node-value")
	if err := env.db.MergeDeclaredCapability(ctx, valNode.ID, store.DeclaredCapability{
		Name: capRow.Name, Version: capRow.Version, Digest: capRow.Digest,
		Commands: []protocol.HelloCommand{{Name: "git", Found: true}},
	}); err != nil {
		t.Fatalf("merge declared: %v", err)
	}

	status := env.capabilityStatus(t, env.nsA, "node-reasons")
	cond := capConditionOf(t, status, "NodesAvailable")
	if cond["status"] != "False" || capString(t, cond, "reason") != "NamespaceUnauthorized" {
		t.Fatalf("NodesAvailable = %#v", cond)
	}
	got := make([]string, 0)
	for _, raw := range capArray(t, cond["nodeReasons"], "NodesAvailable.nodeReasons") {
		item := capObject(t, raw, "nodeReasons[]")
		got = append(got, capString(t, item, "name")+"="+capString(t, item, "reason"))
	}
	want := []string{
		"node-cmd=CommandMissing",
		"node-config=ConfigPending",
		"node-notdeployed=NotDeployed",
		"node-offline=NodeOffline",
		"node-unauth=NamespaceUnauthorized",
		"node-value=ValueMissing",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("nodeReasons = %v, want %v", got, want)
	}
	for _, item := range capArray(t, status["conditions"], "status.conditions") {
		c := capObject(t, item, "condition")
		if capString(t, c, "type") == "NodesAvailable" {
			continue
		}
		if _, ok := c["nodeReasons"]; ok {
			t.Fatalf("只有 NodesAvailable 带逐节点原因: %#v", c)
		}
	}
}

func TestCapabilityStatusDeployExcluded(t *testing.T) {
	env := newCapTestEnv(t)
	ctx := context.Background()
	env.createCapability(t, env.nsA, "cand-excl", "#!/bin/sh\necho ok\n")
	env.deployNode(t, "node-cand", store.NodeStatusOnline, []string{"*"})
	draining := env.deployNode(t, "node-draining", store.NodeStatusOnline, []string{"*"})
	if _, err := env.db.SetNodeDraining(ctx, draining.ID, true, "test"); err != nil {
		t.Fatalf("drain: %v", err)
	}
	unauth := env.deployNode(t, "node-unauth", store.NodeStatusOnline, []string{"*"})
	grantNodeNamespaces(t, env.db, unauth.ID, "other-ns")
	env.deployNode(t, "node-notdeclared", store.NodeStatusOnline, []string{"other-ns"})

	status := env.capabilityStatus(t, env.nsA, "cand-excl")
	cands := capArray(t, status["deployCandidates"], "status.deployCandidates")
	if len(cands) != 1 || capString(t, capObject(t, cands[0], "candidate"), "name") != "node-cand" {
		t.Fatalf("deployCandidates = %#v", cands)
	}
	got := []string{}
	for _, raw := range capArray(t, status["deployExcluded"], "status.deployExcluded") {
		item := capObject(t, raw, "deployExcluded[]")
		got = append(got, capString(t, item, "name")+"="+capString(t, item, "reason"))
	}
	want := []string{
		"node-draining=draining",
		"node-notdeclared=namespace_not_declared",
		"node-unauth=namespace_unauthorized",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("deployExcluded = %v, want %v", got, want)
	}
}

func TestCapabilityStatusDeployExcludedEmptyArray(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "no-nodes", "#!/bin/sh\necho ok\n")
	status := env.capabilityStatus(t, env.nsA, "no-nodes")
	if got := capArray(t, status["deployExcluded"], "status.deployExcluded"); len(got) != 0 {
		t.Fatalf("deployExcluded = %#v, want []", got)
	}
}
