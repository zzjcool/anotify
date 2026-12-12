package protocol

import (
	"net/url"
	"reflect"
	"testing"
	"time"
)

var timeType = reflect.TypeOf(time.Time{})

func normalizeTimesToUTC(frame any) {
	v := reflect.ValueOf(frame)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return
	}
	v = v.Elem()
	if v.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		if field.Type() != timeType || !field.CanSet() {
			continue
		}
		at := field.Interface().(time.Time)
		if !at.IsZero() {
			field.Set(reflect.ValueOf(at.UTC()))
		}
	}
}

func frameTimes(frame any) []time.Time {
	v := reflect.ValueOf(frame).Elem()
	out := make([]time.Time, 0, v.NumField())
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Type() == timeType {
			out = append(out, v.Field(i).Interface().(time.Time))
		}
	}
	return out
}

func sameInstants(a, b []time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].Equal(b[i]) {
			return false
		}
	}
	return true
}

func FuzzProtocolDecode(f *testing.F) {
	for _, seed := range []string{
		`{"type":"hello"}`,
		`{"type":"welcome"}`,
		`{"type":"config.get"}`,
		`{"type":"task.dispatch","taskId":"t1","assignmentId":"a1","proposedAttempt":1,"namespace":"ns","capability":{"name":"c","version":1,"digest":"sha256:ab"},"params":{},"namespaceVars":{},"namespaceVarsRevision":"v1","configRevision":"r1","assignmentExpiresAt":"2026-01-01T00:00:00Z","resume":true}`,
		`{"type":"task.accept","taskId":"t1","attempt":1,"leaseId":"l1","slot":0}`,
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"2026-01-01T00:00:00Z"}`,
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"2026-01-01T00:00:00+24:00"}`,
		`{"type":"lease.ack","taskId":"t1","attempt":1,"leaseId":"l1","expiresAt":"2026-01-01T00:00:00-24:30"}`,
		`{"type":"task.result","taskId":"t1","attempt":1,"leaseId":"l1","outcome":"succeeded","files":{},"logs":""}`,
		`{"type":"task.result","taskId":"t1","attempt":1,"leaseId":"l1","outcome":"failed","files":{},"logs":"","startedAt":"2026-01-01T00:00:00+24:00","finishedAt":"2026-01-01T00:00:00-24:59"}`,
		`{"type":"task.emit","requestId":"r1","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","to":"next","data":{"a":1}}`,
		`{"type":"task.emit.ack","requestId":"r1","taskId":"t1","attempt":1,"httpStatus":200,"response":{}}`,
		`{"type":"task.emit.ack","requestId":"r1","taskId":"t1","attempt":1,"httpStatus":400,"error":{"error":"missing_target","message":"m"}}`,
		`{"type":"no.such.frame"}`,
		`{"type":1}`,
		`{"type":"hello","type":"welcome"}`,
		`[]`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		frame, err := Decode(data)
		if err != nil {
			if frame != nil {
				t.Fatalf("Decode 同时返回帧与错误: %T %q: %v", frame, data, err)
			}
			return
		}
		if frame == nil {
			t.Fatalf("Decode 成功但帧为 nil: %q", data)
		}
		frameType, ferr := FrameTypeOf(data)
		if ferr != nil {
			t.Fatalf("Decode 成功但 FrameTypeOf 失败: %q: %v", data, ferr)
		}
		if unknown, ok := frame.(*UnknownFrame); ok {
			if unknown.Type != frameType {
				t.Fatalf("未知帧类型 %q 与判别位 %q 不一致", unknown.Type, frameType)
			}
			return
		}
		normalizeTimesToUTC(frame)
		encoded, eerr := Encode(frame)
		if eerr != nil {
			t.Fatalf("归一到 UTC 后仍无法重新编码 %T: %v", frame, eerr)
		}
		if got, gerr := FrameTypeOf(encoded); gerr != nil || got != frameType {
			t.Fatalf("重新编码后判别位漂移: %q -> %q (%v)", frameType, got, gerr)
		}
		again, derr := Decode(encoded)
		if derr != nil {
			t.Fatalf("重新编码的帧解不回来 %T: %v", frame, derr)
		}
		if reflect.TypeOf(again) != reflect.TypeOf(frame) {
			t.Fatalf("往返后帧类型变化: %T -> %T", frame, again)
		}
		if !sameInstants(frameTimes(frame), frameTimes(again)) {
			t.Fatalf("往返改变了时刻: %T %q", frame, data)
		}
	})
}

func TestDecodeRejectsTimeOutsideEncodableYears(t *testing.T) {
	for _, raw := range []string{
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"0000-01-01T00:00:00+23:59"}`,
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"9999-12-31T23:59:59-24:00"}`,
		`{"type":"lease.ack","taskId":"t1","attempt":1,"leaseId":"l1","expiresAt":"0000-01-01T00:00:00+24:00"}`,
		`{"type":"task.dispatch","taskId":"t1","assignmentId":"a1","proposedAttempt":1,"namespace":"ns","capability":{"name":"c","version":1,"digest":"sha256:ab"},"params":{},"namespaceVars":{},"namespaceVarsRevision":"v1","configRevision":"r1","assignmentExpiresAt":"0000-01-01T00:00:00+23:59"}`,
		`{"type":"task.result","taskId":"t1","attempt":1,"leaseId":"l1","startedAt":"2026-01-01T00:00:00Z","finishedAt":"9999-12-31T23:59:59-23:59"}`,
	} {
		frame, err := Decode([]byte(raw))
		if err == nil {
			t.Fatalf("Decode 接受了一个自己编码不出来的时刻: %T %s", frame, raw)
		}
		if frame != nil {
			t.Fatalf("Decode 失败却带出帧 %T: %v (%s)", frame, err, raw)
		}
	}
}

func TestDecodeAcceptsTimeAtEncodableYearBoundary(t *testing.T) {
	for _, raw := range []string{
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"0000-01-01T00:00:00Z"}`,
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"0000-01-01T00:00:00-24:00"}`,
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"9999-12-31T23:59:59Z"}`,
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"9999-12-31T23:59:59+24:00"}`,
	} {
		frame, err := Decode([]byte(raw))
		if err != nil {
			t.Fatalf("Decode 拒绝了边界内的时刻: %v (%s)", err, raw)
		}
		normalizeTimesToUTC(frame)
		if _, err := Encode(frame); err != nil {
			t.Fatalf("%T 归一到 UTC 后仍无法编码: %v (%s)", frame, err, raw)
		}
	}
}

func TestDecodeWideZoneOffsetFrameReEncodesAsUTC(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{"type":"task.dispatch","taskId":"t1","assignmentId":"a1","proposedAttempt":1,"namespace":"ns","capability":{"name":"c","version":1,"digest":"sha256:ab"},"params":{},"namespaceVars":{},"namespaceVarsRevision":"v1","configRevision":"r1","assignmentExpiresAt":"2026-01-01T00:00:00+24:00"}`,
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"2026-01-01T00:00:00+24:00"}`,
		`{"type":"lease.ack","taskId":"t1","attempt":1,"leaseId":"l1","expiresAt":"2026-01-01T00:00:00-24:30"}`,
		`{"type":"task.result","taskId":"t1","attempt":1,"leaseId":"l1","outcome":"succeeded","files":{},"logs":"","startedAt":"2026-01-01T00:00:00+24:00","finishedAt":"2026-01-01T00:00:00-24:59"}`,
	} {
		frame, err := Decode([]byte(raw))
		if err != nil {
			t.Fatalf("Decode(%s): %v", raw, err)
		}
		normalizeTimesToUTC(frame)
		encoded, err := Encode(frame)
		if err != nil {
			t.Fatalf("%T 归一到 UTC 后仍无法编码: %v (%s)", frame, err, raw)
		}
		again, err := Decode(encoded)
		if err != nil {
			t.Fatalf("重新编码的 %T 解不回来: %v (%s)", frame, err, encoded)
		}
		if !sameInstants(frameTimes(frame), frameTimes(again)) {
			t.Fatalf("往返改变了 %T 的时刻: %s -> %s", frame, raw, encoded)
		}
	}
}

func FuzzArtifactPathHeader(f *testing.F) {
	for _, seed := range []string{
		"a", "a/b.txt", "dir/sub/file.png", "a b/c.png", "a%2Fb", "%2e%2e/etc/passwd",
		"../etc/passwd", "a//b", "a/./b", "/abs", `a\b`, "a\x00b", "a\r\nb", "%zz",
		"%", "%25", "50%off", "a%00b", "\xff\xfe", "\u0080\u009f", "a\u0085b",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, v string) {
		p, err := DecodeArtifactPathHeader(v)
		if err != nil {
			if p != "" {
				t.Fatalf("解码失败却带出路径 %q: %q: %v", p, v, err)
			}
			if raw, uerr := url.PathUnescape(v); uerr == nil && ValidArtifactLogicalPath(raw) {
				t.Fatalf("拒绝了按同一判据合法的路径 %q -> %q: %v", v, raw, err)
			}
			return
		}
		if !ValidArtifactLogicalPath(p) {
			t.Fatalf("解码接受了一个它自己判为非法的路径: %q -> %q", v, p)
		}
		encoded, eerr := EncodeArtifactPathHeader(p)
		if eerr != nil {
			t.Fatalf("解码得出的路径无法编码 %q: %v", p, eerr)
		}
		back, derr := DecodeArtifactPathHeader(encoded)
		if derr != nil {
			t.Fatalf("编码结果无法解码 %q -> %q: %v", p, encoded, derr)
		}
		if back != p {
			t.Fatalf("往返不等: %q -> %q -> %q", p, encoded, back)
		}
	})
}
