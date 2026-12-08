package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

func TestRequestBodyReadHasSingleImplementation(t *testing.T) {
	root := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(root, ".anotify", "modules.json"))
	if err != nil {
		t.Fatalf("读 .anotify/modules.json: %v", err)
	}
	var cfg struct {
		Modules []struct {
			Area  string   `json:"area"`
			Paths []string `json:"paths"`
		} `json:"modules"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("解 .anotify/modules.json: %v", err)
	}
	var dirs []string
	for _, m := range cfg.Modules {
		if m.Area != "server" {
			continue
		}
		for _, p := range m.Paths {
			if strings.HasSuffix(p, "/**") {
				dirs = append(dirs, strings.TrimSuffix(p, "/**"))
			}
		}
	}
	if len(dirs) == 0 {
		t.Fatalf(".anotify/modules.json 的 server area 没有 /** 形式的 paths")
	}

	allowed := map[string]bool{"internal/server/request_body.go": true}
	banned := []string{
		"io.ReadAll(io.LimitReader(r.Body",
		"http.MaxBytesReader(",
		"json.NewDecoder(r.Body)",
	}
	scanned := 0
	for _, dir := range dirs {
		full := filepath.Join(root, dir)
		if _, statErr := os.Stat(full); statErr != nil {
			t.Fatalf("server area 的 path 不存在：%s", dir)
		}
		walkErr := filepath.WalkDir(full, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			slash := filepath.ToSlash(rel)
			if allowed[slash] {
				return nil
			}
			body, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			scanned++
			for _, marker := range banned {
				if bytes.Contains(body, []byte(marker)) {
					t.Errorf("%s 里出现了 `%s`：请求体读取与上限的唯一实现是 internal/server/request_body.go 的 readBody / readJSONBody（#919），"+
						"第二份实现就是下一个「太大」口径分叉点", slash, marker)
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("扫 %s: %v", dir, walkErr)
		}
	}
	if scanned < 40 {
		t.Fatalf("只扫到 %d 个非测试 Go 文件 —— 扫描面坏了（modules.json 的 server paths 或是 WalkDir）", scanned)
	}
}

func statusField(t *testing.T, rr *httptest.ResponseRecorder, key string) string {
	t.Helper()
	doc := decode(t, rr)
	s, _ := doc[key].(string)
	return s
}

func TestWriteEndpointsUniformBodyContract(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "uniform-cap", "#!/bin/sh\necho hi\n")
	jsonEndpoints := []struct {
		name         string
		path         string
		limit        int64
		bodyRequired bool
	}{
		{"资源写请求", env.capPath(env.nsA, "", ""), writeBodyLimit, true},
		{"动作体", env.capPath(env.nsA, "uniform-cap", "deploy"), jsonBodyLimit, false},
		{"YAML 写", env.capPath(env.nsA, "", "yaml"), writeBodyLimit, true},
	}

	post := func(path, body, contentType string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.AddCookie(env.cookie)
		req.Header.Set("Content-Type", contentType)
		rr := httptest.NewRecorder()
		env.mux.ServeHTTP(rr, req)
		return rr
	}

	for _, ep := range jsonEndpoints {
		t.Run(ep.name+"·空体与 null", func(t *testing.T) {
			for _, body := range []string{"", "null"} {
				rr := post(ep.path, body, "application/json")
				if !ep.bodyRequired {
					if rr.Code != http.StatusOK {
						t.Fatalf("body=%q 是合法输入（可选体），得到 %d：%s", body, rr.Code, rr.Body.String())
					}
					continue
				}
				if rr.Code != http.StatusBadRequest {
					t.Fatalf("body=%q 期望 400（必填体），得到 %d：%s", body, rr.Code, rr.Body.String())
				}
				if got := statusField(t, rr, "reason"); got != reasonBadRequest {
					t.Fatalf("body=%q reason = %q，want %q", body, got, reasonBadRequest)
				}
			}
		})
		t.Run(ep.name+"·超限", func(t *testing.T) {
			body := `{"pad":"` + strings.Repeat("a", int(ep.limit)) + `"}`
			rr := post(ep.path, body, "application/json")
			if rr.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("超 %d 字节期望 413，得到 %d：%s", ep.limit, rr.Code, rr.Body.String())
			}
			if got := statusField(t, rr, "reason"); got != reasonBadRequest {
				t.Fatalf("超限 reason = %q，want %q（三条路径同一口径）", got, reasonBadRequest)
			}
			if msg := statusField(t, rr, "message"); !strings.Contains(msg, "too large") {
				t.Fatalf("超限 message = %q，应说明请求体超限", msg)
			}
		})
		t.Run(ep.name+"·非 JSON Content-Type", func(t *testing.T) {
			rr := post(ep.path, `{"version":3}`, "text/plain")
			if rr.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("text/plain 期望 415，得到 %d：%s", rr.Code, rr.Body.String())
			}
		})
	}

	t.Run("资源写·415 之后没有副作用", func(t *testing.T) {
		const name = "no-side-effect-415"
		body := `{"kind":"Capability","metadata":{"name":"` + name + `"},"spec":{"run":{"shell":"/bin/sh"}}}`
		if rr := post(env.capPath(env.nsA, "", ""), body, "text/plain"); rr.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("text/plain 期望 415，得到 %d：%s", rr.Code, rr.Body.String())
		}
		read := httptest.NewRequest(http.MethodGet, env.capPath(env.nsA, name, ""), nil)
		read.AddCookie(env.cookie)
		rr := httptest.NewRecorder()
		env.mux.ServeHTTP(rr, read)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("415 的写请求不得建出能力：GET 得到 %d（%s）", rr.Code, rr.Body.String())
		}
	})

	t.Run("webhook·超限仍 413 且不被 415 误伤", func(t *testing.T) {
		hookEnv := newSourceResEnv(t)
		const token = "src_uniform_TOKEN"
		hookEnv.createSource(map[string]any{
			"kind":   "webhook",
			"config": map[string]any{"token": token},
		}, map[string]any{"name": "uniform-hook"})

		tooBig := make([]byte, sourcespec.DefaultWebhookMaxBodyBytes+1)
		if rr := hookPost(t, hookEnv, token, tooBig, ""); rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("超 %d 字节期望 413，得到 %d：%s", sourcespec.DefaultWebhookMaxBodyBytes, rr.Code, rr.Body.String())
		}
		req := httptest.NewRequest(http.MethodPost, srcHookPathPrefix+token, bytes.NewReader([]byte(`{"id":"uniform-ok","payload":{}}`)))
		req.Header.Set("Content-Type", "text/plain")
		rr := httptest.NewRecorder()
		hookEnv.mux.ServeHTTP(rr, req)
		if rr.Code == http.StatusUnsupportedMediaType {
			t.Fatalf("webhook 的 body 是原始字节，不能按 Content-Type 判 415：%s", rr.Body.String())
		}
	})
}

func TestWriteEndpointTransportContractAcrossDomains(t *testing.T) {
	app := newProductionAppForTest(t)
	ctx := context.Background()
	user := &store.User{
		ID:        store.NewUserID(),
		Username:  "body-contract",
		Role:      store.RoleAdmin,
		CreatedAt: store.Now(),
	}
	ns, err := app.DB.RegisterUser(ctx, user)
	if err != nil {
		t.Fatalf("register user: %v", err)
	}
	sess, err := app.AuthSvc.Sessions().Create(user.ID, "body contract")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}

	cases := []struct {
		name          string
		method        string
		path          string
		limit         int64
		bodyRequired  bool
		mediaTypeGate bool
		authorization string
	}{
		{"node 配置", http.MethodPut, "/v1/nodes/body-contract/config", writeBodyLimit, true, true, ""},
		{"node 升级", http.MethodPost, "/v1/nodes/body-contract/upgrade", jsonBodyLimit, false, true, ""},
		{"secret 写", http.MethodPut, "/v1/namespaces/" + ns.Slug + "/secrets/body-contract", jsonBodyLimit, true, true, ""},
		{"playbook 动作", http.MethodPost, "/v1/namespaces/" + ns.Slug + "/playbooks/body-contract/install", writeBodyLimit, false, true, ""},
		{"playbook 恢复", http.MethodPost, "/v1/namespaces/" + ns.Slug + "/playbooks/body-contract/releases/r1/restore", jsonBodyLimit, false, true, ""},
		{"task 取消", http.MethodPost, "/v1/namespaces/" + ns.Slug + "/tasks/tsk_body_contract/cancel", taskActionBodyLimit, false, true, ""},
		{"决策体", http.MethodPost, protocol.DecisionPath("tsk_body_contract"), protocol.DecisionMaxBody, false, false, "Bearer body-contract"},
	}

	for _, tc := range cases {
		tc := tc
		do := func(t *testing.T, body, contentType string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(body))
			req.AddCookie(cookie)
			if contentType != "" {
				req.Header.Set("Content-Type", contentType)
			}
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			rr := httptest.NewRecorder()
			app.Handler.ServeHTTP(rr, req)
			return rr
		}

		t.Run(tc.name+"·超限 413", func(t *testing.T) {
			rr := do(t, strings.Repeat("x", int(tc.limit)+1), "application/json")
			if rr.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("超 %d 字节期望 413，得到 %d：%s", tc.limit, rr.Code, rr.Body.String())
			}
			if got := statusField(t, rr, "reason"); got != reasonBadRequest {
				t.Fatalf("超限 reason = %q，want %q", got, reasonBadRequest)
			}
		})

		t.Run(tc.name+"·空体", func(t *testing.T) {
			rr := do(t, "", "application/json")
			if !tc.bodyRequired {
				if rr.Code == http.StatusRequestEntityTooLarge || rr.Code == http.StatusUnsupportedMediaType {
					t.Fatalf("空 body 是合法输入（可选体），得到传输层 %d：%s", rr.Code, rr.Body.String())
				}
				return
			}
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("空 body 期望 400（必填体），得到 %d：%s", rr.Code, rr.Body.String())
			}
			if got := statusField(t, rr, "reason"); got != reasonBadRequest {
				t.Fatalf("空体 reason = %q，want %q", got, reasonBadRequest)
			}
		})

		if tc.mediaTypeGate {
			t.Run(tc.name+"·非 JSON 415", func(t *testing.T) {
				rr := do(t, `{"version":3}`, "text/plain")
				if rr.Code != http.StatusUnsupportedMediaType {
					t.Fatalf("text/plain 期望 415，得到 %d：%s", rr.Code, rr.Body.String())
				}
				if got := statusField(t, rr, "reason"); got != reasonBadRequest {
					t.Fatalf("415 reason = %q，want %q", got, reasonBadRequest)
				}
			})
			continue
		}

		t.Run(tc.name+"·原始体不被 415 拦", func(t *testing.T) {
			rr := do(t, `{}`, "text/plain")
			if rr.Code == http.StatusUnsupportedMediaType {
				t.Fatalf("原始体入口不能按 Content-Type 判 415：%s", rr.Body.String())
			}
		})
	}
}

func TestChunkedEmptyBodySkipsMediaType(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "chunked-cap", "#!/bin/sh\necho hi\n")
	srv := httptest.NewServer(env.mux)
	t.Cleanup(srv.Close)

	send := func(t *testing.T, body io.Reader, contentType string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+env.capPath(env.slugA, "chunked-cap", "deploy"), io.NopCloser(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.AddCookie(env.cookie)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if got := send(t, bytes.NewReader(nil), ""); got != http.StatusOK {
		t.Fatalf("chunked 空 body（无 Content-Type）期望 200（空 body 豁免 415），得到 %d", got)
	}
	if got := send(t, strings.NewReader("{}"), ""); got != http.StatusUnsupportedMediaType {
		t.Fatalf("chunked 非空 body 且无 Content-Type 期望 415，得到 %d", got)
	}
	if got := send(t, strings.NewReader("{}"), "text/plain"); got != http.StatusUnsupportedMediaType {
		t.Fatalf("chunked 非空 body + text/plain 期望 415，得到 %d", got)
	}
}
