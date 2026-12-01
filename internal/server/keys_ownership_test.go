package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// 本文件锁的是 #608：**用户级写端点的归属**。
//
// 漏洞原状：`POST /v1/keys/{id}/revoke` 只检查「已登录」，不检查 id 是不是当前用户的
// ——任何登录用户拿到别人的 key id 就能让对方的 CI 集成静默 401；不存在的 id 也回
// `200 {"ok":true}`，调用方无法区分「成功」与「根本没有这个对象」。
//
// 两层判据：
//  1. 具体端点：别人的 id / 不存在的 id 一律 404，且库里与验证缓存都没被改动；
//  2. 路由表对账（userScopedIDEndpoints）：所有「路径里带对象 id 的用户级写端点」
//     过同一把尺子。新增这类端点必须往表里加一行 —— 漏测的形态正是 #608 这一种。

// userScopedIDEndpoints 是「路径里带对象 id 的用户级写端点」清单。
//
// path 里的 %s 是**用户 A 的对象 id**：用例用**用户 B 的会话**去打，必须 404；
// 再用**用户 A 自己的会话**打同一个 id，必须成功（正向对照，证明 404 不是「全都拒」）。
var userScopedIDEndpoints = []struct {
	name   string
	method string
	path   string
}{
	{"keys.revoke", http.MethodPost, "/v1/keys/%s/revoke"},
}

// newOtherUser 建第二个用户并给它一个会话 cookie（与 env.userID 无关）。
func newOtherUser(t *testing.T, env *wiringEnv, username string) (string, *http.Cookie) {
	t.Helper()
	uid := store.NewUserID()
	if _, err := env.db.RegisterUser(context.Background(), &store.User{
		ID: uid, Username: username, DisplayName: "Other", CreatedAt: store.Now(),
	}); err != nil {
		t.Fatalf("register user %s: %v", username, err)
	}
	sess, err := env.svc.Sessions().Create(uid, "test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return uid, &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}
}

// doAs 用指定 cookie 打 env.mux。
func doAs(t *testing.T, env *wiringEnv, cookie *http.Cookie, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.AddCookie(cookie)
	rr := httptest.NewRecorder()
	env.mux.ServeHTTP(rr, req)
	return rr
}

// keyEnabled 读库确认 key 的 enabled 位（不信任 handler 的响应体）。
func keyEnabled(t *testing.T, env *wiringEnv, prefix string) bool {
	t.Helper()
	rec, err := env.db.GetAPIKeyByPrefix(prefix)
	if err != nil {
		t.Fatalf("get key by prefix: %v", err)
	}
	return rec.Enabled
}

// TestKeysRevoke_OtherUsersKey_Returns404AndKeepsKeyEnabled 是 #608 的主用例：
// B 吊销 A 的 key → 404；A 的 key 仍 enabled，且**仍能通过 Bearer 校验**
// （含缓存命中路径：越权吊销不得把别人的热条目冲掉）。
func TestKeysRevoke_OtherUsersKey_Returns404AndKeepsKeyEnabled(t *testing.T) {
	env := newWiringEnv(t)
	km := env.svc.Keys()

	plaintext, rec, err := km.CreateKey(env.userID, "a-key", []string{auth.ScopeNotifySend})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	// 打热缓存，记下基线：越权吊销之后这次命中必须照旧命中。
	if _, _, err := km.ValidateKey(plaintext); err != nil {
		t.Fatalf("首次校验应成功: %v", err)
	}
	_, hitsBefore, missesBefore := km.CacheStats()

	_, otherCookie := newOtherUser(t, env, "user-b")
	rr := doAs(t, env, otherCookie, http.MethodPost, "/v1/keys/"+rec.ID+"/revoke")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("别人吊销 key 应 404，实际 %d body=%s", rr.Code, rr.Body.String())
	}
	if !keyEnabled(t, env, rec.Prefix) {
		t.Fatalf("越权吊销后 key 必须仍然 enabled")
	}

	// 缓存没被误失效：这次校验走命中路径（0 次 DB 往返），且必须通过。
	if _, _, err := km.ValidateKey(plaintext); err != nil {
		t.Fatalf("越权吊销不得影响 key 的可用性: %v", err)
	}
	_, hitsAfter, missesAfter := km.CacheStats()
	if hitsAfter != hitsBefore+1 || missesAfter != missesBefore {
		t.Fatalf("越权吊销不得让别人的 key 掉出缓存: hits %d→%d misses %d→%d",
			hitsBefore, hitsAfter, missesBefore, missesAfter)
	}
}

// TestKeysRevoke_UnknownID_Returns404 锁住「不存在的 id 也是 404」：
// 200 会让调用方无法区分「已经吊销」与「根本没有这个对象」，也把本端点当成 id 探测器。
func TestKeysRevoke_UnknownID_Returns404(t *testing.T) {
	env := newWiringEnv(t)
	rr := env.do(t, http.MethodPost, "/v1/keys/"+store.NewEventID()+"/revoke")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("不存在的 key id 应 404，实际 %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestUserScopedIDEndpoints_ForeignIDIs404 是路由表对账：每一个「路径里带对象 id 的
// 用户级写端点」都必须把**别人的 id** 拒成 404，且不动对方的数据；而**自己的 id**
// 必须成功。新增同类端点时往 userScopedIDEndpoints 加一行即可继承这两条判据。
func TestUserScopedIDEndpoints_ForeignIDIs404(t *testing.T) {
	for _, ep := range userScopedIDEndpoints {
		t.Run(ep.name, func(t *testing.T) {
			env := newWiringEnv(t)
			_, rec, err := env.svc.Keys().CreateKey(env.userID, "owned", []string{auth.ScopeNotifySend})
			if err != nil {
				t.Fatalf("create key: %v", err)
			}
			path := fmt.Sprintf(ep.path, rec.ID)

			// 1) 别人的会话 + 我的 id → 404，我的对象不受影响。
			_, otherCookie := newOtherUser(t, env, "intruder")
			rr := doAs(t, env, otherCookie, ep.method, path)
			if rr.Code != http.StatusNotFound {
				t.Fatalf("越权写应 404，实际 %d body=%s", rr.Code, rr.Body.String())
			}
			if !keyEnabled(t, env, rec.Prefix) {
				t.Fatalf("越权写后对象必须保持原样（仍 enabled）")
			}

			// 2) 不存在的 id → 同样 404。
			rr = doAs(t, env, env.cookie, ep.method, fmt.Sprintf(ep.path, store.NewEventID()))
			if rr.Code != http.StatusNotFound {
				t.Fatalf("不存在的 id 应 404，实际 %d body=%s", rr.Code, rr.Body.String())
			}

			// 3) 自己的会话 + 自己的 id → 成功（正向对照）。
			rr = doAs(t, env, env.cookie, ep.method, path)
			if rr.Code == http.StatusNotFound || rr.Code == http.StatusInternalServerError {
				t.Fatalf("属主写自己的对象不应失败，实际 %d body=%s", rr.Code, rr.Body.String())
			}
			if keyEnabled(t, env, rec.Prefix) {
				t.Fatalf("属主写自己的对象后必须生效（enabled=false）")
			}
		})
	}
}
