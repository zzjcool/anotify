package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/store"
)

func TestErrorToStatusDocOmitsNilDetails(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"源码配置裸 wrap（无位置信息）", fmt.Errorf("%w: config 必须是 JSON 对象", store.ErrInvalidSourceConfig)},
		{"能力锁定的 consumers 为空", &store.CapabilityLockedError{Capability: "notify"}},
		{"apiError 不带 details", errStatus(http.StatusBadRequest, reasonValueInvalid, "坏输入")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw, err := json.Marshal(errorToStatusDoc(c.err))
			if err != nil {
				t.Fatalf("marshal status doc: %v", err)
			}
			if strings.Contains(string(raw), `"details"`) {
				t.Fatalf("details 为 nil 时不得落键（契约 Status.details 是对象，不是 null）：%s", raw)
			}
		})
	}
}

func TestErrorToStatusDocKeepsStructuredDetails(t *testing.T) {
	docs := map[string]*statusDoc{
		"能力锁定": errorToStatusDoc(&store.CapabilityLockedError{
			Capability: "notify",
			Consumers:  []store.DependencyConsumer{{Playbook: "pb", Release: "r1"}},
		}),
		"apiError": errorToStatusDoc(&apiError{
			Code:    http.StatusBadRequest,
			Reason:  reasonValueInvalid,
			Message: "坏输入",
			Details: &statusDetails{Causes: []statusCause{{Reason: reasonValueInvalid, Field: "spec.config"}}},
		}),
	}
	for name, doc := range docs {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("marshal status doc: %v", err)
			}
			if !strings.Contains(string(raw), `"details":{"`) {
				t.Fatalf("有值时必须落 details 对象：%s", raw)
			}
		})
	}
}
