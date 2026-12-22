// Package decisions 是 v4 决策索引的代码侧落点：编号即外键（`@decision` 按它解析），每条指向执行者。
package decisions

const (
	LightweightResourceAPI  = "V4-D1"
	NamespaceVarsScopes     = "V4-D2"
	InstallAdditiveOnly     = "V4-D3"
	SafeExecution           = "V4-D4"
	RuntimeEnvAndCreds      = "V4-D5"
	BoundedRetention        = "V4-D6"
	PushDomainRetired       = "V4-D7"
	ControlledAutoPlacement = "V4-D8"
	// @decision V4-D9
	AgentOperability = "V4-D9"
)

// Implementations 把决策号映射到执行它的文件（相对仓库根）；刻意没有代码落点的决策登记在 NoCodeLanding 并写明理由，两侧与 CONTRACT §0 的双向对账、以及目标文件里的 `@decision <id>` 反向外键都在 decisions_test.go 里判红。
var Implementations = map[string]string{
	LightweightResourceAPI:  "internal/server/api_envelope.go",
	NamespaceVarsScopes:     "internal/store/config.go",
	InstallAdditiveOnly:     "internal/pkgspec/plan.go",
	SafeExecution:           "cmd/anode/internal/runner/runner.go",
	RuntimeEnvAndCreds:      "cmd/anode/internal/execenv/execenv.go",
	BoundedRetention:        "internal/server/capability_gc.go",
	ControlledAutoPlacement: "internal/server/resource_capability.go",
	AgentOperability:        "internal/decisions/decisions.go",
}

var NoCodeLanding = map[string]string{
	PushDomainRetired: "推送域整体退役取决于「代码不存在」而不是某个执行者：删除清单与验证方式在 docs/reports/retire-push.md",
}
