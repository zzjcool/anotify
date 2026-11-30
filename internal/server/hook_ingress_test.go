package server

// hook_ingress_test.go 覆盖 #622 的两个入口加固（都在「限流之后、验签之前」那一小段）：
//
//  1. 顺序：token 先定源（404），**再**读 body。反过来的实现会让一个不存在的 token
//     换来最多 4 MiB 的缓冲分配 —— 这条路由是唯一免登录的写入口。
//  2. 上限：读 body 用的是**该源**的 `config.maxBodyBytes`（缺省 4 MiB，只能调小）。
//
// 判别性：第 1 条用会计数的 body 断言「真实被读走的字节数」，不是只看状态码 ——
// 只要实现仍先读 body，状态码仍是 404，只有计数会红。

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/sourcespec"
)

// hookCountingBody 记录真实被读走的字节数（读放大探针）。
type hookCountingBody struct {
	r io.Reader
	n int
}

func (b *hookCountingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += n
	return n, err
}

func (b *hookCountingBody) Close() error { return nil }

// TestHookUnknownTokenDoesNotReadBody 是 #622 的验收用例 1：不存在的 token → 404 且
// **一个字节都不读**（审计实测：改造前 5 MiB 投递会先读掉 4 MiB 才回 413）。
func TestHookUnknownTokenDoesNotReadBody(t *testing.T) {
	env := newSourceResEnv(t)
	body := &hookCountingBody{r: bytes.NewReader(make([]byte, sourcespec.DefaultWebhookMaxBodyBytes))}

	req := httptest.NewRequest(http.MethodPost, "/v1/hooks/src_absent_TOKEN", nil)
	req.Body = body
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("不存在的 token 期望 404，得到 %d：%s", rr.Code, rr.Body.String())
	}
	if body.n != 0 {
		t.Fatalf("不存在的 token 不该读 body，实际读了 %d 字节（顺序仍是 body → token）", body.n)
	}
}

// hookJSONBody 造一个**恰好** size 字节的合法投递体（多一个字节就该 413）。
func hookJSONBody(t *testing.T, size int, id string) []byte {
	t.Helper()
	prefix := `{"id":"` + id + `","payload":{"pad":"`
	suffix := `"}}`
	pad := size - len(prefix) - len(suffix)
	if pad < 0 {
		t.Fatalf("size %d 装不下最小投递体", size)
	}
	return []byte(prefix + strings.Repeat("a", pad) + suffix)
}

// TestHookBodyLimitIsPerSource 是 #622 的验收用例 2：上限按源配置（64 KiB 的源，65 KiB
// 投递 → 413），不是全局 4 MiB；恰好等于上限仍然 200（客户端按配置发满没有回归）。
func TestHookBodyLimitIsPerSource(t *testing.T) {
	env := newSourceResEnv(t)
	const (
		name  = "limited-hook"
		token = "src_limit_TOKEN"
		limit = 64 << 10
	)
	doc := env.createSource(map[string]any{
		"kind":   "webhook",
		"config": map[string]any{"token": token, "maxBodyBytes": limit},
	}, map[string]any{"name": name})

	// 写进去的配置必须能读回来（归一化不吞字段）。
	cfg := sourceResObj(t, sourceResObj(t, doc["spec"])["config"])
	if got, ok := cfg["maxBodyBytes"].(float64); !ok || int(got) != limit {
		t.Fatalf("config.maxBodyBytes 往返不一致：%v", cfg["maxBodyBytes"])
	}

	ok := hookJSONBody(t, limit, "limit-ok")
	if rr := hookPost(t, env, token, ok, ""); rr.Code != http.StatusOK {
		t.Fatalf("恰好 %d 字节期望 200，得到 %d：%s", limit, rr.Code, rr.Body.String())
	}

	tooBig := hookJSONBody(t, limit+1, "limit-too-big")
	before := hookSnapshot(t, env)
	if rr := hookPost(t, env, token, tooBig, ""); rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("%d 字节超过源上限 %d 期望 413，得到 %d：%s", limit+1, limit, rr.Code, rr.Body.String())
	}
	hookAssertNoRows(t, before, hookSnapshot(t, env), "超源上限的投递")

	// 上限仍是**每源**的：另一个源（未配置）在同一测试里照旧接受 64 KiB+1。
	otherToken := "src_limit_default_TOKEN"
	hookCreateSecretSource(t, env, "default-limit-hook", otherToken, "")
	if rr := hookPost(t, env, otherToken, tooBig, ""); rr.Code != http.StatusOK {
		t.Fatalf("未配置 maxBodyBytes 的源应按缺省 4 MiB 接受，得到 %d：%s", rr.Code, rr.Body.String())
	}
}

// TestGitHubSchemeDefaultsDeliveryIDToHeader 是 #622 的验收用例 3：`signature.scheme:
// github-sha256` 且未配 `envelope.deliveryId` 时，同一个 `X-GitHub-Delivery` 重投 →
// 第二次 duplicate:true 且不新建任务（审计实测：改造前 duplicate 均为 false）。
func TestGitHubSchemeDefaultsDeliveryIDToHeader(t *testing.T) {
	env := newSourceResEnv(t)
	const (
		name   = "gh-dedup-hook"
		token  = "src_gh_dedup_TOKEN"
		secret = "gh-dedup-secret"
	)
	env.createSource(map[string]any{
		"kind": "webhook",
		"config": map[string]any{
			"token":     token,
			"secret":    secret,
			"signature": map[string]any{"scheme": "github-sha256"},
		},
		"targets": []any{map[string]any{"capability": "notify"}},
	}, map[string]any{"name": name})

	raw := []byte(`{"action":"opened"}`)
	deliver := func(delivery string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/hooks/"+token, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Hub-Signature-256", hookSign(secret, raw))
		req.Header.Set("X-GitHub-Delivery", delivery)
		rr := httptest.NewRecorder()
		env.mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GitHub 投递期望 200，得到 %d：%s", rr.Code, rr.Body.String())
		}
		return env.doc(rr)
	}

	first := deliver("gh-622-1")
	if first["duplicate"] != false {
		t.Fatalf("第一次投递不该是 duplicate：%v", first)
	}
	before := hookSnapshot(t, env)
	second := deliver("gh-622-1")
	if second["duplicate"] != true {
		t.Fatalf("同一 X-GitHub-Delivery 重投必须 duplicate:true：%v", second)
	}
	if second["eventId"] != first["eventId"] {
		t.Fatalf("重投应回原事件（eventId %v → %v）", first["eventId"], second["eventId"])
	}
	hookAssertNoRows(t, before, hookSnapshot(t, env), "同一 X-GitHub-Delivery 的重投")

	// 换一个 delivery id 才是一条新事件（去重键不是「源名」）。
	if third := deliver("gh-622-2"); third["duplicate"] != false {
		t.Fatalf("不同的 X-GitHub-Delivery 应建新事件：%v", third)
	}
}
