package server

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

type pageProbeRow struct {
	at int64
	id string
}

func pageProbeFull(rows []pageProbeRow) []pageProbeRow {
	out := append([]pageProbeRow(nil), rows...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].at != out[j].at {
			return out[i].at > out[j].at
		}
		return out[i].id > out[j].id
	})
	return out
}

func pageProbeAfter(rows []pageProbeRow, at int64, id string) []pageProbeRow {
	if id == "" {
		return append([]pageProbeRow(nil), rows...)
	}
	var out []pageProbeRow
	for _, r := range rows {
		if r.at < at || (r.at == at && r.id < id) {
			out = append(out, r)
		}
	}
	return out
}

func pageProbeAfterInclusive(rows []pageProbeRow, at int64, id string) []pageProbeRow {
	if id == "" {
		return pageProbeAfter(rows, at, id)
	}
	var out []pageProbeRow
	for _, r := range rows {
		if r.at < at || (r.at == at && r.id <= id) {
			out = append(out, r)
		}
	}
	return out
}

func pageProbeKeyOf(r pageProbeRow) []string {
	return []string{pageKeyInt64(r.at), r.id}
}

type pageProbePage struct {
	ids      []string
	token    string
	cursorAT int64
	cursorID string
}

func pageProbeWalk(all []pageProbeRow, limits []int, afterFn func([]pageProbeRow, int64, string) []pageProbeRow) ([]pageProbePage, string) {
	var pages []pageProbePage
	sorted := pageProbeFull(all)
	at, id := int64(0), ""
	for i := 0; i < len(all)+2; i++ {
		limit := limits[i%len(limits)]
		window := afterFn(sorted, at, id)
		if len(window) > limit {
			window = window[:limit+1]
		}
		page, token := pageCut(window, limit, "probe", pageProbeKeyOf)
		entry := pageProbePage{token: token}
		for _, r := range page {
			entry.ids = append(entry.ids, r.id)
		}
		if token != "" {
			keys, err := decodePageCursor(token, "probe", 2)
			if err != nil {
				return pages, fmt.Sprintf("游标解不回来: %v", err)
			}
			cursorAT, err := pageCursorInt64(keys[0])
			if err != nil {
				return pages, fmt.Sprintf("游标里的 at 解不回来: %v", err)
			}
			entry.cursorAT, entry.cursorID = cursorAT, keys[1]
			at, id = cursorAT, keys[1]
		}
		pages = append(pages, entry)
		if token == "" {
			return pages, ""
		}
	}
	return pages, fmt.Sprintf("翻页没有终止（%d 页后 token 仍非空）", len(pages))
}

func pageProbeCheck(all []pageProbeRow, pages []pageProbePage, limits []int) string {
	full := pageProbeFull(all)
	want := make([]string, 0, len(full))
	for _, r := range full {
		want = append(want, r.id)
	}
	got := make([]string, 0, len(want))
	for i, p := range pages {
		if i < len(pages)-1 && len(p.ids) != limits[i%len(limits)] {
			return fmt.Sprintf("第 %d 页取了 %d 行，非末页必须取满 %d 行", i, len(p.ids), limits[i%len(limits)])
		}
		got = append(got, p.ids...)
	}
	if len(got) != len(want) {
		return fmt.Sprintf("翻页结果 %d 行，全量 %d 行（漏或重）: %v vs %v", len(got), len(want), got, want)
	}
	seen := make(map[string]bool, len(got))
	for i := range got {
		if seen[got[i]] {
			return fmt.Sprintf("行 %s 出现了两次: %v", got[i], got)
		}
		seen[got[i]] = true
		if got[i] != want[i] {
			return fmt.Sprintf("第 %d 行 = %s, want %s（顺序不单调）: %v vs %v", i, got[i], want[i], got, want)
		}
	}
	consumed := 0
	for i, p := range pages {
		consumed += len(p.ids)
		if (p.token == "") != (consumed == len(all)) {
			return fmt.Sprintf("第 %d 页带了 token=%q，但已取 %d/%d 行（末页不该带游标，非末页必须带）", i, p.token, consumed, len(all))
		}
	}
	byID := make(map[string]pageProbeRow, len(all))
	for _, r := range all {
		byID[r.id] = r
	}
	for i, p := range pages {
		if p.token == "" {
			continue
		}
		if len(p.ids) == 0 {
			return fmt.Sprintf("第 %d 页没有行却带了 token=%q", i, p.token)
		}
		last, ok := byID[p.ids[len(p.ids)-1]]
		if !ok {
			return fmt.Sprintf("第 %d 页末行 %s 不在全量集合里", i, p.ids[len(p.ids)-1])
		}
		if last.at != p.cursorAT || last.id != p.cursorID {
			return fmt.Sprintf("第 %d 页的游标 = (%d,%s)，不是本页末行的键 (%d,%s)", i, p.cursorAT, p.cursorID, last.at, last.id)
		}
	}
	for i := 1; i < len(pages); i++ {
		prev, cur := pages[i-1], pages[i]
		if prev.token == "" {
			break
		}
		if cur.cursorAT > prev.cursorAT || (cur.cursorAT == prev.cursorAT && cur.cursorID >= prev.cursorID) {
			return fmt.Sprintf("跨页游标没有严格单调：第 %d 页 (%d,%s) 没有排在 (at DESC, id DESC) 的第 %d 页 (%d,%s) 之后",
				i, cur.cursorAT, cur.cursorID, i-1, prev.cursorAT, prev.cursorID)
		}
	}
	return ""
}

type pageProbeFatal interface {
	Helper()
	Fatalf(format string, args ...any)
}

func pageProbeCheckError(t pageProbeFatal, err error, wantMessage string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望 400 %q，得到 nil", wantMessage)
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("期望 *apiError，得到 %T: %v", err, err)
	}
	if ae.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", ae.Code)
	}
	if !strings.Contains(ae.Message, wantMessage) {
		t.Fatalf("错误文本 = %q, want 含 %q", ae.Message, wantMessage)
	}
}

func pageProbeRows(t *rapid.T) []pageProbeRow {
	n := rapid.IntRange(0, 12).Draw(t, "n")
	rows := make([]pageProbeRow, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, pageProbeRow{
			at: int64(rapid.IntRange(0, 3).Draw(t, fmt.Sprintf("at-%d", i))),
			id: fmt.Sprintf("id-%02d", i),
		})
	}
	return rows
}

func pageProbeLimits(t *rapid.T, n int) []int {
	if n == 0 {
		return []int{rapid.IntRange(1, 4).Draw(t, "limit-empty")}
	}
	return rapid.SliceOfN(rapid.IntRange(1, 4), 1, 12).Draw(t, "limits")
}

func TestPageCutPropertyNoDupNoGap(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		all := pageProbeRows(t)
		limits := pageProbeLimits(t, len(all))
		pages, problem := pageProbeWalk(all, limits, pageProbeAfter)
		if problem != "" {
			t.Fatalf("%s（n=%d limits=%v）", problem, len(all), limits)
		}
		if problem := pageProbeCheck(all, pages, limits); problem != "" {
			t.Fatalf("%s（n=%d limits=%v）", problem, len(all), limits)
		}
	})
}

func TestPageCutPropertyCheckerHasTeeth(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		all := pageProbeRows(t)
		if len(all) < 2 {
			return
		}
		limits := pageProbeLimits(t, len(all))
		correct, problem := pageProbeWalk(all, limits, pageProbeAfter)
		if problem != "" || len(correct) < 2 {
			return
		}
		buggy, walkProblem := pageProbeWalk(all, limits, pageProbeAfterInclusive)
		if walkProblem == "" && pageProbeCheck(all, buggy, limits) == "" {
			t.Fatalf("游标条件是 `<=`（把上一页末行又取回来）却被判为「无重无漏」：n=%d limits=%v pages=%+v", len(all), limits, buggy)
		}
	})
}

func TestPageCursorRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		binding := rapid.StringMatching(`[a-z][a-z0-9:./-]{0,20}`).Draw(t, "binding")
		n := rapid.IntRange(1, 3).Draw(t, "n")
		keys := make([]string, 0, n)
		for i := 0; i < n; i++ {
			key := rapid.StringMatching(`[\p{L}\p{N} _.:-]{1,16}`).Draw(t, fmt.Sprintf("key-%d", i))
			keys = append(keys, key)
		}
		token := encodePageCursor(binding, keys...)
		if token == "" {
			t.Fatalf("encodePageCursor(%q, %v) 返回空串", binding, keys)
		}
		got, err := decodePageCursor(token, binding, n)
		if err != nil {
			t.Fatalf("decode(encode(%q, %v)) 报错: %v", binding, keys, err)
		}
		if len(got) != len(keys) {
			t.Fatalf("键个数 %d, want %d", len(got), len(keys))
		}
		for i := range keys {
			if got[i] != keys[i] {
				t.Fatalf("第 %d 键 = %q, want %q", i, got[i], keys[i])
			}
		}
	})
}

func TestPageCursorBindingIsolationProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		binding := rapid.StringMatching(`[a-z][a-z0-9-]{0,10}`).Draw(t, "binding")
		other := rapid.StringMatching(`[a-z][a-z0-9-]{0,10}`).Draw(t, "other")
		n := rapid.IntRange(1, 3).Draw(t, "n")
		keys := make([]string, 0, n)
		for i := 0; i < n; i++ {
			keys = append(keys, rapid.StringMatching(`[a-z0-9]{1,8}`).Draw(t, fmt.Sprintf("key-%d", i)))
		}
		token := encodePageCursor(binding, keys...)
		if other == binding {
			return
		}
		pageProbeCheckError(t, func() error {
			_, err := decodePageCursor(token, other, n)
			return err
		}(), "does not belong to this query")
	})
}

func TestPageCursorRejectsWrongShape(t *testing.T) {
	valid := encodePageCursor("probe", "10", "id-1")
	cases := []struct {
		name    string
		raw     string
		binding string
		want    int
		message string
	}{
		{"键个数少一个", valid, "probe", 3, "malformed"},
		{"键个数多一个", valid, "probe", 1, "malformed"},
		{"空键", encodePageCursor("probe", "10", ""), "probe", 2, "malformed"},
		{"不是 base64", "!!!not-a-token!!!", "probe", 2, "malformed"},
		{"不是 json", "bm90IGpzb24", "probe", 2, "malformed"},
		{"跨端点", valid, "other", 2, "does not belong to this query"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := decodePageCursor(c.raw, c.binding, c.want); err == nil {
				t.Fatalf("坏游标 %q 被接受了", c.raw)
			} else {
				pageProbeCheckError(t, err, c.message)
			}
		})
	}
	if keys, err := decodePageCursor("", "probe", 2); err != nil || keys != nil {
		t.Fatalf("空游标应返回 (nil, nil)，得到 (%v, %v)", keys, err)
	}
}

func TestPageKeyInt64RoundTripProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		v := rapid.Int64().Draw(t, "v")
		got, err := pageCursorInt64(pageKeyInt64(v))
		if err != nil {
			t.Fatalf("pageCursorInt64(pageKeyInt64(%d)) 报错: %v", v, err)
		}
		if got != v {
			t.Fatalf("往返 = %d, want %d", got, v)
		}
	})
}

func TestPageCursorInt64RejectsGarbage(t *testing.T) {
	for _, raw := range []string{"", " 1x", "1.5", "0x10", "١٢"} {
		if _, err := pageCursorInt64(raw); err == nil {
			t.Fatalf("坏整数键 %q 被接受了", raw)
		}
	}
}
