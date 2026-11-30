package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
)

type decodeCodedError interface { // 解码期自带 reason / 字段 / 人话的错误（#599）
	error
	Code() string    // 直接当 reason（env_invalid / requires_invalid / …）
	Field() string   // 相对自身的字段路径，调用方拼前缀
	Message() string // 已剔除 encoding/json 原文，可直接回给客户端
}

// strictJSONError 把严格解码错误翻成 400 Status：语法 / 未知字段 / 类型三类分开报，都带 causes[] 与字段路径，不透传 Go 原文。
func strictJSONError(err error, raw []byte, dst any, prefix string) error {
	var coded decodeCodedError
	if errors.As(err, &coded) {
		field := prefix
		if at, ok := locateJSONDecodeField(raw, dst, prefix, coded); ok {
			field = joinJSONPath(at, coded.Field())
		}
		msg := coded.Message()
		return jsonStatusError(coded.Code(), jsonLocated(field, msg), field, msg)
	}
	var syn *json.SyntaxError
	if errors.As(err, &syn) {
		msg := "请求体不是合法 JSON"
		if syn.Offset > 0 {
			msg = fmt.Sprintf("请求体不是合法 JSON（第 %d 字节附近）", syn.Offset)
		}
		return jsonStatusError(reasonInvalidJSON, msg, "", msg)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		msg := "请求体不是合法 JSON（内容不完整）"
		return jsonStatusError(reasonInvalidJSON, msg, "", msg)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		field := joinJSONPath(prefix, typeErr.Field)
		if field == "" {
			field = prefix
		}
		msg := "必须是" + jsonTypeWord(typeErr.Type) + "，实际是" + jsonValueWord(typeErr.Value)
		return jsonStatusError(reasonValueInvalid, jsonLocated(field, msg), field, msg)
	}
	if name, ok := unknownJSONField(err); ok { // 该错误没有类型，只能按文本取值
		field, allowed := locateJSONUnknownField(raw, dst, name, prefix)
		msg := jsonUnknownFieldMessage(name, allowed)
		return jsonStatusError(reasonUnknownField, jsonLocated(field, msg), field, msg)
	}
	msg := "请求体里有一处取值不符合要求" // 没带分类：JSON 已解出来，不能谎报 invalid_json
	return jsonStatusError(reasonValueInvalid, jsonLocated(prefix, msg), prefix, msg)
}

// locateJSONDecodeField 复走解码，找出产生 target 的那条路径（自定义 Unmarshaler 不回填 Field）。
// 多错误并存时按文档序比对码 / 相对字段 / 人话只认同一处，否则会拿 A 的路径拼 B 的字段（review r2）。
func locateJSONDecodeField(raw []byte, dst any, prefix string, target decodeCodedError) (string, bool) {
	return walkJSONDecodeField(raw, reflect.TypeOf(dst), prefix, 0, target)
}

func walkJSONDecodeField(raw []byte, t reflect.Type, path string, depth int, target decodeCodedError) (string, bool) {
	if t == nil || len(raw) == 0 || depth > 32 {
		return "", false
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if hasJSONUnmarshaler(t) {
		var coded decodeCodedError
		err := json.Unmarshal(raw, reflect.New(t).Interface())
		if err != nil && errors.As(err, &coded) && coded.Code() == target.Code() &&
			coded.Field() == target.Field() && coded.Message() == target.Message() {
			return path, true
		}
		return "", false
	}
	switch t.Kind() {
	case reflect.Struct:
		entries, ok := jsonObjectInOrder(raw)
		if !ok {
			return "", false
		}
		keys := jsonStructKeys(t)
		for _, e := range entries {
			if ft, ok := keys[e.key]; ok {
				if p, hit := walkJSONDecodeField(e.value, ft, joinJSONPath(path, e.key), depth+1, target); hit {
					return p, true
				}
			}
		}
	case reflect.Slice, reflect.Array:
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) != nil {
			return "", false
		}
		for i, item := range arr {
			if p, hit := walkJSONDecodeField(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i), depth+1, target); hit {
				return p, true
			}
		}
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return "", false
		}
		entries, ok := jsonObjectInOrder(raw)
		if !ok {
			return "", false
		}
		for _, e := range entries {
			if p, hit := walkJSONDecodeField(e.value, t.Elem(), joinJSONPath(path, e.key), depth+1, target); hit {
				return p, true
			}
		}
	}
	return "", false
}

type jsonEntry struct { // 对象的一个键值对；jsonObjectInOrder 保留文档顺序（与 encoding/json 解码同序）
	key   string
	value json.RawMessage
}

func jsonObjectInOrder(raw []byte) ([]jsonEntry, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, false
	}
	entries := make([]jsonEntry, 0, 8)
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := tok.(string)
		if !ok {
			return nil, false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, false
		}
		entries = append(entries, jsonEntry{key: key, value: value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	return entries, true
}

func jsonStatusError(reason, message, field, causeMessage string) error {
	return &apiError{
		Code:    http.StatusBadRequest,
		Reason:  reason,
		Message: message,
		Details: &statusDetails{Causes: []statusCause{{Reason: reason, Field: field, Message: causeMessage}}},
	}
}

func jsonLocated(field, msg string) string {
	if field == "" {
		return msg
	}
	return field + "：" + msg
}

func joinJSONPath(parent, name string) string {
	if parent == "" {
		return name
	}
	if name == "" {
		return parent
	}
	return parent + "." + name
}

func jsonUnknownFieldMessage(name string, allowed []string) string {
	if len(allowed) == 0 {
		return fmt.Sprintf("未知字段「%s」（该位置不接受任何字段）", name)
	}
	return fmt.Sprintf("未知字段「%s」（允许：%s）", name, strings.Join(allowed, ", "))
}

func jsonTypeWord(t reflect.Type) string {
	if t == nil {
		return "值"
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return "字符串"
	case reflect.Bool:
		return "布尔"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "整数"
	case reflect.Float32, reflect.Float64:
		return "数字"
	case reflect.Slice, reflect.Array:
		return "数组"
	case reflect.Struct, reflect.Map:
		return "对象"
	}
	return "值"
}

func jsonValueWord(value string) string {
	switch value {
	case "object":
		return "对象"
	case "array":
		return "数组"
	case "string":
		return "字符串"
	case "number":
		return "数字"
	case "bool":
		return "布尔"
	case "null":
		return "空值"
	}
	return "别的类型"
}

func unknownJSONField(err error) (string, bool) {
	const marker = "json: unknown field "
	msg := err.Error()
	if !strings.HasPrefix(msg, marker) {
		return "", false
	}
	name := strings.Trim(strings.TrimPrefix(msg, marker), `"`)
	if name == "" {
		return "", false
	}
	return name, true
}

type jsonUnknownKey struct {
	key     string
	field   string
	allowed []string
}

func locateJSONUnknownField(raw []byte, dst any, name, prefix string) (string, []string) {
	t := reflect.TypeOf(dst)
	if raw == nil || t == nil {
		return prefix, nil
	}
	found := make([]jsonUnknownKey, 0, 4)
	collectUnknownJSONKeys(raw, t, prefix, &found)
	if len(found) == 0 {
		return prefix, nil
	}
	pick := found[0]
	for _, cand := range found {
		if cand.key == name {
			pick = cand
			break
		}
	}
	return pick.field, pick.allowed
}

func collectUnknownJSONKeys(raw json.RawMessage, t reflect.Type, path string, out *[]jsonUnknownKey) { // 与 encoding/json 同序：同名字段散在多处时才认对那一处
	if t == nil || len(raw) == 0 || len(*out) >= 8 {
		return
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if hasJSONUnmarshaler(t) {
		return // json.RawMessage / time.Time / 自带解码的类型：内部形状不归这里判
	}
	switch t.Kind() {
	case reflect.Struct:
		entries, ok := jsonObjectInOrder(raw)
		if !ok {
			return
		}
		keys := jsonStructKeys(t)
		allowed := make([]string, 0, len(keys))
		for k := range keys {
			allowed = append(allowed, k)
		}
		sort.Strings(allowed)
		for _, e := range entries {
			if ft, ok := keys[e.key]; ok {
				collectUnknownJSONKeys(e.value, ft, joinJSONPath(path, e.key), out)
				continue
			}
			*out = append(*out, jsonUnknownKey{key: e.key, field: joinJSONPath(path, e.key), allowed: allowed})
		}
	case reflect.Slice, reflect.Array:
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) != nil {
			return
		}
		for i, item := range arr {
			collectUnknownJSONKeys(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i), out)
			if len(*out) >= 8 {
				return
			}
		}
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return
		}
		entries, ok := jsonObjectInOrder(raw)
		if !ok {
			return
		}
		for _, e := range entries {
			collectUnknownJSONKeys(e.value, t.Elem(), joinJSONPath(path, e.key), out)
			if len(*out) >= 8 {
				return
			}
		}
	}
}

var jsonUnmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()

func hasJSONUnmarshaler(t reflect.Type) bool {
	return t.Implements(jsonUnmarshalerType) || reflect.PointerTo(t).Implements(jsonUnmarshalerType)
}

func jsonStructKeys(t reflect.Type) map[string]reflect.Type {
	keys := make(map[string]reflect.Type, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct && f.Tag.Get("json") == "" {
			for k, ft := range jsonStructKeys(f.Type) {
				keys[k] = ft
			}
			continue
		}
		if f.PkgPath != "" {
			continue
		}
		name := jsonFieldName(f)
		if name == "" {
			continue
		}
		keys[name] = f.Type
	}
	return keys
}

func sortedJSONKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
