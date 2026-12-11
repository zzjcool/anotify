// Package jsonutil 是全仓唯一的「任意 JSON 解码与语义比较」实现（#1166）：Value 用 UseNumber 保留数字原写法，Same 忽略键序、空白与数字写法差异（1 与 1.0 仍不相等）。
package jsonutil

import (
	"bytes"
	"encoding/json"
	"reflect"
)

func Value(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func Same(a, b []byte) bool {
	va, err := Value(a)
	if err != nil {
		return false
	}
	vb, err := Value(b)
	if err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}
