package source

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

// inputFor 把一条 item 翻成一次标准入站：三个指针在 item 内部取值，缺省同 #515
// （type → 源名、deliveryId → 看 envelope.contentHash、payload → 整个 item）。
func inputFor(src *store.Source, cfg sourcespec.Config, item any) (Input, pollDeliveryKey, error) {
	in := Input{Source: src, Type: src.Name}
	env := cfg.Envelope
	value := item
	if env != nil {
		if text, ok := fieldText(item, env.Type); ok {
			in.Type = text
		}
		if text, ok := fieldText(item, env.DeliveryID); ok {
			in.DeliveryID = text
		}
		if env.Payload != nil && !env.Payload.Whole {
			found, ok := sourcespec.LookupIn(item, env.Payload.Pointer)
			if !ok {
				return Input{}, pollKeyNone, fmt.Errorf("payload 指针 %q 在该条 item 上取不到", env.Payload.Pointer)
			}
			value = found
		}
	}
	key := pollKeyDelivery
	switch {
	case in.DeliveryID != "":
	case env != nil && env.ContentHash:
		id, err := contentDeliveryID(item)
		if err != nil {
			return Input{}, pollKeyNone, err
		}
		in.DeliveryID = id
		key = pollKeyHash
	default:
		key = pollKeyNone
	}
	raw, err := marshalItem(value)
	if err != nil {
		return Input{}, pollKeyNone, err
	}
	in.Payload = raw
	return in, key, nil
}

type pollDeliveryKey int

const (
	pollKeyDelivery pollDeliveryKey = iota
	pollKeyHash
	pollKeyNone
)

func contentDeliveryID(item any) (string, error) {
	raw, err := json.Marshal(item)
	if err != nil {
		return "", fmt.Errorf("item 算不出内容哈希: %w", err)
	}
	sum := sha256.Sum256(raw)
	return "pollhash:" + hex.EncodeToString(sum[:16]), nil
}

func fieldText(item any, field *sourcespec.FieldSource) (string, bool) {
	if field == nil {
		return "", false
	}
	text := ""
	if field.Pointer != "" {
		if value, ok := sourcespec.LookupIn(item, field.Pointer); ok {
			text, _ = sourcespec.ScalarText(value)
		}
	}
	if joined, ok := joinText(item, field.JoinFrom); ok && text != "" && joined != "" {
		text += "." + joined
	}
	return text, text != ""
}

func joinText(item any, pointer string) (string, bool) {
	if pointer == "" {
		return "", false
	}
	value, ok := sourcespec.LookupIn(item, pointer)
	if !ok {
		return "", false
	}
	text, ok := sourcespec.ScalarText(value)
	return text, ok
}

func marshalItem(value any) (json.RawMessage, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("item 无法编码成 JSON: %w", err)
	}
	return raw, nil
}
