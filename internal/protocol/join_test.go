package protocol

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

func joinPolicyWireValues() []string {
	return []string{"all_settled", "all_succeeded", "first_succeeded"}
}

func stripLineComments(src string) string {
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		if j := strings.Index(line, "//"); j >= 0 {
			lines[i] = line[:j]
		}
	}
	return strings.Join(lines, "\n")
}

func TestJoinPoliciesDeclaredOrderAndValues(t *testing.T) {
	t.Parallel()
	want := joinPolicyWireValues()
	got := JoinPolicies()
	if len(got) != len(want) {
		t.Fatalf("JoinPolicies() 返回 %d 条 %v，期望 %d 条 %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("JoinPolicies()[%d] = %q，期望 %q（声明序 %v）", i, got[i], want[i], want)
		}
	}
}

func TestJoinPoliciesReturnsFreshSlice(t *testing.T) {
	t.Parallel()
	want := joinPolicyWireValues()
	first := JoinPolicies()
	first[0] = "mutated"
	second := JoinPolicies()
	if second[0] != want[0] {
		t.Fatalf("改写 JoinPolicies() 的返回值污染了下一次调用：[0] = %q，期望 %q", second[0], want[0])
	}
	third := JoinPolicies()
	_ = append(third[:0], "mutated")
	fourth := JoinPolicies()
	if fourth[0] != want[0] {
		t.Fatalf("append 到 JoinPolicies() 返回值背后追写污染了下一次调用：[0] = %q，期望 %q", fourth[0], want[0])
	}
	if first == nil || second == nil || third == nil || fourth == nil {
		t.Fatal("JoinPolicies() 返回 nil，期望非空切片")
	}
}

func TestIsJoinPolicyKnownValues(t *testing.T) {
	t.Parallel()
	for _, p := range joinPolicyWireValues() {
		if !IsJoinPolicy(p) {
			t.Fatalf("IsJoinPolicy(%q) = false，已知策略必须为 true", p)
		}
	}
}

func TestIsJoinPolicyRejectsUnknownValues(t *testing.T) {
	t.Parallel()
	for _, p := range []string{
		"", "unknown", "all", "join",
		"All_Settled", "ALL_SETTLED", "First_Succeeded", "AllSucceeded",
		"all-settled", "all succeeded", " all_settled", "all_settled ",
	} {
		if IsJoinPolicy(p) {
			t.Fatalf("IsJoinPolicy(%q) = true，只认 %v", p, joinPolicyWireValues())
		}
	}
}

func TestJoinParamNameIsJoin(t *testing.T) {
	t.Parallel()
	if JoinParamName != "join" {
		t.Fatalf("JoinParamName = %q，期望 %q", JoinParamName, "join")
	}
}

func TestJoinPoliciesSingleSourceOfTruth(t *testing.T) {
	t.Parallel()
	want := joinPolicyWireValues()
	members := make(map[string]bool, len(want))
	for _, p := range want {
		members[p] = true
	}
	for _, p := range JoinPolicies() {
		if !members[p] {
			t.Fatalf("JoinPolicies() 多出 %q，真源只有 %v", p, want)
		}
		if !IsJoinPolicy(p) {
			t.Fatalf("JoinPolicies() 里的 %q 被 IsJoinPolicy 判为未知：列表与判定两份不一致", p)
		}
	}
	for _, p := range append(append([]string{}, want...), "all", "settled", "", "ALL_SETTLED", "first-succeeded") {
		if got, inList := IsJoinPolicy(p), members[p]; got != inList {
			t.Fatalf("IsJoinPolicy(%q) = %v，而它在 JoinPolicies() 里 = %v：列表与判定两份不一致", p, got, inList)
		}
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读 internal/protocol 目录失败: %v", err)
	}
	scanned := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, readErr := os.ReadFile(name)
		if readErr != nil {
			t.Fatalf("读 %s 失败: %v", name, readErr)
		}
		scanned++
		body := stripLineComments(string(raw))
		for _, policy := range want {
			hits := strings.Count(body, strconv.Quote(policy))
			if hits == 0 {
				continue
			}
			if name != "join.go" {
				t.Fatalf("汇聚策略字面量 %q 在 %s 出现 %d 次：真源只能是 join.go 的常量块", policy, name, hits)
			}
			if hits != 1 {
				t.Fatalf("join.go 里 %q 的字面量出现 %d 次，期望 1 次（其余引用走常量）", policy, hits)
			}
		}
	}
	if scanned < 5 {
		t.Fatalf("只扫到 %d 个非测试 .go 文件：扫描面坏了", scanned)
	}
}
