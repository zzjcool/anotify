package source

import (
	"encoding/json"
	"fmt"
	"reflect"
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

func TestConfigOfMatchesParseConfig(t *testing.T) {
	src := &store.Source{
		ID:     "src_dirty",
		Kind:   sourcespec.KindWebhook,
		Config: json.RawMessage(`{"token":"src_x","maxBodyBytes":8388608}`),
	}
	want := sourcespec.ParseConfig(src.Kind, src.Config)
	if got := configOf(src); !reflect.DeepEqual(got, want) {
		t.Fatalf("configOf 必须与 ParseConfig 逐字段一致，得到 %#v / %#v", got, want)
	}
	if got := HookBodyLimit(src); got != sourcespec.DefaultWebhookMaxBodyBytes {
		t.Fatalf("越界的 maxBodyBytes 运行期按缺省回落，得到 %d", got)
	}
	if got := HookBodyLimit(&store.Source{Kind: sourcespec.KindWebhook, Config: json.RawMessage(`{"token":"t","maxBodyBytes":65536}`)}); got != 65536 {
		t.Fatalf("合法值必须原样生效，得到 %d", got)
	}
}
