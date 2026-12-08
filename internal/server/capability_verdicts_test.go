package server

import (
	"fmt"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
)

func verdictFixture(name string) *artifact.Artifact {
	return &artifact.Artifact{
		APIVersion: artifact.APIVersion,
		Kind:       artifact.KindCapability,
		Metadata:   artifact.Metadata{Name: name, Version: 1},
		Spec: artifact.Spec{
			Run: artifact.Run{
				Entrypoint: "run.sh",
				Files:      map[string]string{"run.sh": "#!/bin/sh\necho hi\n"},
			},
		},
	}
}

func TestCapabilityVerdictsReuseByDigest(t *testing.T) {
	v := newCapabilityVerdicts()
	bad := func(name string) *artifact.Artifact {
		a := verdictFixture(name)
		a.Metadata.Name = "非法 " + name
		return a
	}

	first := v.verifyDigest("digest-1", bad("first"))
	if first == nil {
		t.Fatal("非法正文应返回错误")
	}
	second := v.verifyDigest("digest-1", bad("second"))
	if second == nil || second.Error() != first.Error() {
		t.Fatalf("同一 digest 应复用已有结论：\nfirst  %v\nsecond %v", first, second)
	}
	third := v.verifyDigest("digest-2", bad("second"))
	if third == nil || third.Error() == first.Error() {
		t.Fatalf("不同 digest 必须现算（名字不同 → 错误文本不同）：\nfirst %v\nthird %v", first, third)
	}
	if got := v.misses.Load(); got != 2 {
		t.Fatalf("两次未命中应记 2 次校验，实际 %d", got)
	}

	if err := v.verifyDigest("", verdictFixture("no-digest")); err != nil {
		t.Fatalf("合法正文应通过: %v", err)
	}
	if got := v.misses.Load(); got != 2 {
		t.Fatalf("空 digest 不进缓存也不记账：期望仍是 2 次，实际 %d", got)
	}

	var nilMemo *capabilityVerdicts
	if err := nilMemo.verifyDigest("digest-1", verdictFixture("nil-memo")); err != nil {
		t.Fatalf("nil 缓存应退化为现算: %v", err)
	}
}

func TestCapabilityVerdictsEvictsOldest(t *testing.T) {
	v := newCapabilityVerdicts()
	valid := verdictFixture("evict")
	for i := 0; i < capabilityVerdictEntries; i++ {
		if err := v.verifyDigest(fmt.Sprintf("digest-%05d", i), valid); err != nil {
			t.Fatalf("合法正文应通过: %v", err)
		}
	}
	if got := len(v.filled); got != capabilityVerdictEntries {
		t.Fatalf("缓存应有 %d 条，实际 %d", capabilityVerdictEntries, got)
	}
	if err := v.verifyDigest("digest-extra", valid); err != nil {
		t.Fatalf("合法正文应通过: %v", err)
	}
	if got := len(v.filled); got != capabilityVerdictEntries {
		t.Fatalf("淘汰后仍应为 %d 条，实际 %d", capabilityVerdictEntries, got)
	}
	if _, ok := v.filled["digest-00000"]; ok {
		t.Fatal("最旧的一条应被淘汰")
	}
	if _, ok := v.filled["digest-extra"]; !ok {
		t.Fatal("新写入的一条必须在缓存里")
	}
}
