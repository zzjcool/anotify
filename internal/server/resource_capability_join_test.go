package server

import (
	"net/http"
	"testing"
)

// TestCapabilityPatchJoin spec.join 的可写/可清路径（#812 review r1 阻断 2）。
func TestCapabilityPatchJoin(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "collect", "#!/bin/sh\nexit 0\n")
	fanout := capabilityBody("fanout", 0, "#!/bin/sh\nexit 0\n")
	fanout["spec"].(map[string]any)["next"] = []string{"collect"}
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), fanout)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create fanout: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rv := func(res map[string]any) string {
		return capString(t, capObject(t, res["metadata"], "metadata"), "resourceVersion")
	}
	joinOf := func(res map[string]any) any {
		return capObject(t, res["spec"], "spec")["join"]
	}
	created := decodeCapJSON(t, rec)

	// 写 join：不再被 immutable_field 拒掉，且不产生新版本 / 不改 digest。
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "fanout", ""), map[string]any{
		"metadata": map[string]any{"resourceVersion": rv(created)},
		"spec":     map[string]any{"join": map[string]any{"policy": "all_settled", "to": "collect", "scope": "subtree"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 写 join: status=%d body=%s", rec.Code, rec.Body.String())
	}
	withJoin := decodeCapJSON(t, rec)
	join := capObject(t, joinOf(withJoin), "spec.join")
	if join["policy"] != "all_settled" || join["to"] != "collect" || join["scope"] != "subtree" {
		t.Fatalf("spec.join = %#v", join)
	}
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "fanout", ""), map[string]any{
		"metadata": map[string]any{"resourceVersion": rv(withJoin)},
		"spec":     map[string]any{"join": map[string]any{"policy": "first_succeeded", "to": "collect", "scope": "subtree"}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("first_succeeded + subtree 应 400: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "join_invalid" {
		t.Fatalf("reason = %q, want join_invalid", got)
	}
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "fanout", ""), map[string]any{
		"metadata": map[string]any{"resourceVersion": rv(withJoin)},
		"spec":     map[string]any{"join": map[string]any{"policy": "all_settled", "to": "collect", "scope": nil}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("join.scope=null 应 400: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "join_invalid" {
		t.Fatalf("reason = %q, want join_invalid", got)
	}
	if got := capNumber(t, capObject(t, withJoin["metadata"], "metadata"), "version"); got != 1 {
		t.Fatalf("改 join 不该长新版本, version=%d", got)
	}

	// 收敛目标不在 next 里 → join_invalid（内容规则仍然生效）。
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "fanout", ""), map[string]any{
		"metadata": map[string]any{"resourceVersion": rv(withJoin)},
		"spec":     map[string]any{"join": map[string]any{"policy": "all_settled", "to": "ghost"}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("join.to 不在 next: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "join_invalid" {
		t.Fatalf("reason = %q, want join_invalid", got)
	}

	// next 去掉收敛目标：必须同时给出 join 决定，缺了就是 400（错误里带一步到位的写法）。
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "fanout", ""), map[string]any{
		"metadata": map[string]any{"resourceVersion": rv(withJoin)},
		"spec":     map[string]any{"next": []string{}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("next 去掉收敛目标却不给 join 决定: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 同一个 PATCH 里改 next + 清 join：一步到位。
	rec = env.do(t, http.MethodPatch, env.capPath(env.nsA, "fanout", ""), map[string]any{
		"metadata": map[string]any{"resourceVersion": rv(withJoin)},
		"spec":     map[string]any{"next": []string{}, "join": nil},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH 同时改 next + 清 join: status=%d body=%s", rec.Code, rec.Body.String())
	}
	cleared := decodeCapJSON(t, rec)
	if cleared["spec"].(map[string]any)["join"] != nil {
		t.Fatalf("join 应被清空, got %#v", cleared["spec"].(map[string]any)["join"])
	}
	if got := capArray(t, capObject(t, cleared["spec"], "spec")["next"], "spec.next"); len(got) != 0 {
		t.Fatalf("spec.next 应清空, got %#v", got)
	}
}

// TestCapabilityCreateJoinDiffersOnReuse 同版本同内容但 join 不同的 create 不静默丢弃声明。
func TestCapabilityCreateJoinDiffersOnReuse(t *testing.T) {
	env := newCapTestEnv(t)
	env.createCapability(t, env.nsA, "collect", "#!/bin/sh\nexit 0\n")
	body := capabilityBody("fanout", 1, "#!/bin/sh\nexit 0\n")
	body["spec"].(map[string]any)["next"] = []string{"collect"}
	body["spec"].(map[string]any)["join"] = map[string]any{"policy": "all_settled", "to": "collect"}
	rec := env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create fanout@1: status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := decodeCapJSON(t, rec)

	body["spec"].(map[string]any)["join"] = map[string]any{"policy": "all_succeeded", "to": "collect"}
	rec = env.do(t, http.MethodPost, env.capPath(env.nsA, "", ""), body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("同版本异 join 应 400: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := capString(t, decodeCapJSON(t, rec), "reason"); got != "routing_differs" {
		t.Fatalf("reason = %q, want routing_differs", got)
	}

	// 被拒的写入没有改任何事实：读回来仍是 all_settled。
	rec = env.do(t, http.MethodGet, env.capPath(env.nsA, "fanout", "")+"?includeBody=true", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get fanout: status=%d body=%s", rec.Code, rec.Body.String())
	}
	join := capObject(t, capObject(t, decodeCapJSON(t, rec)["spec"], "spec")["join"], "spec.join")
	if join["policy"] != "all_settled" {
		t.Fatalf("被拒的 create 改了已存 join: %#v", join)
	}
	if got := capNumber(t, capObject(t, created["metadata"], "metadata"), "version"); got != 1 {
		t.Fatalf("fixture version = %d", got)
	}
}
