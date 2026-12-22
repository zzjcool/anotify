package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/logging"
	"github.com/zzjcool/anotify/internal/store"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logResponseWriteFailed(w, err)
	}
}

func writeRawBody(w http.ResponseWriter, body []byte) {
	if _, err := w.Write(body); err != nil {
		logResponseWriteFailed(w, err)
	}
}

func logResponseWriteFailed(w http.ResponseWriter, err error) {
	slog.Warn("response write failed",
		"event", "server.response_write_failed",
		"request_id", w.Header().Get(requestIDHeader),
		"error", err.Error())
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

const internalErrMsg = "服务内部错误，请带上 requestId 联系管理员" // #624：库层原文只进日志
const requestIDHeader = logging.RequestIDHeader

func logInternal(w http.ResponseWriter, err error) {
	slog.Error("internal error",
		"event", "server.internal_error",
		"request_id", w.Header().Get(requestIDHeader),
		"error", err.Error())
}

func writeInternal(w http.ResponseWriter, err error) {
	logInternal(w, err)
	writeErr(w, http.StatusInternalServerError, internalErrMsg)
}

var errUnsupportedMediaType = errors.New("unsupported media type: request body must be application/json")

// readJSON 校验非空请求体的 Content-Type 为 application/json（#615），是 JSON 解码唯一入口。
func readJSON(r *http.Request, v any) error {
	raw, err := readJSONBody(r, jsonBodyLimit)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return io.EOF
	}
	return json.NewDecoder(bytes.NewReader(raw)).Decode(v)
}

// writeReadJSONErr 把 readJSON 的错误翻译成响应：非 JSON → 415、超限 → 413，其余 → 400。
//
// 调用纪律：凡是用 readJSON 的 handler 都必须走它（而不是自己 writeErr(w, 400, ...)），
// 否则「Content-Type 不对」会被报成「请求体解析失败」，客户端永远查不出原因。
// 参数 msg 保留各端点原来的 400 文案（有的端点用「缺少 role」而不是「解析失败」）。
func writeReadJSONErr(w http.ResponseWriter, err error, msg string) {
	if errors.Is(err, errUnsupportedMediaType) {
		writeErr(w, http.StatusUnsupportedMediaType, "请求体必须是 application/json")
		return
	}
	if errors.Is(err, errBodyTooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, errBodyTooLarge.Error())
		return
	}
	writeErr(w, http.StatusBadRequest, msg)
}

// readOptionalJSON 读「可选 body」的两种端点（Content-Type 只在**真的有 body 时**校验）。
//
// 空 body 对调用方是合法输入（discoverable 登录 / 删除密码时前端可以不传 body），
// 所以 EOF 必须放行；但「有 body 且不是 JSON」不能静默吞掉 —— 旧写法 `_ = readJSON`
// 会让带 body 的跨站表单看起来「成功但字段全空」，比报错更难查。
func readOptionalJSON(r *http.Request, v any) error {
	err := readJSON(r, v)
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// ---------- Keys ----------

type keysHandler struct {
	keys *auth.KeyManager
	db   *store.DB
}

type keyCreateReq struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

func (h *keysHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/keys"), "/")
	// /v1/keys/{id}/revoke
	if rest != "" && strings.HasSuffix(rest, "/revoke") {
		id := strings.TrimSuffix(rest, "/revoke")
		id = strings.Trim(id, "/")
		if r.Method == http.MethodPost {
			h.revoke(w, r, id)
			return
		}
		writeErr(w, 405, "method not allowed")
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.list(w, r)
	case http.MethodPost:
		h.create(w, r)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// keyPublic 是 API Key 的安全公开视图：绝不含 key_hash（密钥材料不外泄），字段 camelCase。
type keyPublic struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Prefix     string   `json:"prefix"`
	Scopes     []string `json:"scopes"`
	Enabled    bool     `json:"enabled"`
	CreatedAt  int64    `json:"createdAt"`
	LastUsedAt *int64   `json:"lastUsedAt,omitempty"`
}

func toKeyPublic(k *store.APIKey) keyPublic {
	var last *int64
	if k.LastUsedAt.Valid {
		last = &k.LastUsedAt.Int64
	}
	return keyPublic{
		ID: k.ID, Name: k.Name, Prefix: k.Prefix, Scopes: k.Scopes,
		Enabled: k.Enabled, CreatedAt: k.CreatedAt, LastUsedAt: last,
	}
}

func (h *keysHandler) list(w http.ResponseWriter, r *http.Request) {
	uid := requestUserID(r.Context())
	if uid == "" {
		writeErr(w, 401, "未登录")
		return
	}
	if msg := plainUnknownQuery(r, "limit", "continue"); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	limit, msg := pageLimitPlain(r, pageLimitClamp)
	if msg != "" {
		writeErr(w, 400, msg)
		return
	}
	binding := "keys|" + uid
	afterAt, afterID, err := pageAfterTimeID(r, binding)
	if err != nil {
		writeErr(w, 400, pageCursorMessage(err))
		return
	}
	recs, err := h.db.ListAPIKeysByUserPage(r.Context(), uid, afterAt, afterID, limit+1)
	if err != nil {
		writeInternal(w, err)
		return
	}
	recs, cont := pageCut(recs, limit, binding, func(k *store.APIKey) []string {
		return []string{pageKeyInt64(k.CreatedAt), k.ID}
	})
	out := make([]keyPublic, 0, len(recs))
	for _, k := range recs {
		out = append(out, toKeyPublic(k))
	}
	// count 是**本页**条数；`continue` 非空表示还有下一页（末页回 ""）。
	writeJSON(w, 200, map[string]any{"keys": out, "count": len(out), "continue": cont})
}

func (h *keysHandler) create(w http.ResponseWriter, r *http.Request) {
	uid := requestUserID(r.Context())
	if p := principalFromContext(r.Context()); p != nil && p.Kind == PrincipalLocal {
		var uerr error
		uid, uerr = ensureLocalPrincipalUser(r.Context(), h.db, p)
		if uerr != nil {
			writeInternal(w, uerr)
			return
		}
	}
	var req keyCreateReq
	if err := readJSON(r, &req); err != nil {
		writeReadJSONErr(w, err, "请求体解析失败")
		return
	}
	if len(req.Scopes) == 0 {
		writeErr(w, 400, "至少选择一个 scope")
		return
	}
	plaintext, rec, err := h.keys.CreateKey(uid, req.Name, req.Scopes)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// 明文仅此一次返回；record 用安全公开视图（不含哈希）
	writeJSON(w, 200, map[string]any{"ok": true, "key": plaintext, "record": toKeyPublic(rec)})
	slog.Info("key created",
		"event", "key.created",
		"user_id", uid,
		"key_id", rec.ID,
		"scopes", req.Scopes,
	)
}

func (h *keysHandler) revoke(w http.ResponseWriter, r *http.Request, id string) {
	uid := requestUserID(r.Context())
	ok, err := h.keys.RevokeKey(uid, id)
	if err != nil {
		writeInternal(w, err)
		return
	}
	if !ok {
		writeErr(w, 404, "Key 不存在")
		return
	}
	slog.Info("key revoked",
		"event", "key.revoked",
		"user_id", uid,
		"key_id", id,
	)
	writeJSON(w, 200, map[string]any{"ok": true})
}
