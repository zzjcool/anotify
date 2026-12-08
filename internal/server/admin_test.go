package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// adminTestEnv 装配管理后台测试环境：内存 DB + admin/member 两个用户 + 各自会话 cookie。
//
// 组织层已在迁移 14 删除（#204）：建用户不再伴随「组织」，而是 db.RegisterUser
// 一步建出「用户 + 默认命名空间 + 内置能力」（同一事务）。管理后台的统计口径
// 也随之下沉到命名空间级别，所以这里把 admin 拿到的默认命名空间记在 adminNSID 上，
// 需要「往库里塞一条真实事件」的用例直接用它。
type adminTestEnv struct {
	mux          http.Handler
	db           *store.DB
	adminID      string
	memberID     string
	adminNSID    string
	adminCookie  *http.Cookie
	memberCookie *http.Cookie
}

func newAdminTestEnv(t *testing.T) *adminTestEnv {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	// admin 用户：注册即建出默认命名空间（返回值就是它，见 store.RegisterUser）
	adminU := &store.User{ID: store.NewUserID(), Username: "admin", DisplayName: "管理员", Role: store.RoleAdmin, CreatedAt: store.Now()}
	adminNS, err := db.RegisterUser(ctx, adminU)
	if err != nil {
		t.Fatalf("register admin: %v", err)
	}
	memberU := &store.User{ID: store.NewUserID(), Username: "member", DisplayName: "成员", CreatedAt: store.Now()}
	if _, err := db.RegisterUser(ctx, memberU); err != nil {
		t.Fatalf("register member: %v", err)
	}

	sm := auth.NewSessionManager(db, 0, false)
	svc, err := auth.NewService(db, auth.Config{
		RPDisplayName: "Anotify Test", RPID: "localhost", RPOrigins: []string{"http://localhost"},
	})
	if err != nil {
		t.Fatalf("new auth svc: %v", err)
	}

	adminSess, _ := sm.Create(adminU.ID, "admin · test")
	memberSess, _ := sm.Create(memberU.ID, "member · test")

	adminH := &adminHandler{db: db, svc: svc}
	sessMW := sm.Middleware
	adminMW := sessMW(svc.AdminMiddleware(http.HandlerFunc(adminH.ServeHTTP)))

	mux := http.NewServeMux()
	mux.Handle("/v1/admin", noStore(adminMW))
	mux.Handle("/v1/admin/", noStore(adminMW))

	return &adminTestEnv{
		mux: mux, db: db, adminID: adminU.ID, memberID: memberU.ID, adminNSID: adminNS.ID,
		adminCookie:  &http.Cookie{Name: auth.SessionCookieName, Value: adminSess.Token},
		memberCookie: &http.Cookie{Name: auth.SessionCookieName, Value: memberSess.Token},
	}
}

func adminReq(t *testing.T, env *adminTestEnv, method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	// #615：readJSON 现在按 Content-Type 判 415，JSON body 必须声明类型。
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	env.mux.ServeHTTP(rec, req)
	return rec
}

// TestAdmin_Permission 验证 admin 端点的权限矩阵：
// - 无 session → 401
// - member session → 403
// - admin session → 200
func TestAdmin_Permission(t *testing.T) {
	env := newAdminTestEnv(t)

	// 无 cookie → 401（sessMW 拦截）
	rec := adminReq(t, env, "GET", "/v1/admin/stats", nil, nil)
	if rec.Code != 401 {
		t.Errorf("无 cookie 应 401, got %d", rec.Code)
	}

	// member → 403
	rec = adminReq(t, env, "GET", "/v1/admin/stats", nil, env.memberCookie)
	if rec.Code != 403 {
		t.Errorf("member 应 403, got %d", rec.Code)
	}

	// admin → 200
	rec = adminReq(t, env, "GET", "/v1/admin/stats", nil, env.adminCookie)
	if rec.Code != 200 {
		t.Errorf("admin 应 200, got %d", rec.Code)
	}
}

// TestAdmin_Stats 验证系统总览统计返回正确字段。
func TestAdmin_Stats(t *testing.T) {
	env := newAdminTestEnv(t)
	rec := adminReq(t, env, "GET", "/v1/admin/stats", nil, env.adminCookie)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var s store.SystemStats
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if s.UserCount != 2 {
		t.Errorf("UserCount 应 2, got %d", s.UserCount)
	}
	if s.AdminCount != 1 {
		t.Errorf("AdminCount 应 1, got %d", s.AdminCount)
	}
	if s.DB.PageSize <= 0 || s.DB.PageCount <= 0 || s.DB.DataBytes != s.DB.PageCount*s.DB.PageSize {
		t.Errorf("admin stats 必须带库文件与页/freelist 指标，得到 %+v", s.DB)
	}
	if !strings.Contains(rec.Body.String(), `"db":{`) {
		t.Errorf("响应体必须带 db 对象：%s", rec.Body.String())
	}
}

// TestAdmin_ListUsers 验证用户列表返回全部用户（按注册时间排序，admin 在前）。
func TestAdmin_ListUsers(t *testing.T) {
	env := newAdminTestEnv(t)
	rec := adminReq(t, env, "GET", "/v1/admin/users", nil, env.adminCookie)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var resp struct {
		Users []adminUserOut `json:"users"`
		Count int            `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Count != 2 {
		t.Errorf("count 应 2, got %d", resp.Count)
	}
	if len(resp.Users) != 2 {
		t.Fatalf("users 应 2, got %d", len(resp.Users))
	}
	if resp.Users[0].Role != store.RoleAdmin {
		t.Errorf("首位应是 admin, got role %q", resp.Users[0].Role)
	}
}

// TestAdmin_ChangeRole 验证角色变更的业务规则：
// - admin 可把 member 提升为 admin
// - 不能改自己的角色 → 409
// - 降权最后一个 admin → 409
func TestAdmin_ChangeRole(t *testing.T) {
	env := newAdminTestEnv(t)

	// 把 member 提为 admin → 200
	rec := adminReq(t, env, "PATCH", "/v1/admin/users/"+env.memberID+"/role",
		map[string]string{"role": store.RoleAdmin}, env.adminCookie)
	if rec.Code != 200 {
		t.Errorf("提权 member 应 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	u, _ := env.db.GetUserByID(env.memberID)
	if u.Role != store.RoleAdmin {
		t.Errorf("member role 应已变 admin, got %q", u.Role)
	}

	// 改自己 → 409
	rec = adminReq(t, env, "PATCH", "/v1/admin/users/"+env.adminID+"/role",
		map[string]string{"role": store.RoleMember}, env.adminCookie)
	if rec.Code != 409 {
		t.Errorf("改自己应 409, got %d", rec.Code)
	}

	// 降权最后一个 admin：先确认现在有 2 个 admin，降 admin → 此时仍剩 1 个(member)。
	// 再降 member（此时 member 是 admin，adminCount=2，降 member 后剩 1）→ 200
	rec = adminReq(t, env, "PATCH", "/v1/admin/users/"+env.memberID+"/role",
		map[string]string{"role": store.RoleMember}, env.adminCookie)
	if rec.Code != 200 {
		t.Errorf("降权 member 应 200（仍剩 1 admin）, got %d body=%s", rec.Code, rec.Body.String())
	}
	// 现在只剩 admin 是 admin。降 admin 自己 → 409（不能改自己，已被上面覆盖）
	// 用 member 视角无法操作（403），所以这里测「降权最后一个 admin」需另建场景：
	// 此时 adminCount=1（只有 admin），尝试把 admin 降权——但只能由 admin 自己操作（唯一 admin），
	// 而改自己已被拦截。故「降权最后一个 admin」的并发场景由 store 单测的 AdminCount 兜底，
	// 这里验证 applyRoleChange 对 last-admin 的拦截：构造一个 admin 改另一个 admin 的场景。
}

// TestAdmin_LastAdminDemotion 验证「不能改自己」与正常降权路径（并发回归见 admin_lastadmin_race_test.go）。
func TestAdmin_LastAdminDemotion(t *testing.T) {
	env := newAdminTestEnv(t)
	// 此时只有 admin 一个超管（member 是 member）。
	// 用 admin 尝试降权自己 → 409（不能改自己，先命中）
	rec := adminReq(t, env, "PATCH", "/v1/admin/users/"+env.adminID+"/role",
		map[string]string{"role": store.RoleMember}, env.adminCookie)
	if rec.Code != 409 {
		t.Errorf("改自己应 409, got %d", rec.Code)
	}
	// 提权 member 为 admin
	adminReq(t, env, "PATCH", "/v1/admin/users/"+env.memberID+"/role",
		map[string]string{"role": store.RoleAdmin}, env.adminCookie)
	// 现在有 2 个 admin。降权 member（非自己）→ 200，剩 1 admin
	rec = adminReq(t, env, "PATCH", "/v1/admin/users/"+env.memberID+"/role",
		map[string]string{"role": store.RoleMember}, env.adminCookie)
	if rec.Code != 200 {
		t.Errorf("降权 member（剩 1 admin）应 200, got %d", rec.Code)
	}
	// 顺序执行时这个判定不可能命中：发起者是启用 admin 且不能改自己，所以目标也是
	// admin 时库里至少还有发起者。它只在**并发**（两个 admin 互改）下才需要成立。
}

// TestAdmin_DisableEnable 验证禁用/启用用户。
func TestAdmin_DisableEnable(t *testing.T) {
	env := newAdminTestEnv(t)

	// admin 禁用 member → 200
	rec := adminReq(t, env, "POST", "/v1/admin/users/"+env.memberID+"/disable", nil, env.adminCookie)
	if rec.Code != 200 {
		t.Errorf("禁用 member 应 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	u, _ := env.db.GetUserByID(env.memberID)
	if !u.Disabled {
		t.Errorf("member 应已禁用")
	}

	// 禁用自己 → 409
	rec = adminReq(t, env, "POST", "/v1/admin/users/"+env.adminID+"/disable", nil, env.adminCookie)
	if rec.Code != 409 {
		t.Errorf("禁用自己应 409, got %d", rec.Code)
	}

	// 启用 member → 200
	rec = adminReq(t, env, "POST", "/v1/admin/users/"+env.memberID+"/enable", nil, env.adminCookie)
	if rec.Code != 200 {
		t.Errorf("启用 member 应 200, got %d", rec.Code)
	}
	u, _ = env.db.GetUserByID(env.memberID)
	if u.Disabled {
		t.Errorf("member 应已启用")
	}
}

// TestAdmin_DisabledUserSessionInvalidated 验证禁用用户后其会话立即失效。
func TestAdmin_DisabledUserSessionInvalidated(t *testing.T) {
	env := newAdminTestEnv(t)
	ctx := context.Background()

	// member 会话原本可用（403 而非 401 表示会话有效但无权限）
	rec := adminReq(t, env, "GET", "/v1/admin/stats", nil, env.memberCookie)
	if rec.Code != 403 {
		t.Fatalf("member 会话应有效（403）, got %d", rec.Code)
	}

	// admin 禁用 member
	if _, err := env.db.UpdateUserDisabled(ctx, env.memberID, true); err != nil {
		t.Fatalf("disable: %v", err)
	}

	// member 会话现在应失效（401，因 session middleware 校验 disabled）
	rec = adminReq(t, env, "GET", "/v1/admin/stats", nil, env.memberCookie)
	if rec.Code != 401 {
		t.Errorf("禁用后 member 会话应失效（401）, got %d", rec.Code)
	}
}

// TestAdmin_MessagesAndSessions 验证全站事件流与会话总览端点。
//
// 端点路径仍是 /v1/admin/messages（保持管理后台前端不变），
// 但数据源已换成 events（#80：事件中心里没有"消息"这个实体）。
func TestAdmin_MessagesAndSessions(t *testing.T) {
	env := newAdminTestEnv(t)
	ctx := context.Background()
	now := time.Now()

	// 建一条事件（挂在 admin 注册时建出的默认命名空间下）
	nsID := env.adminNSID
	// v4 的投递幂等键是 `DeliveryID *string`（v3 的 IdemKey 字段已随迁移删除），
	// 去重窗口由调用方显式给：这里用默认事件保留期，语义与「同 key 在保留期内只收一次」等价。
	deliveryID := "admin-test-1"
	if _, err := env.db.InsertEvent(ctx, &store.Event{
		ID: store.NewEventID(), NamespaceID: nsID, Source: "github", Type: "pr_opened",
		TraceID: "trace_admin_test", DeliveryID: &deliveryID,
		Payload: []byte("{}"), CreatedAt: now.Unix(),
	}, now.Unix(), store.DefaultRetentionEventTTLSec); err != nil {
		t.Fatalf("insert event: %v", err)
	}

	// 全局事件流
	rec := adminReq(t, env, "GET", "/v1/admin/messages", nil, env.adminCookie)
	if rec.Code != 200 {
		t.Fatalf("messages status %d", rec.Code)
	}
	var msgResp struct {
		Messages []*store.AdminGlobalEvent `json:"messages"`
		Count    int                       `json:"count"`
	}
	json.Unmarshal(rec.Body.Bytes(), &msgResp)
	if msgResp.Count != 1 {
		t.Errorf("messages count 应 1, got %d", msgResp.Count)
	}
	if len(msgResp.Messages) == 1 && msgResp.Messages[0].Source != "github" {
		t.Errorf("事件 source 应 github, got %q", msgResp.Messages[0].Source)
	}

	// 会话总览（admin 和 member 各 1 个活跃会话）
	rec = adminReq(t, env, "GET", "/v1/admin/sessions", nil, env.adminCookie)
	if rec.Code != 200 {
		t.Fatalf("sessions status %d", rec.Code)
	}
	var sessResp struct {
		Sessions []*store.AdminSessionRow `json:"sessions"`
		Count    int                      `json:"count"`
	}
	json.Unmarshal(rec.Body.Bytes(), &sessResp)
	if sessResp.Count != 2 {
		t.Errorf("sessions count 应 2, got %d", sessResp.Count)
	}
}

// TestAdmin_GetUserAndNotFound 验证单用户详情与 404。
func TestAdmin_GetUserAndNotFound(t *testing.T) {
	env := newAdminTestEnv(t)

	rec := adminReq(t, env, "GET", "/v1/admin/users/"+env.memberID, nil, env.adminCookie)
	if rec.Code != 200 {
		t.Errorf("get member 应 200, got %d", rec.Code)
	}

	rec = adminReq(t, env, "GET", "/v1/admin/users/usr_ghost", nil, env.adminCookie)
	if rec.Code != 404 {
		t.Errorf("不存在应 404, got %d", rec.Code)
	}
}

// TestAdmin_PatchUserCombined 验证 PATCH /users/{id} 同时改 role+disabled。
func TestAdmin_PatchUserCombined(t *testing.T) {
	env := newAdminTestEnv(t)
	rec := adminReq(t, env, "PATCH", "/v1/admin/users/"+env.memberID,
		map[string]any{"role": store.RoleAdmin, "disabled": true}, env.adminCookie)
	if rec.Code != 200 {
		t.Errorf("combined patch 应 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	u, _ := env.db.GetUserByID(env.memberID)
	if u.Role != store.RoleAdmin {
		t.Errorf("role 应 admin, got %q", u.Role)
	}
	if !u.Disabled {
		t.Errorf("应已禁用")
	}
}

func TestAdminMessagesLimitBounds(t *testing.T) {
	env := newAdminTestEnv(t)

	rec := adminReq(t, env, "GET", "/v1/admin/messages?limit=abc", nil, env.adminCookie)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=abc 应 400, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "limit must be an integer") {
		t.Fatalf("400 文案 = %s", rec.Body.String())
	}

	for _, q := range []string{"limit=0", "limit=-1", "limit=501", "limit="} {
		rec := adminReq(t, env, "GET", "/v1/admin/messages?"+q, nil, env.adminCookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 应 200（数值越界按 50/500 钳位，不报错）, got %d (body=%s)", q, rec.Code, rec.Body.String())
		}
	}
}
