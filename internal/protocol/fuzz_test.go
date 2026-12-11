package protocol

import (
	"reflect"
	"testing"
)

func FuzzProtocolDecode(f *testing.F) {
	for _, seed := range []string{
		`{"type":"hello"}`,
		`{"type":"welcome"}`,
		`{"type":"config.get"}`,
		`{"type":"task.dispatch","taskId":"t1","assignmentId":"a1","proposedAttempt":1,"namespace":"ns","capability":{"name":"c","version":1,"digest":"sha256:ab"},"params":{},"namespaceVars":{},"namespaceVarsRevision":"v1","configRevision":"r1","assignmentExpiresAt":"2026-01-01T00:00:00Z","resume":true}`,
		`{"type":"task.accept","taskId":"t1","attempt":1,"leaseId":"l1","slot":0}`,
		`{"type":"lease.grant","taskId":"t1","attempt":1,"leaseId":"l1","attemptToken":"k","expiresAt":"2026-01-01T00:00:00Z"}`,
		`{"type":"task.result","taskId":"t1","attempt":1,"leaseId":"l1","outcome":"succeeded","files":{},"logs":""}`,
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
		encoded, eerr := Encode(frame)
		if eerr != nil {
			t.Fatalf("解码成功却无法重新编码 %T: %v", frame, eerr)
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
	})
}

func FuzzArtifactPathHeader(f *testing.F) {
	for _, seed := range []string{
		"a", "a/b.txt", "dir/sub/file.png", "a b/c.png", "a%2Fb", "%2e%2e/etc/passwd",
		"../etc/passwd", "a//b", "a/./b", "/abs", `a\b`, "a\x00b", "a\r\nb", "%zz",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, v string) {
		p, err := DecodeArtifactPathHeader(v)
		if err != nil {
			if p != "" {
				t.Fatalf("解码失败却带出路径 %q: %q: %v", p, v, err)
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
