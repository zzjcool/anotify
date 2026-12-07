package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/source"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

const secretResClock = 1_700_000_000

type secretResEnv struct {
	t        *testing.T
	db       *store.DB
	mux      http.Handler
	svc      *source.Service
	nsID     string
	userID   string
	memberID string
}

func newSecretResEnv(t *testing.T) *secretResEnv {
	t.Helper()
	sourcespec.SetPollAllowPrivateTargets(true)
	t.Cleanup(func() { sourcespec.SetPollAllowPrivateTargets(false) })
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "secret.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		if cerr := db.Close(); cerr != nil {
			t.Errorf("close db: %v", cerr)
		}
	})
	userID, err := db.InsertUser(ctx, "", "secuser", "Secret User")
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := db.UpdateUserRole(ctx, userID, store.RoleAdmin); err != nil {
		t.Fatalf("promote user: %v", err)
	}
	memberID, err := db.InsertUser(ctx, "", "secmember", "Secret Member")
	if err != nil {
		t.Fatalf("insert member: %v", err)
	}
	ns, err := db.CreateNamespace(ctx, "default", "默认")
	if err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	if err := db.CreateCapability(ctx, &store.CapabilityVersion{
		NamespaceID: ns.ID,
		Name:        "notify",
		Version:     1,
		Spec: artifact.Spec{
			Params: json.RawMessage(`{"type":"object"}`),
			Run:    artifact.Run{Entrypoint: "run.sh", Files: map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"}},
		},
	}); err != nil {
		t.Fatalf("create capability: %v", err)
	}
	router := route.New(db)
	svc := source.NewWithClock(db, router, func() int64 { return secretResClock })
	deps := &serverDeps{
		DB:      db,
		Router:  router,
		Sources: svc,
		Now:     func() int64 { return secretResClock * 1000 },
		Session: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				uid := r.Header.Get("X-Test-User")
				if uid == "" {
					uid = userID
				}
				next.ServeHTTP(w, r.WithContext(auth.WithUserID(r.Context(), uid)))
			})
		},
	}
	mux := http.NewServeMux()
	newSecretAPI(deps).register(mux)
	newSourceAPI(deps).register(mux)
	return &secretResEnv{t: t, db: db, mux: mux, svc: svc, nsID: ns.ID, userID: userID, memberID: memberID}
}

func (e *secretResEnv) secretsPath() string { return "/v1/namespaces/" + e.nsID + "/secrets" }

func (e *secretResEnv) secretPath(name string) string { return e.secretsPath() + "/" + name }

func (e *secretResEnv) sourcesPath() string { return "/v1/namespaces/" + e.nsID + "/sources" }

func (e *secretResEnv) request(method, target string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.requestAs(e.userID, method, target, body)
}

func (e *secretResEnv) requestAs(userID, method, target string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader io.Reader
	switch v := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			e.t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Content-Type", "application/json")
	if userID != e.userID {
		req.Header.Set("X-Test-User", userID)
	}
	e.mux.ServeHTTP(rr, req)
	return rr
}

func (e *secretResEnv) doc(rr *httptest.ResponseRecorder) map[string]any {
	e.t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		e.t.Fatalf("响应不是 JSON 对象（%d）：%s", rr.Code, rr.Body.String())
	}
	return out
}

func (e *secretResEnv) putSecret(name, value string) map[string]any {
	e.t.Helper()
	rr := e.request(http.MethodPut, e.secretPath(name), map[string]any{"value": value})
	if rr.Code != http.StatusOK {
		e.t.Fatalf("PUT 凭据期望 200，得到 %d：%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), value) {
		e.t.Fatalf("PUT 响应回显了值：#554 语义 1 要求值永不回显：%s", rr.Body.String())
	}
	return e.doc(rr)
}

func (e *secretResEnv) createPollSource(name string, config map[string]any) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.request(http.MethodPost, e.sourcesPath(), map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "Source",
		"metadata":   map[string]any{"name": name},
		"spec": map[string]any{
			"kind":    "poll",
			"config":  config,
			"targets": []any{map[string]any{"capability": "notify"}},
		},
	})
}

func (e *secretResEnv) auditRows(name string) []store.NamespaceSecretAuditEntry {
	e.t.Helper()
	rows, err := e.db.ListNamespaceSecretAudit(context.Background(), e.nsID, name, 0, 50)
	if err != nil {
		e.t.Fatalf("read audit: %v", err)
	}
	return rows
}

func expectCauseField(t *testing.T, rr *httptest.ResponseRecorder, field string) map[string]any {
	t.Helper()
	var body struct {
		Reason  string `json:"reason"`
		Details struct {
			Causes []struct {
				Field   string `json:"field"`
				Message string `json:"message"`
			} `json:"causes"`
		} `json:"details"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("错误体不是 Status：%s", rr.Body.String())
	}
	for _, c := range body.Details.Causes {
		if c.Field == field {
			return map[string]any{"reason": body.Reason, "message": c.Message}
		}
	}
	t.Fatalf("details.causes[] 里没有 field=%q 的一条：%s", field, rr.Body.String())
	return nil
}

func TestSecretResourceReadFaceHasNoValue(t *testing.T) {
	env := newSecretResEnv(t)
	const v1 = "tok-first-9f1"
	const v2 = "tok-rotated-2b7"

	created := env.putSecret("gh-token", v1)
	if created["name"] != "gh-token" || created["updatedAt"] == "" {
		t.Fatalf("读投影缺 name/updatedAt: %v", created)
	}
	if usedBy, ok := created["usedBy"].([]any); !ok || len(usedBy) != 0 {
		t.Fatalf("未引用时 usedBy 必须是 []: %v", created["usedBy"])
	}
	if _, ok := created["value"]; ok {
		t.Fatal("读投影里出现了 value 键")
	}

	list := env.request(http.MethodGet, env.secretsPath(), nil)
	if list.Code != http.StatusOK {
		t.Fatalf("列表期望 200，得到 %d：%s", list.Code, list.Body.String())
	}
	if strings.Contains(list.Body.String(), v1) {
		t.Fatalf("列表回显了值：%s", list.Body.String())
	}
	var listDoc struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listDoc); err != nil || len(listDoc.Items) != 1 {
		t.Fatalf("列表形状不对（%v）：%s", err, list.Body.String())
	}

	single := env.request(http.MethodGet, env.secretPath("gh-token"), nil)
	if single.Code != http.StatusOK || strings.Contains(single.Body.String(), v1) {
		t.Fatalf("单条读回显了值或状态不对（%d）：%s", single.Code, single.Body.String())
	}

	env.putSecret("gh-token", v2)
	if got, err := env.db.GetNamespaceSecret(context.Background(), env.nsID, "gh-token"); err != nil || got != v2 {
		t.Fatalf("轮换后 store 里必须是新值：%q %v", got, err)
	}

	rows := env.auditRows("gh-token")
	if len(rows) != 2 || rows[0].Action != store.NamespaceSecretRotated || rows[1].Action != store.NamespaceSecretCreated {
		t.Fatalf("创建/轮换各一条审计: %+v", rows)
	}
	for _, row := range rows {
		if row.ActorID != env.userID {
			t.Fatalf("审计必须记 actor: %+v", row)
		}
		if strings.Contains(row.Name, v1) || strings.Contains(row.Name, v2) || strings.Contains(row.ActorID, v1) {
			t.Fatalf("审计行不许含值: %+v", row)
		}
	}
}

func TestSecretResourceDeleteGuardListsReferencingSources(t *testing.T) {
	env := newSecretResEnv(t)
	env.putSecret("gh-token", "tok-1")
	cfg := map[string]any{
		"url":      "https://example.com/feed",
		"schedule": map[string]any{"expr": "*/5 * * * *"},
		"secretRef": map[string]any{
			"name": "gh-token", "header": "Authorization", "prefix": "Bearer ",
		},
	}
	if rr := env.createPollSource("poll-src", cfg); rr.Code != http.StatusCreated {
		t.Fatalf("按 secretRef 建源期望 201，得到 %d：%s", rr.Code, rr.Body.String())
	}
	single := env.request(http.MethodGet, env.secretPath("gh-token"), nil)
	if !strings.Contains(single.Body.String(), "poll-src") {
		t.Fatalf("usedBy 必须列出引用它的源名：%s", single.Body.String())
	}

	blocked := env.request(http.MethodDelete, env.secretPath("gh-token"), nil)
	if blocked.Code != http.StatusConflict {
		t.Fatalf("被引用时 DELETE 期望 409，得到 %d：%s", blocked.Code, blocked.Body.String())
	}
	var conflict struct {
		Reason  string `json:"reason"`
		Details struct {
			Causes []struct {
				Field   string `json:"field"`
				Message string `json:"message"`
			} `json:"causes"`
		} `json:"details"`
	}
	if err := json.Unmarshal(blocked.Body.Bytes(), &conflict); err != nil {
		t.Fatalf("409 错误体不是 Status：%s", blocked.Body.String())
	}
	if conflict.Reason != reasonSecretInUse {
		t.Fatalf("409 reason 必须是 %q，得到 %q", reasonSecretInUse, conflict.Reason)
	}
	if len(conflict.Details.Causes) != 1 || !strings.Contains(conflict.Details.Causes[0].Message, "poll-src") {
		t.Fatalf("causes 必须列引用它的源名：%s", blocked.Body.String())
	}
	if rr := env.request(http.MethodGet, env.secretPath("gh-token"), nil); rr.Code != http.StatusOK {
		t.Fatalf("拒删不得删掉凭据：%d %s", rr.Code, rr.Body.String())
	}

	cur := env.request(http.MethodGet, env.sourcesPath()+"/poll-src", nil)
	if cur.Code != http.StatusOK {
		t.Fatalf("读源取 CAS 令牌失败：%d %s", cur.Code, cur.Body.String())
	}
	rv, _ := env.doc(cur)["metadata"].(map[string]any)["resourceVersion"].(string)
	patch := map[string]any{
		"apiVersion": "anotify/v1",
		"kind":       "Source",
		"metadata":   map[string]any{"name": "poll-src", "resourceVersion": rv},
		"spec": map[string]any{
			"kind": "poll",
			"config": map[string]any{
				"url":      "https://example.com/feed",
				"schedule": map[string]any{"expr": "*/5 * * * *"},
			},
		},
	}
	if rr := env.request(http.MethodPatch, env.sourcesPath()+"/poll-src", patch); rr.Code != http.StatusOK {
		t.Fatalf("改源 secretRef 期望 200，得到 %d：%s", rr.Code, rr.Body.String())
	}
	ok := env.request(http.MethodDelete, env.secretPath("gh-token"), nil)
	if ok.Code != http.StatusNoContent {
		t.Fatalf("没人引用后 DELETE 期望 204，得到 %d：%s", ok.Code, ok.Body.String())
	}
	if missing := env.request(http.MethodGet, env.secretPath("gh-token"), nil); missing.Code != http.StatusNotFound ||
		!strings.Contains(missing.Body.String(), reasonSecretAbsent) {
		t.Fatalf("删除后读单条必须 404 %s：%d %s", reasonSecretAbsent, missing.Code, missing.Body.String())
	}
	if again := env.request(http.MethodDelete, env.secretPath("gh-token"), nil); again.Code != http.StatusNotFound {
		t.Fatalf("删不存在的凭据必须 404：%d %s", again.Code, again.Body.String())
	}
	if rows := env.auditRows("gh-token"); len(rows) != 2 || rows[0].Action != store.NamespaceSecretDeleted {
		t.Fatalf("删除也要留一条审计: %+v", rows)
	}
}

func TestSecretResourceNameRuleSharedWithSecretRef(t *testing.T) {
	env := newSecretResEnv(t)
	for _, name := range []string{"-bad", "has%20space", strings.Repeat("a", 65)} {
		rr := env.request(http.MethodPut, env.secretPath(name), map[string]any{"value": "v"})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%q 期望 400，得到 %d：%s", name, rr.Code, rr.Body.String())
		}
		cause := expectCauseField(t, rr, "name")
		if !strings.Contains(cause["message"].(string), "只允许") && !strings.Contains(cause["message"].(string), "最长") &&
			!strings.Contains(cause["message"].(string), "必填") {
			t.Fatalf("%q 的 cause 文案不像名字规则：%v", name, cause)
		}

		bad := env.createPollSource("src-bad", map[string]any{
			"url":       "https://example.com/feed",
			"schedule":  map[string]any{"expr": "*/5 * * * *"},
			"secretRef": map[string]any{"name": name, "header": "Authorization"},
		})
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("config.secretRef.name=%q 期望 400，得到 %d：%s", name, bad.Code, bad.Body.String())
		}
		if !strings.Contains(bad.Body.String(), "secretRef") {
			t.Fatalf("老路径的 cause 要点到 config.secretRef：%s", bad.Body.String())
		}
	}
}

func TestSecretResourceWriteBodyIsStrict(t *testing.T) {
	env := newSecretResEnv(t)
	cases := []struct {
		name string
		body any
		want int
		code string
	}{
		{"未知字段", map[string]any{"value": "v", "extra": 1}, http.StatusBadRequest, reasonUnknownField},
		{"缺 value", map[string]any{}, http.StatusBadRequest, reasonValueInvalid},
		{"空 value", map[string]any{"value": ""}, http.StatusBadRequest, reasonValueInvalid},
		{"CRLF", map[string]any{"value": "a\r\nb"}, http.StatusBadRequest, reasonValueInvalid},
	}
	for _, tc := range cases {
		rr := env.request(http.MethodPut, env.secretPath("gh-token"), tc.body)
		if rr.Code != tc.want {
			t.Fatalf("%s 期望 %d，得到 %d：%s", tc.name, tc.want, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), tc.code) {
			t.Fatalf("%s 的 reason 期望 %q：%s", tc.name, tc.code, rr.Body.String())
		}
	}
	if rr := env.request(http.MethodGet, env.secretPath("gh-token"), nil); rr.Code != http.StatusNotFound {
		t.Fatalf("被拒的写不该落库：%d %s", rr.Code, rr.Body.String())
	}
}

func TestSecretResourceOldPathStillCreates(t *testing.T) {
	env := newSecretResEnv(t)
	const legacy = "legacy-tok-77"
	rr := env.createPollSource("legacy-src", map[string]any{
		"url":       "https://example.com/feed",
		"schedule":  map[string]any{"expr": "*/5 * * * *"},
		"secretRef": map[string]any{"name": "gh", "header": "Authorization", "prefix": "Bearer "},
		"secret":    legacy,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("老路径期望 201，得到 %d：%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), legacy) {
		t.Fatalf("源响应回显了 config.secret：%s", rr.Body.String())
	}
	list := env.request(http.MethodGet, env.secretsPath(), nil)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"gh"`) ||
		!strings.Contains(list.Body.String(), "legacy-src") {
		t.Fatalf("老路径建的凭据要出现在读面并带引用者：%d %s", list.Code, list.Body.String())
	}
	if value, err := env.db.GetNamespaceSecret(context.Background(), env.nsID, "gh"); err != nil || value != legacy {
		t.Fatalf("老路径落库值不一致：%q %v", value, err)
	}
}

func TestSecretResourceRotationTakesEffectOnNextPoll(t *testing.T) {
	env := newSecretResEnv(t)
	const v1 = "token-one-31"
	const v2 = "token-two-42"

	headers := make(chan string, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[{"id":"a","type":"advisory"}]`))
	}))
	defer upstream.Close()

	env.putSecretWithHosts("gh-token", v1, []string{"127.0.0.1"})
	created := env.createPollSource("poll-src", map[string]any{
		"url":                upstream.URL,
		"schedule":           map[string]any{"expr": "*/5 * * * *"},
		"allowInsecure":      true,
		"secretRef":          map[string]any{"name": "gh-token", "header": "Authorization", "prefix": "Bearer "},
		"secretAllowedHosts": []string{"127.0.0.1"},
		"envelope":           map[string]any{"items": ".", "type": map[string]any{"pointer": "type"}, "deliveryId": map[string]any{"pointer": "id"}},
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("建 poll 源期望 201，得到 %d：%s", created.Code, created.Body.String())
	}
	src, err := env.db.GetSourceByName(context.Background(), env.nsID, "poll-src")
	if err != nil || src.NextFireAt == nil {
		t.Fatalf("回读源失败（nextFireAt 必须有）：%v %+v", err, src)
	}
	now := time.Unix(*src.NextFireAt, 0)

	round := func(want string, prevLastPoll *int64) *int64 {
		t.Helper()
		poller := source.NewPoller(env.db, env.svc, nil, source.WithClock(func() time.Time { return now }))
		if n, err := poller.Sweep(context.Background()); err != nil || n != 1 {
			t.Fatalf("Sweep 应起 1 轮（%d, %v）——源必须到点", n, err)
		}
		select {
		case got := <-headers:
			if got != "Bearer "+want {
				t.Fatalf("下一轮 poll 的请求头 = %q，want %q", got, "Bearer "+want)
			}
			if want == v2 && strings.Contains(got, v1) {
				t.Fatalf("轮换后旧值仍出现在请求头里：%q", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("上游没收到 poll 请求")
		}
		deadline := time.Now().Add(5 * time.Second)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			got, err := env.db.GetSourceByName(context.Background(), env.nsID, "poll-src")
			if err != nil {
				t.Fatalf("回读源: %v", err)
			}
			if got.LastPollAt != nil && (prevLastPoll == nil || *got.LastPollAt != *prevLastPoll) {
				last := *got.LastPollAt
				return &last
			}
			if time.Now().After(deadline) {
				t.Fatalf("这一轮没跑完：%+v", got)
			}
			<-tick.C
		}
	}

	first := round(v1, nil)
	env.putSecretWithHosts("gh-token", v2, []string{"127.0.0.1"})
	now = now.Add(5 * time.Minute)
	second := round(v2, first)
	if *second == *first {
		t.Fatalf("两轮的时间戳相同（%d）—— 收尾判据退化，这不是证据", *second)
	}
}

func TestSecretResourcePlaintextNeverLeaks(t *testing.T) {
	var logBuf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	env := newSecretResEnv(t)
	const v1 = "plain-v1-9c2a"
	const v2 = "plain-v2-4b8e"
	const legacy = "plain-legacy-71f3"

	var bodies bytes.Buffer
	keep := func(rr *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		bodies.WriteString(rr.Body.String())
		bodies.WriteString("\n")
		return rr
	}
	keep(env.request(http.MethodPut, env.secretPath("gh-token"), map[string]any{"value": v1}))
	keep(env.request(http.MethodPut, env.secretPath("gh-token"), map[string]any{"value": v2}))
	keep(env.request(http.MethodGet, env.secretsPath(), nil))
	keep(env.request(http.MethodGet, env.secretPath("gh-token"), nil))
	keep(env.request(http.MethodPut, env.secretPath("-bad"), map[string]any{"value": v1}))
	keep(env.request(http.MethodPut, env.secretPath("gh-token"), map[string]any{"value": ""}))
	keep(env.createPollSource("poll-src", map[string]any{
		"url":       "https://example.com/feed",
		"schedule":  map[string]any{"expr": "*/5 * * * *"},
		"secretRef": map[string]any{"name": "gh-token", "header": "Authorization"},
	}))
	keep(env.request(http.MethodDelete, env.secretPath("gh-token"), nil))
	keep(env.createPollSource("legacy-src", map[string]any{
		"url":       "https://example.com/other",
		"schedule":  map[string]any{"expr": "*/5 * * * *"},
		"secretRef": map[string]any{"name": "legacy", "header": "Authorization"},
		"secret":    legacy,
	}))

	for _, value := range []string{v1, v2, legacy} {
		if strings.Contains(bodies.String(), value) {
			t.Fatalf("响应体里出现了明文值 %q：\n%s", value, bodies.String())
		}
		if strings.Contains(logBuf.String(), value) {
			t.Fatalf("日志里出现了明文值 %q：\n%s", value, logBuf.String())
		}
	}
	var auditDump strings.Builder
	rows, err := env.db.Query(`SELECT name || action || actor_id FROM namespace_secret_audit`)
	if err != nil {
		t.Fatalf("dump audit: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		auditDump.WriteString(line)
	}
	for _, value := range []string{v1, v2, legacy} {
		if strings.Contains(auditDump.String(), value) {
			t.Fatalf("审计里出现了明文值 %q：%s", value, auditDump.String())
		}
	}
}

func (e *secretResEnv) putSecretWithHosts(name, value string, hosts []string) map[string]any {
	e.t.Helper()
	rr := e.request(http.MethodPut, e.secretPath(name), map[string]any{"value": value, "allowedHosts": hosts})
	if rr.Code != http.StatusOK {
		e.t.Fatalf("PUT 凭据（带 allowedHosts）期望 200，得到 %d：%s", rr.Code, rr.Body.String())
	}
	return e.doc(rr)
}

// TestSecretResourceAllowedHostsRoundTrip 钉住凭据的授权集合（#620）：归一/去重/排序，
// 轮换省略 allowedHosts = 保留，显式空数组 = 收回全部授权（fail closed）。
func TestSecretResourceAllowedHostsRoundTrip(t *testing.T) {
	env := newSecretResEnv(t)
	doc := env.putSecretWithHosts("gh-token", "tok-1", []string{"API.GitHub.com.", "api.github.com", "10.0.0.5"})
	hosts, _ := doc["allowedHosts"].([]any)
	if len(hosts) != 2 || hosts[0] != "10.0.0.5" || hosts[1] != "api.github.com" {
		t.Fatalf("allowedHosts 读投影必须归一、去重、排序: %v", doc["allowedHosts"])
	}
	kept := env.putSecret("gh-token", "tok-2")
	if got, _ := kept["allowedHosts"].([]any); len(got) != 2 {
		t.Fatalf("省略 allowedHosts 的轮换不得清掉授权集合: %v", kept["allowedHosts"])
	}
	cleared := env.putSecretWithHosts("gh-token", "tok-3", []string{})
	if got, ok := cleared["allowedHosts"].([]any); !ok || len(got) != 0 {
		t.Fatalf("显式空数组 = 收回全部授权，读投影必须是 []: %v", cleared["allowedHosts"])
	}
	bad := env.request(http.MethodPut, env.secretPath("gh-token"), map[string]any{
		"value": "tok-4", "allowedHosts": []string{"*.github.com"},
	})
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("通配项必须 400，得到 %d：%s", bad.Code, bad.Body.String())
	}
	if cause := expectCauseField(t, bad, "allowedHosts"); cause["reason"] != reasonValueInvalid {
		t.Fatalf("allowedHosts 的 cause 必须点到该字段: %v", cause)
	}
}

// TestSecretResourceWriteRequiresAdmin 是 #620 review 的第 1 条：allowedHosts 是判据，
// 写凭据（判据 + 值）只给 admin，否则同一个成员可以既声明「能发到哪」又声明「发什么」。
func TestSecretResourceWriteRequiresAdmin(t *testing.T) {
	env := newSecretResEnv(t)
	rr := env.requestAs(env.memberID, http.MethodPut, env.secretPath("gh-token"), map[string]any{
		"value": "v", "allowedHosts": []string{"evil.test"},
	})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("非 admin 写凭据必须 403，得到 %d：%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), reasonCredentialWriteRequiresAdmin) {
		t.Fatalf("403 的 reason 必须是 %q：%s", reasonCredentialWriteRequiresAdmin, rr.Body.String())
	}
	if got := env.request(http.MethodGet, env.secretPath("gh-token"), nil); got.Code != http.StatusNotFound {
		t.Fatalf("被拒的写不得落库：%d %s", got.Code, got.Body.String())
	}
}

// TestSourceCredentialWriteRequiresAdmin 是 #620 review 的第 3 条：引用命名空间凭据（config.secret
// 或 config.secretRef）的创建/更新只给 admin —— 两种写法都会产生带凭据的出网行为。
func TestSourceCredentialWriteRequiresAdmin(t *testing.T) {
	env := newSecretResEnv(t)
	env.putSecretWithHosts("gh-token", "tok-1", []string{"example.com"})
	cfg := func(url string, withSecret bool) map[string]any {
		out := map[string]any{
			"url":       url,
			"schedule":  map[string]any{"expr": "*/5 * * * *"},
			"secretRef": map[string]any{"name": "gh-token", "header": "Authorization"},
		}
		if withSecret {
			out["secret"] = "rotated-secret"
		}
		return out
	}
	target := "https://example.com/feed"
	createAs := func(uid, name string, config map[string]any) *httptest.ResponseRecorder {
		return env.requestAs(uid, http.MethodPost, env.sourcesPath(), map[string]any{
			"apiVersion": "anotify/v1", "kind": "Source",
			"metadata": map[string]any{"name": name},
			"spec":     map[string]any{"kind": "poll", "config": config},
		})
	}

	for _, tc := range []struct {
		name    string
		withVal bool
	}{
		{"member-secret-src", true},
		{"member-ref-src", false},
	} {
		denied := createAs(env.memberID, tc.name, cfg(target, tc.withVal))
		if denied.Code != http.StatusForbidden {
			t.Fatalf("非 admin 建引用凭据的源（withSecret=%v）必须 403，得到 %d：%s", tc.withVal, denied.Code, denied.Body.String())
		}
		if !strings.Contains(denied.Body.String(), reasonCredentialReferenceRequiresAdmin) {
			t.Fatalf("403 的 reason 必须是 %q：%s", reasonCredentialReferenceRequiresAdmin, denied.Body.String())
		}
		if got := env.request(http.MethodGet, env.sourcesPath()+"/"+tc.name, nil); got.Code != http.StatusNotFound {
			t.Fatalf("被拒的创建不得落库：%d %s", got.Code, got.Body.String())
		}
	}

	if ref := createAs(env.userID, "ref-only", cfg(target, false)); ref.Code != http.StatusCreated {
		t.Fatalf("admin 只引用既有凭据必须 201，得到 %d：%s", ref.Code, ref.Body.String())
	}
	patchAs := func(uid string, config map[string]any) *httptest.ResponseRecorder {
		cur := env.request(http.MethodGet, env.sourcesPath()+"/ref-only", nil)
		if cur.Code != http.StatusOK {
			t.Fatalf("读源取 CAS 令牌失败：%d %s", cur.Code, cur.Body.String())
		}
		rv, _ := env.doc(cur)["metadata"].(map[string]any)["resourceVersion"].(string)
		return env.requestAs(uid, http.MethodPatch, env.sourcesPath()+"/ref-only", map[string]any{
			"apiVersion": "anotify/v1", "kind": "Source",
			"metadata": map[string]any{"name": "ref-only", "resourceVersion": rv},
			"spec":     map[string]any{"kind": "poll", "config": config},
		})
	}
	if denied := patchAs(env.memberID, cfg("https://example.com/other", false)); denied.Code != http.StatusForbidden {
		t.Fatalf("非 admin 改引用凭据的 config（换 url）必须 403，得到 %d：%s", denied.Code, denied.Body.String())
	}
	if denied := patchAs(env.memberID, cfg(target, true)); denied.Code != http.StatusForbidden {
		t.Fatalf("非 admin 用 PATCH 写 config.secret 必须 403，得到 %d：%s", denied.Code, denied.Body.String())
	}
	if ok := patchAs(env.userID, cfg(target, true)); ok.Code != http.StatusOK {
		t.Fatalf("admin 用 PATCH 写 config.secret 必须 200，得到 %d：%s", ok.Code, ok.Body.String())
	}
	if drop := patchAs(env.memberID, map[string]any{
		"url": "https://example.com/feed", "schedule": map[string]any{"expr": "*/5 * * * *"},
	}); drop.Code != http.StatusOK {
		t.Fatalf("非 admin 解除凭据引用（config 不再有 secretRef）必须放行，得到 %d：%s", drop.Code, drop.Body.String())
	}
	if ok := env.createPollSource("admin-src", cfg(target, true)); ok.Code != http.StatusCreated {
		t.Fatalf("admin 写 config.secret 必须 201，得到 %d：%s", ok.Code, ok.Body.String())
	}
}

// TestSecretResourceDeleteRequiresAdmin 与 PUT 同一道闸门（#620）：删凭据会拿走授权集合，属安全面操作。
func TestSecretResourceDeleteRequiresAdmin(t *testing.T) {
	env := newSecretResEnv(t)
	env.putSecret("gh-token", "tok-1")
	rr := env.requestAs(env.memberID, http.MethodDelete, env.secretPath("gh-token"), nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("非 admin 删凭据必须 403，得到 %d：%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), reasonCredentialDeleteRequiresAdmin) {
		t.Fatalf("403 的 reason 必须是 %q：%s", reasonCredentialDeleteRequiresAdmin, rr.Body.String())
	}
	if got := env.request(http.MethodGet, env.secretPath("gh-token"), nil); got.Code != http.StatusOK {
		t.Fatalf("被拒的删除不得落库：%d %s", got.Code, got.Body.String())
	}
}

// TestSecretResourceAllowedHostsChangeIsAudited 让「改安全判据」与「只轮换值」在审计上可区分（#620）。
func TestSecretResourceAllowedHostsChangeIsAudited(t *testing.T) {
	env := newSecretResEnv(t)
	env.putSecretWithHosts("gh-token", "tok-1", []string{"api.github.com"})
	env.putSecretWithHosts("gh-token", "tok-2", []string{"API.GitHub.com."})
	env.putSecret("gh-token", "tok-3")
	env.putSecretWithHosts("gh-token", "tok-4", []string{"api.github.com", "other.example.com"})

	var actions []string
	for _, row := range env.auditRows("gh-token") {
		actions = append(actions, row.Action)
	}
	want := []string{
		store.NamespaceSecretAllowedHostsChanged,
		store.NamespaceSecretRotated,
		store.NamespaceSecretRotated,
		store.NamespaceSecretRotated,
		store.NamespaceSecretCreated,
	}
	if strings.Join(actions, ",") != strings.Join(want, ",") {
		t.Fatalf("审计动作 = %v, want %v（同名集合不算变更）", actions, want)
	}
}
