package server

import (
	"fmt"
	"net/http"
	"sort"
)

// unknownQueryParam 返回第一个未声明的 query 参数名（排序后取首个）；ok=false 表示没有。
// 空名参数（`?=1`）也是未声明参数，不能拿 "" 当「没有」的哨兵（#600 review）。
func unknownQueryParam(r *http.Request, allowed ...string) (name string, ok bool) {
	if r == nil {
		return "", false
	}
	q := r.URL.Query()
	if len(q) == 0 {
		return "", false
	}
	known := make(map[string]bool, len(allowed))
	for _, allow := range allowed {
		known[allow] = true
	}
	bad := make([]string, 0, len(q))
	for name := range q {
		if !known[name] {
			bad = append(bad, name)
		}
	}
	if len(bad) == 0 {
		return "", false
	}
	sort.Strings(bad)
	return bad[0], true
}

// rejectUnknownQuery 是资源域（Status 错误体）的判据。
func rejectUnknownQuery(r *http.Request, allowed ...string) error {
	name, bad := unknownQueryParam(r, allowed...)
	if !bad {
		return nil
	}
	return errStatus(http.StatusBadRequest, reasonUnknownField,
		fmt.Sprintf("query parameter %q is not defined for this list", name))
}

// plainUnknownQuery 是 auth / admin 域（`{error}` 错误体）的同一判据：非空即 400 文本。
func plainUnknownQuery(r *http.Request, allowed ...string) string {
	name, bad := unknownQueryParam(r, allowed...)
	if !bad {
		return ""
	}
	return fmt.Sprintf("query parameter %q is not defined for this list", name)
}
