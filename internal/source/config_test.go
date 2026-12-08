package source

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/sourcespec"
	"github.com/zzjcool/anotify/internal/store"
)

func TestConfigFallbackLogDue(t *testing.T) {
	var log configFallbackLog
	if !log.due("src_a", "w1") {
		t.Fatalf("首次读到脏 config 必须告警一次")
	}
	if log.due("src_a", "w1") {
		t.Fatalf("同一份脏 config 不该每跳都告警")
	}
	if !log.due("src_a", "w2") {
		t.Fatalf("回落原因变了要重新告警")
	}
	if log.due("src_a", "") {
		t.Fatalf("config 修好了不该告警")
	}
	if !log.due("src_a", "w2") {
		t.Fatalf("修好后再次变坏要重新告警")
	}
	if !log.due("src_b", "w1") {
		t.Fatalf("另一个源各自计一次")
	}
	for i := 0; i <= configFallbackCap; i++ {
		log.due(fmt.Sprintf("src_%d", i), "w")
	}
	if len(log.seen) > configFallbackCap {
		t.Fatalf("告警台账要有上限（%d），实际 %d", configFallbackCap, len(log.seen))
	}
}

func dirtyWebhook(id string) *store.Source {
	return &store.Source{
		ID:     id,
		Kind:   sourcespec.KindWebhook,
		Config: json.RawMessage(`{"token":"src_x","maxBodyBytes":8388608}`),
	}
}

func TestConfigOfMatchesParseConfig(t *testing.T) {
	svc := NewWithClock(nil, nil, nil)
	src := dirtyWebhook("src_dirty_parse")
	want := sourcespec.ParseConfig(src.Kind, src.Config)
	if got := svc.ConfigOf(src); !reflect.DeepEqual(got, want) {
		t.Fatalf("ConfigOf 必须与 ParseConfig 逐字段一致，得到 %#v / %#v", got, want)
	}
	if got := svc.ConfigOf(src).HookBodyLimit(); got != sourcespec.DefaultWebhookMaxBodyBytes {
		t.Fatalf("越界的 maxBodyBytes 运行期按缺省回落，得到 %d", got)
	}
	if got := svc.ConfigOf(&store.Source{Kind: sourcespec.KindWebhook, Config: json.RawMessage(`{"token":"t","maxBodyBytes":65536}`)}).HookBodyLimit(); got != 65536 {
		t.Fatalf("合法值必须原样生效，得到 %d", got)
	}
}

func TestConfigFallbackLogPerInstance(t *testing.T) {
	var first, second bytes.Buffer
	a := NewWithClock(nil, nil, nil).WithLogger(slog.New(slog.NewTextHandler(&first, nil)))
	b := NewWithClock(nil, nil, nil).WithLogger(slog.New(slog.NewTextHandler(&second, nil)))
	src := dirtyWebhook("src_shared_id")
	a.ConfigOf(src)
	b.ConfigOf(src)
	if !strings.Contains(first.String(), "src_shared_id") || !strings.Contains(second.String(), "src_shared_id") {
		t.Fatalf("各实例各自收得到回落告警，得到 %q / %q", first.String(), second.String())
	}
}

func TestConfigFallbackUsesInjectedLogger(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	svc := NewWithClock(nil, nil, nil).WithLogger(logger)
	poller := NewPoller(nil, nil, logger)

	svc.ConfigOf(dirtyWebhook("src_logger_service"))
	if text := buf.String(); !strings.Contains(text, "src_logger_service") || !strings.Contains(text, "source.config.fallback") {
		t.Fatalf("service 的回落告警必须走注入的 logger，得到 %q", text)
	}
	buf.Reset()
	poller.configOf(dirtyWebhook("src_logger_poller"))
	if text := buf.String(); !strings.Contains(text, "src_logger_poller") {
		t.Fatalf("poller 的回落告警必须走注入的 logger，得到 %q", text)
	}
	buf.Reset()
	svc.ConfigOf(&store.Source{ID: "src_logger_clean", Kind: sourcespec.KindWebhook, Config: json.RawMessage(`{"token":"t"}`)})
	if buf.Len() != 0 {
		t.Fatalf("读得懂的 config 不该告警，得到 %q", buf.String())
	}
}

func (s *Service) WithLogger(log *slog.Logger) *Service {
	if log != nil {
		s.log = log
	}
	return s
}
