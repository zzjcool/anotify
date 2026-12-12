package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var timePointerType = reflect.TypeOf((*time.Time)(nil))

type frameTimeHit struct {
	at      []string
	depth   int
	pointer bool
}

func (h frameTimeHit) fieldPath() string {
	return strings.Join(h.at, ".")
}

func (h frameTimeHit) violation() string {
	switch {
	case h.pointer:
		return "是指针 *time.Time"
	case h.depth != 1:
		return fmt.Sprintf("不在帧顶层（第 %d 层）", h.depth)
	}
	return ""
}

func frameTimeHits(root reflect.Type) []frameTimeHit {
	if root == nil {
		return nil
	}
	var hits []frameTimeHit
	onPath := map[reflect.Type]bool{}
	var walk func(reflect.Type, []string, int)
	walk = func(typ reflect.Type, at []string, depth int) {
		switch typ {
		case timeType:
			hits = append(hits, frameTimeHit{at: at, depth: depth})
			return
		case timePointerType:
			hits = append(hits, frameTimeHit{at: at, depth: depth, pointer: true})
			return
		}
		switch typ.Kind() {
		case reflect.Pointer:
			walk(typ.Elem(), at, depth)
		case reflect.Slice, reflect.Array, reflect.Map:
			walk(typ.Elem(), at, depth+1)
		case reflect.Struct:
			if onPath[typ] {
				return
			}
			onPath[typ] = true
			for i := 0; i < typ.NumField(); i++ {
				field := typ.Field(i)
				if field.PkgPath != "" && !field.Anonymous {
					continue
				}
				if jsonKeyOf(field) == "-" {
					continue
				}
				walk(field.Type, append(append([]string(nil), at...), field.Name), depth+1)
			}
			delete(onPath, typ)
		}
	}
	walk(root, nil, 0)
	return hits
}

func frameTimeViolations(root reflect.Type) []frameTimeHit {
	var out []frameTimeHit
	for _, hit := range frameTimeHits(root) {
		if hit.violation() != "" {
			out = append(out, hit)
		}
	}
	return out
}

func jsonKeyOf(field reflect.StructField) string {
	name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	if name == "" {
		return field.Name
	}
	return name
}

func directTimeFields(root reflect.Type) map[string]string {
	for root != nil && root.Kind() == reflect.Pointer {
		root = root.Elem()
	}
	out := map[string]string{}
	if root == nil || root.Kind() != reflect.Struct {
		return out
	}
	for i := 0; i < root.NumField(); i++ {
		field := root.Field(i)
		if field.Type == timeType && jsonKeyOf(field) != "-" {
			out[field.Name] = jsonKeyOf(field)
		}
	}
	return out
}

type frameTimeNested struct {
	When time.Time
}

type frameTimeFree struct {
	Label string
}

type frameTimeFlat struct {
	Type string
	When time.Time `json:"when"`
	Refs frameTimeFree
}

type frameTimeSkipped struct {
	Type string
	When time.Time `json:"-"`
}

type frameTimeInNested struct {
	Type string
	Refs frameTimeNested
}

type frameTimeEmbedded struct {
	Type string
	frameTimeNested
}

type frameTimeInPointer struct {
	Type string
	When *time.Time
}

type frameTimeInNestedPointer struct {
	Type string
	Refs *frameTimeNested
}

type frameTimeInSlice struct {
	Type  string
	Whens []time.Time
}

type frameTimeInMap struct {
	Type  string
	Whens map[string]time.Time
}

func TestFrameTimeGuardRejectsNestedAndPointerTimes(t *testing.T) {
	cases := []struct {
		name string
		typ  reflect.Type
		want string
	}{
		{name: "子结构里的时刻", typ: reflect.TypeOf(frameTimeInNested{}), want: "Refs.When"},
		{name: "匿名嵌入的时刻", typ: reflect.TypeOf(frameTimeEmbedded{}), want: "frameTimeNested.When"},
		{name: "帧顶层的指针", typ: reflect.TypeOf(frameTimeInPointer{}), want: "When"},
		{name: "子结构指针里的时刻", typ: reflect.TypeOf(frameTimeInNestedPointer{}), want: "Refs.When"},
		{name: "slice 元素", typ: reflect.TypeOf(frameTimeInSlice{}), want: "Whens"},
		{name: "map 值", typ: reflect.TypeOf(frameTimeInMap{}), want: "Whens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			violations := frameTimeViolations(tc.typ)
			if len(violations) != 1 {
				t.Fatalf("%s: 判出 %d 条违规，期望 1 条（漏判就是假绿，这条判据等于没写）：%v", tc.name, len(violations), violations)
			}
			if got := violations[0].fieldPath(); got != tc.want {
				t.Fatalf("%s: 违规字段路径 = %q，期望 %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestFrameTimeGuardAcceptsTopLevelTimes(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeOf(frameTimeFlat{}),
		reflect.TypeOf(frameTimeSkipped{}),
		reflect.TypeOf(frameTimeFree{}),
	} {
		if violations := frameTimeViolations(typ); len(violations) != 0 {
			t.Fatalf("%v: 顶层 time.Time 被误判为违规 %v（假红会逼人删掉合法字段）", typ, violations)
		}
	}
	flat := reflect.TypeOf(frameTimeFlat{})
	if hits := frameTimeHits(flat); len(hits) != 1 {
		t.Fatalf("帧顶层的 time.Time 应该被遍历到 1 条，实际 %d 条：%v", len(hits), hits)
	}
	if got := directTimeFields(flat); len(got) != 1 || got["When"] != "when" {
		t.Fatalf("顶层时间字段（Go 名 → json 键）= %v，期望 map[When:when]", got)
	}
	if got := frameTimeViolations(reflect.TypeOf(frameTimeSkipped{})); len(got) != 0 {
		t.Fatalf("json:\"-\" 的时间字段不进 wire，不该判违规：%v", got)
	}
}

func TestFrameTimeFieldsStayOnTopLevel(t *testing.T) {
	fixtures := frameFixtures()
	if want := len(UpstreamFrames()) + len(DownstreamFrames()); len(fixtures) != want {
		t.Fatalf("frameFixtures 覆盖 %d 帧，方向表共 %d 帧：新帧不补 fixture，本守卫就扫不到它的时间字段", len(fixtures), want)
	}
	seen := 0
	for _, fx := range fixtures {
		typ := reflect.TypeOf(fx.frame)
		hits := frameTimeHits(typ)
		for _, hit := range hits {
			if reason := hit.violation(); reason != "" {
				t.Fatalf("帧 %s 的时间字段 %s %s：checkFrameTimes 只校验帧顶层、非指针的 time.Time，嵌套结构/slice/map/匿名嵌入/指针里的时刻会静默绕过年份校验，于是「Decode 成功 ⇒ Encode 成功」对这条帧不再成立。要么把它展平到帧顶层（time.Time，不用指针、不进子结构/slice/map），要么让 checkFrameTimes 递归进这种形状并同步更新本守卫。", fx.name, hit.fieldPath(), reason)
			}
		}
		reached := map[string]bool{}
		for _, hit := range hits {
			if hit.depth == 1 && !hit.pointer {
				reached[hit.fieldPath()] = true
			}
		}
		direct := directTimeFields(typ)
		for name := range direct {
			if !reached[name] {
				t.Fatalf("帧 %s 顶层的 time.Time 字段 %s 没被遍历到：守卫的遍历面比顶层扫描窄，等于漏扫", fx.name, name)
			}
		}
		if len(reached) != len(direct) {
			t.Fatalf("帧 %s 的顶层时间字段 = %v，遍历到 = %v", fx.name, direct, reached)
		}
		seen += len(direct)
	}
	if seen == 0 {
		t.Fatal("24 帧里一个顶层 time.Time 都没看到：帧清单或遍历已经失明，本守卫是假绿")
	}
}

func TestDecodeRejectsOutOfRangeTimeOnEveryTimeField(t *testing.T) {
	const bad = `"9999-12-31T23:59:59-24:00"`
	checked := 0
	for _, fx := range frameFixtures() {
		keys := directTimeFields(reflect.TypeOf(fx.frame))
		if len(keys) == 0 {
			continue
		}
		raw, err := Encode(fx.frame)
		if err != nil {
			t.Fatalf("%s: Encode: %v", fx.name, err)
		}
		if _, err := Decode(raw); err != nil {
			t.Fatalf("%s: 未改动的帧解不回来，后面的红不能归因到时刻校验：%v", fx.name, err)
		}
		for name, key := range keys {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(raw, &obj); err != nil {
				t.Fatalf("%s: 帧不是 JSON 对象：%v", fx.name, err)
			}
			obj[key] = json.RawMessage(bad)
			payload, err := json.Marshal(obj)
			if err != nil {
				t.Fatalf("%s: 重组 JSON：%v", fx.name, err)
			}
			frame, err := Decode(payload)
			if err == nil {
				t.Fatalf("帧 %s 的 %s（json 键 %s）改成越界时刻后 Decode 仍然成功（%T）：这个字段不在 checkFrameTimes 的校验面上", fx.name, name, key, frame)
			}
			if frame != nil {
				t.Fatalf("帧 %s 的 %s 解码失败却带出 %T: %v", fx.name, name, frame, err)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("没有一条帧走到越界时刻校验：帧清单或字段识别失明")
	}
}

var decodeBenchPayload = []byte(`{"type":"task.result","taskId":"tsk_1","attempt":2,"node":"node-a","leaseId":"lease_1","phase":"failed","exitCode":1,"result":{"summary":"boom","artifacts":[{"path":"artifacts/report.md","sha256":"ff"}],"error":{"reason":"script_failed","message":"exit 1"}},"startedAt":"2026-11-10T11:59:00Z","finishedAt":"2026-11-10T12:00:05Z"}`)

func BenchmarkDecodeTaskResult(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Decode(decodeBenchPayload); err != nil {
			b.Fatal(err)
		}
	}
}

type timeFieldCacheProbe struct {
	Type      string
	StartedAt time.Time
	Attempt   int
	EndedAt   time.Time
}

func forgetTimeFieldIdxs(typ reflect.Type) {
	timeFieldMu.Lock()
	defer timeFieldMu.Unlock()
	delete(timeFieldIdxs, typ)
}

func cachedTimeFieldIdxs(typ reflect.Type) []int {
	timeFieldMu.RLock()
	defer timeFieldMu.RUnlock()
	return timeFieldIdxs[typ]
}

func TestTimeFieldIndexesMatchFrameTopLevelTimes(t *testing.T) {
	checked := 0
	for _, fx := range frameFixtures() {
		typ := reflect.TypeOf(fx.frame).Elem()
		want := map[string]bool{}
		for i := 0; i < typ.NumField(); i++ {
			if field := typ.Field(i); field.PkgPath == "" && field.Type == timeType {
				want[field.Name] = true
			}
		}
		indexes := timeFieldsOf(typ)
		got := map[string]bool{}
		for _, i := range indexes {
			field := typ.Field(i)
			if field.Type != timeType {
				t.Fatalf("帧 %s 的缓存索引 %d 指向 %s 字段 %s：非 time.Time 被当成时刻校验面", fx.name, i, field.Type, field.Name)
			}
			if field.PkgPath != "" {
				t.Fatalf("帧 %s 的缓存索引 %d 指向非导出字段 %s：Interface() 会 panic", fx.name, i, field.Name)
			}
			got[field.Name] = true
		}
		if len(indexes) != len(want) || len(got) != len(want) {
			t.Fatalf("帧 %s 的缓存索引 = %v（去重 %v），导出且类型恰为 time.Time 的顶层字段 = %v", fx.name, indexes, got, want)
		}
		for name := range want {
			if !got[name] {
				t.Fatalf("帧 %s 的顶层时刻 %s 不在缓存索引里：checkFrameTimes 会漏校验", fx.name, name)
			}
		}
		for name := range directTimeFields(typ) {
			if !got[name] {
				t.Fatalf("帧 %s 的 json 可见顶层时刻 %s 不在缓存索引里：checkFrameTimes 会漏校验", fx.name, name)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("24 帧里一个顶层时刻都没比对到：本用例是空转")
	}
}

func TestTimeFieldIndexesAreScannedOnce(t *testing.T) {
	typ := reflect.TypeOf(timeFieldCacheProbe{})
	forgetTimeFieldIdxs(typ)
	first := timeFieldsOf(typ)
	if len(first) != 2 || first[0] != 1 || first[1] != 3 {
		t.Fatalf("%v 的时刻字段索引 = %v，期望 [1 3]", typ, first)
	}
	for i := 0; i < 128; i++ {
		again := timeFieldsOf(typ)
		if len(again) != len(first) || &again[0] != &first[0] {
			t.Fatalf("第 %d 次取索引拿到 %v，不是首次扫出来的那一份 %v：每次都重扫并分配新表", i+2, again, first)
		}
	}
	if cached := cachedTimeFieldIdxs(typ); len(cached) != len(first) || &cached[0] != &first[0] {
		t.Fatalf("缓存里存的是 %v，首次返回的是 %v：扫出来的表没被缓存复用", cached, first)
	}
}

func TestDecodeReusesTimeFieldIndexes(t *testing.T) {
	typ := reflect.TypeOf(TaskResultFrame{})
	forgetTimeFieldIdxs(typ)
	if cached := cachedTimeFieldIdxs(typ); cached != nil {
		t.Fatalf("清掉之后缓存里还有 %v：本用例没从冷启动开始", cached)
	}
	if _, err := Decode(decodeBenchPayload); err != nil {
		t.Fatalf("冷启动解码基准载荷: %v", err)
	}
	cached := cachedTimeFieldIdxs(typ)
	if len(cached) != 2 {
		t.Fatalf("解一帧之后 %v 的时刻字段索引 = %v，期望 2 个顶层时刻：Decode 没走 timeFieldsOf", typ, cached)
	}
	for i := 0; i < 200; i++ {
		if _, err := Decode(decodeBenchPayload); err != nil {
			t.Fatalf("第 %d 次解码: %v", i+2, err)
		}
	}
	again := cachedTimeFieldIdxs(typ)
	if len(again) != len(cached) || &again[0] != &cached[0] {
		t.Fatalf("连解 200 帧 task.result 后又换了一份索引 %v（首次 %v）：字段索引没按帧类型缓存", again, cached)
	}
}

func TestDecodeConcurrentTimeValidation(t *testing.T) {
	const bad = `"9999-12-31T23:59:59-23:59"`
	const good = `"2026-11-10T12:00:05Z"`
	if !bytes.Contains(decodeBenchPayload, []byte(good)) {
		t.Fatalf("基准载荷里找不到 %s，本用例没在测越界时刻", good)
	}
	badPayload := bytes.Replace(decodeBenchPayload, []byte(good), []byte(bad), 1)
	if bytes.Equal(badPayload, decodeBenchPayload) {
		t.Fatal("越界时刻没替换进去，下面的红会是假绿")
	}
	if frame, err := Decode(badPayload); err == nil || frame != nil {
		t.Fatalf("越界时刻的帧解码出了 %T（err=%v）：并发用例的前提不成立", frame, err)
	}
	typ := reflect.TypeOf(TaskResultFrame{})
	forgetTimeFieldIdxs(typ)
	var wrong atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 64; i++ {
				if _, err := Decode(decodeBenchPayload); err != nil {
					wrong.Add(1)
				}
				if frame, err := Decode(badPayload); err == nil || frame != nil {
					wrong.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if n := wrong.Load(); n != 0 {
		t.Fatalf("并发解码 %d 次结果不对：越界时刻在并发路径上同样必须被拒", n)
	}
	if cached := cachedTimeFieldIdxs(typ); len(cached) != 2 {
		t.Fatalf("并发解码后 %v 的时刻字段索引 = %v，期望 2 个顶层时刻：本用例没跑到缓存的并发填充", typ, cached)
	}
	cached := cachedTimeFieldIdxs(typ)
	if _, err := Decode(decodeBenchPayload); err != nil {
		t.Fatalf("并发之后单线程解码: %v", err)
	}
	again := cachedTimeFieldIdxs(typ)
	if len(again) != len(cached) || &again[0] != &cached[0] {
		t.Fatalf("并发填充之后单线程解码又换了一份索引 %v（并发后 %v）：缓存没在并发路径上复用", again, cached)
	}
}
