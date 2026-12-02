package server

import (
	"fmt"
	"net/http"
	"sort"
)

// unknownQueryParam 返回第一个未声明的 query 参数名（排序后取首个），没有则 ""。
//
// 列表端点对未声明的参数一律 400（契约写在 api/resource.yaml 的 info.description，#600）：
// 静默忽略拼错的过滤参数会返回**未过滤的全量**，调用方以为筛过了。
func unknownQueryParam(r *http.Request, allowed ...string) string {
	if r == nil {
		return ""
	}
	q := r.URL.Query()
	if len(q) == 0 {
		return ""
	}
	ok := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		ok[name] = true
	}
	bad := make([]string, 0, len(q))
	for name := range q {
		if !ok[name] {
			bad = append(bad, name)
		}
	}
	if len(bad) == 0 {
		return ""
	}
	sort.Strings(bad)
	return bad[0]
}

// rejectUnknownQuery 是资源域（Status 错误体）的判据。
func rejectUnknownQuery(r *http.Request, allowed ...string) error {
	name := unknownQueryParam(r, allowed...)
	if name == "" {
		return nil
	}
	return errStatus(http.StatusBadRequest, reasonUnknownField,
		fmt.Sprintf("query parameter %q is not defined for this list", name))
}

// plainUnknownQuery 是 auth / admin 域（`{error}` 错误体）的同一判据：非空即 400 文本。
func plainUnknownQuery(r *http.Request, allowed ...string) string {
	name := unknownQueryParam(r, allowed...)
	if name == "" {
		return ""
	}
	return fmt.Sprintf("query parameter %q is not defined for this list", name)
}
