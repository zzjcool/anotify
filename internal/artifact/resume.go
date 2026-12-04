package artifact

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/zzjcool/anotify/internal/protocol"
)

// ResumeMode 是「这一跳失败后平台怎么续」（#862）。
type ResumeMode string

const (
	// ResumeModeRerun 用原参数从头重跑一条新任务：只有副作用可重入的能力能声明它。
	ResumeModeRerun ResumeMode = "rerun"
	// ResumeModeFromArtifact 是从上次产物续跑。#862 只把名字占住：解析认它、校验拒绝，
	// 因为「agent 进程能读上次 artifacts」还不存在，认下来就会静默按 rerun 跑。
	ResumeModeFromArtifact ResumeMode = "resume-from-artifact"

	// DefaultResumeMaxRounds 是省略 resume.maxRounds 时的自动续跑轮数。
	DefaultResumeMaxRounds = 1
	// MaxResumeMaxRounds 是自动续跑轮数的上限：再大就不是「外部故障后接着跑」。
	MaxResumeMaxRounds = 10
	// MaxResumePreChecks 是 resume.preCheck 的条数上限。
	MaxResumePreChecks = 8
	// MaxResumePreCheckRunBytes 是单条 preCheck.run 的字节上限。
	MaxResumePreCheckRunBytes = 2048
	// maxResumePreCheckNameLen 是 preCheck.name 的长度上限（findings 里要能显示完整名字）。
	maxResumePreCheckNameLen = 64
)

// Resume 是能力自描述的恢复策略（#862）：哪些失败码允许自动续跑、续跑怎么续、
// 续跑前要满足什么。
//
// 为什么由能力声明而不是平台硬编码：「重跑是否安全」取决于能力的副作用（开 PR /
// 发评论 / 推分支），只有作者知道；review 可以随便重跑，implement 得先确认 PR 还在。
type Resume struct {
	// When 是允许自动续跑的失败码（闭集见 protocol.TaskFailureReasons()）。
	When []string `json:"when"`
	// Mode 是续跑方式；省略/未知都不猜，校验期就报错。
	Mode ResumeMode `json:"mode"`
	// MaxRounds 是自动续跑轮数（≥0，默认 1；0 = 声明了但当前关掉）。
	MaxRounds *int `json:"maxRounds,omitempty"`
	// PreCheck 是续跑前置条件：任一条非零就当作「不该续」，交给 onFailure。
	PreCheck []ResumeCheck `json:"preCheck,omitempty"`
}

// ResumeCheck 是续跑前要满足的一条前置条件。
//
// Run 是 shell 单行命令，与 run.entrypoint 同一沙箱、同一 requires、同一 env（由节点在执行前跑，
// 见 internal/protocol 的 task.dispatch.resume）：平台只拿它的退出码决定续不续 —— 它能做的事
// 入口脚本也能做，所以声明方要自己保证它没有副作用。
type ResumeCheck struct {
	Name string `json:"name"`
	Run  string `json:"run"`
}

// EffectiveMaxRounds 返回生效的自动续跑轮数（省略 → 1）。
func (r *Resume) EffectiveMaxRounds() int {
	if r == nil || r.MaxRounds == nil {
		return DefaultResumeMaxRounds
	}
	return *r.MaxRounds
}

// AllowsReason 报告这个失败码是否允许自动续跑。
func (r *Resume) AllowsReason(reason string) bool {
	if r == nil {
		return false
	}
	for _, allowed := range r.When {
		if allowed == reason {
			return true
		}
	}
	return false
}

// UnmarshalJSON 严格解析 resume：拼错的子键是 resume_invalid，而不是被静默忽略后
// 按默认策略继续跑（那会把「写错策略」变成「照旧中断」或「多续一轮」）。
func (r *Resume) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &fieldError{code: CodeResumeInvalid,
			msg: "lifecycle.resume 必须是对象（{when,mode,maxRounds,preCheck}），实际 " + compactJSON(data)}
	}
	var out Resume
	for key, value := range raw {
		switch key {
		case "when":
			if err := json.Unmarshal(value, &out.When); err != nil {
				return &fieldError{code: CodeResumeInvalid, field: "when",
					msg: "lifecycle.resume.when 必须是失败码字符串数组"}
			}
		case "mode":
			if err := json.Unmarshal(value, &out.Mode); err != nil {
				return &fieldError{code: CodeResumeInvalid, field: "mode",
					msg: "lifecycle.resume.mode 必须是字符串"}
			}
		case "maxRounds":
			if err := json.Unmarshal(value, &out.MaxRounds); err != nil {
				return &fieldError{code: CodeResumeInvalid, field: "maxRounds",
					msg: "lifecycle.resume.maxRounds 必须是整数"}
			}
		case "preCheck":
			if err := json.Unmarshal(value, &out.PreCheck); err != nil {
				return &fieldError{code: CodeResumeInvalid, field: "preCheck",
					msg: "lifecycle.resume.preCheck 必须是 [{name,run}] 数组"}
			}
		default:
			return &fieldError{code: CodeResumeInvalid, field: key,
				msg: fmt.Sprintf("lifecycle.resume 不认识的子键 %q（只有 when / mode / maxRounds / preCheck）", key)}
		}
	}
	*r = out
	return nil
}

// UnmarshalJSON 严格解析单条 preCheck。
func (c *ResumeCheck) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &fieldError{code: CodeResumeInvalid,
			msg: "lifecycle.resume.preCheck 的条目必须是对象（{name,run}），实际 " + compactJSON(data)}
	}
	var out ResumeCheck
	for key, value := range raw {
		switch key {
		case "name":
			if err := json.Unmarshal(value, &out.Name); err != nil {
				return &fieldError{code: CodeResumeInvalid, field: "name",
					msg: "lifecycle.resume.preCheck[].name 必须是字符串"}
			}
		case "run":
			if err := json.Unmarshal(value, &out.Run); err != nil {
				return &fieldError{code: CodeResumeInvalid, field: "run",
					msg: "lifecycle.resume.preCheck[].run 必须是字符串（shell 单行命令）"}
			}
		default:
			return &fieldError{code: CodeResumeInvalid, field: key,
				msg: fmt.Sprintf("lifecycle.resume.preCheck 不认识的子键 %q（只有 name / run）", key)}
		}
	}
	*c = out
	return nil
}

// validateResume 校验 resume 的语义（默认值由 Normalize 补），问题带完整字段路径，
// 让写入期的 400 用 causes[0].field 指到出错的子键（api/resource.yaml 的严格解码段）。
func validateResume(lc *Lifecycle) ([]string, []string) {
	if lc == nil || lc.Resume == nil {
		return nil, nil
	}
	r := lc.Resume
	var p, fields []string
	addAt := func(field, format string, args ...any) {
		p = append(p, CodeResumeInvalid+": "+fmt.Sprintf(format, args...))
		fields = append(fields, field)
	}
	const (
		modeField      = "spec.lifecycle.resume.mode"
		whenField      = "spec.lifecycle.resume.when"
		maxRoundsField = "spec.lifecycle.resume.maxRounds"
		preCheckField  = "spec.lifecycle.resume.preCheck"
	)
	switch r.Mode {
	case ResumeModeRerun:
	case ResumeModeFromArtifact:
		addAt(modeField, "lifecycle.resume.mode=%q 是 #862 预留的名字（从上次 artifacts 续跑），本版只实现 %q",
			ResumeModeFromArtifact, ResumeModeRerun)
	case "":
		addAt(modeField, "lifecycle.resume.mode 必填（本版只有 %q）", ResumeModeRerun)
	default:
		addAt(modeField, "lifecycle.resume.mode=%q 不认识（本版只有 %q）", r.Mode, ResumeModeRerun)
	}
	if len(r.When) == 0 {
		addAt(whenField, "lifecycle.resume.when 不能为空：必须写明哪些失败码允许自动续跑（省略 resume 才是不续）")
	}
	seen := make(map[string]bool, len(r.When))
	for _, reason := range r.When {
		if reason == protocol.ReasonResumePreCheckFailed {
			addAt(whenField, "lifecycle.resume.when 不能包含 %q：前置条件没满足就是这个码，续它等于绕过自己声明的检查",
				protocol.ReasonResumePreCheckFailed)
			continue
		}
		if reason == protocol.ReasonCancelledByUser || reason == protocol.ReasonAbandonedByUser {
			addAt(whenField, "lifecycle.resume.when 不能包含 %q：人主动结束的那一次不自动续跑（续跑只接外部故障）", reason)
			continue
		}
		if !protocol.IsTaskFailureReason(reason) {
			addAt(whenField, "lifecycle.resume.when 里的 %q 不是任务失败码（允许：%v）", reason, protocol.TaskFailureReasons())
			continue
		}
		if seen[reason] {
			addAt(whenField, "lifecycle.resume.when 里的 %q 重复", reason)
		}
		seen[reason] = true
	}
	if rounds := r.EffectiveMaxRounds(); rounds < 0 || rounds > MaxResumeMaxRounds {
		addAt(maxRoundsField, "lifecycle.resume.maxRounds 必须在 0..%d 之间（0 = 关掉自动续跑），实际 %d",
			MaxResumeMaxRounds, rounds)
	}
	if len(r.PreCheck) > MaxResumePreChecks {
		addAt(preCheckField, "lifecycle.resume.preCheck 最多 %d 条，实际 %d", MaxResumePreChecks, len(r.PreCheck))
	}
	names := make(map[string]bool, len(r.PreCheck))
	for i, check := range r.PreCheck {
		field := fmt.Sprintf("%s[%d]", preCheckField, i)
		name := strings.TrimSpace(check.Name)
		switch {
		case name == "":
			addAt(field+".name", "%s.name 不能为空：findings 里要靠它说清是哪条前置条件拦下了续跑", field)
		case len(name) > maxResumePreCheckNameLen:
			addAt(field+".name", "%s.name 最长 %d 字节，实际 %d", field, maxResumePreCheckNameLen, len(name))
		case names[name]:
			addAt(field+".name", "%s.name %q 重复（findings 里分不清是哪条）", field, name)
		}
		names[name] = true
		addResumeRunProblems(addAt, field+".run", check.Run)
	}
	return p, fields
}

// addResumeRunProblems 校验 preCheck.run 的形状：它是 shell 单行命令，不是多行脚本。
//
// 为什么钉死形状：这条命令在节点上以能力自己的身份执行，「形状宽松」就是把
// run.entrypoint 的沙箱纪律打个洞（#862 边界）。
func addResumeRunProblems(addAt func(string, string, ...any), field, run string) {
	switch {
	case strings.TrimSpace(run) == "":
		addAt(field, "%s 不能为空（shell 单行命令）", field)
	case len(run) > MaxResumePreCheckRunBytes:
		addAt(field, "%s 最长 %d 字节，实际 %d", field, MaxResumePreCheckRunBytes, len(run))
	case strings.ContainsRune(run, 0):
		addAt(field, "%s 不能包含 NUL", field)
	case strings.ContainsAny(run, "\n\r"):
		addAt(field, "%s 必须是单行命令（多行前置条件请拆成多条 preCheck，或用 && 串联）", field)
	}
}

// cloneResume 深拷贝 resume（Normalize 不改调用方的结构）。
func cloneResume(r *Resume) *Resume {
	if r == nil {
		return nil
	}
	out := &Resume{Mode: r.Mode}
	out.When = append(make([]string, 0, len(r.When)), r.When...)
	if r.MaxRounds != nil {
		out.MaxRounds = intPtr(*r.MaxRounds)
	}
	if r.PreCheck != nil {
		out.PreCheck = append(make([]ResumeCheck, 0, len(r.PreCheck)), r.PreCheck...)
	}
	return out
}
