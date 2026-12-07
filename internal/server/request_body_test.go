package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/sourcespec"
)

// TestRequestBodyReadHasSingleImplementation 钉住 #919 的单一实现：读原始 body 的两条
// 途径只允许出现在 request_body.go。issue 的验收命令是
// `rg 'io\.ReadAll\(io\.LimitReader\(r\.Body|http\.MaxBytesReader\(.*r\.Body' internal/server`
// 只命中 1 处；这里用同样的字面量在包内扫，免得测试依赖 rg。
func TestRequestBodyReadHasSingleImplementation(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读包目录: %v", err)
	}
	banned := []string{"io.ReadAll(io.LimitReader(r.Body", "http.MaxBytesReader("}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "request_body.go" {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("读 %s: %v", name, err)
		}
		for _, marker := range banned {
			if bytes.Contains(raw, []byte(marker)) {
				t.Errorf("%s 里出现了 `%s`：请求体读取与上限的唯一实现是 request_body.go 的 readBody（#919），"+
					"第二份实现就是下一个「太大」口径分叉点", name, marker)
			}
		}
	}
}

// statusField 取 Status 信封里的一个字符串字段（失败信息带原文）。
func statusField(t *testing.T, rr *httptest.ResponseRecorder, key string) string {
	t.Helper()
	doc := decode(t, rr)
	s, _ := doc[key].(string)
	return s
}

// TestWriteEndpointsUniformBodyContract 对三类 JSON 写入口（资源信封 / 动作体 / YAML 写）
// 断言同一组 (status, reason)：空体与 null 是 400，超限是 413，非 JSON Content-Type 是 415。
//
// webhook 入口的 body 是**原始字节**（签名就对着它算），所以它只有 413 与「不被 415 误伤」
// 这两条 —— 把 Content-Type 判据套到它身上会让所有第三方投递方当场全灭。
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
