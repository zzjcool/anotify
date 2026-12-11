package store

import (
	"context"
	"fmt"
	"testing"

	"pgregory.net/rapid"
)

func pagePropertyIDs(rows []*Source) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

func TestListSourcesPageProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		db, err := Open(":memory:")
		if err != nil {
			rt.Fatalf("open: %v", err)
		}
		defer db.Close()
		ctx := context.Background()
		ns, err := db.CreateNamespace(ctx, "page-property", "分页属性")
		if err != nil {
			rt.Fatalf("create namespace: %v", err)
		}
		nsID := ns.ID

		n := rapid.IntRange(0, 9).Draw(rt, "n")
		for i := 0; i < n; i++ {
			src := &Source{NamespaceID: nsID, Name: fmt.Sprintf("src-%02d", i), Kind: SourceKindWebhook}
			if err := db.CreateSource(ctx, src); err != nil {
				rt.Fatalf("create source %d: %v", i, err)
			}
			at := int64(rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("at-%d", i)))
			if _, err := db.Exec(`UPDATE sources SET created_at = ? WHERE id = ?`, at, src.ID); err != nil {
				rt.Fatalf("set created_at of source %d: %v", i, err)
			}
		}

		full, err := db.ListSources(ctx, nsID)
		if err != nil {
			rt.Fatalf("list sources: %v", err)
		}
		want := pagePropertyIDs(full)
		limit := rapid.IntRange(1, 4).Draw(rt, "limit")

		var got, offsetGot []string
		var afterAt int64
		afterID := ""
		var prevAt int64
		prevID := ""
		page := 0
		for ; ; page++ {
			if page > n+2 {
				rt.Fatalf("翻页不收敛：%d 页后仍在继续（n=%d limit=%d）", page, n, limit)
			}
			rows, err := db.ListSourcesPage(ctx, nsID, afterAt, afterID, limit)
			if err != nil {
				rt.Fatalf("page %d: %v", page, err)
			}
			if len(rows) > limit {
				rt.Fatalf("page %d 返回 %d 行，超过 limit=%d", page, len(rows), limit)
			}
			off, err := db.QueryContext(ctx,
				`SELECT `+sourceColumns+` FROM sources WHERE namespace_id = ?
				  ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`, nsID, limit, page*limit)
			if err != nil {
				rt.Fatalf("offset page %d: %v", page, err)
			}
			var offsetIDs []string
			for off.Next() {
				row, serr := scanSource(off)
				if serr != nil {
					off.Close()
					rt.Fatalf("scan offset row: %v", serr)
				}
				offsetIDs = append(offsetIDs, row.ID)
			}
			if err := off.Err(); err != nil {
				off.Close()
				rt.Fatalf("offset rows: %v", err)
			}
			off.Close()
			offsetGot = append(offsetGot, offsetIDs...)
			if len(rows) == 0 {
				if len(offsetIDs) != 0 {
					rt.Fatalf("page %d: keyset 已空，OFFSET 还返回 %d 行", page, len(offsetIDs))
				}
				break
			}
			if page > 0 {
				head := rows[0]
				if head.CreatedAt > prevAt || (head.CreatedAt == prevAt && head.ID >= prevID) {
					rt.Fatalf("游标没有单调前进：上一页末行 (%d,%s)，本页首行 (%d,%s)", prevAt, prevID, head.CreatedAt, head.ID)
				}
			}
			for _, row := range rows {
				got = append(got, row.ID)
			}
			last := rows[len(rows)-1]
			afterAt, afterID = last.CreatedAt, last.ID
			prevAt, prevID = afterAt, afterID
			if len(rows) < limit {
				break
			}
		}

		if !pageTestEqualStrings(got, want) {
			rt.Fatalf("keyset 翻页拼起来 = %v, 全量 = %v（漏或重）", got, want)
		}
		if !pageTestEqualStrings(offsetGot, want) {
			rt.Fatalf("OFFSET 差分 = %v, 全量 = %v", offsetGot, want)
		}
	})
}

func TestListSourcesPageReturnsAllRowsExactlyOnce(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	nsID, _ := newTestNS(t, db)
	for i := 0; i < 7; i++ {
		src := &Source{NamespaceID: nsID, Name: fmt.Sprintf("fixed-%02d", i), Kind: SourceKindWebhook}
		if err := db.CreateSource(ctx, src); err != nil {
			t.Fatalf("create source %d: %v", i, err)
		}
		pageTestSetCreatedAt(t, db, "sources", src.ID, int64(i%3))
	}
	full, err := db.ListSources(ctx, nsID)
	if err != nil {
		t.Fatalf("list sources: %v", err)
	}
	want := pagePropertyIDs(full)
	for _, limit := range []int{1, 2, 3, 7, 8} {
		var got []string
		afterAt, afterID := int64(0), ""
		for page := 0; ; page++ {
			if page > 10 {
				t.Fatalf("limit=%d 翻页不收敛", limit)
			}
			rows, err := db.ListSourcesPage(ctx, nsID, afterAt, afterID, limit)
			if err != nil {
				t.Fatalf("limit=%d page %d: %v", limit, page, err)
			}
			if len(rows) == 0 {
				break
			}
			for _, row := range rows {
				got = append(got, row.ID)
			}
			last := rows[len(rows)-1]
			afterAt, afterID = last.CreatedAt, last.ID
			if len(rows) < limit {
				break
			}
		}
		if !pageTestEqualStrings(got, want) {
			t.Fatalf("limit=%d: 翻页 = %v, want %v", limit, got, want)
		}
	}
}
