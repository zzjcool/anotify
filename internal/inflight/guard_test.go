package inflight

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/guardtest"
)

var (
	namedTableField = regexp.MustCompile(`^\s*[A-Za-z0-9_]*([Ii]nflight|[Ww]aiter|[Ss]ingleflight)[A-Za-z0-9_]*\s+(map\[|sync\.Map)`)
	anyMapField     = regexp.MustCompile(`^\s*[A-Za-z_][A-Za-z0-9_]*\s+(map\[|sync\.Map)`)
	gateCall        = regexp.MustCompile(`TryLock\(|LoadOrStore\(`)
	exemptMarker    = "inflight-exempt"
)

func scanHandRolledTables(files []guardtest.Source) []string {
	var bad []string
	for _, f := range files {
		lines := strings.Split(f.Body, "\n")
		hasMap := false
		for i, line := range lines {
			code := guardtest.StripComment(line)
			if anyMapField.MatchString(code) {
				hasMap = true
			}
			if namedTableField.MatchString(code) && !guardtest.ExemptNear(lines, i, exemptMarker) {
				bad = append(bad, fmt.Sprintf("%s:%d 命名在飞表", f.Path, i+1))
			}
		}
		if !hasMap {
			continue
		}
		for i, line := range lines {
			code := guardtest.StripComment(line)
			if gateCall.MatchString(code) && !guardtest.ExemptNear(lines, i, exemptMarker) {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.Path, i+1, strings.TrimSpace(code)))
			}
		}
	}
	return bad
}

func TestNoHandRolledInFlightTables(t *testing.T) {
	t.Parallel()
	if bad := scanHandRolledTables(guardtest.Scan(t, "internal/inflight")); len(bad) > 0 {
		t.Fatalf(`手写单飞/在飞表（#952）：这些形状必须改用 inflight.Table，否则上限、TTL 与"超限/过期打 WARN"各写一遍：
  %s
合法的一次性非阻塞试锁点（不建表）用 `+"`// inflight-exempt: <理由>`"+` 显式豁免。`, strings.Join(bad, "\n  "))
	}
}

func TestHandRolledTableGuardCriteria(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "map 字段 + TryLock",
			body: "package x\n\ntype t struct {\n\tpending map[string]struct{}\n\tmu      sync.Mutex\n}\n\nfunc (t *t) try() { t.mu.TryLock() }\n",
			want: 1,
		},
		{
			name: "sync.Map + LoadOrStore",
			body: "package x\n\ntype t struct {\n\tseen sync.Map\n}\n\nfunc (t *t) try() { _, _ = t.seen.LoadOrStore(\"a\", 1) }\n",
			want: 1,
		},
		{
			name: "无 map 字段的一次性非阻塞试锁",
			body: "package x\n\nfunc tryOnce(mu *sync.Mutex) bool { return mu.TryLock() }\n",
			want: 0,
		},
		{
			name: "有 map 字段但没有并发闸门",
			body: "package x\n\ntype t struct {\n\tcache map[string]int\n\tmu    sync.Mutex\n}\n\nfunc (t *t) put(k string) { t.mu.Lock(); t.cache[k] = 1; t.mu.Unlock() }\n",
			want: 0,
		},
		{
			name: "命名在飞表不靠闸门也判红",
			body: "package x\n\ntype t struct {\n\tinflight map[string]struct{}\n\tmu       sync.Mutex\n}\n\nfunc (t *t) begin(k string) bool { t.mu.Lock(); defer t.mu.Unlock(); if _, ok := t.inflight[k]; ok { return false }; t.inflight[k] = struct{}{}; return true }\n",
			want: 1,
		},
		{
			name: "显式豁免标记",
			body: "package x\n\ntype t struct{ pending map[string]struct{} }\n\nfunc (t *t) try(mu *sync.Mutex) bool { return mu.TryLock() } // inflight-exempt: 只是探测锁是否空闲\n",
			want: 0,
		},
	}
	for _, tc := range cases {
		got := scanHandRolledTables([]guardtest.Source{{Path: tc.name + ".go", Body: tc.body}})
		if len(got) != tc.want {
			t.Fatalf("%s：命中 %d 条（want %d）：%v", tc.name, len(got), tc.want, got)
		}
	}
}
