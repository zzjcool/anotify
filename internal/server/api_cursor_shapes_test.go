package server

import (
	"errors"
	"testing"
)

func cursorErrorOf(t *testing.T, err error) *apiError {
	t.Helper()
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("期望 apiError，得到 %#v", err)
	}
	return ae
}

func TestCursorShapesRoundTripToTheSameKeysetPosition(t *testing.T) {
	const binding = "ns_demo|phase=failed"
	const id = "task_01J"
	const at = int64(1700000000)

	idFromCas, atFromCas, err := decodeCursor(encodeCursor(binding, id, at), binding)
	if err != nil {
		t.Fatalf("cursorEnvelope 自己编的令牌必须解得回：%v", err)
	}
	keys, err := decodePageCursor(encodePageCursor(binding, pageKeyInt64(at), id), binding, 2)
	if err != nil {
		t.Fatalf("pageCursorEnvelope 自己编的令牌必须解得回：%v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("pageCursorEnvelope 应解出 2 个排序键，得到 %v", keys)
	}
	atFromPage, err := pageCursorInt64(keys[0])
	if err != nil {
		t.Fatalf("游标里的时间键必须是十进制秒：%v", err)
	}
	if idFromCas != keys[1] || atFromCas != atFromPage {
		t.Fatalf("两种游标形状必须指向同一位置：{b,i,t}→(%q,%d) vs {b,k}→(%q,%d)",
			idFromCas, atFromCas, keys[1], atFromPage)
	}
}

func TestCursorShapesRejectForeignBindingsWithTheSameError(t *testing.T) {
	const binding = "ns_demo|phase=failed"
	const other = "ns_other|phase=failed"
	const id = "task_01J"
	const at = int64(1700000000)

	_, _, casErr := decodeCursor(encodeCursor(binding, id, at), other)
	_, pageErr := decodePageCursor(encodePageCursor(binding, pageKeyInt64(at), id), other, 2)
	if casErr == nil || pageErr == nil {
		t.Fatalf("两个解码器都必须拒绝别人的 binding：cas=%v page=%v", casErr, pageErr)
	}
	casAE, pageAE := cursorErrorOf(t, casErr), cursorErrorOf(t, pageErr)
	if casAE.Code != 400 || pageAE.Code != 400 {
		t.Fatalf("binding 不匹配必须是 400：cas=%d page=%d", casAE.Code, pageAE.Code)
	}
	if casAE.Message != pageAE.Message {
		t.Fatalf("绑定不匹配的错误必须同一条文案（否则只改一处会静默分叉）：cas=%q page=%q", casAE.Message, pageAE.Message)
	}
}

func TestCursorShapesRejectTheSameMalformedPositions(t *testing.T) {
	const binding = "ns_demo|phase=failed"
	malformed := []struct {
		name  string
		token string
	}{
		{"空 id", encodeCursor(binding, "", 1700000000)},
		{"零 / 负时间", encodeCursor(binding, "task_01J", 0)},
	}
	for _, tc := range malformed {
		if _, _, err := decodeCursor(tc.token, binding); err == nil {
			t.Fatalf("%s：cursorEnvelope 必须判坏令牌", tc.name)
		}
	}
	if _, err := decodePageCursor(encodePageCursor(binding, pageKeyInt64(0), ""), binding, 2); err == nil {
		t.Fatal("pageCursorEnvelope 的空排序键必须判坏令牌（与 cursorEnvelope 的 id 非空同一判据）")
	}
	if _, err := decodePageCursor("!!not-base64!!", binding, 2); err == nil {
		t.Fatal("坏 base64 必须判坏令牌")
	}
	if _, _, err := decodeCursor("!!not-base64!!", binding); err == nil {
		t.Fatal("坏 base64 必须判坏令牌（cas 形状）")
	}
}

func TestPageCutEmitsTheTokenItsDecoderAccepts(t *testing.T) {
	const binding = "ns_demo|name"
	rows := []string{"a", "b", "c"}
	got, cont := pageCut(rows, 2, binding, func(row string) []string { return []string{row, row + "-id"} })
	if len(got) != 2 || cont == "" {
		t.Fatalf("三行取二必须截断并给出 continue：rows=%v cont=%q", got, cont)
	}
	keys, err := decodePageCursor(cont, binding, 2)
	if err != nil {
		t.Fatalf("pageCut 的 continue 必须能被 decodePageCursor 解回：%v", err)
	}
	if keys[0] != "b" || keys[1] != "b-id" {
		t.Fatalf("末行排序键投影错了：%v", keys)
	}
	if _, empty := pageCut(rows[:2], 2, binding, func(row string) []string { return []string{row} }); empty != "" {
		t.Fatalf("末页 continue 必须是空串，得到 %q", empty)
	}
}
