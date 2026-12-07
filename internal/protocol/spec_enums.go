package protocol

// ReasonScope 是封闭码表所属的 wire 域。
//
// 不同域的码表**故意不同**（emit 的剪枝码与 Status 的 reason 各是一张表），所以
// 对账按 scope 分组，不并成一个大集合（#939）。
type ReasonScope string

const (
	ScopeEmitError           ReasonScope = "EmitError"
	ScopeTaskCancelReason    ReasonScope = "TaskCancelFrame.reason"
	ScopeTaskRejectReason    ReasonScope = "TaskRejectFrame.reason"
	ScopeTaskPhase           ReasonScope = "TaskResultFrame.phase"
	ScopeWaitingReason       ReasonScope = "TaskStatus.waitingReason"
	ScopeConditionType       ReasonScope = "CapabilityCondition.type"
	ScopeConditionStatus     ReasonScope = "CapabilityCondition.status"
	ScopeConditionReason     ReasonScope = "CapabilityCondition.reason"
	ScopeUpgradePhase        ReasonScope = "UpgradeStatusFrame.phase"
	ScopeArtifactUploadError ReasonScope = "ArtifactUploadErrorBody.error"
)

// SpecEnum 是「api/ 下的一个 enum 字段 ↔ 一张 Go 词表」的对账单元。
//
// File 是 api/ 下的文件名，Schema 是 components.schemas 的键，Field 是 schema
// properties 下的字段名；Codes 是 Go 侧词表（顺序固定，与 api/ 里的枚举顺序无关）。
type SpecEnum struct {
	Scope  ReasonScope
	File   string
	Schema string
	Field  string
	Codes  []string
}

var specEnumSources = []struct {
	Scope  ReasonScope
	File   string
	Schema string
	Field  string
}{
	{ScopeEmitError, "agent.yaml", "EmitError", "error"},
	{ScopeTaskCancelReason, "agent.yaml", "TaskCancelFrame", "reason"},
	{ScopeTaskRejectReason, "agent.yaml", "TaskRejectFrame", "reason"},
	{ScopeTaskPhase, "agent.yaml", "TaskResultFrame", "phase"},
	{ScopeWaitingReason, "resource.yaml", "TaskStatus", "waitingReason"},
	{ScopeConditionType, "resource.yaml", "CapabilityCondition", "type"},
	{ScopeConditionStatus, "resource.yaml", "CapabilityCondition", "status"},
	{ScopeConditionReason, "resource.yaml", "CapabilityCondition", "reason"},
	{ScopeUpgradePhase, "agent.yaml", "UpgradeStatusFrame", "phase"},
	{ScopeArtifactUploadError, "agent.yaml", "ArtifactUploadErrorBody", "error"},
}

// SpecEnums 返回全部对账单元（码表已填好，调用方可安全修改）。
//
// 这是「api 的 enum」与「Go 词表」之间唯一的映射表：TestSpecEnumsMatchGo 逐组比对，
// 生成器也以它为真源（#939）。
func SpecEnums() []SpecEnum {
	out := make([]SpecEnum, 0, len(specEnumSources))
	for _, src := range specEnumSources {
		out = append(out, SpecEnum{
			Scope:  src.Scope,
			File:   src.File,
			Schema: src.Schema,
			Field:  src.Field,
			Codes:  ReasonCodes(src.Scope),
		})
	}
	return out
}

// ReasonCodes 返回 scope 指定的封闭集合（拷贝，未知 scope 返回 nil）。
func ReasonCodes(scope ReasonScope) []string {
	switch scope {
	case ScopeEmitError:
		return EmitErrorCodes()
	case ScopeTaskCancelReason:
		return TaskCancelReasons()
	case ScopeTaskRejectReason:
		return TaskRejectReasons()
	case ScopeTaskPhase:
		return TaskPhases()
	case ScopeWaitingReason:
		return WaitingReasons()
	case ScopeConditionType:
		return ConditionTypes()
	case ScopeConditionStatus:
		return ConditionStatuses()
	case ScopeConditionReason:
		return ConditionReasonsAll()
	case ScopeUpgradePhase:
		return UpgradeStatusPhases()
	case ScopeArtifactUploadError:
		return ArtifactUploadErrorCodes()
	}
	return nil
}

// ValidReason 报告 code 是否属于 scope 指定的封闭集合。
func ValidReason(scope ReasonScope, code string) bool {
	return containsString(ReasonCodes(scope), code)
}
