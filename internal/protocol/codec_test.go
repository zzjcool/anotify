package protocol

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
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
