// Package artifact 定义「能力产物」（Capability Artifact）的 v4 线上格式、校验与内容寻址标识。
package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/schema"
	"gopkg.in/yaml.v3"
)

const (
	// APIVersion 是本包唯一支持的格式版本。
	APIVersion = "anotify/v1"

	// KindCapability 是唯一支持的 kind。
	KindCapability = "Capability"

	// DigestPrefix 是内容寻址标识的前缀（与容器镜像生态一致）。
	DigestPrefix = "sha256:"

	// MaxFileBytes 是单个文件的体积上限（256 KiB）。
	MaxFileBytes = 256 << 10
	// MaxTotalBytes 是一份产物全部文件的合计上限（1 MiB）。
	MaxTotalBytes = 1 << 20
	// MaxFiles 是一份产物最多的文件数。
	MaxFiles = 255
	// MaxFilePathLen 是产物内相对路径的长度上限。
	MaxFilePathLen = 255
	// MaxNext 是 spec.next 的元素上限（capability.md §2.3）。
	MaxNext = 32
	// MaxRequires 是 requires.commands / requires.values 各自的上限。
	MaxRequires = 16
	// MaxTimeoutSec 是本地执行超时上限（24 小时）。
	MaxTimeoutSec = 86400
	// MaxNameLen 是能力名长度上限（与节点名同口径）。
	MaxNameLen = 63
	// MaxWorkDirLen 是 run.workDir 的长度上限。
	MaxWorkDirLen = 1024
	// MaxResumeRounds 是自动续跑轮数的上限（#862）：再大就是「永不放弃」，只会烧掉链上的额度。
	MaxResumeRounds = 10
	// MaxPreChecks 是 resume.preCheck 的条数上限（每条是一次真实 exec）。
	MaxPreChecks = 8
	// MaxPreCheckRunLen 是单条 preCheck.run 脚本的长度上限。
	MaxPreCheckRunLen = 4096
	// MaxPreCheckNameLen 是 preCheck.name 的长度上限（它会进事件与错误正文）。
	MaxPreCheckNameLen = 64
)

// spec 默认值（capability.md §2.3）。归一化把这些填进产物，所以「省略」与
// 「显式写默认值」是同一份内容、同一个 digest。
const (
	// DefaultMaxAttempts 是总尝试次数（含第一次）。
	DefaultMaxAttempts = 3
	// DefaultResultTTLSec 是结果保留期（7 天）；0 = 永不清理。
	DefaultResultTTLSec = 604800
	// DefaultMaxPerNode 是同一能力在一台节点上的并发预算。
	DefaultMaxPerNode = 1
	// DefaultResumeRounds 是省略 resume.maxRounds 时的自动续跑轮数（#862）。
	DefaultResumeRounds = 1
)

// 问题短码（capability.md §6.1 的封闭集合；BadRequest 是 api-conventions.md §4.2
// 的通用码，用于 §6.1 没有单列码的信封/取值形状错误）。
const (
	// CodeBadRequest 是信封与取值形状的通用写期错误（apiVersion/name/version/
	// params 形状/next 形状/lifecycle 取值）。
	CodeBadRequest = "BadRequest"
	// CodeUnknownField 是未知字段（DisallowUnknownFields / YAML 解析不出）。
	CodeUnknownField = "unknown_field"
	// CodeInvalidYAML 是 YAML 本身解析不了。
	CodeInvalidYAML = "invalid_yaml"
	// CodeKindMismatch 是 kind 不是 Capability。
	CodeKindMismatch = "kind_mismatch"

	CodeEntrypointMissing    = "entrypoint_missing"      // run.entrypoint 缺失（空串）
	CodeEntrypointNotInFiles = "entrypoint_not_in_files" // run.entrypoint 不是 run.files 的一个 key
	CodeEntrypointNoShebang  = "entrypoint_no_shebang"   // 入口文件正文不以 #! 开头
	// CodeFilesInvalid 是 files 的路径形状或限额不合格（写入期不解析符号链接）。
	CodeFilesInvalid = "files_invalid"
	// CodeEnvInvalid 是 env 的键名、保留前缀、PATH 覆盖或 HOME 字面量不合格。
	CodeEnvInvalid = "env_invalid"
	// CodeWorkDirInvalid 是 workDir 超长/含 NUL/不是绝对路径/含 .. 或非常规写法。
	CodeWorkDirInvalid = "workdir_invalid"
	// CodeUndeclaredNeed 是 run.env 引用了 vars.* 却没写进 requires.values。
	CodeUndeclaredNeed = "undeclared_need"
	// CodeUnknownFieldPath 是 fieldPath 不在 README.md 的封闭集合里。
	CodeUnknownFieldPath = "unknown_field_path"
	// CodeNonPathField 是 workDir 引用的 env 值不是目录类事实。
	CodeNonPathField = "non_path_field"
	// CodeUndefinedEnvRef 是 workDir 引用了 run.env 里没声明的名字。
	CodeUndefinedEnvRef = "undefined_env_ref"
	// CodeUndefinedParamRef 是 workDir 引用了 spec.params 里没声明的参数。
	CodeUndefinedParamRef = "undefined_param_ref"
	// CodeConcurrencyInvalid 是 concurrency.maxPerNode < 1 或不是整数。
	CodeConcurrencyInvalid = "concurrency_invalid"
	// CodeJoinInvalid 是 spec.join 不是对象 / 策略不认识 / to 为空或不在 next 里。
	CodeJoinInvalid = "join_invalid"
	// CodeParamEnvCollision 是两个参数名归一后撞同一个 ANOTIFY_PARAM_*。
	CodeParamEnvCollision   = "param_env_collision"
	CodeParamPatternInvalid = "param_pattern_invalid" // pattern 不是字符串 / 编译不过 / 超长
	CodeParamSchemaInvalid  = "param_schema"          // 运行期不可用的形状（type 不是 object 等，#612）
	// CodeRequiresInvalid 是 requires 不是对象 / 元素不合格 / 超上限 / 未知子键。
	CodeRequiresInvalid = "requires_invalid"
	// CodeVersionContentImmutable 是显式同版内容不同（store 判定，本包给辅助）。
	CodeVersionContentImmutable = "version_content_immutable"
)

var (
	namePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	envKeyPattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	varNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	// workDirRefPattern 只认 $(vars.NAME) / $(params.NAME)：其它 $ 写法一律不认。
	workDirRefPattern = regexp.MustCompile(`\$\((vars|params)\.([A-Za-z_][A-Za-z0-9_]*)\)`)
	lockRefPattern    = regexp.MustCompile(`\$\((vars|params)\.([A-Za-z_][A-Za-z0-9_]*)\)`)
)

func IsName(name string) bool { return namePattern.MatchString(name) }

// builtinFieldPaths 是 fieldPath 封闭集合里的内置事实（README.md「fieldPath 封闭
// 集合」）。值是"能不能当 workDir 的最终值"：目录类才允许被 workDir 引用。
//
// vars.<NAME> 不在这张表里：它是开放命名空间（名字由本机/节点默认/ns 默认提供），
// 但同样是目录类。
var builtinFieldPaths = map[string]bool{
	"metadata.name":       false,
	"status.hostIP":       false,
	"status.hostname":     false,
	"status.os":           false,
	"status.arch":         false,
	"status.capacity.cpu": false,
	"status.workRoot":     true,
	"status.homeDir":      true,
}

type Artifact struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       Spec     `json:"spec"`
}

// version 省略（= 0）表示**内容寻址**：按 (name, 执行正文) 复用已有行；显式给就
// 永不折叠。displayName 是纯展示，不进 digest。
type Metadata struct {
	Name        string `json:"name" yaml:"name"`
	Version     int    `json:"version,omitempty" yaml:"version,omitempty"`
	DisplayName string `json:"displayName,omitempty" yaml:"displayName,omitempty"`
}

// Spec 是产物的全部内容。顶层字段严格是这六个（capability.md §2.3）。
//
// 字段声明顺序即 canonical JSON 的字段顺序，顺序参与 digest —— 改动顺序会让所有
// 已有产物的 digest 失效。
type Spec struct {
	// Params 是任务的输入契约（JSON Schema 对象；省略 = {} = 怎么传都过）。
	Params json.RawMessage `json:"params"`
	// Next 是下游引用（`name` 或 `name@version`；省略 = [] = 终端能力）。
	// 它是路由事实，**不参与 foldKey / digest**。
	Next []string `json:"next"`
	Join *Join    `json:"join,omitempty"`
	// Run 是怎么跑（脚本，唯一实现形式）。
	Run Run `json:"run"`
	// Requires 是节点要提供什么。
	Requires Requires `json:"requires"`
	// Lifecycle 是一次运行能活多久、能不能重放。
	Lifecycle Lifecycle `json:"lifecycle"`
	// Concurrency 是这台节点上最多同时跑几个。
	Concurrency Concurrency `json:"concurrency"`
}

// Join 是「扇出之后怎么汇总」：本任务 emit 出去的子任务满足策略后，中枢派发 to，
// 并把成员事实按同名直取传成目标参数 join（protocol.JoinParamName）。
//
// 为什么策略是封闭词表：判据要在终态写入路径上求值，且必须能被 SQL 直接表达（
// 见 internal/store/join.go 的开放判据），自由表达式会退化成在写事务里跑用户逻辑。
type Join struct {
	Policy string `json:"policy"`
	To     string `json:"to"`
}

// UnmarshalJSON 严格解析 join：未知子键与非法形状都是 join_invalid（与 requires 同口径）。
func (j *Join) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &fieldError{code: CodeJoinInvalid,
			msg: "spec.join 必须是对象（{policy,to}），实际 " + compactJSON(data)}
	}
	var out Join
	for key, value := range raw {
		switch key {
		case "policy":
			if err := json.Unmarshal(value, &out.Policy); err != nil {
				return &fieldError{code: CodeJoinInvalid, msg: "spec.join.policy 必须是字符串"}
			}
		case "to":
			if err := json.Unmarshal(value, &out.To); err != nil {
				return &fieldError{code: CodeJoinInvalid, msg: "spec.join.to 必须是字符串"}
			}
		default:
			return &fieldError{code: CodeJoinInvalid,
				msg: fmt.Sprintf("spec.join 不认识的子键 %q（只有 policy / to）", key)}
		}
	}
	*j = out
	return nil
}

type Run struct {
	// Entrypoint 必须是 Files 里的一个 key，且内容以 "#!" 开头（直接 exec，不经 shell）。
	Entrypoint string `json:"entrypoint"`
	// Files 是相对路径 → 文件内容；全部展开进工作目录（0600，入口额外 0700）。
	Files map[string]string `json:"files"`
	// Env 是机器事实的唯一入口：键名就是脚本里的 $NAME，值 = 字面量或 valueFrom。
	Env map[string]EnvValue `json:"env,omitempty"`
	// WorkDir 是执行目录模板：空 = 每次任务一个独立目录；否则绝对路径模板，
	// 可含 $(vars.NAME)（必须 ∈ Env）或 $(params.NAME)（必须 ∈ Params）。
	// 解析后必须是绝对路径、无 ..、已存在（执行前检查）。
	WorkDir string `json:"workDir,omitempty"`
}

// EnvValue 是 env 的一个值：字面量，或 `{valueFrom:{fieldRef:{fieldPath}}}`。
//
// FieldPath 非空 = 引用机器事实（唯一的取值边界）；否则 Value 是字面量。
// 空串本身是合法字面量（"空串就是空串"），所以这里不能用 "" 表示「未设置」。
type EnvValue struct {
	// Value 是字面量值。
	Value string
	// FieldPath 是 k8s 风格的取值路径（封闭集合见 builtinFieldPaths / vars.<NAME>）。
	FieldPath string
}

func (v EnvValue) IsValueFrom() bool { return v.FieldPath != "" }

// envFieldRef / envValueFrom / envRefValue 是 wire 上的 k8s 风格引用形状。
type envFieldRef struct {
	FieldPath string `json:"fieldPath"`
}

type envValueFrom struct {
	FieldRef envFieldRef `json:"fieldRef"`
}

type envRefValue struct {
	ValueFrom envValueFrom `json:"valueFrom"`
}

// MarshalJSON 把 env 值写成 wire 形状：字面量是字符串，引用是 k8s 风格的 valueFrom。
func (v EnvValue) MarshalJSON() ([]byte, error) {
	if v.FieldPath == "" {
		return json.Marshal(v.Value)
	}
	return json.Marshal(envRefValue{ValueFrom: envValueFrom{FieldRef: envFieldRef{FieldPath: v.FieldPath}}})
}

// UnmarshalJSON 解析字面量或 valueFrom 两种形状；严格拒绝其它形状（含数字/布尔/null）：
// env 的值类型是 string（capability.md §2.3），把 `JOBS: 4` 静默转成 "4" 会让「类型
// 写错了」变成「跑起来才发现」。
func (v *EnvValue) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return &fieldError{code: CodeEnvInvalid, msg: "env 值为空"}
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return &fieldError{code: CodeEnvInvalid, msg: "env 字面量不是合法字符串"}
		}
		*v = EnvValue{Value: s}
		return nil
	}
	var ref struct {
		ValueFrom *struct {
			FieldRef *struct {
				FieldPath string `json:"fieldPath"`
			} `json:"fieldRef"`
		} `json:"valueFrom"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ref); err != nil {
		return &fieldError{code: CodeEnvInvalid,
			msg: "env 值必须是字面量字符串或 {valueFrom:{fieldRef:{fieldPath}}}" + unknownKeySuffix(err)}
	}
	if ref.ValueFrom == nil || ref.ValueFrom.FieldRef == nil || ref.ValueFrom.FieldRef.FieldPath == "" {
		return &fieldError{code: CodeEnvInvalid,
			msg: "env 的 valueFrom 必须给出 fieldRef.fieldPath"}
	}
	*v = EnvValue{FieldPath: ref.ValueFrom.FieldRef.FieldPath}
	return nil
}

// Requires 是「节点要提供什么」：要装的命令 + 要能解析出的值。
type Requires struct {
	// Commands 是命令名（节点 LookPath 探测；缺一条 → 该节点不匹配）。
	Commands []string `json:"commands"`
	// Values 是 `vars.<NAME>`（不写来源；解析顺序 local → node → namespace）。
	Values []string `json:"values"`
}

// UnmarshalJSON 严格解析 requires：未知子键是 requires_invalid，而不是被静默忽略。不用
// DisallowUnknownFields：整份 spec 的 "unknown field" 会盖掉「requires 里拼错的键」。
func (r *Requires) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &fieldError{code: CodeRequiresInvalid,
			msg: "requires 必须是对象（{commands,values}），实际 " + compactJSON(data)}
	}
	var out Requires
	for key, value := range raw {
		switch key {
		case "commands":
			if err := json.Unmarshal(value, &out.Commands); err != nil {
				return &fieldError{code: CodeRequiresInvalid, field: "commands", msg: "requires.commands 必须是字符串数组"}
			}
		case "values":
			if err := json.Unmarshal(value, &out.Values); err != nil {
				return &fieldError{code: CodeRequiresInvalid, field: "values", msg: "requires.values 必须是字符串数组"}
			}
		default:
			return &fieldError{code: CodeRequiresInvalid, field: key,
				msg: fmt.Sprintf("requires 不认识的子键 %q（只有 commands / values）", key)}
		}
	}
	*r = out
	return nil
}

// Lifecycle 是一次运行的生命周期（capability.md §2.3）。
//
// 指针字段是"省略 vs 显式"的分界线：maxAttempts 省略 = 3、显式 0 = 非法；
// resultTtlSec 省略 = 604800、显式 0 = 永不清理。用 int 吞掉这个区别就会把
// 「写错了」变成「按默认值跑」。
type Lifecycle struct {
	// Idempotent 是「明确幂等」的事实声明，不参与重试判定（#669）：绝不重跑写 maxAttempts: 1。
	Idempotent bool `json:"idempotent"`
	// MaxAttempts 是总尝试次数（含第一次，≥1，默认 3）。
	MaxAttempts *int `json:"maxAttempts,omitempty"`
	// ResultTTLSec 是结果保留期（秒，≥0，默认 604800；0 = 永不清理）。
	ResultTTLSec *int `json:"resultTtlSec,omitempty"`
	// TimeoutSec 是本地执行超时（从子进程启动起算，0..86400；0 = 不设）。
	TimeoutSec int `json:"timeoutSec"`
	// IdleTimeoutSec 是「无进展」上限（秒，省略 = 节点默认，节点缺省 = 关闭；0 = 关闭）（#700）。
	IdleTimeoutSec *int `json:"idleTimeoutSec,omitempty"`
	// OnFailure 是终态失败的兜底下游（#700）：被 timeout 杀掉的是进程组，脚本回写不了。
	OnFailure *Fallback `json:"onFailure,omitempty"`
	// Resume 是终态失败后自动续跑的自描述策略（#862）；nil = 不自动续跑。
	Resume *Resume `json:"resume,omitempty"`
}

// Resume 是「这一跳终态失败后能不能自动续跑」的自描述策略（#862）。
//
// 为什么写进能力里而不是平台硬编码：重跑是否安全取决于这一跳的副作用（开 PR /
// 发评论 / 推分支），只有作者知道。平台只负责按这份声明执行，不猜。
//
// 省略整段 = 不自动续跑，行为与引入它之前完全一致（fail closed）。
type Resume struct {
	// When 是允许自动续跑的失败码（闭集见 protocol.TaskFailureReasons）。
	//
	// 必填且不得为空：空 = 「任何失败都续跑」，那会把作者没想过的病因
	// （如 files_escape）也当成可重入 —— 该写空的场景是删掉整段 resume。
	When []string `json:"when"`
	// Mode 是恢复方式；省略 = rerun（原参数从头跑）。
	Mode string `json:"mode,omitempty"`
	// MaxRounds 是自动续跑的轮数上限（≥1，默认 1；超了走 onFailure）。
	MaxRounds *int `json:"maxRounds,omitempty"`
	// PreCheck 是续跑前必须全部通过的条件（shell，与 run 同一沙箱、同一 requires）。
	PreCheck []PreCheck `json:"preCheck,omitempty"`
}

// ResumeModeRerun 是唯一已实现的恢复方式：用原任务参数新建一条任务（#862）。
const ResumeModeRerun = "rerun"

// ResumeModeFromArtifact 是**预留**的恢复方式：从上次的 artifacts 接着跑。
//
// 它需要 agent 进程能读到上一次的产物，是另一个更大的话题；写入期直接拒绝而不是
// 静默按 rerun 执行 —— 声明与行为不一致比不支持更危险（#862 边界）。
const ResumeModeFromArtifact = "resume-from-artifact"

// PreCheck 是续跑前的一次条件判定：run 的退出码为 0 才算满足。
type PreCheck struct {
	// Name 是条件的封闭标识（进事件与 findings，人读的是一句话）。
	Name string `json:"name"`
	// Run 是 shell 片段：非零退出 = 条件不满足。
	Run string `json:"run"`
}

func (r *Resume) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &fieldError{code: CodeBadRequest,
			msg: "lifecycle.resume 必须是对象（{when,mode,maxRounds,preCheck}），实际 " + compactJSON(data)}
	}
	var out Resume
	for key, value := range raw {
		switch key {
		case "when":
			if err := json.Unmarshal(value, &out.When); err != nil {
				return &fieldError{code: CodeBadRequest, field: "when", msg: "lifecycle.resume.when 必须是字符串数组"}
			}
		case "mode":
			if err := json.Unmarshal(value, &out.Mode); err != nil {
				return &fieldError{code: CodeBadRequest, field: "mode", msg: "lifecycle.resume.mode 必须是字符串"}
			}
		case "maxRounds":
			var n int
			if err := json.Unmarshal(value, &n); err != nil {
				return &fieldError{code: CodeBadRequest, field: "maxRounds", msg: "lifecycle.resume.maxRounds 必须是整数"}
			}
			out.MaxRounds = &n
		case "preCheck":
			if err := json.Unmarshal(value, &out.PreCheck); err != nil {
				return &fieldError{code: CodeBadRequest, field: "preCheck", msg: "lifecycle.resume.preCheck 必须是 {name,run} 数组"}
			}
		default:
			return &fieldError{code: CodeBadRequest, field: key,
				msg: fmt.Sprintf("lifecycle.resume 不认识的子键 %q（只有 when / mode / maxRounds / preCheck）", key)}
		}
	}
	*r = out
	return nil
}

func (p *PreCheck) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &fieldError{code: CodeBadRequest,
			msg: "lifecycle.resume.preCheck 的每一项必须是对象（{name,run}），实际 " + compactJSON(data)}
	}
	var out PreCheck
	for key, value := range raw {
		switch key {
		case "name":
			if err := json.Unmarshal(value, &out.Name); err != nil {
				return &fieldError{code: CodeBadRequest, field: "name", msg: "lifecycle.resume.preCheck.name 必须是字符串"}
			}
		case "run":
			if err := json.Unmarshal(value, &out.Run); err != nil {
				return &fieldError{code: CodeBadRequest, field: "run", msg: "lifecycle.resume.preCheck.run 必须是字符串"}
			}
		default:
			return &fieldError{code: CodeBadRequest, field: key,
				msg: fmt.Sprintf("lifecycle.resume.preCheck 不认识的子键 %q（只有 name / run）", key)}
		}
	}
	*p = out
	return nil
}

// EffectiveMode 返回生效的恢复方式（省略 → rerun）。
func (r *Resume) EffectiveMode() string {
	if r == nil || r.Mode == "" {
		return ResumeModeRerun
	}
	return r.Mode
}

// EffectiveMaxRounds 返回生效的自动续跑轮数（省略 → 1）。
func (r *Resume) EffectiveMaxRounds() int {
	if r == nil || r.MaxRounds == nil {
		return DefaultResumeRounds
	}
	return *r.MaxRounds
}

// Allows 报告这个失败码是否在 resume.when 里（空 = 不允许，fail closed）。
func (r *Resume) Allows(reason string) bool {
	if r == nil || reason == "" {
		return false
	}
	for _, allowed := range r.When {
		if allowed == reason {
			return true
		}
	}
	return false
}

// EffectiveMaxAttempts 返回生效的总尝试次数（省略 → 3）。
func (l Lifecycle) EffectiveMaxAttempts() int {
	if l.MaxAttempts == nil {
		return DefaultMaxAttempts
	}
	return *l.MaxAttempts
}

// EffectiveResultTTLSec 返回生效的结果保留期（省略 → 604800）。
func (l Lifecycle) EffectiveResultTTLSec() int {
	if l.ResultTTLSec == nil {
		return DefaultResultTTLSec
	}
	return *l.ResultTTLSec
}

// EffectiveTimeoutSec 返回生效的本地执行超时。
func (l Lifecycle) EffectiveTimeoutSec() int { return l.TimeoutSec }

func (l Lifecycle) EffectiveIdleTimeoutSec(nodeDefault int) int {
	if l.IdleTimeoutSec == nil {
		return nodeDefault
	}
	return *l.IdleTimeoutSec
}

type Fallback struct {
	To      string         `json:"to"`
	Params  map[string]any `json:"params,omitempty"`
	Reasons []string       `json:"reasons,omitempty"` // 省略 = 任何失败都触发；零重合不派。
}

func (f *Fallback) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &fieldError{code: CodeBadRequest,
			msg: "lifecycle.onFailure 必须是对象（{to,params}），实际 " + compactJSON(data)}
	}
	var out Fallback
	for key, value := range raw {
		switch key {
		case "to":
			if err := json.Unmarshal(value, &out.To); err != nil {
				return &fieldError{code: CodeBadRequest, field: "to", msg: "lifecycle.onFailure.to 必须是字符串"}
			}
		case "params":
			if err := json.Unmarshal(value, &out.Params); err != nil {
				return &fieldError{code: CodeBadRequest, field: "params", msg: "lifecycle.onFailure.params 必须是 JSON 对象"}
			}
		case "reasons":
			if err := json.Unmarshal(value, &out.Reasons); err != nil {
				return &fieldError{code: CodeBadRequest, field: "reasons", msg: "lifecycle.onFailure.reasons 必须是字符串数组"}
			}
		default:
			return &fieldError{code: CodeBadRequest, field: key,
				msg: fmt.Sprintf("lifecycle.onFailure 不认识的子键 %q（只有 to / params / reasons）", key)}
		}
	}
	*f = out
	return nil
}

// LockMode 是命名资源锁的持有方式。
type LockMode string

// LockScope 是命名资源锁的作用域：node（默认，仅同节点互斥）或 namespace（跨节点同命名空间互斥）。
type LockScope string

const (
	LockExclusive LockMode = "exclusive"
	LockShared    LockMode = "shared"

	LockScopeNode      LockScope = "node"
	LockScopeNamespace LockScope = "namespace"
)

const (
	MaxLocks       = 16
	MaxLockNameLen = 128
)

// Lock 是共享资源锁的一条声明：name 可含 $(vars.NAME) / $(params.NAME) 引用，
// mode 省略 = exclusive，scope 省略 = node。
type Lock struct {
	Name  string    `json:"name"`
	Mode  LockMode  `json:"mode,omitempty"`
	Scope LockScope `json:"scope,omitempty"`
}

// EffectiveScope 返回锁的生效作用域（省略 → node）。
func (l Lock) EffectiveScope() LockScope {
	if l.Scope == "" {
		return LockScopeNode
	}
	return l.Scope
}

// Concurrency 是「这台节点上最多同时跑几个」，以及它要独占或共享哪些节点级资源。
type Concurrency struct {
	// MaxPerNode ≥1（默认 1）。超了不失败：任务停在 waiting_for_slot。
	MaxPerNode *int   `json:"maxPerNode,omitempty"`
	Locks      []Lock `json:"locks,omitempty"`
}

// UnmarshalJSON 严格解析 concurrency：未知子键与非法形状都是 concurrency_invalid。
func (c *Concurrency) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return &fieldError{code: CodeConcurrencyInvalid,
			msg: "concurrency 必须是对象（{maxPerNode, locks}），实际 " + compactJSON(data)}
	}
	var out Concurrency
	for key, value := range raw {
		switch key {
		case "maxPerNode":
			var n int
			if err := json.Unmarshal(value, &n); err != nil {
				return &fieldError{code: CodeConcurrencyInvalid, field: "maxPerNode", msg: "concurrency.maxPerNode 必须是整数"}
			}
			out.MaxPerNode = &n
		case "locks":
			locks, err := parseLocks(value)
			if err != nil {
				return err
			}
			out.Locks = locks
		default:
			return &fieldError{code: CodeConcurrencyInvalid,
				msg: fmt.Sprintf("concurrency 不认识的子键 %q（只有 maxPerNode / locks）", key)}
		}
	}
	*c = out
	return nil
}

// EffectiveMaxPerNode 返回生效的单节点并发预算（省略 → 1）。
func (c Concurrency) EffectiveMaxPerNode() int {
	if c.MaxPerNode == nil {
		return DefaultMaxPerNode
	}
	return *c.MaxPerNode
}

// EffectiveLocks 返回生效的锁声明：mode 省略补 exclusive，scope=node 归一为空（保住存量 digest），
// 同名合并成最强模式（exclusive 胜），按名字排序。
func (c Concurrency) EffectiveLocks() []Lock {
	if len(c.Locks) == 0 {
		return nil
	}
	merged := make(map[string]Lock, len(c.Locks))
	names := make([]string, 0, len(c.Locks))
	for _, l := range c.Locks {
		mode := l.Mode
		if mode == "" {
			mode = LockExclusive
		}
		scope := l.Scope
		if scope == LockScopeNode {
			scope = ""
		}
		if prev, ok := merged[l.Name]; ok {
			if prev.Mode == LockExclusive || mode == LockExclusive {
				prev.Mode = LockExclusive
			}
			if prev.Scope == LockScopeNamespace || scope == LockScopeNamespace {
				prev.Scope = LockScopeNamespace
			}
			merged[l.Name] = prev
			continue
		}
		merged[l.Name] = Lock{Name: l.Name, Mode: mode, Scope: scope}
		names = append(names, l.Name)
	}
	sort.Strings(names)
	out := make([]Lock, 0, len(names))
	for _, name := range names {
		out = append(out, merged[name])
	}
	return out
}

// ExpandLockName 展开 locks[].name 里的 $(vars.NAME)（机器级生效值 > ns 默认值）。
func ExpandLockName(template string, machineVars, namespaceVars map[string]string) string {
	return ExpandLockNameWithParams(template, machineVars, namespaceVars, nil)
}

// ExpandLockNameWithParams 展开 locks[].name 里的 $(vars.NAME) 与 $(params.NAME)；缺失或非标量保留原文。
func ExpandLockNameWithParams(template string, machineVars, namespaceVars map[string]string, params json.RawMessage) string {
	var parsedParams map[string]any
	parsedLoaded := false
	lookupParam := func(name string) (string, bool) {
		if !parsedLoaded {
			parsedLoaded = true
			if len(bytes.TrimSpace(params)) > 0 {
				dec := json.NewDecoder(bytes.NewReader(params))
				dec.UseNumber()
				_ = dec.Decode(&parsedParams)
			}
		}
		if parsedParams == nil {
			return "", false
		}
		raw, ok := parsedParams[name]
		if !ok || raw == nil {
			return "", false
		}
		switch v := raw.(type) {
		case string:
			return v, v != ""
		case json.Number:
			s := v.String()
			return s, s != ""
		case bool:
			return strconv.FormatBool(v), true
		default:
			return "", false
		}
	}
	return lockRefPattern.ReplaceAllStringFunc(template, func(match string) string {
		sub := lockRefPattern.FindStringSubmatch(match)
		kind, name := sub[1], sub[2]
		if kind == "params" {
			if v, ok := lookupParam(name); ok {
				return v
			}
			return match
		}
		if v, ok := machineVars[name]; ok && v != "" {
			return v
		}
		if v, ok := namespaceVars[name]; ok && v != "" {
			return v
		}
		return match
	})
}

// ResolveLocks 展开一组锁声明的 $(vars.NAME)，模式省略补 exclusive。
func ResolveLocks(locks []Lock, machineVars, namespaceVars map[string]string) []Lock {
	return ResolveLocksForTask(locks, machineVars, namespaceVars, nil)
}

// ResolveLocksForTask 展开一组锁声明的 $(vars.NAME) 与 $(params.NAME)（中枢与节点共用同一份语义）。
func ResolveLocksForTask(locks []Lock, machineVars, namespaceVars map[string]string, params json.RawMessage) []Lock {
	if len(locks) == 0 {
		return nil
	}
	out := make([]Lock, 0, len(locks))
	for _, l := range locks {
		mode := l.Mode
		if mode == "" {
			mode = LockExclusive
		}
		scope := l.Scope
		if scope == LockScopeNode {
			scope = ""
		}
		out = append(out, Lock{
			Name:  ExpandLockNameWithParams(l.Name, machineVars, namespaceVars, params),
			Mode:  mode,
			Scope: scope,
		})
	}
	return out
}

// LocksConflict 报告两组资源锁里第一条互斥的锁名（同作用域且同名，任一方 exclusive 即互斥）。
func LocksConflict(a, b []Lock) string {
	if len(a) == 0 || len(b) == 0 {
		return ""
	}
	held := lockModes(a)
	mine := lockModes(b)
	keys := make([]lockKey, 0, len(mine))
	for k := range mine {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].name != keys[j].name {
			return keys[i].name < keys[j].name
		}
		return keys[i].scope < keys[j].scope
	})
	for _, k := range keys {
		other, ok := held[k]
		if !ok {
			continue
		}
		if other == LockExclusive || mine[k] == LockExclusive {
			return k.name
		}
	}
	return ""
}

type lockKey struct {
	scope LockScope
	name  string
}

func lockModes(locks []Lock) map[lockKey]LockMode {
	out := make(map[lockKey]LockMode, len(locks))
	for _, l := range locks {
		mode := l.Mode
		if mode == "" {
			mode = LockExclusive
		}
		k := lockKey{scope: l.EffectiveScope(), name: l.Name}
		if prev, ok := out[k]; ok && prev == LockExclusive {
			continue
		}
		out[k] = mode
	}
	return out
}

func parseLocks(data []byte) ([]Lock, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, &fieldError{code: CodeConcurrencyInvalid,
			msg: "concurrency.locks 必须是对象数组（[{name, mode}]），实际 " + compactJSON(data)}
	}
	if len(items) > MaxLocks {
		return nil, &fieldError{code: CodeConcurrencyInvalid,
			msg: fmt.Sprintf("concurrency.locks 最多 %d 项，实际 %d", MaxLocks, len(items))}
	}
	out := make([]Lock, 0, len(items))
	for i, item := range items {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(item, &raw); err != nil {
			return nil, &fieldError{code: CodeConcurrencyInvalid,
				msg: fmt.Sprintf("concurrency.locks[%d] 必须是对象（{name, mode}），实际 %s", i, compactJSON(item))}
		}
		var lock Lock
		for key, value := range raw {
			switch key {
			case "name":
				if err := json.Unmarshal(value, &lock.Name); err != nil {
					return nil, &fieldError{code: CodeConcurrencyInvalid,
						msg: fmt.Sprintf("concurrency.locks[%d].name 必须是字符串", i)}
				}
			case "mode":
				var mode string
				if err := json.Unmarshal(value, &mode); err != nil {
					return nil, &fieldError{code: CodeConcurrencyInvalid,
						msg: fmt.Sprintf("concurrency.locks[%d].mode 必须是字符串", i)}
				}
				lock.Mode = LockMode(mode)
			case "scope":
				var scope string
				if err := json.Unmarshal(value, &scope); err != nil {
					return nil, &fieldError{code: CodeConcurrencyInvalid,
						msg: fmt.Sprintf("concurrency.locks[%d].scope 必须是字符串", i)}
				}
				lock.Scope = LockScope(scope)
			default:
				return nil, &fieldError{code: CodeConcurrencyInvalid,
					msg: fmt.Sprintf("concurrency.locks[%d] 不认识的子键 %q（只有 name / mode / scope）", i, key)}
			}
		}
		out = append(out, lock)
	}
	seen := make(map[string]struct{}, len(out))
	for i, lock := range out {
		if lock.Name == "" {
			continue
		}
		if _, dup := seen[lock.Name]; dup {
			return nil, &fieldError{code: CodeConcurrencyInvalid,
				msg: fmt.Sprintf("concurrency.locks[%d].name %q 重复（同名即同一份资源，写一条就够）", i, lock.Name)}
		}
		seen[lock.Name] = struct{}{}
	}
	return out, nil
}

// fieldError 是解码期的带码错误：Parse 把它翻译成对应短码，而不是一律 unknown_field。
type fieldError struct {
	code  string
	field string // 相对自身的字段路径（可空，由调用方拼前缀）
	msg   string // 不许拼 encoding/json 原文：它会被原样回给客户端
}

func (e *fieldError) Error() string   { return e.code + ": " + e.msg }
func (e *fieldError) Code() string    { return e.code }
func (e *fieldError) Field() string   { return e.field }
func (e *fieldError) Message() string { return e.msg }

// unknownKeySuffix 把解码器的未知键提成提示：原文（`json: unknown field "x"`）不能回给
// 客户端，但键名对用户有用（#599）。
func unknownKeySuffix(err error) string {
	const marker = `json: unknown field "`
	text := err.Error()
	i := strings.Index(text, marker)
	if i < 0 {
		return ""
	}
	rest := text[i+len(marker):]
	if j := strings.IndexByte(rest, '"'); j > 0 {
		return fmt.Sprintf("（不认识的键 %q）", rest[:j])
	}
	return ""
}

// Error 汇总一份产物上的全部问题。
//
// 一次报全部、不只报第一条：手写 YAML 时用户要的是「哪里全错了」，
// 而不是修一条、再跑一次、再发现下一条。
type Error struct {
	Problems []string
	Fields   []string
}

func (e *Error) Error() string { return strings.Join(e.Problems, "; ") }

// errIfLocated 在 Problems 非空时返回 *Error，并保留 field 与 problem 的平行关系。
func errIfLocated(problems, fields []string) error {
	if len(problems) == 0 {
		return nil
	}
	return &Error{Problems: problems, Fields: fields}
}

// Code 返回第一个问题的机器可读短码（用于 HTTP Status.reason / apply 帧的 reason）。
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) && len(e.Problems) > 0 {
		return ProblemCode(e.Problems[0])
	}
	return "invalid_artifact"
}

// ProblemCode 取**单条**问题文本的机器可读短码（"<短码>: <人话>" 的第一段）。
func ProblemCode(problem string) string {
	if i := strings.Index(problem, ":"); i > 0 {
		return problem[:i]
	}
	return problem
}

// ProblemMessage 取单条问题文本的人话部分（去掉短码前缀）。
func ProblemMessage(problem string) string {
	if i := strings.Index(problem, ":"); i > 0 {
		return strings.TrimSpace(problem[i+1:])
	}
	return problem
}

// Parse 从 YAML 或 JSON 解析一份产物并做完整校验。
//
// YAML 是 JSON 的超集，所以单条路径同时支持两种写法：先解成 map，再转 JSON，
// 最后严格解码进结构体（未知字段是错误——拼错的字段名静默失效比解析失败更难查）。
// 返回的产物是**归一化后**的（默认值已补齐、params 已 canonical），因此
// Parse → MarshalYAML → Parse 的 digest 永远相同。
func Parse(data []byte) (*Artifact, error) {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, &Error{Problems: []string{CodeInvalidYAML + ": " + err.Error()}}
	}
	if raw == nil {
		return nil, &Error{Problems: []string{CodeInvalidYAML + ": 文档为空"}}
	}
	norm, err := json.Marshal(normalizeMaps(raw))
	if err != nil {
		return nil, &Error{Problems: []string{CodeInvalidYAML + ": " + err.Error()}}
	}

	var a Artifact
	dec := json.NewDecoder(bytes.NewReader(norm))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		var fe *fieldError
		if errors.As(err, &fe) {
			return nil, &Error{Problems: []string{fe.Error()}}
		}
		return nil, &Error{Problems: []string{CodeUnknownField + ": " + err.Error()}}
	}

	out, err := Normalize(&a)
	if err != nil {
		return nil, err
	}
	if err := Validate(out); err != nil {
		return nil, err
	}
	return out, nil
}

// normalizeMaps 把 yaml.v3 可能产出的 map[any]any 递归换成 map[string]any。
func normalizeMaps(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = normalizeMaps(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[fmt.Sprint(k)] = normalizeMaps(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = normalizeMaps(val)
		}
		return out
	default:
		return v
	}
}

// canonicalizeJSON 把任意 JSON 归一成「key 有序、无多余空白」的紧凑形式。
func canonicalizeJSON(raw []byte) (json.RawMessage, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}

// Normalize 返回归一化副本（**不修改调用方的对象**）：
//
//   - 省略的默认值补成显式值（所以「省略」与「显式写默认值」是同一份内容）；
//   - params 缺省成 `{}`、next/requires 的空列表补成 `[]`（空列表纪律：不是 null）；
//   - params 归一成 key 有序的紧凑 JSON（digest 与书写顺序无关）。
//
// 只补默认值、不改非法值：显式 `maxPerNode: 0` 归一后仍是 0，由 Validate 拒。
func Normalize(a *Artifact) (*Artifact, error) {
	if a == nil {
		return nil, &Error{Problems: []string{CodeBadRequest + ": 产物为空"}}
	}
	clone := *a
	clone.Spec = cloneSpec(a.Spec)

	params := clone.Spec.Params
	if len(bytes.TrimSpace(params)) == 0 {
		params = json.RawMessage(`{}`)
	}
	canon, err := canonicalizeJSON(params)
	if err != nil {
		return nil, &Error{Problems: []string{CodeBadRequest + ": spec.params 不是合法 JSON: " + err.Error()}}
	}
	clone.Spec.Params = canon
	return &clone, nil
}

// cloneSpec 深拷贝 spec（map / slice / 指针），保证 Normalize 不动调用方。
func cloneSpec(spec Spec) Spec {
	out := spec
	out.Next = append(make([]string, 0, len(spec.Next)), spec.Next...)
	out.Requires = Requires{
		Commands: append(make([]string, 0, len(spec.Requires.Commands)), spec.Requires.Commands...),
		Values:   append(make([]string, 0, len(spec.Requires.Values)), spec.Requires.Values...),
	}
	out.Run = Run{Entrypoint: spec.Run.Entrypoint, WorkDir: spec.Run.WorkDir}
	if spec.Run.Files != nil {
		out.Run.Files = make(map[string]string, len(spec.Run.Files))
		for k, v := range spec.Run.Files {
			out.Run.Files[k] = v
		}
	}
	if spec.Run.Env != nil {
		out.Run.Env = make(map[string]EnvValue, len(spec.Run.Env))
		for k, v := range spec.Run.Env {
			out.Run.Env[k] = v
		}
	}
	if spec.Lifecycle.MaxAttempts == nil {
		out.Lifecycle.MaxAttempts = intPtr(DefaultMaxAttempts)
	} else {
		out.Lifecycle.MaxAttempts = intPtr(*spec.Lifecycle.MaxAttempts)
	}
	if spec.Lifecycle.ResultTTLSec == nil {
		out.Lifecycle.ResultTTLSec = intPtr(DefaultResultTTLSec)
	} else {
		out.Lifecycle.ResultTTLSec = intPtr(*spec.Lifecycle.ResultTTLSec)
	}
	if spec.Concurrency.MaxPerNode == nil {
		out.Concurrency.MaxPerNode = intPtr(DefaultMaxPerNode)
	} else {
		out.Concurrency.MaxPerNode = intPtr(*spec.Concurrency.MaxPerNode)
	}
	out.Concurrency.Locks = spec.Concurrency.EffectiveLocks()
	return out
}

func intPtr(v int) *int { return &v }

// Validate 校验一份产物，返回汇总了**全部**问题的 *Error（或 nil）。
func Validate(a *Artifact) error { return validateArtifact(a, true) }

// ValidateMetadataUpdate 跳过 #612 的 params 可用性判据（只改元数据，不判新写入的内容）。
func ValidateMetadataUpdate(a *Artifact) error { return validateArtifact(a, false) }

// Warnings 返回写入期**非致命**提示（#669）：非幂等 + 预算>1 会重跑；绝不拦写入。
func Warnings(a *Artifact) []string {
	if a == nil {
		return nil
	}
	var out []string
	lc := a.Spec.Lifecycle
	if attempts := lc.EffectiveMaxAttempts(); !lc.Idempotent && attempts > 1 {
		out = append(out, fmt.Sprintf(
			"lifecycle.idempotent=false 且 maxAttempts=%d（含首次）：租约失联会按预算重跑同一次执行，"+
				"非幂等能力重跑可能重复副作用（固定分支名 / 重复推送）；确实不该重跑请写 maxAttempts: 1",
			attempts))
	}
	return out
}

func validateArtifact(a *Artifact, checkParamUsable bool) error {
	if a == nil {
		return &Error{Problems: []string{CodeBadRequest + ": 产物为空"}}
	}
	var p []string
	var fields []string
	add := func(code, format string, args ...any) {
		p = append(p, code+": "+fmt.Sprintf(format, args...))
		fields = append(fields, "")
	}
	addProblems := func(problems []string) {
		for _, problem := range problems {
			p = append(p, problem)
			fields = append(fields, "")
		}
	}
	addLocated := func(problems, located []string) {
		for i, problem := range problems {
			p = append(p, problem)
			field := ""
			if i < len(located) {
				field = located[i]
			}
			fields = append(fields, field)
		}
	}

	if a.APIVersion != APIVersion {
		add(CodeBadRequest, "apiVersion 期望 %q，实际 %q", APIVersion, a.APIVersion)
	}
	if a.Kind != KindCapability {
		add(CodeKindMismatch, "kind 期望 %q，实际 %q", KindCapability, a.Kind)
	}
	if !namePattern.MatchString(a.Metadata.Name) {
		add(CodeBadRequest, "能力名「%s」只能包含小写字母、数字、点、下划线、短横线，"+
			"长度 1..%d，且必须以字母或数字开头", a.Metadata.Name, MaxNameLen)
	}
	if a.Metadata.Version < 0 {
		add(CodeBadRequest, "version 必须 ≥1（省略 = 内容寻址），实际 %d", a.Metadata.Version)
	}

	params, paramProblems := validateParams(a.Spec.Params)
	addProblems(paramProblems)
	patternProblems := validateParamPatterns(a.Spec.Params)
	patternFields := make(map[string]struct{}, len(patternProblems))
	for _, located := range patternProblems {
		p = append(p, located.problem)
		fields = append(fields, located.field)
		patternFields[located.field] = struct{}{}
	}
	if checkParamUsable {
		for _, located := range validateParamSchemaUsable(a.Spec.Params, patternFields) {
			p = append(p, located.problem)
			fields = append(fields, located.field)
		}
	}
	addProblems(validateNext(a.Spec.Next))
	addProblems(validateJoin(a.Spec.Join, a.Spec.Next))
	addProblems(validateRequires(&a.Spec.Requires))
	runProblems, runFields := validateRun(&a.Spec, params)
	addLocated(runProblems, runFields)
	addProblems(validateLifecycle(&a.Spec.Lifecycle))
	addProblems(validateOnFailure(&a.Spec.Lifecycle, a.Spec.Next))
	addProblems(validateResume(&a.Spec.Lifecycle))
	addProblems(validateConcurrency(&a.Spec.Concurrency, &a.Spec.Requires, params))

	return errIfLocated(p, fields)
}

// paramInfo 是校验期从 params schema 里读出来的那点信息。
type paramInfo struct {
	properties map[string]struct{} // 顶层参数名（workDir 的 $(params.X) 只能引用这里）
}

// validateParams 校验 params 是 JSON 对象，并检查 ANOTIFY_PARAM_* 归一撞名。
func validateParams(params json.RawMessage) (paramInfo, []string) {
	info := paramInfo{properties: map[string]struct{}{}}
	var p []string
	add := func(format string, args ...any) {
		p = append(p, CodeBadRequest+": "+fmt.Sprintf(format, args...))
	}
	if len(params) == 0 {
		return info, nil
	}

	var decoded struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(params, &decoded); err != nil {
		add("params 必须是 JSON Schema 对象（省略 = {}）：%s", err.Error())
		return info, p
	}

	// 两个参数名归一后撞同一个 ANOTIFY_PARAM_* → 写入期拒（capability.md §2.3）：
	// 运行期「谁覆盖谁」是隐式的，而隐式行为在排障时永远说不清。
	byEnvName := map[string][]string{}
	for name := range decoded.Properties {
		info.properties[name] = struct{}{}
		envName := protocol.ParamEnvName(name)
		byEnvName[envName] = append(byEnvName[envName], name)
	}
	collisions := make([]string, 0)
	for envName, names := range byEnvName {
		if len(names) > 1 {
			sort.Strings(names)
			collisions = append(collisions,
				fmt.Sprintf("%s（%s）", envName, strings.Join(names, "、")))
		}
	}
	if len(collisions) > 0 {
		sort.Strings(collisions)
		p = append(p, CodeParamEnvCollision+": 参数名归一后撞同一个环境变量："+strings.Join(collisions, "; "))
	}
	return info, p
}

// paramEnvName 保留包内调用形状；归一化只有 protocol 一份实现。
func paramEnvName(name string) string { return protocol.ParamEnvName(name) }

type locatedProblem struct {
	problem string
	field   string
}

func validateParamPatterns(params json.RawMessage) []locatedProblem {
	trimmed := bytes.TrimSpace(params)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil // 形状错误由 validateParams 报，不重复
	}
	node, ok := root.(map[string]any)
	if !ok {
		return nil
	}
	var out []locatedProblem
	var walk func(map[string]any, string)
	walk = func(sch map[string]any, path string) {
		if raw, ok := sch["pattern"]; ok {
			fieldPath := path + ".pattern"
			pattern, isString := raw.(string)
			if !isString {
				out = append(out, locatedProblem{
					problem: CodeParamPatternInvalid + ": " + fieldPath + " 必须是字符串",
					field:   fieldPath,
				})
			} else if _, err := compileParamPattern(pattern); err != nil {
				out = append(out, locatedProblem{
					problem: fmt.Sprintf("%s: %s 不是合法的 RE2 正则 %q：%v",
						CodeParamPatternInvalid, fieldPath, pattern, err),
					field: fieldPath,
				})
			}
		}
		if props, ok := sch["properties"].(map[string]any); ok {
			for _, name := range sortedMapKeys(props) {
				if child, ok := props[name].(map[string]any); ok {
					walk(child, path+".properties."+name)
				}
			}
		}
		if child, ok := sch["additionalProperties"].(map[string]any); ok {
			walk(child, path+".additionalProperties")
		}
		if child, ok := sch["items"].(map[string]any); ok {
			walk(child, path+".items")
		}
		if prefix, ok := sch["prefixItems"].([]any); ok {
			for i, item := range prefix {
				if child, ok := item.(map[string]any); ok {
					walk(child, fmt.Sprintf("%s.prefixItems[%d]", path, i))
				}
			}
		}
	}
	walk(node, "spec.params")
	return out
}

// validateParamSchemaUsable 把运行期不可用的 schema 翻成写入期 400（#612）：分流按
// Keyword 不按路径文本（参数名可以就叫 pattern）；pattern 已报的仍走 #475 的错误码。
func validateParamSchemaUsable(params json.RawMessage, reported map[string]struct{}) []locatedProblem {
	if len(bytes.TrimSpace(params)) == 0 {
		return nil
	}
	_, problems := schema.ParseParams(params)
	out := make([]locatedProblem, 0, len(problems))
	for _, problem := range problems {
		if problem.Path == "" { // 根问题（不是对象）由 validateParams 报（同一件事不报两遍）
			continue
		}
		field := "spec.params." + problem.Path
		if problem.Keyword == schema.KeywordPattern {
			if _, ok := reported[field]; ok {
				continue
			}
		}
		out = append(out, locatedProblem{
			problem: CodeParamSchemaInvalid + ": " + problem.Msg,
			field:   field,
		})
	}
	return out
}

const maxParamPatternLen = 1024

func compileParamPattern(pattern string) (*regexp.Regexp, error) {
	if len(pattern) > maxParamPatternLen {
		return nil, fmt.Errorf("pattern 长度 %d 字节，超过上限 %d", len(pattern), maxParamPatternLen)
	}
	return regexp.Compile(pattern)
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// validateNext 校验 spec.next 的形状（≤32 个，`name` 或 `name@version`）。
//
// 名字能不能解析（目标是否存在）是**写入路径**的事（单建报 unknown_target，
// 预案 install 允许先装上游），不是本包的静态校验。
func validateNext(next []string) []string {
	var p []string
	add := func(format string, args ...any) {
		p = append(p, CodeBadRequest+": "+fmt.Sprintf(format, args...))
	}
	if len(next) > MaxNext {
		add("spec.next 最多 %d 个下游，实际 %d", MaxNext, len(next))
	}
	for _, ref := range next {
		name, version, hasVersion := splitRef(ref)
		if name == "" {
			add("spec.next 的元素 %q 为空：必须是 name 或 name@version", ref)
			continue
		}
		if !namePattern.MatchString(name) {
			add("spec.next 的元素 %q：能力名不合法（%s）", ref, namePattern.String())
			continue
		}
		if !hasVersion {
			continue
		}
		if version < 1 {
			add("spec.next 的元素 %q：@version 必须是 ≥1 的整数", ref)
		}
	}
	return p
}

func validateJoin(j *Join, next []string) []string {
	if j == nil {
		return nil
	}
	add := func(format string, args ...any) []string {
		return []string{CodeJoinInvalid + ": " + fmt.Sprintf(format, args...)}
	}
	if !protocol.IsJoinPolicy(j.Policy) {
		return add("spec.join.policy 必须是 %v 之一，实际 %q", protocol.JoinPolicies(), j.Policy)
	}
	to := strings.TrimSpace(j.To)
	if to == "" {
		return add("spec.join.to 不能为空：必须写一个本能力的下游名字")
	}
	name, _, _ := splitRef(to)
	for _, ref := range next {
		if declared, _, _ := splitRef(ref); declared == name && name != "" {
			return nil
		}
	}
	return add("spec.join.to %q 不在 spec.next %v 里", j.To, next)
}

// splitRef 拆 `name@version`（没有 @ 时 hasVersion=false）。
//
// 只拆最后一个 @：能力名正则里没有 @，所以位置唯一；版本不是整数时 version=0
// 交由调用方报错。
func splitRef(ref string) (name string, version int, hasVersion bool) {
	i := strings.LastIndexByte(ref, '@')
	if i < 0 {
		return ref, 0, false
	}
	v, err := strconv.Atoi(ref[i+1:])
	if err != nil {
		return ref[:i], 0, true
	}
	return ref[:i], v, true
}

// validateRequires 校验 requires（capability.md §2.3：各 ≤16、values 形状固定）。
func validateRequires(req *Requires) []string {
	var p []string
	add := func(format string, args ...any) {
		p = append(p, CodeRequiresInvalid+": "+fmt.Sprintf(format, args...))
	}
	if len(req.Commands) > MaxRequires {
		add("requires.commands 最多 %d 项，实际 %d", MaxRequires, len(req.Commands))
	}
	for _, cmd := range req.Commands {
		if cmd == "" {
			add("requires.commands 含空命令名")
			continue
		}
		if strings.Contains(cmd, `\`) {
			add("requires.commands 的命令名 %q 含反斜杠（只接受命令名，不接受路径）", cmd)
		}
		if strings.ContainsRune(cmd, 0) {
			add("requires.commands 的命令名 %q 含 NUL 字节", cmd)
		}
	}
	if len(req.Values) > MaxRequires {
		add("requires.values 最多 %d 项，实际 %d", MaxRequires, len(req.Values))
	}
	for _, value := range req.Values {
		name, ok := trimVarPrefix(value)
		if !ok || !varNamePattern.MatchString(name) {
			add("requires.values 的元素 %q 必须是 vars.<NAME>（NAME 匹配 %s）",
				value, varNamePattern.String())
		}
	}
	return p
}

// varsFieldPathPrefix 是节点变量 fieldPath 的前缀（`vars.<NAME>`，NAME 由本机/节点默认/ns 默认提供）。
const varsFieldPathPrefix = "vars."

// trimVarPrefix 把 `vars.<NAME>` 拆出 NAME（不是 vars. 前缀时 ok=false）。
func trimVarPrefix(fieldPath string) (string, bool) {
	if !strings.HasPrefix(fieldPath, varsFieldPathPrefix) {
		return "", false
	}
	return strings.TrimPrefix(fieldPath, varsFieldPathPrefix), true
}

// validateRun 校验 run：files / entrypoint / env / workDir。
// 第二个返回值与 problems 平行：能定位到字段的问题给 field（供 details.causes[]）。
func validateRun(spec *Spec, params paramInfo) ([]string, []string) {
	run := &spec.Run
	var p []string
	var fields []string
	add := func(code, format string, args ...any) {
		p = append(p, code+": "+fmt.Sprintf(format, args...))
		fields = append(fields, "")
	}
	addAt := func(field, code, format string, args ...any) {
		p = append(p, code+": "+fmt.Sprintf(format, args...))
		fields = append(fields, field)
	}

	// files：路径形状 + 限额。写入期**只校验字符串/限额**，不解析符号链接
	// （真实边界在执行前查，越界是运行期 files_escape）。
	paths := make([]string, 0, len(run.Files))
	for name := range run.Files {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	if len(run.Files) == 0 {
		add(CodeFilesInvalid, "run.files 至少要有一个文件")
	}
	if len(run.Files) > MaxFiles {
		add(CodeFilesInvalid, "run.files 最多 %d 个文件，实际 %d", MaxFiles, len(run.Files))
	}
	var total int
	for _, name := range paths {
		body := run.Files[name]
		if msg := filePathProblem(name); msg != "" {
			add(CodeFilesInvalid, "%s", msg)
			continue
		}
		if len(body) > MaxFileBytes {
			add(CodeFilesInvalid, "文件 %q 有 %d 字节，单文件上限 %d", name, len(body), MaxFileBytes)
		}
		total += len(body)
	}
	if total > MaxTotalBytes {
		add(CodeFilesInvalid, "run.files 合计 %d 字节，上限 %d", total, MaxTotalBytes)
	}

	// entrypoint：必须在 files 里，且以 #! 开头。
	const entrypointField = "spec.run.entrypoint"
	if run.Entrypoint == "" {
		addAt(entrypointField, CodeEntrypointMissing, "run.entrypoint 必填（必须是 files 里的一个 key）")
	} else if body, ok := run.Files[run.Entrypoint]; !ok {
		addAt(entrypointField, CodeEntrypointNotInFiles, "run.entrypoint %q 不在 files 里", run.Entrypoint)
	} else if !strings.HasPrefix(body, "#!") {
		addAt(entrypointField, CodeEntrypointNoShebang, "入口文件 %q 必须以 #! 开头（执行方式是直接 exec，不经 shell）",
			run.Entrypoint)
	}

	for _, problem := range validateEnv(run, &spec.Requires) {
		p = append(p, problem)
		fields = append(fields, "")
	}
	for _, problem := range validateWorkDir(run, params) {
		p = append(p, problem)
		fields = append(fields, "")
	}
	return p, fields
}

// filePathProblem 校验产物体内的相对路径，返回空串表示合法。
func filePathProblem(name string) string {
	if name == "" {
		return "文件路径不能为空"
	}
	if len(name) > MaxFilePathLen {
		return fmt.Sprintf("文件路径 %q 超过 %d 字符", name, MaxFilePathLen)
	}
	if strings.ContainsRune(name, 0) {
		return fmt.Sprintf("文件路径 %q 含 NUL 字节", name)
	}
	if strings.Contains(name, `\`) {
		return fmt.Sprintf("文件路径 %q 含反斜杠（只接受 / 分隔的 POSIX 相对路径）", name)
	}
	if path.IsAbs(name) {
		return fmt.Sprintf("文件路径 %q 必须是相对路径", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" {
			return fmt.Sprintf("文件路径 %q 含空路径段", name)
		}
		if seg == "." || seg == ".." {
			return fmt.Sprintf("文件路径 %q 含 %q 路径段", name, seg)
		}
	}
	return ""
}

func validateEnv(run *Run, req *Requires) []string {
	var p []string
	add := func(code, format string, args ...any) {
		p = append(p, code+": "+fmt.Sprintf(format, args...))
	}
	declared := make(map[string]struct{}, len(req.Values))
	for _, v := range req.Values {
		declared[v] = struct{}{}
	}

	keys := make([]string, 0, len(run.Env))
	for k := range run.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		value := run.Env[k]
		if !envKeyPattern.MatchString(k) {
			add(CodeEnvInvalid, "环境变量名 %q 不合法（只能包含字母、数字、下划线，且不能以数字开头）", k)
			continue
		}
		if strings.HasPrefix(k, "ANOTIFY_") {
			add(CodeEnvInvalid, "环境变量名 %q 属于契约变量（ANOTIFY_ 开头），产物不得覆盖", k)
			continue
		}
		if k == "PATH" {
			// PATH 取 anode 守护进程启动时的基线，探测与执行同一份；本轮不支持覆盖。
			add(CodeEnvInvalid, "不得在 run.env 里覆盖 PATH（任务 PATH = 节点启动基线，%s）", k)
			continue
		}
		if !value.IsValueFrom() {
			if k == "HOME" && !filepath.IsAbs(value.Value) {
				add(CodeEnvInvalid, "HOME 的字面量必须是绝对路径，实际 %q", value.Value)
			}
			continue
		}
		// valueFrom：fieldPath 必须是封闭集合里的名字；vars.* 必须写进 requires.values。
		if !isKnownFieldPath(value.FieldPath) {
			add(CodeUnknownFieldPath, "fieldPath %q 不在封闭集合里（%s / vars.<NAME>）",
				value.FieldPath, "metadata.* / status.*")
			continue
		}
		if _, isVar := trimVarPrefix(value.FieldPath); isVar {
			if _, ok := declared[value.FieldPath]; !ok {
				add(CodeUndeclaredNeed, "run.env 的 %s 引用了 %s，但没写进 spec.requires.values",
					k, value.FieldPath)
			}
		}
	}
	return p
}

// isKnownFieldPath 报告 fieldPath 是否属于 README.md 的封闭集合。
func isKnownFieldPath(fieldPath string) bool {
	if _, ok := builtinFieldPaths[fieldPath]; ok {
		return true
	}
	if name, ok := trimVarPrefix(fieldPath); ok {
		return varNamePattern.MatchString(name)
	}
	return false
}

// isDirFieldPath 报告一个 fieldPath 的值是否属于「目录类」（能当 workDir 的最终值）。
func isDirFieldPath(fieldPath string) bool {
	if _, isVar := trimVarPrefix(fieldPath); isVar {
		return true
	}
	dir, ok := builtinFieldPaths[fieldPath]
	return ok && dir
}

// validateWorkDir 校验 run.workDir 的模板形状。
//
// 只做**静态**校验：解析后的目录存不存在、是不是目录、软链是否越界只有节点知道
// （workdir_unavailable / files_escape 是执行层的事）。
func validateWorkDir(run *Run, params paramInfo) []string {
	dir := run.WorkDir
	var p []string
	addCode := func(code, format string, args ...any) {
		p = append(p, code+": "+fmt.Sprintf(format, args...))
	}
	add := func(format string, args ...any) {
		addCode(CodeWorkDirInvalid, format, args...)
	}
	if dir == "" {
		return nil
	}
	if len(dir) > MaxWorkDirLen {
		add("run.workDir 有 %d 字节，上限 %d", len(dir), MaxWorkDirLen)
		return p
	}
	if strings.ContainsRune(dir, 0) {
		add("run.workDir %q 含 NUL 字节", dir)
		return p
	}
	if strings.HasPrefix(dir, "~") {
		add("run.workDir 不支持 ~ 写法（家目录也是机器事实：用 fieldPath status.homeDir）")
		return p
	}

	matches := workDirRefPattern.FindAllStringSubmatchIndex(dir, -1)
	if len(matches) == 0 {
		if !strings.HasPrefix(dir, "/") {
			add("run.workDir 必须是绝对路径或 $(vars.X)/$(params.X) 模板，实际 %q"+
				"（留空 = 每次任务一个独立目录）", dir)
			return p
		}
		return append(p, workDirLiteralProblems(dir)...)
	}

	// 字面量前缀：模板以引用开头（引用值本身可能是绝对路径）或者以 / 开头。
	if matches[0][0] != 0 && !strings.HasPrefix(dir[:matches[0][0]], "/") {
		add("run.workDir 必须以绝对路径或 $(vars.X)/$(params.X) 开头，实际 %q", dir)
	}
	cursor := 0
	for _, m := range matches {
		literal := dir[cursor:m[0]]
		if strings.Contains(literal, "$") {
			add("run.workDir 只接受 $(vars.X) / $(params.X)，实际 %q", dir)
			return p
		}
		p = append(p, workDirLiteralProblems(literal)...)
		kind, name := dir[m[2]:m[3]], dir[m[4]:m[5]]
		switch kind {
		case "vars":
			value, ok := run.Env[name]
			if !ok {
				addCode(CodeUndefinedEnvRef, "run.workDir 引用了 $(vars.%s)，但 run.env 里没有声明 %s",
					name, name)
			} else if value.IsValueFrom() && !isDirFieldPath(value.FieldPath) {
				addCode(CodeNonPathField, "run.workDir 引用了 $(vars.%s)，但它指向 %s（标量，不是目录类事实）",
					name, value.FieldPath)
			}
		case "params":
			if _, ok := params.properties[name]; !ok {
				addCode(CodeUndefinedParamRef, "run.workDir 引用了 $(params.%s)，但 spec.params 里没有声明这个参数", name)
			}
		}
		cursor = m[1]
	}
	if tail := dir[cursor:]; strings.Contains(tail, "$") {
		add("run.workDir 只接受 $(vars.X) / $(params.X)，实际 %q", dir)
	}
	p = append(p, workDirLiteralProblems(dir[cursor:])...)
	return p
}

// workDirLiteralProblems 校验 workDir 里的一段字面量：不含 NUL 外的怪异段
// （空段 / "." / ".."），且不含未解析的 $。
func workDirLiteralProblems(literal string) []string {
	if literal == "" || literal == "/" {
		return nil
	}
	var p []string
	add := func(format string, args ...any) {
		p = append(p, CodeWorkDirInvalid+": "+fmt.Sprintf(format, args...))
	}
	if strings.Contains(literal, "//") {
		add("run.workDir %q 含连续斜杠（空路径段）", literal)
	}
	for _, seg := range strings.Split(literal, "/") {
		switch seg {
		case "..":
			add("run.workDir %q 含 \"..\" 路径段", literal)
		case ".":
			add("run.workDir %q 含 \".\" 路径段", literal)
		}
	}
	return p
}

// validateLifecycle 校验 lifecycle 的取值（默认值由 Normalize 补）。
func validateLifecycle(lc *Lifecycle) []string {
	var p []string
	add := func(format string, args ...any) {
		p = append(p, CodeBadRequest+": "+fmt.Sprintf(format, args...))
	}
	if lc.MaxAttempts != nil && *lc.MaxAttempts < 1 {
		add("lifecycle.maxAttempts 必须 ≥1（总尝试次数含第一次），实际 %d", *lc.MaxAttempts)
	}
	if lc.ResultTTLSec != nil && *lc.ResultTTLSec < 0 {
		add("lifecycle.resultTtlSec 必须 ≥0（0 = 永不清理），实际 %d", *lc.ResultTTLSec)
	}
	if lc.TimeoutSec < 0 || lc.TimeoutSec > MaxTimeoutSec {
		add("lifecycle.timeoutSec 必须在 0..%d 之间（0 = 不设本地执行超时），实际 %d",
			MaxTimeoutSec, lc.TimeoutSec)
	}
	if lc.IdleTimeoutSec != nil && (*lc.IdleTimeoutSec < 0 || *lc.IdleTimeoutSec > MaxTimeoutSec) {
		add("lifecycle.idleTimeoutSec 必须在 0..%d 之间（0 = 关闭无进展判据），实际 %d",
			MaxTimeoutSec, *lc.IdleTimeoutSec)
	}
	return p
}

func validateOnFailure(lc *Lifecycle, next []string) []string {
	if lc == nil || lc.OnFailure == nil {
		return nil
	}
	var p []string
	add := func(format string, args ...any) {
		p = append(p, CodeBadRequest+": "+fmt.Sprintf(format, args...))
	}
	to := strings.TrimSpace(lc.OnFailure.To)
	if to == "" {
		return append(p, CodeBadRequest+": lifecycle.onFailure.to 不能为空：必须是 spec.next 里的下游引用")
	}
	if strings.Contains(to, "$(") {
		return append(p, CodeBadRequest+": lifecycle.onFailure.to 是静态声明，不能写模板（实际 "+to+"）")
	}
	if _, declared := schema.DeclaredRef(next, to); !declared {
		add("lifecycle.onFailure.to %q 不在 spec.next (%v) 里", to, next)
	}
	for name, value := range lc.OnFailure.Params {
		if s, ok := value.(string); ok && strings.Contains(s, "$(") {
			add("lifecycle.onFailure.params.%s 只能是字面值（实际 %q）：上下文由父任务 params 带过来", name, s)
		}
	}
	seen := make(map[string]bool, len(lc.OnFailure.Reasons))
	for _, reason := range lc.OnFailure.Reasons {
		if !protocol.IsTaskFailureReason(reason) {
			add("lifecycle.onFailure.reasons 里的 %q 不是任务失败码（允许：%v）",
				reason, protocol.TaskFailureReasons())
			continue
		}
		if seen[reason] {
			add("lifecycle.onFailure.reasons 里的 %q 重复", reason)
		}
		seen[reason] = true
	}
	return p
}

// validateResume 校验 lifecycle.resume 的形状（#862）：声明与平台行为必须一一对应。
//
// 拒绝得比 onFailure 严：兜底只是多派一条下游，续跑是**再来一次真实执行**，声明错
// 就会烧掉额度甚至重复副作用。
func validateResume(lc *Lifecycle) []string {
	if lc == nil || lc.Resume == nil {
		return nil
	}
	resume := lc.Resume
	var p []string
	add := func(format string, args ...any) {
		p = append(p, CodeBadRequest+": "+fmt.Sprintf(format, args...))
	}
	if len(resume.When) == 0 {
		add("lifecycle.resume.when 不能为空：必须显式列出允许续跑的失败码（想禁止续跑就删掉整段 resume）")
	}
	seen := make(map[string]bool, len(resume.When))
	for _, reason := range resume.When {
		if !protocol.IsTaskFailureReason(reason) {
			add("lifecycle.resume.when 里的 %q 不是任务失败码（允许：%v）", reason, protocol.TaskFailureReasons())
			continue
		}
		if seen[reason] {
			add("lifecycle.resume.when 里的 %q 重复", reason)
		}
		seen[reason] = true
	}
	switch resume.Mode {
	case "", ResumeModeRerun:
	case ResumeModeFromArtifact:
		add("lifecycle.resume.mode %q 还没实现（#862 只做 %q）：不要声明一个平台不会照做的恢复方式",
			ResumeModeFromArtifact, ResumeModeRerun)
	default:
		add("lifecycle.resume.mode %q 不认识（只有 %q）", resume.Mode, ResumeModeRerun)
	}
	if resume.MaxRounds != nil && (*resume.MaxRounds < 1 || *resume.MaxRounds > MaxResumeRounds) {
		add("lifecycle.resume.maxRounds 必须在 1..%d 之间（省略 = %d），实际 %d",
			MaxResumeRounds, DefaultResumeRounds, *resume.MaxRounds)
	}
	if len(resume.PreCheck) > MaxPreChecks {
		add("lifecycle.resume.preCheck 最多 %d 条，实际 %d", MaxPreChecks, len(resume.PreCheck))
	}
	byName := make(map[string]bool, len(resume.PreCheck))
	for i, check := range resume.PreCheck {
		name := strings.TrimSpace(check.Name)
		if name == "" {
			add("lifecycle.resume.preCheck[%d].name 不能为空（它会进事件与 findings）", i)
		} else if len(name) > MaxPreCheckNameLen {
			add("lifecycle.resume.preCheck[%d].name 超过 %d 字节", i, MaxPreCheckNameLen)
		} else if byName[name] {
			add("lifecycle.resume.preCheck 的 name %q 重复", name)
		} else {
			byName[name] = true
		}
		if strings.TrimSpace(check.Run) == "" {
			add("lifecycle.resume.preCheck[%d].run 不能为空（非零退出 = 不续跑）", i)
		} else if len(check.Run) > MaxPreCheckRunLen {
			add("lifecycle.resume.preCheck[%d].run 超过 %d 字节", i, MaxPreCheckRunLen)
		} else if strings.Contains(check.Run, "$(payload.") || strings.Contains(check.Run, "$(params.") ||
			strings.Contains(check.Run, "$(vars.") {
			add("lifecycle.resume.preCheck[%d].run 是 shell，不是模板：$() 只当命令行用，参数请从环境变量读", i)
		}
	}
	return p
}

func MissingFallbackParams(parentParams, targetParams json.RawMessage, declared map[string]any) []string {
	down, problems := schema.ParseParams(targetParams)
	if down.Permissive || len(problems) > 0 {
		return nil
	}
	parent, problems := schema.ParseParams(parentParams)
	if parent.Permissive || len(problems) > 0 {
		return nil
	}
	available := make(map[string]bool, len(parent.Properties)+len(declared))
	for name, prop := range parent.Properties {
		if parent.Required[name] || prop.HasDefault {
			available[name] = true
		}
	}
	for name := range declared {
		available[name] = true
	}
	var missing []string
	for name := range down.Required {
		if !available[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	return missing
}

func validateConcurrency(c *Concurrency, req *Requires, params paramInfo) []string {
	var p []string
	if c.MaxPerNode != nil && *c.MaxPerNode < 1 {
		p = append(p, fmt.Sprintf("%s: concurrency.maxPerNode 必须 ≥1，实际 %d",
			CodeConcurrencyInvalid, *c.MaxPerNode))
	}
	declared := make(map[string]struct{}, len(req.Values))
	for _, v := range req.Values {
		declared[v] = struct{}{}
	}
	for i, l := range c.Locks {
		if l.Name == "" {
			p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].name 不能为空", CodeConcurrencyInvalid, i))
			continue
		}
		if len(l.Name) > MaxLockNameLen {
			p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].name 最多 %d 字节，实际 %d",
				CodeConcurrencyInvalid, i, MaxLockNameLen, len(l.Name)))
		}
		if strings.ContainsRune(l.Name, 0) || strings.ContainsAny(l.Name, "\r\n") {
			p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].name 不得含 NUL 或换行", CodeConcurrencyInvalid, i))
		}
		switch l.Mode {
		case "", LockExclusive, LockShared:
		default:
			p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].mode 只能是 exclusive 或 shared，实际 %q",
				CodeConcurrencyInvalid, i, l.Mode))
		}
		switch l.Scope {
		case "", LockScopeNode, LockScopeNamespace:
		default:
			p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].scope 只能是 node 或 namespace，实际 %q",
				CodeConcurrencyInvalid, i, l.Scope))
		}
		for _, m := range lockRefPattern.FindAllStringSubmatch(l.Name, -1) {
			kind, name := m[1], m[2]
			if kind == "vars" {
				if !varNamePattern.MatchString(name) {
					p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].name 的 vars.%s 名字不合法",
						CodeConcurrencyInvalid, i, name))
					continue
				}
				field := "vars." + name
				if _, ok := declared[field]; !ok {
					p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].name 引用了 %s，但没写进 spec.requires.values",
						CodeUndeclaredNeed, i, field))
				}
			} else if _, ok := params.properties[name]; !ok {
				p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].name 引用了 $(params.%s)，但 spec.params 里没有声明这个参数",
					CodeUndefinedParamRef, i, name))
			}
		}
		if stray := lockRefPattern.ReplaceAllString(l.Name, ""); strings.Contains(stray, "$(") {
			p = append(p, fmt.Sprintf("%s: concurrency.locks[%d].name 只接受 $(vars.NAME) / $(params.NAME) 引用，实际 %q",
				CodeConcurrencyInvalid, i, l.Name))
		}
	}
	return p
}

// IsDirClassFieldPath 报告 fieldPath 是否是目录类机器事实（vars.* 或内置目录事实）。
func IsDirClassFieldPath(fieldPath string) bool {
	if strings.HasPrefix(fieldPath, varsFieldPathPrefix) {
		return true
	}
	return builtinFieldPaths[fieldPath]
}

// ValidateConcurrencyIsolation 是写入期判据（#737）：并发 >1 时要求每个任务有独立执行根。
// 不进 Validate（节点取旧产物、安装已发布的包不能因升级失败），调用点在 store 与 playbook 发布期。
func ValidateConcurrencyIsolation(spec *Spec) error {
	if spec == nil {
		return nil
	}
	n := spec.Concurrency.EffectiveMaxPerNode()
	if n <= 1 {
		return nil
	}
	evidence := ConcurrencyIsolation(n, spec.Run.WorkDir, DirClassEnvNames(spec.Run.Env),
		spec.Run.Files[spec.Run.Entrypoint])
	if evidence == "" {
		return nil
	}
	return &Error{
		Problems: []string{fmt.Sprintf("%s: concurrency.maxPerNode = %d，但 %s"+
			"—— 同一节点上这个能力的每个任务都会落在同一个执行目录里；并发只限流、不提供隔离，"+
			"两个任务会在同一棵检出上切分支（#737）。要么把 maxPerNode 改成 1，"+
			"要么让每个任务有自己的目录（留空 run.workDir，且脚本不要把节点目录当工作目录）",
			CodeConcurrencyInvalid, n, evidence)},
		Fields: []string{"spec.concurrency.maxPerNode"},
	}
}

// DirClassEnvNames 返回 run.env 里由目录类机器事实提供的变量名（有序，错误文本才稳定）。
func DirClassEnvNames(env map[string]EnvValue) []string {
	names := make([]string, 0, len(env))
	for name, v := range env {
		if v.IsValueFrom() && IsDirClassFieldPath(v.FieldPath) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// ConcurrencyIsolation 是判据本体：返回共享执行根的证据（空串 = 没有可证明的共享）。
// $(params.X) 与「只读了机器事实」放行 —— 目录按参数分槽，读写从正文看不出来。
func ConcurrencyIsolation(maxPerNode int, workDir string, dirEnv []string, script string) string {
	if maxPerNode <= 1 {
		return ""
	}
	if wd := strings.TrimSpace(workDir); wd != "" && !strings.Contains(wd, "$(params.") {
		return fmt.Sprintf("run.workDir = %q 是固定路径", wd)
	}
	if line := chdirIntoMachineDir(script, dirEnv); line != "" {
		return fmt.Sprintf("入口脚本把节点目录当工作目录（%q）", line)
	}
	return ""
}

func chdirIntoMachineDir(script string, dirEnv []string) string {
	if len(dirEnv) == 0 || strings.TrimSpace(script) == "" {
		return ""
	}
	names := make(map[string]bool, len(dirEnv))
	for _, n := range dirEnv {
		names[n] = true
	}
	lines := strings.Split(script, "\n")
	for round := 0; round < 3; round++ {
		grew := false
		for _, line := range lines {
			name, value, ok := shellAssignment(line)
			if !ok || names[name] {
				continue
			}
			if mentionsShellVar(value, names) {
				names[name] = true
				grew = true
			}
		}
		if !grew {
			break
		}
	}
	for _, line := range lines {
		if isWorkingDirCommand(line) && mentionsShellVar(line, names) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

func shellAssignment(line string) (name, value string, ok bool) {
	l := strings.TrimPrefix(strings.TrimSpace(line), "export ")
	lhs, rhs, found := strings.Cut(l, "=")
	if !found {
		return "", "", false
	}
	if lhs = strings.TrimSpace(lhs); !isShellName(lhs) {
		return "", "", false
	}
	return lhs, rhs, true
}

func isShellName(s string) bool {
	if s == "" || (s[0] >= '0' && s[0] <= '9') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isShellNameByte(s[i]) {
			return false
		}
	}
	return true
}

func isShellNameByte(b byte) bool {
	return b == '_' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}

func mentionsShellVar(s string, names map[string]bool) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			continue
		}
		j, braced := i+1, false
		if j < len(s) && s[j] == '{' {
			j, braced = j+1, true
		}
		start := j
		for j < len(s) && isShellNameByte(s[j]) {
			j++
		}
		if j == start || !names[s[start:j]] {
			continue
		}
		if braced || j >= len(s) || !isShellNameByte(s[j]) {
			return true
		}
	}
	return false
}

// readOnlyGit 是「在共享检出上执行也不改变其状态」的子命令：不写 index、不建 worktree、
// 不动 ref，只用对象库作答（`git -C $repo show origin/main:.anotify/modules.json`）。
var readOnlyGit = map[string]bool{
	"show": true, "rev-parse": true, "ls-tree": true, "cat-file": true, "log": true, "diff": true,
}

func isWorkingDirCommand(line string) bool {
	segments := strings.FieldsFunc(line, func(r rune) bool { return r == ';' || r == '|' || r == '&' })
	for _, seg := range segments {
		fields := strings.Fields(seg)
		for len(fields) > 0 {
			switch fields[0] {
			case "then", "do", "else", "{", "(":
				fields = fields[1:]
				continue
			}
			break
		}
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "cd" || fields[0] == "pushd" {
			return true
		}
		if fields[0] == "git" && len(fields) > 1 && fields[1] == "-C" {
			// worktree / fetch 是隔离脚本的既定用法；show / rev-parse 这类只读子命令
			// 不碰共享工作区、也不取 index 锁，读基线分支里的文件（如模块清单）是合法用法。
			if len(fields) > 3 && (fields[3] == "worktree" || fields[3] == "fetch" || readOnlyGit[fields[3]]) {
				continue
			}
			return true
		}
	}
	return false
}

// digestDocument 是 digest 的 canonical 文档：{name, version, 内容字段}。
type digestDocument struct {
	Name        string          `json:"name"`
	Version     int             `json:"version"`
	Params      json.RawMessage `json:"params"`
	Requires    Requires        `json:"requires"`
	Lifecycle   Lifecycle       `json:"lifecycle"`
	Concurrency Concurrency     `json:"concurrency"`
	Run         Run             `json:"run"`
}

// foldDocument 是 foldKey 的 canonical 文档：{name, 内容字段}（**不含 version**）。
type foldDocument struct {
	Name        string          `json:"name"`
	Params      json.RawMessage `json:"params"`
	Requires    Requires        `json:"requires"`
	Lifecycle   Lifecycle       `json:"lifecycle"`
	Concurrency Concurrency     `json:"concurrency"`
	Run         Run             `json:"run"`
}

// canonicalMetadata 是参与 CanonicalJSON 的身份字段（name + version）。
type canonicalMetadata struct {
	Name    string `json:"name"`
	Version int    `json:"version,omitempty"`
}

// canonicalDoc 是 CanonicalJSON 的形状：整份产物，metadata 只取 name+version。
//
// 没有 displayName：它不进 digest，也不该出现在「规范字节」里。next 在——它不参与
// 身份，但它是路由的原始事实，落库必须存（capability.md §8.2）。
type canonicalDoc struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Metadata   canonicalMetadata `json:"metadata"`
	Spec       Spec              `json:"spec"`
}

// CanonicalJSON 返回产物的规范字节（**不含 displayName**）。
//
// 确定性来自三处：struct 字段顺序固定、map key 由 encoding/json 排序、
// params 先归一。因此同一份产物无论用 YAML 还是 JSON 写、无论 key 顺序如何，结果相同。
func CanonicalJSON(a *Artifact) ([]byte, error) {
	clone, err := Normalize(a)
	if err != nil {
		return nil, err
	}
	return json.Marshal(&canonicalDoc{
		APIVersion: clone.APIVersion,
		Kind:       clone.Kind,
		Metadata:   canonicalMetadata{Name: clone.Metadata.Name, Version: clone.Metadata.Version},
		Spec:       clone.Spec,
	})
}

// FoldKey 返回折叠键（形如 "sha256:<64 hex>"），用于判「是不是同一行」。
//
// 不含 version / next / displayName：省略 version 时先按它复用已有行、没有才分配
// 下一个 version；「只改 next」因此不会长出新版本。
func FoldKey(a *Artifact) (string, error) {
	clone, err := Normalize(a)
	if err != nil {
		return "", err
	}
	return hashJSON(&foldDocument{
		Name:        clone.Metadata.Name,
		Params:      clone.Spec.Params,
		Requires:    clone.Spec.Requires,
		Lifecycle:   clone.Spec.Lifecycle,
		Concurrency: clone.Spec.Concurrency,
		Run:         clone.Spec.Run,
	})
}

// Digest 返回部署身份（形如 "sha256:<64 hex>"），覆盖 {name, version, 内容字段}。
//
// 调用前 version 必须已确定（显式给或由 store 分配）：version=0 是「还没分配」，
// 这时候算 digest 会把「未分配」当成一个版本号混进身份里。
func Digest(a *Artifact) (string, error) {
	clone, err := Normalize(a)
	if err != nil {
		return "", err
	}
	if clone.Metadata.Version < 1 {
		return "", &Error{Problems: []string{fmt.Sprintf(
			"%s: 算 digest 之前必须先确定 version（省略 version = 内容寻址，由 store 先分配），实际 %d",
			CodeBadRequest, clone.Metadata.Version)}}
	}
	return hashJSON(&digestDocument{
		Name:        clone.Metadata.Name,
		Version:     clone.Metadata.Version,
		Params:      clone.Spec.Params,
		Requires:    clone.Spec.Requires,
		Lifecycle:   clone.Spec.Lifecycle,
		Concurrency: clone.Spec.Concurrency,
		Run:         clone.Spec.Run,
	})
}

// hashJSON 是两级身份共用的哈希入口。
func hashJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("artifact: 序列化内容身份: %w", err)
	}
	sum := sha256.Sum256(b)
	return DigestPrefix + hex.EncodeToString(sum[:]), nil
}

// SameFold 报告两份产物是否会折叠到同一行（foldKey 相同）。
//
// 它是「省略 version 时是否复用已有版本」的判据。
func SameFold(a, b *Artifact) (bool, error) {
	ka, err := FoldKey(a)
	if err != nil {
		return false, err
	}
	kb, err := FoldKey(b)
	if err != nil {
		return false, err
	}
	return ka == kb, nil
}

// SameContent 报告两份产物的部署身份是否相同（digest 相同）。
//
// 它是「显式同版内容不可变」的判据：同一 (namespace, name, version) 的两份产物
// SameContent=false 时必须换 version（否则 400 version_content_immutable）；
// next / displayName 是既定例外——它们不进 digest，SameContent 仍为 true。
func SameContent(a, b *Artifact) (bool, error) {
	da, err := Digest(a)
	if err != nil {
		return false, err
	}
	db, err := Digest(b)
	if err != nil {
		return false, err
	}
	return da == db, nil
}

// MarshalYAML 把产物序列化成落盘用的 YAML。
//
// 先转 JSON 再转 YAML：保证「落盘 → 重新 Parse」得到完全相同的 digest。
// 与 CanonicalJSON 的差别只有一个：**保留 displayName**（它不进 digest，但不是
// 不存在——节点侧人读产物文件时应该看得见作者取的名字）。
func MarshalYAML(a *Artifact) ([]byte, error) {
	clone, err := Normalize(a)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(clone)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return yaml.Marshal(v)
}

// Decode 一步完成 Parse + digest，是节点侧与应用侧最常用的入口。
func Decode(data []byte) (*Artifact, string, error) {
	a, err := Parse(data)
	if err != nil {
		return nil, "", err
	}
	d, err := Digest(a)
	if err != nil {
		return nil, "", err
	}
	return a, d, nil
}

// compactJSON 把一段原始 JSON 压成一行，用于错误信息（不改变语义）。
func compactJSON(raw []byte) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}
