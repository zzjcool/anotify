package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// 列表分页的 HTTP 口径（#377）。
//
// 八个列表端点（sources / capabilities / playbooks / nodes / keys / admin users /
// auth sessions / auth passkeys）共用同一套语义，与 `console/events`、
// `tasks/{id}/emissions` 逐字一致：
//
//   - `limit`：缺省 50；非整数 → 400（`limit must be an integer`）；越界由端点的
//     pageLimitMode 定：clamp 钳到上限（#236），fold 照 store 的 `>cap→缺省`（tasks 列表）；
//   - `continue`：不透明游标，绑定查询作用域（namespace / 用户 / 列表身份）。坏令牌、
//     跨作用域的令牌 → 400；**不**做「尽力解释」——静默回退成第一页会让翻页莫名跳回最新；
//   - 末页不带 `continue`（资源信封的 `metadata.continue` 省略；非信封列表回 `""`）。
//
// 游标是 **keyset**：令牌里存上一页最后一行的排序键 + 破平局的 id，翻页只做 `<`/`>`
// 比较，不用 OFFSET——跨页插入/删除不会让同一行出现两次或被跳过。
const (
	pageDefaultLimit = 50
	pageLimitCap     = 500
)

// pageLimitMode 是 `?limit=` 越界时各端点的既有语义（契约差异，不要合并成一档）。
type pageLimitMode int

const (
	pageLimitClamp    pageLimitMode = iota // `<=0` → 缺省；`> 上限` → 钳到上限（列表端点，含 capability audit 的 50/200）
	pageLimitFold                          // `<=0` 或 `> 上限` → 缺省（tasks 列表；同 store.ListTasks）
	pageLimitStrict                        // `< 1` 或 `> 上限` → 400（source / secret audit）
	pageLimitPositive                      // 显式 `<=0` → 400；`cap<=0` 时上限由 store 钳（orphans）
)

// pageLimit 解析 `?limit=`（错误是 Status 信封）。
func pageLimit(r *http.Request, mode pageLimitMode) (int, error) {
	n, msg := pageLimitValue(r.URL.Query().Get("limit"), pageDefaultLimit, pageLimitCap, mode)
	if msg != "" {
		return 0, errStatus(http.StatusBadRequest, reasonBadRequest, msg)
	}
	return n, nil
}

// pageLimitPlain 是 auth / admin 域（错误体是 `{error}`）的同一套口径；第二个返回值非空是 400 文本。
func pageLimitPlain(r *http.Request, mode pageLimitMode) (int, string) {
	return pageLimitValue(r.URL.Query().Get("limit"), pageDefaultLimit, pageLimitCap, mode)
}

// pageLimitValue 解析原始 limit 并按 mode 归一化；def / cap 是该端点的契约口径。
func pageLimitValue(raw string, def, cap int, mode pageLimitMode) (int, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, ""
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, "limit must be an integer"
	}
	switch mode {
	case pageLimitFold:
		if n <= 0 || n > cap {
			return def, ""
		}
	case pageLimitStrict:
		if n < 1 || n > cap {
			return 0, fmt.Sprintf("limit must be between 1 and %d", cap)
		}
	case pageLimitPositive:
		if n <= 0 {
			return 0, "limit must be a positive integer"
		}
		if cap > 0 && n > cap {
			return cap, ""
		}
	default:
		if n <= 0 {
			return def, ""
		}
		if n > cap {
			return cap, ""
		}
	}
	return n, ""
}

// pageCursorEnvelope 是通用 keyset 游标：binding + 有序排序键的字符串投影。
//
// 与 `cursorEnvelope`（events / emissions 的 `{b,i,t}`）并存：换形状会让已发出去的游标失效。
// 令牌里没有秘密，因此不签名：防的是误用与越权组合，不是伪造。
type pageCursorEnvelope struct {
	B string   `json:"b"`
	K []string `json:"k"`
}

// encodePageCursor 生成不透明 continue 令牌（keys 按列表的排序键顺序）。
func encodePageCursor(binding string, keys ...string) string {
	raw, err := json.Marshal(pageCursorEnvelope{B: binding, K: keys})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodePageCursor 解码并校验 binding 与键个数；want 是列表的排序键个数。
func decodePageCursor(raw, binding string, want int) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errPageCursorMalformed()
	}
	var env pageCursorEnvelope
	if err := json.Unmarshal(decoded, &env); err != nil {
		return nil, errPageCursorMalformed()
	}
	if env.B != binding {
		return nil, errStatus(http.StatusBadRequest, reasonBadRequest,
			"continue token does not belong to this query")
	}
	if len(env.K) != want {
		return nil, errPageCursorMalformed()
	}
	for _, key := range env.K {
		if key == "" {
			return nil, errPageCursorMalformed()
		}
	}
	return env.K, nil
}

// errPageCursorMalformed 是与既有游标解码同族的 400（不新增错误码）。
func errPageCursorMalformed() error {
	return errStatus(http.StatusBadRequest, reasonBadRequest, "continue token is malformed")
}

// pageCursorInt64 把游标里的整数排序键解回来；坏值按坏令牌处理。
func pageCursorInt64(raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, errPageCursorMalformed()
	}
	return n, nil
}

// pageCursorMessage 把游标错误翻成 auth / admin 域（`{error}`）的 400 文本。
func pageCursorMessage(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Message
	}
	return err.Error()
}

// pageKeyInt64 是整数排序键的字符串投影（与 pageCursorInt64 互逆）。
func pageKeyInt64(v int64) string { return strconv.FormatInt(v, 10) }

// pageAfterTimeID 解析 `(created_at, id)` 两键游标；没有游标时返回 (0, "", nil)。
func pageAfterTimeID(r *http.Request, binding string) (int64, string, error) {
	keys, err := decodePageCursor(r.URL.Query().Get("continue"), binding, 2)
	if err != nil || len(keys) == 0 {
		return 0, "", err
	}
	at, err := pageCursorInt64(keys[0])
	if err != nil {
		return 0, "", err
	}
	return at, keys[1], nil
}

// pageAfterNameID 解析 `(name, id)` 两键游标（nodes / capabilities）；没有游标时返回 ("", "", nil)。
func pageAfterNameID(r *http.Request, binding string) (string, string, error) {
	keys, err := decodePageCursor(r.URL.Query().Get("continue"), binding, 2)
	if err != nil || len(keys) == 0 {
		return "", "", err
	}
	return keys[0], keys[1], nil
}

// pageAfterNameVersion 解析 `(name, version)` 两键游标（capabilities）。
func pageAfterNameVersion(r *http.Request, binding string) (string, int, error) {
	name, rawVersion, err := pageAfterNameID(r, binding)
	if err != nil || rawVersion == "" {
		return "", 0, err
	}
	version, err := pageCursorInt64(rawVersion)
	if err != nil {
		return "", 0, err
	}
	return name, int(version), nil
}

// pageAfterSessionRank 解析 `(rank, created_at, rowid)` 三键游标（auth sessions）。
func pageAfterSessionRank(r *http.Request, binding string) (int, int64, int64, error) {
	keys, err := decodePageCursor(r.URL.Query().Get("continue"), binding, 3)
	if err != nil || len(keys) == 0 {
		return 0, 0, 0, err
	}
	rank, err := pageCursorInt64(keys[0])
	if err != nil {
		return 0, 0, 0, err
	}
	at, err := pageCursorInt64(keys[1])
	if err != nil {
		return 0, 0, 0, err
	}
	rowID, err := pageCursorInt64(keys[2])
	if err != nil {
		return 0, 0, 0, err
	}
	return int(rank), at, rowID, nil
}

// pageCut 收口「多取一行判定还有没有下一页」+ 生成末行游标（末页 continue 为空串）。
// rows 是 `limit+1` 条候选；keyOf 把一行投影成它的排序键（与列表的 ORDER BY 同序）。
func pageCut[T any](rows []T, limit int, binding string, keyOf func(T) []string) ([]T, string) {
	if len(rows) <= limit {
		return rows, ""
	}
	rows = rows[:limit]
	if len(rows) == 0 {
		return rows, ""
	}
	return rows, encodePageCursor(binding, keyOf(rows[len(rows)-1])...)
}
