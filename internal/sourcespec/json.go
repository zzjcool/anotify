package sourcespec

import (
	"encoding/json"
)

// marshal 把值编成 RawMessage（本包所有输出的唯一出口）。
func marshal(v any) (json.RawMessage, error) {
	b, err := marshalCanonical(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

// marshalCanonical 编 JSON：encoding/json 对 map 键排序，字节形态因此确定。不需要跨语言
// 可复现性（那才要自造 canonicalizer），只要「同一份值 → 同一串字节」。
func marshalCanonical(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, errf("无法编码 JSON：%v", err)
	}
	return b, nil
}
