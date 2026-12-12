package store

import (
	"testing"

	"github.com/zzjcool/anotify/internal/protocol"
)

func TestCommandMissingMergesDuplicateDeclarations(t *testing.T) {
	cmd := func(name string, found bool) protocol.HelloCommand {
		return protocol.HelloCommand{Name: name, Found: found}
	}
	cap1 := func(version int, cmds ...protocol.HelloCommand) DeclaredCapability {
		return DeclaredCapability{Name: "anotify-record", Version: version, Commands: cmds}
	}
	required := []string{"gh", "git", "jq", "pi", "awk"}
	all := []protocol.HelloCommand{cmd("gh", true), cmd("git", true), cmd("jq", true), cmd("pi", true), cmd("awk", true)}

	cases := []struct {
		name     string
		declared []DeclaredCapability
		want     bool
	}{
		{"单条声明全部探到", []DeclaredCapability{cap1(1, all...)}, false},
		{"重复声明：首条只探到部分，合并后齐了", []DeclaredCapability{cap1(1, cmd("gh", true)), cap1(1, all...)}, false},
		{"重复声明：哪条都没探到 pi", []DeclaredCapability{cap1(1, cmd("gh", true), cmd("git", true), cmd("jq", true), cmd("awk", true)), cap1(1, cmd("gh", true))}, true},
		{"没有匹配声明", []DeclaredCapability{cap1(2, all...)}, true},
		{"空声明", nil, true},
		{"Found=false 不算探到", []DeclaredCapability{cap1(1, cmd("gh", true), cmd("git", true), cmd("jq", true), cmd("pi", false), cmd("awk", true))}, true},
	}
	for _, c := range cases {
		if got := commandMissing(c.declared, "anotify-record", 1, required); got != c.want {
			t.Errorf("%s：commandMissing = %v，期望 %v", c.name, got, c.want)
		}
	}
}
