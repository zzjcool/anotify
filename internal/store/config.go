package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/zzjcool/anotify/internal/protocol"
)

// 三层配置（config.md §2/§3/§4）：系统保留期、命名空间默认值、节点默认值 + 本机快照。三种值、三层作用域，但只有**两套版本**（config.md §2.4 / C18）：
//	resource_version  写并发令牌（CAS），每次成功写入 +1
//	revision          配置生效版本；命名空间与节点各有一份，互不混用
//	applied_revision  节点回报的机器级 revision（只对节点默认值有意义）
// ns 默认值（namespace_configs）与节点默认值（node_configs）各有自己的 revision；任务帧同时带 configRevision（机器级）与 namespaceVarsRevision（ns 级），
// 但两者在库里是两行，绝不共用一个计数器。本机（anode.yaml）的 vars/limits 不落中枢业务表：它们由 hello 上报，
// 作为**快照**存在 node_configs.local_vars / local_limits，只用于匹配与展示。它永远不参与「节点默认值」的 apply 状态（D-I3：ns 默认值不落 applied、不上报；
// 本机快照也不是中枢配置）。

// 配置值校验上限（config.md §3.1 / anode.md §2）。
const (
	// VarsMaxEntries 是一个 vars 映射最多几项（本机 / 节点默认 / ns 默认同一上限）。
	VarsMaxEntries = 64
	// VarValueMaxBytes 是单个 vars 值的字节上限。
	VarValueMaxBytes = 4096
	// NamespaceWildcard 是「全部命名空间」的字面量（节点申报与授权共用）。
	NamespaceWildcard = "*"
)

// 系统保留期默认值（config.md §3.6）。
const (
	DefaultRetentionEventTTLSec  int64 = 2592000 // 30 天
	DefaultRetentionTaskTTLSec   int64 = 2592000 // 30 天
	DefaultRetentionResultTTLSec int64 = 604800  // 7 天
)

// 配置 API 的稳定错误码（server 按 sentinel 翻 400/409，Code 只用于响应体）。
const (
	CodeValueInvalid            = "value_invalid"
	CodeResourceVersionRequired = "resource_version_required"
	CodeResourceVersionConflict = "resource_version_conflict"
)

// 配置写入的哨兵错误（config.md §5.2）。
var (
	// ErrConfigInvalid：中枢配置（节点 / ns / 系统）的名字、值或形状不合规 → 400 value_invalid。
	ErrConfigInvalid = errors.New("store: config value invalid")
	// ErrResourceVersionRequired：写配置没带 resourceVersion 前置条件 → 400 resource_version_required。
	ErrResourceVersionRequired = errors.New("store: resource version required")
	// ErrResourceVersionConflict：resourceVersion 已旧 → 409 resource_version_conflict。
	ErrResourceVersionConflict = errors.New("store: resource version conflict")
)

// varNamePattern 是 vars 键名（三层共用一套；anode.md §3.1）。
var configVarNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// configNamespacePattern 是命名空间名 / 节点申报 / 授权列表元素的形状（api-conventions §7.4）。
var configNamespacePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// varSource* 是 EffectiveVar.Source 的封闭取值（config.md C11）。
const (
	VarSourceLocal     = "local"
	VarSourceNode      = "node"
	VarSourceNamespace = "namespace"
)

// EffectiveVar 是一个名字在 (节点, ns) 上下文里的生效值 + 来源层。
//
// 来源必须能看见（config.md §2.3）：节点页标 local / node，任务详情标
// local / node / namespace。值本身是非敏感的（不是秘密），所以可以一起给。
type EffectiveVar struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}

// SystemConfig 是中枢系统配置（config.md §3.6）：保留期三项 + CAS 令牌。
type SystemConfig struct {
	RetentionEventTTLSec  int64 `json:"retentionEventTtlSec"`
	RetentionTaskTTLSec   int64 `json:"retentionTaskTtlSec"`
	RetentionResultTTLSec int64 `json:"retentionResultTtlSec"`
	ResourceVersion       int64 `json:"resourceVersion"`
}

// NamespaceConfig 是一个命名空间的默认 vars（config.md §3）。
//
// Revision 是 namespaceVarsRevision（配置生效版本，每次写入 +1）；
// ResourceVersion 是写并发令牌。两者不能压成一个（C18）。
type NamespaceConfig struct {
	NamespaceID     string            `json:"namespaceId"`
	Vars            map[string]string `json:"vars"`
	Revision        int64             `json:"revision"`
	ResourceVersion int64             `json:"resourceVersion"`
}

// NodeConfig 是一台节点的中枢侧默认值与上报快照（config.md §4）。
//
//	Namespaces   授权列表（ns 名或 "*"），与节点申报取交集；不是逐层优先
//	Vars/Limits  节点默认值（机器级，跨 ns 共用）
//	Revision     本行的 configRevision（中枢生成）
//	Applied*     节点 hello 回报的机器级快照（revision/hash/at）
//	LocalVars/LocalLimits  本机上报值（只用于匹配与展示，不是中枢配置）
type NodeConfig struct {
	NodeID          string            `json:"nodeId"`
	Namespaces      []string          `json:"namespaces"`
	Vars            map[string]string `json:"vars"`
	Limits          map[string]any    `json:"limits"`
	Revision        int64             `json:"revision"`
	ResourceVersion int64             `json:"resourceVersion"`
	AppliedRevision int64             `json:"appliedRevision"`
	AppliedHash     string            `json:"appliedHash"`
	AppliedAt       *int64            `json:"appliedAt"`
	LocalVars       map[string]string `json:"localVars"`
	LocalLimits     map[string]any    `json:"localLimits"`
}

// NodeConfigFailure 是批量写节点配置里**逐台**的失败（一台失败不连坐其它台）。
type NodeConfigFailure struct {
	NodeID string `json:"nodeId"`
	Err    error  `json:"-"`
}

// NodeCapabilityReport 是 RecordHello 的 capabilities[] 参数（一帧多条）；元素形状复用
// internal/protocol 的唯一源（D-I13），store 不再定义第二份。
type NodeCapabilityReport = []DeclaredCapability

// DeclaredCapability 是 hello.capabilities[] 的一条（能力名 + 命令探测结果）。
type DeclaredCapability = protocol.HelloCapability

// NodeFacts 是 hello.facts（内置机器事实，anode.md §3.6）。
type NodeFacts = protocol.NodeFacts

// ValidateVars 校验一份 vars 映射（本机 / 节点默认 / ns 默认同一套规则）。
//
// 规则（config.md §3.1）：键 `^[A-Z][A-Z0-9_]{0,63}$`；值非空、≤4096 字节、无 NUL；
// 最多 64 项。违反一律 ErrConfigInvalid（400 value_invalid），**不做部分接受**。
func ValidateVars(vars map[string]string) error {
	if len(vars) > VarsMaxEntries {
		return fmt.Errorf("%w: vars 最多 %d 项，实际 %d", ErrConfigInvalid, VarsMaxEntries, len(vars))
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys) // 错误顺序确定：同一份坏输入永远报同一个键
	for _, k := range keys {
		if !configVarNamePattern.MatchString(k) {
			return fmt.Errorf("%w: vars 键 %q 不合法（需匹配 ^[A-Z][A-Z0-9_]{0,63}$）", ErrConfigInvalid, k)
		}
		v := vars[k]
		if v == "" {
			return fmt.Errorf("%w: vars.%s 不能是空串（缺失就不写这一项）", ErrConfigInvalid, k)
		}
		if len(v) > VarValueMaxBytes {
			return fmt.Errorf("%w: vars.%s 超过 %d 字节（实际 %d）", ErrConfigInvalid, k, VarValueMaxBytes, len(v))
		}
		if strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("%w: vars.%s 含 NUL", ErrConfigInvalid, k)
		}
	}
	return nil
}

// ValidateConfigNamespaces 校验一份 ns 列表（节点申报 / 授权）：元素是 ns 名或 "*"。
//
// 允许空列表（谁都不授权，也是缺省）；要全部授权必须显式写 "*"（config.md §4.1）。
func ValidateConfigNamespaces(list []string) error {
	for _, raw := range list {
		name := strings.TrimSpace(raw)
		if name == NamespaceWildcard {
			continue
		}
		if !configNamespacePattern.MatchString(name) {
			return fmt.Errorf("%w: namespaces 元素 %q 不合法（ns 名或 \"*\"）", ErrConfigInvalid, raw)
		}
	}
	return nil
}

// ValidateLimits 校验节点 limits 的形状（anode.md §2）。
//
// 只认 total（≥1）与 perCapability（能力名 / "*" → ≥1），不接受未知维度；
// 显式 null 表示「本层没设这一项」（读面就这么写），0 / 负数 / 字符串仍然拒绝。
func ValidateLimits(limits map[string]any) error {
	for k, v := range limits {
		switch k {
		case "total":
			if v == nil {
				continue
			}
			if _, ok := positiveInt(v); !ok {
				return fmt.Errorf("%w: limits.total 必须是 ≥1 的整数，实际 %v", ErrConfigInvalid, v)
			}
		case "perCapability":
			if v == nil {
				continue
			}
			obj, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("%w: limits.perCapability 必须是对象", ErrConfigInvalid)
			}
			keys := make([]string, 0, len(obj))
			for name := range obj {
				keys = append(keys, name)
			}
			sort.Strings(keys)
			for _, name := range keys {
				if name != NamespaceWildcard && !configNamespacePattern.MatchString(name) {
					return fmt.Errorf("%w: limits.perCapability 键 %q 不是能力名也不是 \"*\"", ErrConfigInvalid, name)
				}
				if obj[name] == nil {
					continue
				}
				if _, ok := positiveInt(obj[name]); !ok {
					return fmt.Errorf("%w: limits.perCapability.%s 必须是 ≥1 的整数", ErrConfigInvalid, name)
				}
			}
		default:
			return fmt.Errorf("%w: limits 未知维度 %q（只认 total / perCapability）", ErrConfigInvalid, k)
		}
	}
	return nil
}

// NormalizeLimits 丢掉显式 null 叶子（total / perCapability / 能力项），返回新映射；
// 未知维度与坏形状原样留给 ValidateLimits 拒绝。
func NormalizeLimits(limits map[string]any) map[string]any {
	out := make(map[string]any, len(limits))
	for k, v := range limits {
		switch k {
		case "total":
			if v != nil {
				out[k] = v
			}
		case "perCapability":
			obj, ok := v.(map[string]any)
			if !ok {
				if v != nil {
					out[k] = v
				}
				continue
			}
			leaves := make(map[string]any, len(obj))
			for name, leaf := range obj {
				if leaf == nil && (name == NamespaceWildcard || configNamespacePattern.MatchString(name)) {
					continue
				}
				leaves[name] = leaf
			}
			if len(leaves) > 0 {
				out[k] = leaves
			}
		default:
			out[k] = v
		}
	}
	return out
}

// positiveInt 把 JSON 解出来的数值归一成正整数；bool=false 表示不是正整数。
func positiveInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, n >= 1
	case int64:
		return int(n), n >= 1
	case float64:
		if n != float64(int64(n)) {
			return 0, false
		}
		return int(n), n >= 1
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), i >= 1
	default:
		return 0, false
	}
}

// ---------- JSON 列编解码（本文件是配置 JSON 的唯一入口） ----------

// marshalStringMap 把字符串映射编成 JSON；nil 归一成 `{}`（不变量 I9）。
func marshalStringMap(m map[string]string) (string, error) {
	if m == nil {
		m = map[string]string{}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("marshal string map: %w", err)
	}
	return string(b), nil
}

// decodeStringMap 解一列字符串映射；空串 / `{}` 都归一成非 nil 空映射。
func decodeStringMap(raw string) (map[string]string, error) {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("decode string map: %w", err)
	}
	if out == nil {
		out = map[string]string{}
	}
	return out, nil
}

// marshalAnyMap 把任意 JSON 对象编成字符串；nil 归一成 `{}`。
func marshalAnyMap(m map[string]any) (string, error) {
	if m == nil {
		m = map[string]any{}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("marshal json map: %w", err)
	}
	return string(b), nil
}

// decodeAnyMap 解一列 JSON 对象（数字保留成 json.Number：limits 的往返不丢整数形态）。
func decodeAnyMap(raw string) (map[string]any, error) {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("decode json map: %w", err)
	}
	if v == nil {
		return out, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("decode json map: want object, got %T", v)
	}
	return obj, nil
}

// marshalStringList 把字符串列表编成 JSON；nil 归一成 `[]`。
func marshalStringList(list []string) (string, error) {
	if list == nil {
		list = []string{}
	}
	b, err := json.Marshal(list)
	if err != nil {
		return "", fmt.Errorf("marshal string list: %w", err)
	}
	return string(b), nil
}

// decodeStringList 解一列字符串数组；空串 / `[]` 都归一成非 nil 空切片。
func decodeStringList(raw string) ([]string, error) {
	out := []string{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("decode string list: %w", err)
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// ---------- 系统配置（config.md §3.6） ----------

// GetSystemConfig 读中枢系统配置；没有行时返回默认保留期。
//
// 没有行时 ResourceVersion = 1：单行表（id 恒为 1）语义上已存在，首次 PUT 必须能带一个
// 合法前置条件（缺失 = 400），所以默认值也给出可用令牌。
//
// 只读路径**不**开事务（形状与理由照 `nodeEligibility`，见 node.go）：`_txlock=immediate`
// （store.go:104）作用于该 DSN 上**每一条**连接 —— 一条 SELECT 包了 `BeginTx` 也会开局抢写
// 锁、排到写者后面，等满 busy_timeout(5000ms) 报 `database is locked`。而这条读在 **ingest
// 热路径**上（`source.Service.eventWindow`，internal/source/source.go:363）：一次锁等待就是
// 一次事件投递失败，并被 ingress 翻成 500。
//
// 为什么去掉事务仍然安全：①读是**单行、单语句**（`WHERE id = 1`），一条语句本身原子；
// ②调用方把错误当**可回落**（eventWindow 出错即用默认保留期，internal/source/source.go:364-367；
// RetentionConfig / RunRetention 只报错不写库）；③没有 check-then-act —— 改配置一律走
// PutSystemConfig 的 CAS，它在**写事务内**重读 resource_version 再比。
func (d *DB) GetSystemConfig(ctx context.Context) (*SystemConfig, error) {
	cfg := &SystemConfig{
		RetentionEventTTLSec:  DefaultRetentionEventTTLSec,
		RetentionTaskTTLSec:   DefaultRetentionTaskTTLSec,
		RetentionResultTTLSec: DefaultRetentionResultTTLSec,
		ResourceVersion:       1,
	}
	err := d.queryRowContext(ctx,
		`SELECT retention_event_ttl_sec, retention_task_ttl_sec,
		        retention_result_ttl_sec, resource_version
		   FROM system_config WHERE id = 1`).
		Scan(&cfg.RetentionEventTTLSec, &cfg.RetentionTaskTTLSec,
			&cfg.RetentionResultTTLSec, &cfg.ResourceVersion)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get system config: %w", err)
	}
	return cfg, nil
}

// PutSystemConfig 写中枢系统配置（CAS：必须带当前 resourceVersion）。
//
// 缺 rv → ErrResourceVersionRequired（400）；rv 已旧 → ErrResourceVersionConflict（409）。
// 成功后 cfg.ResourceVersion 就地 +1。
func (d *DB) PutSystemConfig(ctx context.Context, cfg *SystemConfig, rv int64) error {
	if cfg == nil {
		return fmt.Errorf("put system config: nil")
	}
	if rv <= 0 {
		return fmt.Errorf("%w: 系统配置写入必须带 resourceVersion", ErrResourceVersionRequired)
	}
	for name, v := range map[string]int64{
		"retention.eventTtlSec":  cfg.RetentionEventTTLSec,
		"retention.taskTtlSec":   cfg.RetentionTaskTTLSec,
		"retention.resultTtlSec": cfg.RetentionResultTTLSec,
	} {
		if v < 0 {
			return fmt.Errorf("%w: %s 不能为负（0 = 永久）", ErrConfigInvalid, name)
		}
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("put system config: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur := int64(1) // 无行 = 默认行（见 GetSystemConfig）
	err = tx.QueryRowContext(ctx,
		`SELECT resource_version FROM system_config WHERE id = 1`).Scan(&cur)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("put system config: read current: %w", err)
	}
	if rv != cur {
		return fmt.Errorf("%w: 系统配置 resourceVersion %d 已旧（当前 %d）",
			ErrResourceVersionConflict, rv, cur)
	}
	next := cur + 1
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO system_config
		   (id, retention_event_ttl_sec, retention_task_ttl_sec,
		    retention_result_ttl_sec, resource_version, updated_at)
		 VALUES (1,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		   retention_event_ttl_sec = excluded.retention_event_ttl_sec,
		   retention_task_ttl_sec = excluded.retention_task_ttl_sec,
		   retention_result_ttl_sec = excluded.retention_result_ttl_sec,
		   resource_version = excluded.resource_version,
		   updated_at = excluded.updated_at`,
		cfg.RetentionEventTTLSec, cfg.RetentionTaskTTLSec, cfg.RetentionResultTTLSec,
		next, Now()); err != nil {
		return fmt.Errorf("put system config: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("put system config: commit: %w", err)
	}
	cfg.ResourceVersion = next
	return nil
}

// SeedSystemConfigIfEmpty 在 system_config **无行**时写入给定保留期，返回「确实播种了」；
// 已有行 → 一个字节都不动、返回 false（运行期改配置的唯一路径仍是 PutSystemConfig）。
//
// 为什么需要它（#005）：保留期的**运行期**来源只有一个 —— system_config
// （RunRetention 每轮 GetSystemConfig）。而 env `ANOTIFY_EVENT_RETENTION_DAYS` 在 v4
// 只剩启动日志：运维把 env 改成 90 天、日志也说 90 天，实际仍按默认 30 天删（不可逆）。
// 这个函数让 env 重新有意义，但只在一个**恰好安全**的位置：空库的首次启动。
//
// 为什么是「只播种、不覆盖」而不是让 env 优先：保留期是**运行时可改**的配置
// （GET/PUT /v1/system/config）。若 env 每次启动都覆盖，就退回「双源互相打架」——
// 「昨天在控制台改成 7 天，今天重启又变回 90 天」这类事故比「不生效」更难查。
//
// 并发安全：单条 `INSERT OR IGNORE` 本身原子 —— 多实例同时首次启动只有一行插得进去，另一条
// RowsAffected()==0。刻意**不**写「先查再插」：窗口交给单行表（id 恒为 1）的冲突判定更可靠。
//
// 记账：resource_version 写 1（= 「无行」时 GetSystemConfig 报出的默认令牌）—— 首次 PUT 的
// 前置条件仍成立，且「rv>1」可以当「运维 PUT 过」的证据用。
//
// 校验口径照 PutSystemConfig：nil / 负数 → ErrConfigInvalid，且**不写**。
// 「负数 = 永久保留」这种归一化只发生在解析层（server 侧），store 不接受负数。
func (d *DB) SeedSystemConfigIfEmpty(ctx context.Context, cfg *SystemConfig) (bool, error) {
	if cfg == nil {
		return false, fmt.Errorf("seed system config: nil")
	}
	for name, v := range map[string]int64{
		"retention.eventTtlSec":  cfg.RetentionEventTTLSec,
		"retention.taskTtlSec":   cfg.RetentionTaskTTLSec,
		"retention.resultTtlSec": cfg.RetentionResultTTLSec,
	} {
		if v < 0 {
			return false, fmt.Errorf("%w: %s 不能为负（0 = 永久）", ErrConfigInvalid, name)
		}
	}

	res, err := d.ExecContext(ctx,
		`INSERT OR IGNORE INTO system_config
		   (id, retention_event_ttl_sec, retention_task_ttl_sec,
		    retention_result_ttl_sec, resource_version, updated_at)
		 VALUES (1,?,?,?,1,?)`,
		cfg.RetentionEventTTLSec, cfg.RetentionTaskTTLSec, cfg.RetentionResultTTLSec, Now())
	if err != nil {
		return false, fmt.Errorf("seed system config: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("seed system config: rows: %w", err)
	}
	return n == 1, nil
}

// ---------- 命名空间默认值（config.md §3） ----------

// GetNamespaceConfig 读某个命名空间的默认 vars；没有配置行时返回空默认。
//
// 空默认的 ResourceVersion = 1（与 namespace_configs 列默认同值），让首次 PUT 能带一个
// 合法前置条件。命名空间不存在 → ErrNamespaceNotFound。
//
// 只读路径**不**开事务（机制与热路径见 GetSystemConfig，#008）：写者持锁时这里会等满
// busy_timeout(5000ms) 报 `database is locked`（#008 的 5.006s 500 就是这一步）。
//
// 为什么去掉事务仍然安全：这三条读**不是** check-then-act —— 存在性（namespaceExistsOn）
// 只把「ns 不存在」翻成具名错误；Revision 是调用方带进写事务的「**计划时**钉住的输入版本」，
// 真正的校验在 AcceptSourceEvent 的**写事务内**（internal/store/source_event.go:187-196
// → ErrNamespaceInputsChanged，api 侧 409，调用方重新计划）；namespaces.resource_version
// 同样只是写侧 CAS 的前置条件，写事务内会重读再比。最坏是「略旧快照 → 写事务判 409」。
func (d *DB) GetNamespaceConfig(ctx context.Context, namespaceID string) (*NamespaceConfig, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	// 下面三条读必须走**同一个** ex：一半走池、一半走事务就成了两个快照的
	// 撕裂形态（存在性看见的行与配置看不见的行不是同一个时刻）。
	ex := d
	if err := namespaceExistsOn(ctx, ex, namespaceID); err != nil {
		return nil, err
	}
	cfg := &NamespaceConfig{
		NamespaceID:     namespaceID,
		Vars:            map[string]string{},
		ResourceVersion: 1,
	}
	var rawVars string
	err := ex.queryRowContext(ctx,
		`SELECT vars, revision FROM namespace_configs WHERE namespace_id = ?`,
		namespaceID).Scan(&rawVars, &cfg.Revision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get namespace config: %w", err)
	}
	if err == nil {
		vars, derr := decodeStringMap(rawVars)
		if derr != nil {
			return nil, fmt.Errorf("get namespace config: %w", derr)
		}
		cfg.Vars = vars
	}
	if err := ex.queryRowContext(ctx, "SELECT resource_version FROM namespaces WHERE id = ?", namespaceID).Scan(&cfg.ResourceVersion); err != nil {
		return nil, fmt.Errorf("get namespace config version: %w", err)
	}
	return cfg, nil
}

// PutNamespaceConfig 写某个命名空间的默认 vars（CAS + 单调 revision）。
//
// 每次成功写入：revision +1（namespaceVarsRevision）、resource_version +1；违反 ValidateVars → ErrConfigInvalid。
func (d *DB) PutNamespaceConfig(ctx context.Context, namespaceID string, vars map[string]string, rv int64) (*NamespaceConfig, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	if rv <= 0 {
		return nil, ErrResourceVersionRequired
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("put namespace config: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	cfg, err := putNamespaceConfigOn(ctx, txExec{tx: tx}, namespaceID, vars, rv)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("put namespace config: commit: %w", err)
	}
	return cfg, nil
}

func putNamespaceConfigOn(ctx context.Context, ex queryExec, namespaceID string, vars map[string]string, rv int64) (*NamespaceConfig, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	if rv <= 0 {
		return nil, fmt.Errorf("%w: 命名空间配置写入必须带 resourceVersion", ErrResourceVersionRequired)
	}
	if vars == nil {
		vars = map[string]string{}
	}
	if err := ValidateVars(vars); err != nil {
		return nil, err
	}
	varsJSON, err := marshalStringMap(vars)
	if err != nil {
		return nil, err
	}

	if err := namespaceExistsOn(ctx, ex, namespaceID); err != nil {
		return nil, err
	}
	var curRevision int64
	ns, err := getNamespaceOn(ctx, ex, "id", namespaceID)
	if err != nil {
		return nil, err
	}
	curRV := ns.ResourceVersion
	err = ex.queryRowContext(ctx,
		`SELECT revision FROM namespace_configs WHERE namespace_id = ?`,
		namespaceID).Scan(&curRevision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("put namespace config: read current: %w", err)
	}
	if rv != curRV {
		return nil, resourceVersionConflict(namespaceID, curRV)
	}
	nextRevision, nextRV := curRevision+1, curRV+1
	if _, err := ex.execContext(ctx,
		`INSERT INTO namespace_configs
		   (namespace_id, vars, revision, resource_version, updated_at)
		 VALUES (?,?,?,?,?)
		 ON CONFLICT(namespace_id) DO UPDATE SET
		   vars = excluded.vars,
		   revision = excluded.revision,
		   resource_version = excluded.resource_version,
		   updated_at = excluded.updated_at`,
		namespaceID, varsJSON, nextRevision, nextRV, Now()); err != nil {
		return nil, fmt.Errorf("put namespace config: %w", err)
	}

	res, err := ex.execContext(ctx, "UPDATE namespaces SET resource_version = resource_version + 1 WHERE id = ? AND slug = ? AND resource_version = ?", namespaceID, ns.Slug, curRV)
	if err != nil {
		return nil, fmt.Errorf("put namespace config revision: %w", err)
	}
	if err := requireCASRow(res, ns.ID, curRV); err != nil {
		return nil, err
	}
	return &NamespaceConfig{
		NamespaceID:     namespaceID,
		Vars:            vars,
		Revision:        nextRevision,
		ResourceVersion: nextRV,
	}, nil
}

// namespaceExistsOn 确认命名空间存在（不存在 → ErrNamespaceNotFound）。
//
// 调用方有两种：写路径必须传 `txExec{tx: tx}`（事务内的读不许走池，见 txexec.go），
// 无事务的只读路径传 `d`。
func namespaceExistsOn(ctx context.Context, ex queryExec, namespaceID string) error {
	var one int
	err := ex.queryRowContext(ctx,
		`SELECT 1 FROM namespaces WHERE id = ?`, namespaceID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNamespaceNotFound
	}
	if err != nil {
		return fmt.Errorf("check namespace exists: %w", err)
	}
	return nil
}

// ---------- 节点默认值 + 本机快照（config.md §4） ----------

// GetNodeConfig 读一台节点的中枢侧默认值与上报快照；没有配置行时返回空默认。
//
// 空默认：namespaces = []（默认拒绝，管理员必须显式授权）、vars/limits 空、
// revision 0、resource_version 1（首次 PUT 的合法前置条件）。
// 节点不存在 → ErrNotFound（不是「返回空默认」：那会让一次写错 id 的读看起来成功）。
//
// 只读路径**不**开事务（#617）：`_txlock=immediate` 让空事务也开局抢写锁 → 写者持锁时这里排队到
// 写者提交、满 busy_timeout 报 `database is locked`（实测 4.9s，机制见 GetSystemConfig）；它在
// welcome / config.get、DispatchOnce、GET /v1/nodes 上。安全性同 #008：不是 check-then-act 的前半段
// —— 写方在自己的写事务内重读 resource_version 再 CAS（putNodeConfigOn），最坏是「略旧快照 → 写事务判 409」。
func (d *DB) GetNodeConfig(ctx context.Context, nodeID string) (*NodeConfig, error) {
	if nodeID == "" {
		return nil, fmt.Errorf("get node config: empty node_id")
	}
	// 下面两条读走**同一个** ex：一半走池、一半走事务就成了两个快照的撕裂形态
	// （配置行看见的行与存在性看不见的行不是同一个时刻）。
	ex := queryExec(d)
	cfg, err := scanNodeConfigOn(ctx, ex, nodeID)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		// 没有配置行：节点必须存在（否则是调用方写错 id）。
		if err := nodeExistsOn(ctx, ex, nodeID); err != nil {
			return nil, err
		}
		cfg = emptyNodeConfig(nodeID)
	}
	return cfg, nil
}

// emptyNodeConfig 是「没有配置行」的默认形状（authorization 缺省 [] = 谁都不授权）。
func emptyNodeConfig(nodeID string) *NodeConfig {
	return &NodeConfig{
		NodeID:          nodeID,
		Namespaces:      []string{},
		Vars:            map[string]string{},
		Limits:          map[string]any{},
		ResourceVersion: 1,
		LocalVars:       map[string]string{},
		LocalLimits:     map[string]any{},
	}
}

// nodeConfigSelect 是 node_configs 的读列表（batch 读与单行读共用一份列序）。
const nodeConfigSelect = `node_id, namespaces, vars, limits, local_vars, local_limits,
	        revision, resource_version, applied_revision, applied_hash, applied_at`

// GetNodeConfigs 是一次读多台节点配置的批量版（#962：节点列表每行三条读的其中一条）。
//
// 没有配置行的节点按 emptyNodeConfig 的形状给出：调用方拿到的键集合恒等于入参
// （与逐行 GetNodeConfig 的「无行 = 默认值」一致，不需要再判存在性——节点行已在手上）。
func (d *DB) GetNodeConfigs(ctx context.Context, nodeIDs []string) (map[string]*NodeConfig, error) {
	out := make(map[string]*NodeConfig, len(nodeIDs))
	args := make([]any, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		if _, seen := out[id]; seen {
			continue
		}
		out[id] = emptyNodeConfig(id)
		args = append(args, id)
	}
	if len(args) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := d.queryContext(ctx,
		`SELECT `+nodeConfigSelect+` FROM node_configs WHERE node_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("list node configs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		cfg, serr := scanNodeConfigRow(rows)
		if serr != nil {
			return nil, serr
		}
		if cfg != nil {
			out[cfg.NodeID] = cfg
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list node configs: %w", err)
	}
	return out, nil
}

// scanNodeConfigOn 读一行 node_configs；没有行返回 (nil, nil)。
func scanNodeConfigOn(ctx context.Context, ex queryExec, nodeID string) (*NodeConfig, error) {
	return scanNodeConfigRow(ex.queryRowContext(ctx,
		`SELECT `+nodeConfigSelect+` FROM node_configs WHERE node_id = ?`, nodeID))
}

func scanNodeConfigRow(row scanner) (*NodeConfig, error) {
	var (
		rawNamespaces, rawVars, rawLimits, rawLocalVars, rawLocalLimits string
		appliedAt                                                       sql.NullInt64
	)
	cfg := &NodeConfig{}
	err := row.Scan(&cfg.NodeID, &rawNamespaces, &rawVars, &rawLimits, &rawLocalVars, &rawLocalLimits,
		&cfg.Revision, &cfg.ResourceVersion, &cfg.AppliedRevision, &cfg.AppliedHash, &appliedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get node config: %w", err)
	}
	if cfg.Namespaces, err = decodeStringList(rawNamespaces); err != nil {
		return nil, fmt.Errorf("get node config: %w", err)
	}
	if cfg.Vars, err = decodeStringMap(rawVars); err != nil {
		return nil, fmt.Errorf("get node config: %w", err)
	}
	if cfg.Limits, err = decodeAnyMap(rawLimits); err != nil {
		return nil, fmt.Errorf("get node config: %w", err)
	}
	if cfg.LocalVars, err = decodeStringMap(rawLocalVars); err != nil {
		return nil, fmt.Errorf("get node config: %w", err)
	}
	if cfg.LocalLimits, err = decodeAnyMap(rawLocalLimits); err != nil {
		return nil, fmt.Errorf("get node config: %w", err)
	}
	if appliedAt.Valid {
		v := appliedAt.Int64
		cfg.AppliedAt = &v
	}
	return cfg, nil
}

// nodeExistsOn 确认节点存在（不存在 → ErrNotFound）；ex 可以是 *DB，也可以是事务。
func nodeExistsOn(ctx context.Context, ex queryExec, nodeID string) error {
	var one int
	err := ex.queryRowContext(ctx, `SELECT 1 FROM nodes WHERE id = ?`, nodeID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("check node exists: %w", err)
	}
	return nil
}

// PutNodeConfig 写一台节点的中枢侧默认值（CAS：cfg.ResourceVersion 是前置条件）。
//
// 每次成功写入：revision +1（configRevision）、resource_version +1；不碰 applied_* 与本机
// 快照（那是节点回报/上报的事实）。成功后把新 revision/resourceVersion 就地写回 cfg。
// PutNodeConfig is the immutable-ID revision CAS; HTTP uses PutNodeConfigByName.
func (d *DB) PutNodeConfig(ctx context.Context, cfg *NodeConfig) error {
	if cfg == nil || cfg.NodeID == "" {
		return fmt.Errorf("put node config: missing node")
	}
	if cfg.ResourceVersion <= 0 {
		return ErrResourceVersionRequired
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("put node config: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	updated := *cfg
	if err := putNodeConfigOn(ctx, txExec{tx: tx}, &updated, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("put node config: commit: %w", err)
	}
	*cfg = updated
	return nil
}

// Root spec and config writes share this fact and increment its CAS counter once.
func putNodeConfigOn(ctx context.Context, ex queryExec, cfg *NodeConfig, configChanged bool) error {
	namespaces := normalizeNamespaceList(cfg.Namespaces)
	// nil 与「显式空」同为**谁都不授权**：缺省不扩张权限，全授权只能显式写 "*"。
	if err := ValidateConfigNamespaces(namespaces); err != nil {
		return err
	}
	if cfg.Vars == nil {
		cfg.Vars = map[string]string{}
	}
	if err := ValidateVars(cfg.Vars); err != nil {
		return err
	}
	if cfg.Limits == nil {
		cfg.Limits = map[string]any{}
	}
	if err := ValidateLimits(cfg.Limits); err != nil {
		return err
	}
	cfg.Limits = NormalizeLimits(cfg.Limits)
	namespacesJSON, err := marshalStringList(namespaces)
	if err != nil {
		return err
	}
	varsJSON, err := marshalStringMap(cfg.Vars)
	if err != nil {
		return err
	}
	limitsJSON, err := marshalAnyMap(cfg.Limits)
	if err != nil {
		return err
	}

	if err := nodeExistsOn(ctx, ex, cfg.NodeID); err != nil {
		return err
	}
	var curRevision, curRV int64
	curRV = 1 // 无行 = 默认行（见 GetNodeConfig）
	err = ex.queryRowContext(ctx,
		`SELECT revision, resource_version FROM node_configs WHERE node_id = ?`,
		cfg.NodeID).Scan(&curRevision, &curRV)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("put node config: read current: %w", err)
	}
	if cfg.ResourceVersion != curRV {
		return resourceVersionConflict(cfg.NodeID, curRV)
	}
	nextRevision, nextRV := curRevision, curRV+1
	if configChanged {
		nextRevision++
	}
	if _, err := ex.execContext(ctx,
		`INSERT INTO node_configs
		   (node_id, namespaces, vars, limits, revision, resource_version, updated_at)
		 VALUES (?,?,?,?,?,?,?)
		 ON CONFLICT(node_id) DO UPDATE SET
		   namespaces = excluded.namespaces,
		   vars = excluded.vars,
		   limits = excluded.limits,
		   revision = excluded.revision,
		   resource_version = excluded.resource_version,
		   updated_at = excluded.updated_at`,
		cfg.NodeID, namespacesJSON, varsJSON, limitsJSON,
		nextRevision, nextRV, Now()); err != nil {
		return fmt.Errorf("put node config: %w", err)
	}
	cfg.Namespaces = namespaces
	cfg.Revision = nextRevision
	cfg.ResourceVersion = nextRV
	return nil
}

// PutNodeConfigBatch 批量写节点默认值：逐台独立事务、各自 CAS、各自 revision+1。
//
// 返回失败清单（一台失败不连坐其它台）；空清单 = 全部成功。
// 每台的失败原因原样保留（*ErrResourceVersionConflict / ErrConfigInvalid / ErrNotFound）。
func (d *DB) PutNodeConfigBatch(ctx context.Context, cfgs []*NodeConfig) []NodeConfigFailure {
	failed := []NodeConfigFailure{}
	for _, cfg := range cfgs {
		if err := d.PutNodeConfig(ctx, cfg); err != nil {
			nodeID := ""
			if cfg != nil {
				nodeID = cfg.NodeID
			}
			failed = append(failed, NodeConfigFailure{NodeID: nodeID, Err: err})
		}
	}
	return failed
}

// RecordApplied 记录节点回报的机器级配置已生效（config.md §4.2 的 config.applied）。
//
// 只碰 applied_* 三列：revision 是中枢的配置生效版本，节点只能**回报它应用了哪一版**，不能
// 改写它（那会让「配置没生效」凭空变成「已生效」）。没有配置行时补一行默认值（节点先于中枢配置连上）。
func (d *DB) RecordApplied(ctx context.Context, nodeID string, revision int64, hash string) error {
	if nodeID == "" {
		return fmt.Errorf("record applied: empty node_id")
	}
	if revision < 0 {
		return fmt.Errorf("record applied: negative revision %d", revision)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record applied: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := nodeExistsOn(ctx, txExec{tx: tx}, nodeID); err != nil {
		return err
	}
	now := Now()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO node_configs
		   (node_id, namespaces, applied_revision, applied_hash, applied_at, updated_at)
		 VALUES (?,'[]',?,?,?,?)
		 ON CONFLICT(node_id) DO UPDATE SET
		   applied_revision = excluded.applied_revision,
		   applied_hash = excluded.applied_hash,
		   applied_at = excluded.applied_at,
		   updated_at = excluded.updated_at`,
		nodeID, revision, hash, now, now); err != nil {
		return fmt.Errorf("record applied: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record applied: commit: %w", err)
	}
	return nil
}

// RecordHello 落一次 hello 上报（config.md §4.2 / anode.md §3.3, D-I3）。
//
// 写两处，同一个事务：①nodes —— facts / declared_capabilities / declared_namespaces / agent
// 版本 / last_seen_at（**节点自报的事实**，中枢只存快照）；②node_configs —— local_vars /
// local_limits（本机值快照，只用于匹配与展示）。**不改节点默认值**（vars/limits/namespaces/
// revision）：默认值是中枢配置，两者同名时按 local > node > namespace 逐键解析。
// 节点不存在 → ErrNotFound（不能静默丢配置）。
func (d *DB) RecordHello(ctx context.Context, nodeID string, facts NodeFacts,
	capabilities NodeCapabilityReport, declaredNamespaces []string,
	localVars map[string]string, localLimits map[string]any,
	agentVersion, agentCommit string) error {
	if nodeID == "" {
		return fmt.Errorf("record hello: empty node_id")
	}
	declaredNamespaces = normalizeNamespaceList(declaredNamespaces)
	if err := ValidateConfigNamespaces(declaredNamespaces); err != nil {
		return err
	}
	if localVars == nil {
		localVars = map[string]string{}
	}
	if err := ValidateVars(localVars); err != nil {
		return err
	}
	if localLimits == nil {
		localLimits = map[string]any{}
	}
	if err := ValidateLimits(localLimits); err != nil {
		return err
	}
	localLimits = NormalizeLimits(localLimits)
	if capabilities == nil {
		capabilities = NodeCapabilityReport{}
	}
	for i := range capabilities {
		if capabilities[i].Commands == nil {
			capabilities[i].Commands = []protocol.HelloCommand{}
		}
	}

	factsJSON, err := json.Marshal(facts)
	if err != nil {
		return fmt.Errorf("record hello: marshal facts: %w", err)
	}
	capsJSON, err := json.Marshal(capabilities)
	if err != nil {
		return fmt.Errorf("record hello: marshal capabilities: %w", err)
	}
	namespacesJSON, err := marshalStringList(declaredNamespaces)
	if err != nil {
		return err
	}
	localVarsJSON, err := marshalStringMap(localVars)
	if err != nil {
		return err
	}
	localLimitsJSON, err := marshalAnyMap(localLimits)
	if err != nil {
		return err
	}
	now := Now()

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record hello: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE nodes
		    SET facts = ?, declared_capabilities = ?, declared_namespaces = ?,
		        agent_version = ?, agent_commit = ?, last_seen_at = ?,
		        resource_version = resource_version + 1
		  WHERE id = ?`,
		string(factsJSON), string(capsJSON), namespacesJSON,
		agentVersion, agentCommit, now, nodeID)
	if err != nil {
		return fmt.Errorf("record hello: update node: %w", err)
	}
	if n, rerr := res.RowsAffected(); rerr != nil {
		return fmt.Errorf("record hello: rows: %w", rerr)
	} else if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO node_configs (node_id, namespaces, local_vars, local_limits, updated_at)
		 VALUES (?,'[]',?,?,?)
		 ON CONFLICT(node_id) DO UPDATE SET
		   local_vars = excluded.local_vars,
		   local_limits = excluded.local_limits,
		   updated_at = excluded.updated_at`,
		nodeID, localVarsJSON, localLimitsJSON, now); err != nil {
		return fmt.Errorf("record hello: upsert local snapshot: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record hello: commit: %w", err)
	}
	return nil
}

// MergeDeclaredCapability 用一条**最新探测**更新节点申报里的**一项**（同名同版本替换，其它项
// 保留），并 bump 节点行的 resource_version。
//
// 为什么需要：节点申报（nodes.declared_capabilities，来自 hello.capabilities[]）是「这台机器
// 能不能跑这个能力」的唯一依据（EligibleNodes 的 CommandMissing 就查它），而它历史上只在握手
// 时上报 —— 部署刚落地时节点不重连 ⇒ 中枢一直看到 CommandMissing ⇒ 能力部署成功却永远不可
// 派发（现场：ready 一直 false）。`capability.deployed` 回执带回本次探测结果后用它落账。
//
// 边界：**并集式**更新（节点说它有就记它有，不认识的条目原样保留），不是整份替换（整份替换是
// hello 的 RecordHello，下一次 hello 会对齐全份）。
func (d *DB) MergeDeclaredCapability(ctx context.Context, nodeID string, cap DeclaredCapability) error {
	if nodeID == "" {
		return fmt.Errorf("merge declared capability: empty node_id")
	}
	cap.Name = strings.TrimSpace(cap.Name)
	cap.Digest = strings.TrimSpace(cap.Digest)
	if cap.Name == "" || cap.Version < 1 {
		return fmt.Errorf("merge declared capability: name/version 必填")
	}
	if cap.Commands == nil {
		cap.Commands = []protocol.HelloCommand{}
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("merge declared capability: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT declared_capabilities FROM nodes WHERE id = ?`, nodeID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("merge declared capability: read node: %w", err)
	}
	var list NodeCapabilityReport
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return fmt.Errorf("merge declared capability: decode: %w", err)
		}
	}

	merged := make(NodeCapabilityReport, 0, len(list)+1)
	replaced := false
	for _, item := range list {
		if item.Name == cap.Name && item.Version == cap.Version {
			if !replaced {
				merged = append(merged, cap)
				replaced = true
			}
			continue
		}
		merged = append(merged, item)
	}
	if !replaced {
		merged = append(merged, cap)
	}
	// 与 hello 的申报保持同一顺序（name → version → digest），读侧才能稳定比对。
	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].Name != merged[j].Name {
			return merged[i].Name < merged[j].Name
		}
		if merged[i].Version != merged[j].Version {
			return merged[i].Version < merged[j].Version
		}
		return merged[i].Digest < merged[j].Digest
	})
	for i := range merged {
		if merged[i].Commands == nil {
			merged[i].Commands = []protocol.HelloCommand{}
		}
	}
	capsJSON, err := json.Marshal(merged)
	if err != nil {
		return fmt.Errorf("merge declared capability: marshal: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE nodes SET declared_capabilities = ?, resource_version = resource_version + 1 WHERE id = ?`,
		string(capsJSON), nodeID); err != nil {
		return fmt.Errorf("merge declared capability: update: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("merge declared capability: commit: %w", err)
	}
	return nil
}

// EffectiveVars 解析一批名字在 (node, ns) 上下文里的逐键生效值。
//
// 优先级 local > node > namespace（config.md §2.1）：每个名字独立判定，
// 不是整份覆盖；三层都没有 = 该名字**不出现**（缺失不注入空串）。
func (d *DB) EffectiveVars(ctx context.Context, nodeID, namespaceID string, names []string) (map[string]EffectiveVar, error) {
	if nodeID == "" {
		return nil, fmt.Errorf("effective vars: empty node_id")
	}
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	localVars, nodeVars, nsVars, err := d.loadVarsLayers(ctx, nodeID, namespaceID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]EffectiveVar, len(names))
	for _, raw := range names {
		name, ok := varRefName(raw)
		if !ok {
			continue
		}
		if v, hit := localVars[name]; hit {
			out[name] = EffectiveVar{Value: v, Source: VarSourceLocal}
			continue
		}
		if v, hit := nodeVars[name]; hit {
			out[name] = EffectiveVar{Value: v, Source: VarSourceNode}
			continue
		}
		if v, hit := nsVars[name]; hit {
			out[name] = EffectiveVar{Value: v, Source: VarSourceNamespace}
		}
	}
	return out, nil
}

// loadVarsLayers 一次读出三层 vars（机器级两层 + 任务 ns 一层）；纯读，不开事务（#617，
// 理由见 GetNodeConfig，三层 vars 之间没有跨层不变量）。
func (d *DB) loadVarsLayers(ctx context.Context, nodeID, namespaceID string) (local, node, ns map[string]string, err error) {
	ex := queryExec(d)
	if err := nodeExistsOn(ctx, ex, nodeID); err != nil {
		return nil, nil, nil, err
	}
	if err := namespaceExistsOn(ctx, ex, namespaceID); err != nil {
		return nil, nil, nil, err
	}
	local, node = map[string]string{}, map[string]string{}
	var rawLocal, rawNode string
	qerr := ex.queryRowContext(ctx,
		`SELECT local_vars, vars FROM node_configs WHERE node_id = ?`, nodeID).
		Scan(&rawLocal, &rawNode)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return nil, nil, nil, fmt.Errorf("load vars layers: node config: %w", qerr)
	}
	if qerr == nil {
		if local, err = decodeStringMap(rawLocal); err != nil {
			return nil, nil, nil, fmt.Errorf("load vars layers: node local vars: %w", err)
		}
		if node, err = decodeStringMap(rawNode); err != nil {
			return nil, nil, nil, fmt.Errorf("load vars layers: node vars: %w", err)
		}
	}
	ns = map[string]string{}
	var rawNS string
	qerr = ex.queryRowContext(ctx,
		`SELECT vars FROM namespace_configs WHERE namespace_id = ?`, namespaceID).Scan(&rawNS)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return nil, nil, nil, fmt.Errorf("load vars layers: namespace config: %w", qerr)
	}
	if qerr == nil {
		if ns, err = decodeStringMap(rawNS); err != nil {
			return nil, nil, nil, fmt.Errorf("load vars layers: namespace vars: %w", err)
		}
	}
	return local, node, ns, nil
}

// varRefName 把 `vars.<NAME>`（或裸名）归一成名字；返回 ok=false 表示不是 vars 引用。
func varRefName(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	name := strings.TrimPrefix(s, "vars.")
	if name == "" {
		return "", false
	}
	return name, true
}

// ResolveRequiredValues 判定 `spec.requires.values` 里每个 `vars.*` 名字都能解析。
//
// 只处理 `vars.*`（`status.*` / `metadata.*` 是节点内置事实，不用写进 requires.values，见
// anode.md §3.6）。格式坏掉的元素按缺失处理（宁可少派，也不把拼错的引用当成"不需要值"）；
// missing 保留调用方给的**原字符串**（`vars.SOURCE_ROOT`），直接可回显给用户。
func (d *DB) ResolveRequiredValues(ctx context.Context, nodeID, namespaceID string, values []string) (bool, []string, error) {
	names := make([]string, 0, len(values))
	for _, raw := range values {
		s := strings.TrimSpace(raw)
		if !strings.HasPrefix(s, "vars.") {
			continue // 内置事实（status./metadata.）不参与
		}
		name, ok := varRefName(s)
		if !ok {
			continue
		}
		names = append(names, name)
	}
	effective, err := d.EffectiveVars(ctx, nodeID, namespaceID, names)
	if err != nil {
		return false, nil, err
	}
	missing := []string{}
	for _, raw := range values {
		s := strings.TrimSpace(raw)
		if !strings.HasPrefix(s, "vars.") {
			continue
		}
		name, ok := varRefName(s)
		if !ok {
			missing = append(missing, s) // 形状坏 = 缺失（不静默当"无需值"）
			continue
		}
		if _, hit := effective[name]; !hit {
			missing = append(missing, s)
		}
	}
	return len(missing) == 0, missing, nil
}

// EffectiveLimits 返回一台节点的机器级生效并发预算（local ⊕ node）。
//
// 只有两层（anode.md §2 / C16）：total 同名覆盖；perCapability 递归到每个能力键，
// local 同名覆盖 node、未写继承。没有 ns 层。纯读，不开事务（#617，理由见 GetNodeConfig）：
// limits 与 local_limits 同在一行，合并规则没有跨行不变量。
func (d *DB) EffectiveLimits(ctx context.Context, nodeID string) (map[string]any, error) {
	if nodeID == "" {
		return nil, fmt.Errorf("effective limits: empty node_id")
	}
	ex := queryExec(d)
	if err := nodeExistsOn(ctx, ex, nodeID); err != nil {
		return nil, err
	}
	nodeLimits, localLimits := map[string]any{}, map[string]any{}
	var rawNode, rawLocal string
	qerr := ex.queryRowContext(ctx,
		`SELECT limits, local_limits FROM node_configs WHERE node_id = ?`, nodeID).
		Scan(&rawNode, &rawLocal)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return nil, fmt.Errorf("effective limits: %w", qerr)
	}
	if qerr == nil {
		var err error
		if nodeLimits, err = decodeAnyMap(rawNode); err != nil {
			return nil, fmt.Errorf("effective limits: node limits: %w", err)
		}
		if localLimits, err = decodeAnyMap(rawLocal); err != nil {
			return nil, fmt.Errorf("effective limits: local limits: %w", err)
		}
	}
	return mergeLimits(nodeLimits, localLimits), nil
}

// TypedMachineLimits 把「local ⊕ node 合并后的 limits 映射」归一成协议强类型。
//
// 这是 store 里**唯一**的 limits → protocol.Limits 适配点：共享 hash、grant 的 applied 校验与
// attempt 快照都经由它，禁止在别处再写一份「map 怎么读 total/perCapability」的规则（否则两侧
// 对同一份配置算出不同 hash）。缺省语义交给 protocol.MachineConfigHash（total 未设置归一成 1）；
// 这里是保真转换，非法形状（负数 / 非整数 / 未知维度）直接报错，不静默丢弃（写入期已校验，
// 走到这里说明库里已有坏数据）。
func TypedMachineLimits(raw map[string]any) (protocol.Limits, error) {
	out := protocol.Limits{}
	for k, v := range raw {
		switch k {
		case "total":
			n, ok := positiveInt(v)
			if !ok {
				return out, fmt.Errorf("%w: limits.total 不是 ≥1 的整数：%v", ErrConfigInvalid, v)
			}
			out.Total = n
		case "perCapability":
			obj, ok := v.(map[string]any)
			if !ok {
				return out, fmt.Errorf("%w: limits.perCapability 必须是对象", ErrConfigInvalid)
			}
			out.PerCapability = make(map[string]int, len(obj))
			for name, rawVal := range obj {
				n, ok := positiveInt(rawVal)
				if !ok {
					return out, fmt.Errorf("%w: limits.perCapability.%s 不是 ≥1 的整数", ErrConfigInvalid, name)
				}
				out.PerCapability[name] = n
			}
		default:
			return out, fmt.Errorf("%w: limits 未知维度 %q（只认 total / perCapability）", ErrConfigInvalid, k)
		}
	}
	return out, nil
}

// MachineConfigHash 是 store 侧计算「机器生效配置内容 hash」的唯一入口：把合并后的 vars / limits
// （map 形态，来自 node_configs 的 vars/local_vars/limits/local_limits）适配成强类型后调用
// **共享的** protocol.MachineConfigHash。不在 store 复制 canonical 规则，也不把 namespace 默认值、
// revision、token、凭证、envPassthrough 名单带进 hash（那些不是机器配置内容）。
func MachineConfigHash(vars map[string]string, limits map[string]any) (string, error) {
	typed, err := TypedMachineLimits(limits)
	if err != nil {
		return "", err
	}
	return protocol.MachineConfigHash(vars, typed)
}

// mergeLimits 递归逐叶合并两层 limits：后者（local）同名叶子覆盖前者（node）。
func mergeLimits(base, override map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		if childOverride, ok := v.(map[string]any); ok {
			if childBase, ok := out[k].(map[string]any); ok {
				out[k] = mergeLimits(childBase, childOverride)
				continue
			}
		}
		out[k] = v
	}
	return out
}

// AuthorizedNamespaces 返回一台节点的**生效**命名空间列表（申报 ∩ 授权）。
//
// 两边各有一份列表：node_configs.namespaces 是中枢授权（缺省 [] = 不授权），
// nodes.declared_namespaces 是本机申报（hello 上报）。任一侧 "*" = 全部；这是权限，
// 只能收紧，**不做** local 优先（anode.md D7）；返回 ns 名（slug）或 ["*"]（两边都是 "*"）。
//
// 纯读，不开事务（#617；理由见 GetNodeConfig）：这是下发用的交集，真正的授权判定在写事务
// 内重做（namespaceAllowedOn），稍旧的一次交集只会让某个 ns 本轮多收敛一次。
func (d *DB) AuthorizedNamespaces(ctx context.Context, nodeID string) ([]string, error) {
	if nodeID == "" {
		return nil, fmt.Errorf("authorized namespaces: empty node_id")
	}
	ex := queryExec(d)
	var rawDeclared string
	err := ex.queryRowContext(ctx,
		`SELECT declared_namespaces FROM nodes WHERE id = ?`, nodeID).Scan(&rawDeclared)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("authorized namespaces: %w", err)
	}
	declared, err := decodeStringList(rawDeclared)
	if err != nil {
		return nil, fmt.Errorf("authorized namespaces: %w", err)
	}
	authorized := []string{}
	var rawAuthorized string
	qerr := ex.queryRowContext(ctx,
		`SELECT namespaces FROM node_configs WHERE node_id = ?`, nodeID).Scan(&rawAuthorized)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return nil, fmt.Errorf("authorized namespaces: %w", qerr)
	}
	if qerr == nil {
		if authorized, err = decodeStringList(rawAuthorized); err != nil {
			return nil, fmt.Errorf("authorized namespaces: %w", err)
		}
	}
	return intersectNamespaces(authorized, declared), nil
}

// AuthorizedNamespacesBatch 是一次读多台节点的「申报 ∩ 授权」（#962：节点列表每行三条读的第 3 条）。
//
// 判定与 AuthorizedNamespaces 同源（intersectNamespaces）：节点不存在时报 ErrNotFound，
// 否则缺配置行 = 谁都不授权。
func (d *DB) AuthorizedNamespacesBatch(ctx context.Context, nodeIDs []string) (map[string][]string, error) {
	out := make(map[string][]string, len(nodeIDs))
	args := make([]any, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		if _, seen := out[id]; seen {
			continue
		}
		out[id] = nil
		args = append(args, id)
	}
	if len(args) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := d.queryContext(ctx,
		`SELECT n.id, n.declared_namespaces, COALESCE(c.namespaces, '')
		   FROM nodes n LEFT JOIN node_configs c ON c.node_id = n.id
		  WHERE n.id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("authorized namespaces: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID, rawDeclared, rawAuthorized string
		if err := rows.Scan(&nodeID, &rawDeclared, &rawAuthorized); err != nil {
			return nil, fmt.Errorf("authorized namespaces: %w", err)
		}
		declared, derr := decodeStringList(rawDeclared)
		if derr != nil {
			return nil, fmt.Errorf("authorized namespaces: %w", derr)
		}
		authorized, aerr := decodeStringList(rawAuthorized)
		if aerr != nil {
			return nil, fmt.Errorf("authorized namespaces: %w", aerr)
		}
		out[nodeID] = intersectNamespaces(authorized, declared)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("authorized namespaces: %w", err)
	}
	for _, v := range out {
		if v == nil {
			return nil, ErrNotFound
		}
	}
	return out, nil
}

// intersectNamespaces 计算「申报 ∩ 授权」，两边都支持 "*"。
//
// 结果：两边都 "*" → ["*"]；一侧 "*" → 另一侧；否则取交集（按授权顺序）。
func intersectNamespaces(authorized, declared []string) []string {
	authz := normalizeNamespaceList(authorized)
	decl := normalizeNamespaceList(declared)
	authAll, declAll := hasWildcard(authz), hasWildcard(decl)
	switch {
	case authAll && declAll:
		return []string{NamespaceWildcard}
	case authAll:
		return decl
	case declAll:
		return authz
	}
	declSet := make(map[string]struct{}, len(decl))
	for _, n := range decl {
		declSet[n] = struct{}{}
	}
	out := make([]string, 0, len(authz))
	seen := make(map[string]struct{}, len(authz))
	for _, n := range authz {
		if _, ok := declSet[n]; !ok {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out
}

// hasWildcard 报告列表里是否有 "*"。
func hasWildcard(list []string) bool {
	for _, n := range list {
		if n == NamespaceWildcard {
			return true
		}
	}
	return false
}

// namespacesAllow 报告生效列表是否覆盖某个 ns 名。
func namespacesAllow(effective []string, namespaceName string) bool {
	if hasWildcard(effective) {
		return true
	}
	for _, n := range effective {
		if n == namespaceName {
			return true
		}
	}
	return false
}

// normalizeNamespaceList 去空白、去空项、去重（保持首次出现顺序）。
func normalizeNamespaceList(list []string) []string {
	out := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, raw := range list {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}
