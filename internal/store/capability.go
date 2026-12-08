package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/zzjcool/anotify/internal/artifact"
)

// 能力领域（v4，capability.md §2/§3/§8）。
//
// 三条不变量（本文件是它们的唯一落点）：
//
//	① 两级内容身份：foldKey 判「是不是同一行」，digest 是部署身份（含 version）。
//	② 改 next / displayName **不产生新版本**：同一行原地更新（next 同时重建 edges
//	   并写一条 capability.routing_changed 事件），digest 不变，不重推节点。
//	③ 显式 version 的内容不可变：同 (ns,name,version) 的执行正文不同 → 409 语义的
//	   ErrVersionConflict（稳定码 version_content_immutable）。
//
// 执行正文 = spec.params/requires/lifecycle/concurrency/run；next 与 displayName
// 是既定例外，可原地变化（它们不进 digest）。

// ErrCapabilityInvalid 表示能力的正文（spec）不合法（客户端可修 → HTTP 400）。
//
// 形状规则只有一份（artifact.Validate）；这里只把它归成一个 store 层的哨兵错误。
var ErrCapabilityInvalid = errors.New("capability_invalid")

// ErrVersionConflict 表示 (namespace, name, version) 已经存在，但执行正文**不同**。
//
// 版本行不可变：同一个 name@version 不许换内容覆盖，也不会被静默改写成别的版本号。
// 判定用 artifact.SameContent（digest 相等）；next / displayName 是既定例外。
var ErrVersionConflict = errors.New("store: capability version already exists with different content")

// CodeVersionContentImmutable 是 ErrVersionConflict 的稳定机器码
// （capability.md §6.1 / §9.2：server 直接把它写进 Status.reason）。
const CodeVersionContentImmutable = artifact.CodeVersionContentImmutable

// VersionConflictError 给 server 一个稳定的 Code()（映射 version_content_immutable），
// 同时 errors.Is(err, ErrVersionConflict) 仍然成立。
type VersionConflictError struct {
	NamespaceID string
	Name        string
	Version     int
}

func (e *VersionConflictError) Error() string {
	if e == nil {
		return "store: capability version conflict"
	}
	return fmt.Sprintf("%s: %s@%d（版本行不可变；改内容请开新版本）",
		ErrVersionConflict.Error(), e.Name, e.Version)
}

func (e *VersionConflictError) Unwrap() error { return ErrVersionConflict }

func (e *VersionConflictError) Code() string { return CodeVersionContentImmutable }

// ErrRoutingDiffers 表示同版本、同内容的 create 带着**不同的 spec.join**。
//
// 路由是**原地可变**的事实（PATCH spec.next / spec.join），不随 create 生效。join 以前在这里被
// 静默丢弃（digest/foldKey 都不含它，于是新声明默默消失，#812 review r1 阻断 2）；
// 现在报错，调用方拿着可执行的错误去 PATCH 或抬版本号。
//
// next 不同仍按 foldKey 复用（既有契约：next 不参与身份，用例
// TestCapabilitySpecNextNotInDigest 钉着），改 next 走 PATCH spec.next。
var ErrRoutingDiffers = errors.New("store: 同版本内容相同但 spec.join 声明不同")

// RoutingDiffersError 带上新旧 join 声明，让调用方知道改什么。
type RoutingDiffersError struct {
	Name     string
	Version  int
	JoinFrom string
	JoinTo   string
}

func (e *RoutingDiffersError) Error() string {
	return fmt.Sprintf("%s: %s@%d 的 spec.join %s → %s（create 只做幂等复用；请 PATCH spec.join 改指向 / 清空，或抬高 version 开新版本）",
		ErrRoutingDiffers.Error(), e.Name, e.Version, e.JoinFrom, e.JoinTo)
}

// Unwrap 让 errors.Is(err, ErrRoutingDiffers) 成立。
func (e *RoutingDiffersError) Unwrap() error { return ErrRoutingDiffers }

// CapabilityVersion 是 capability_versions 表的一行：一个 name@version 的定义。
//
// Spec 是正文（params / next / run / requires / lifecycle / concurrency）。
// 其余字段是身份与记账：Digest（含 version 的部署身份）、FoldKey（不含 version
// 的折叠键）、InstalledFrom（首次安装来源）、ResourceVersion（写并发令牌）。
type CapabilityVersion struct {
	ID          string `json:"id"`
	NamespaceID string `json:"namespaceId"`
	Name        string `json:"name"`
	// DisplayName 是纯展示标签：不参与 digest / foldKey，改它不产生新版本。
	DisplayName string `json:"displayName"`
	Version     int    `json:"version"`
	// Digest 是部署身份（`sha256:<hex>`，含 version）。
	Digest string `json:"digest"`
	// FoldKey 是折叠键（`sha256:<hex>`，不含 version / next / displayName）。
	FoldKey string `json:"foldKey"`
	// InstalledFrom 是首次安装来源（安装回执 id；空 = 手建，复用不覆盖）。
	InstalledFrom   string `json:"installedFrom,omitempty"`
	ResourceVersion int64  `json:"resourceVersion"`
	CreatedAt       int64  `json:"createdAt"`
	// Spec 是正文。不进 JSON 响应（列表/详情形状由端点决定）。
	Spec artifact.Spec `json:"-"`
}

// Artifact 把行拼成一份完整产物：metadata 来自列，正文来自 Spec 字段。
//
// 「行 → 产物」只有这一处拼装：校验、digest、读取时拼产物都走它。多拼一份的后果是
// 某天有人少填一个字段，digest 与正文悄悄不一致（症状是部署永远被判成 stale）。
func (c *CapabilityVersion) Artifact() artifact.Artifact {
	if c == nil {
		return artifact.Artifact{}
	}
	return artifact.Artifact{
		APIVersion: artifact.APIVersion,
		Kind:       artifact.KindCapability,
		Metadata: artifact.Metadata{
			Name:        c.Name,
			Version:     c.Version,
			DisplayName: c.DisplayName,
		},
		Spec: c.Spec,
	}
}

// capabilityColumns 是统一的列顺序，scanCapabilityRow 依赖它。
const capabilityColumns = `id, namespace_id, name, display_name, version, spec, digest,
	fold_key, installed_from, resource_version, created_at`

type CapabilityVisibility int

const (
	CapabilityLive CapabilityVisibility = iota
	CapabilityIncludingDeleted
	CapabilityOnlyDeleted
)

const (
	capabilityLivePredicate    = "deleted_at IS NULL"
	capabilityDeletedPredicate = "deleted_at IS NOT NULL"
)

func capabilityVisibilitySQL(vis CapabilityVisibility) string {
	switch vis {
	case CapabilityIncludingDeleted:
		return ""
	case CapabilityOnlyDeleted:
		return " AND " + capabilityDeletedPredicate
	}
	return " AND " + capabilityLivePredicate
}

// normalizeCapability 校验并归一正文，返回归一后的产物（默认值已补齐）。
// 归一化是「省略 ≡ 显式默认」的实现：Normalize 补齐 maxAttempts / resultTtlSec /
// maxPerNode / params / next / requires 的空缺，所以同一份语义只有一份规范字节。
// 校验失败是客户端可修的错（ErrCapabilityInvalid → 400）。
func normalizeCapability(c *CapabilityVersion) (artifact.Artifact, error) {
	return normalizeCapabilityWith(c, artifact.Validate)
}

// normalizeCapabilityMetadata 是 PATCH 用的变体：跳过 #612 的 params 可用性判据（PATCH 只改元数据）。
func normalizeCapabilityMetadata(c *CapabilityVersion) (artifact.Artifact, error) {
	return normalizeCapabilityWith(c, artifact.ValidateMetadataUpdate)
}

func normalizeCapabilityWith(c *CapabilityVersion, validate func(*artifact.Artifact) error) (artifact.Artifact, error) {
	if c == nil {
		return artifact.Artifact{}, fmt.Errorf("%w: 能力为空", ErrCapabilityInvalid)
	}
	a := c.Artifact()
	norm, err := artifact.Normalize(&a)
	if err != nil {
		return artifact.Artifact{}, fmt.Errorf("%w: %w", ErrCapabilityInvalid, err)
	}
	// %w 不用 %s：*artifact.Error 留在链上，handler 才能透出短码与 causes[].field。
	if verr := validate(norm); verr != nil {
		return artifact.Artifact{}, fmt.Errorf("%w: %w", ErrCapabilityInvalid, verr)
	}
	return *norm, nil
}

// validateNewCapabilityConcurrency 只判新写的一行（#737）：PATCH 只改 displayName / next、
// 同内容重发走复用、playbook 安装来自不可变的版本行，这三类都不该在升级后变 400。
func validateNewCapabilityConcurrency(spec artifact.Spec) error {
	if ierr := artifact.ValidateConcurrencyIsolation(&spec); ierr != nil {
		return fmt.Errorf("%w: %w", ErrCapabilityInvalid, ierr)
	}
	return nil
}

// marshalCapabilitySpec 把（已归一的）正文序列成落库字节。
//
// 规范字节只来自 json.Marshal(artifact.Spec)：struct 字段顺序固定、map 键有序、
// params 已归一。同一份语义因此永远得到同一串字节（foldKey 的字节相等比较依赖它）。
func marshalCapabilitySpec(spec artifact.Spec) ([]byte, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("marshal capability spec: %w", err)
	}
	return raw, nil
}

// CreateCapability 写入一个能力版本（内容寻址或显式版本）。
//
//   - 省略 version（<=0）：先按 foldKey 在 (ns, name) 内找同内容行；有则复用
//     （创建复用不修改已存在资源），没有才分配 max+1。
//   - 显式 version：已存在且 SameContent → 只读复用；
//     执行正文不同 → *VersionConflictError（errors.Is(err, ErrVersionConflict)）。
func (d *DB) CreateCapability(ctx context.Context, c *CapabilityVersion) error {
	return d.writeTx(ctx, "create capability: begin tx", func(ex txExec) error {
		if err := createCapabilityTx(ctx, ex, c); err != nil {
			return err
		}
		return nil
	})
}

// createCapabilityTx 是建能力的**唯一**实现（CreateCapability 只是给它开事务）。
//
// ex 决定「读走哪里」：事务外传 *DB，事务内传 txExec。
func createCapabilityTx(ctx context.Context, ex queryExec, c *CapabilityVersion) error {
	if c == nil {
		return fmt.Errorf("create capability: nil")
	}
	if err := requireNamespace(c.NamespaceID); err != nil {
		return err
	}
	if strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("create capability: empty name")
	}

	// ① 显式版本先把版本号放进产物（digest 吃 version）；内容寻址的版本号在下面定。
	explicit := c.Version > 0
	if explicit {
		norm, err := normalizeCapability(c)
		if err != nil {
			return err
		}
		c.Spec = norm.Spec
		existing, gerr := getCapabilityOn(ctx, ex, c.NamespaceID, c.Name, c.Version, CapabilityLive)
		switch {
		case gerr == nil:
			return reuseCapabilityOn(ctx, ex, c, existing)
		case !errors.Is(gerr, ErrNotFound):
			return fmt.Errorf("lookup explicit capability version: %w", gerr)
		}
		if err := validateFallbackParamsOn(ctx, ex, c.NamespaceID, norm.Spec); err != nil {
			return err
		}
		if err := validateNewCapabilityConcurrency(norm.Spec); err != nil {
			return err
		}
		return insertCapabilityOn(ctx, ex, c, &norm)
	}

	// ② 省略 version = 内容寻址：先算 foldKey（不含 version），再找同内容行。
	norm, err := normalizeCapability(c)
	if err != nil {
		return err
	}
	foldDoc := artifact.Artifact{Metadata: artifact.Metadata{Name: c.Name}, Spec: norm.Spec}
	foldKey, err := artifact.FoldKey(&foldDoc)
	if err != nil {
		return fmt.Errorf("fold key for %s: %w", c.Name, err)
	}
	existing, gerr := getCapabilityByFoldKeyOn(ctx, ex, c.NamespaceID, c.Name, foldKey)
	switch {
	case gerr == nil:
		return reuseCapabilityOn(ctx, ex, c, existing)
	case !errors.Is(gerr, ErrNotFound):
		return fmt.Errorf("lookup capability by fold key: %w", gerr)
	}

	// 没有同内容行 → 分配下一个版本号，再用含 version 的 digest 作为部署身份。
	next, nerr := nextCapabilityVersionOn(ctx, ex, c.NamespaceID, c.Name)
	if nerr != nil {
		return nerr
	}
	c.Version = next
	norm.Metadata.Version = next
	if err := validateFallbackParamsOn(ctx, ex, c.NamespaceID, norm.Spec); err != nil {
		return err
	}
	if err := validateNewCapabilityConcurrency(norm.Spec); err != nil {
		return err
	}
	return insertCapabilityOn(ctx, ex, c, &norm)
}

func validateFallbackParamsOn(ctx context.Context, ex queryExec, namespaceID string, spec artifact.Spec) error {
	fb := spec.Lifecycle.OnFailure
	if fb == nil || strings.TrimSpace(fb.To) == "" {
		return nil
	}
	target, err := resolveRefOn(ctx, ex, namespaceID, fb.To)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrRefUnresolved) {
		return nil // 目标还没建：留给运行期白名单，或由 playbook 计划检查。
	}
	if err != nil {
		return fmt.Errorf("resolve onFailure target %q: %w", fb.To, err)
	}
	missing := artifact.MissingFallbackParams(spec.Params, target.Spec.Params, fb.Params)
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%w: lifecycle.onFailure 指向 %s，但 %v 既不在父能力 params 的必填/默认值里，也不在 onFailure.params 里（真失败时只会落一条 param_missing 剪枝）",
		ErrCapabilityInvalid, target.Name, missing)
}

// insertCapabilityOn 落一行能力版本（调用方已确定版本号与归一正文）。
//
// 唯一冲突只可能来自并发写同一 (name, version) 或同一 digest：
// 回查后按「同内容折叠 / 异内容冲突」判定，绝不静默覆盖。
func insertCapabilityOn(ctx context.Context, ex queryExec, c *CapabilityVersion, norm *artifact.Artifact) error {
	digest, err := artifact.Digest(norm)
	if err != nil {
		return fmt.Errorf("digest capability %s@%d: %w", c.Name, c.Version, err)
	}
	foldKey, err := artifact.FoldKey(norm)
	if err != nil {
		return fmt.Errorf("fold key for %s@%d: %w", c.Name, c.Version, err)
	}
	specJSON, err := marshalCapabilitySpec(norm.Spec)
	if err != nil {
		return err
	}
	c.Spec = norm.Spec
	c.Digest = digest
	c.FoldKey = foldKey
	if c.CreatedAt == 0 {
		c.CreatedAt = Now()
	}
	if c.ResourceVersion == 0 {
		c.ResourceVersion = 1
	}
	if c.ID == "" {
		c.ID = NewCapabilityID(strings.TrimPrefix(digest, artifact.DigestPrefix))
	}

	_, ierr := ex.execContext(ctx,
		`INSERT INTO capability_versions
		   (id, namespace_id, name, display_name, version, spec, digest, fold_key,
		    installed_from, resource_version, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.NamespaceID, c.Name, c.DisplayName, c.Version, string(specJSON),
		digest, foldKey, c.InstalledFrom, c.ResourceVersion, c.CreatedAt)
	if ierr == nil {
		// 名字级 edges 只属于 live latest；同事务插入历史低版本不改投影。
		latest, err := getCapabilityLatestOn(ctx, ex, c.NamespaceID, c.Name)
		if err != nil {
			return fmt.Errorf("lookup latest capability after insert: %w", err)
		}
		if latest.ID == c.ID {
			return rebuildCapabilityEdgesOn(ctx, ex, c.NamespaceID, c.Name, norm.Spec.Next)
		}
		return nil
	}
	if !isUniqueConstraintError(ierr) {
		return fmt.Errorf("insert capability: %w", ierr)
	}

	// 并发冲突：先按 (name, version) 回查，再按 digest 回查。
	existing, gerr := getCapabilityOn(ctx, ex, c.NamespaceID, c.Name, c.Version, CapabilityLive)
	if gerr == nil {
		return reuseCapabilityOn(ctx, ex, c, existing)
	}
	if !errors.Is(gerr, ErrNotFound) {
		return fmt.Errorf("lookup capability after conflict: %w", gerr)
	}
	same, serr := getCapabilityByDigestOn(ctx, ex, c.NamespaceID, digest)
	if serr == nil {
		return reuseCapabilityOn(ctx, ex, c, same)
	}
	if !errors.Is(serr, ErrNotFound) {
		return fmt.Errorf("lookup capability by digest after conflict: %w", serr)
	}
	return fmt.Errorf("insert capability: %w", ierr)
}

// reuseCapabilityOn is create-only idempotence: existing routing and metadata never change.
// Mutable exceptions require an explicit CAS update. Content remains immutable.
func reuseCapabilityOn(ctx context.Context, ex queryExec, c, existing *CapabilityVersion) error {
	if existing == nil {
		return nil
	}
	incoming := artifact.Artifact{Metadata: artifact.Metadata{Name: c.Name, Version: existing.Version}, Spec: c.Spec}
	stored := existing.Artifact()
	sameContent, err := artifact.SameContent(&incoming, &stored)
	if err != nil {
		return fmt.Errorf("compare capability content: %w", err)
	}
	if !sameContent {
		return &VersionConflictError{NamespaceID: existing.NamespaceID, Name: existing.Name, Version: existing.Version}
	}
	if err := reuseRoutingCheck(c.Name, existing, c.Spec); err != nil {
		return err
	}

	*c = *existing
	return nil
}

func reuseRoutingCheck(name string, existing *CapabilityVersion, incoming artifact.Spec) error {
	if sameJoin(existing.Spec.Join, incoming.Join) {
		return nil
	}
	return &RoutingDiffersError{
		Name: name, Version: existing.Version,
		JoinFrom: joinLabel(existing.Spec.Join), JoinTo: joinLabel(incoming.Join),
	}
}

func joinLabel(j *artifact.Join) string {
	if j == nil {
		return "未声明"
	}
	return j.Policy + "@" + j.To
}

func sameJoin(a, b *artifact.Join) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Policy == b.Policy && a.To == b.To
}

// sameStringList 判定两个列表是否逐元素相同（nil 与 [] 视为相同）。
func sameStringList(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// UpdateNext 原地替换某个能力版本的 spec.next（不产生新版本）。
//
// 同一事务内做三件事（capability.md §3「改 next 到底发生了什么」）：
//
//  1. 该行 spec.next 原地更新（digest 不变）；
//  2. 该能力的 edges 整体重建（DELETE + INSERT，无端口概念）；
//  3. 落一条 capability.routing_changed 事件（旧 next → 新 next）。
//
// version<=0 表示 latest。返回更新后的行。
func (d *DB) UpdateNext(ctx context.Context, namespaceID, name string, version int, next []string, expectedVersion string) (*CapabilityVersion, error) {
	return d.UpdateCapability(ctx, namespaceID, name, version, CapabilityPatch{Next: &next}, expectedVersion)
}

// UpdateJoin 原地替换（或清除）某个能力版本的 spec.join（不产生新版本）。
//
// join 是路由事实：与 UpdateNext 同一写入路径（CAS + 重建投影），nil = 清除声明。
// 新声明仍要满足 `join.to ∈ spec.next`（由 normalizeCapabilityMetadata 校验）。
func (d *DB) UpdateJoin(ctx context.Context, namespaceID, name string, version int, join *artifact.Join, expectedVersion string) (*CapabilityVersion, error) {
	return d.UpdateCapability(ctx, namespaceID, name, version, CapabilityPatch{Join: &JoinPatch{Value: join}}, expectedVersion)
}

// rebuildCapabilityEdgesOn 整体替换一个能力名的出边（无端口，to_ref 原样保存）。
//
// from_ref 是**能力名**（不是 id / 不是带版本的引用）：边是 next 的投影，
// 「这个能力有哪些出边」只有一份事实。
func rebuildCapabilityEdgesOn(ctx context.Context, ex queryExec, namespaceID, name string, next []string) error {
	if _, err := ex.execContext(ctx,
		`DELETE FROM edges WHERE namespace_id = ? AND from_is_source = 0 AND from_ref = ?`,
		namespaceID, name); err != nil {
		return fmt.Errorf("clear capability edges: %w", err)
	}
	now := Now()
	for _, toRef := range next {
		ref := strings.TrimSpace(toRef)
		if ref == "" {
			continue
		}
		if _, err := ex.execContext(ctx,
			`INSERT INTO edges (namespace_id, from_is_source, from_ref, to_ref, created_at)
			 VALUES (?,0,?,?,?)
			 ON CONFLICT(namespace_id, from_is_source, from_ref, to_ref) DO NOTHING`,
			namespaceID, name, ref, now); err != nil {
			return fmt.Errorf("insert capability edge %s -> %s: %w", name, ref, err)
		}
	}
	return nil
}

// EventTypeCapabilityRoutingChanged 是「改线」事件类型（capability.md §3）。
const EventTypeCapabilityRoutingChanged = "capability.routing_changed"

// eventSourceHub 是中枢自身产生的事件来源名（不是用户建的源）。
const eventSourceHub = "hub"

// EventReasonRoutingChanged 是改线事件的稳定原因码。
const EventReasonRoutingChanged = "RoutingChanged"

// insertRoutingChangedEventOn 落一条 capability.routing_changed 事件（旧 next → 新 next）。
//
// 路由事件不属于任何 trace：trace_id 用能力 id 作关联键（同一能力的改线历史可查）。
func insertRoutingChangedEventOn(ctx context.Context, ex queryExec, c *CapabilityVersion, from, to []string) error {
	payload, err := json.Marshal(map[string]any{
		"capability": c.Name,
		"version":    c.Version,
		"from":       append(make([]string, 0, len(from)), from...),
		"to":         append(make([]string, 0, len(to)), to...),
	})
	if err != nil {
		return fmt.Errorf("marshal routing changed payload: %w", err)
	}
	if _, err := ex.execContext(ctx,
		`INSERT INTO events (id, namespace_id, trace_id, source, type, payload, reason, created_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		NewEventID(), c.NamespaceID, c.ID, eventSourceHub,
		EventTypeCapabilityRoutingChanged, string(payload), EventReasonRoutingChanged, Now()); err != nil {
		return fmt.Errorf("insert routing changed event: %w", err)
	}
	return nil
}

// getCapabilityByFoldKeyOn 按折叠键找同内容行（事务内外共用一份 SQL）。
func getCapabilityByFoldKeyOn(ctx context.Context, ex queryExec, namespaceID, name, foldKey string) (*CapabilityVersion, error) {
	return scanCapabilityOn(ctx, ex,
		`SELECT `+capabilityColumns+` FROM capability_versions
		 WHERE namespace_id = ? AND name = ? AND fold_key = ? AND `+capabilityLivePredicate+` ORDER BY version DESC LIMIT 1`,
		namespaceID, name, foldKey)
}

// nextCapabilityVersionOn 返回某 name 的下一个版本号（无定义时返回 1）。
//
// 写入路径必须在事务内算，否则两次并发创建会拿到同一个 next，后一个直接撞 UNIQUE。
func nextCapabilityVersionOn(ctx context.Context, ex queryExec, namespaceID, name string) (int, error) {
	var maxV sql.NullInt64
	if err := ex.queryRowContext(ctx,
		`SELECT MAX(version) FROM capability_versions WHERE namespace_id = ? AND name = ? AND `+capabilityLivePredicate,
		namespaceID, name).Scan(&maxV); err != nil {
		return 0, fmt.Errorf("next capability version: %w", err)
	}
	if !maxV.Valid {
		return 1, nil
	}
	return int(maxV.Int64) + 1, nil
}

// getCapabilityByDigestOn 按 (namespace_id, digest) 取已有版本（事务内外共用）。
func getCapabilityByDigestOn(ctx context.Context, ex queryExec, namespaceID, digest string) (*CapabilityVersion, error) {
	return scanCapabilityOn(ctx, ex,
		`SELECT `+capabilityColumns+` FROM capability_versions WHERE namespace_id = ? AND digest = ? AND `+capabilityLivePredicate,
		namespaceID, digest)
}

// scanCapabilityOn 是 scanCapabilityRow 的查询封装：所有读都经 ex，
// 事务内传 txExec 才能看到本事务刚写入的行（见 txexec.go）。
func scanCapabilityOn(ctx context.Context, ex queryExec, query string, args ...any) (*CapabilityVersion, error) {
	var c CapabilityVersion
	err := scanCapabilityRow(ex.queryRowContext(ctx, query, args...), &c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func scanCapabilityRow(row scanner, c *CapabilityVersion) error {
	var spec string
	if err := row.Scan(
		&c.ID, &c.NamespaceID, &c.Name, &c.DisplayName, &c.Version, &spec, &c.Digest,
		&c.FoldKey, &c.InstalledFrom, &c.ResourceVersion, &c.CreatedAt,
	); err != nil {
		return err
	}
	if strings.TrimSpace(spec) != "" {
		if err := json.Unmarshal([]byte(spec), &c.Spec); err != nil {
			return fmt.Errorf("decode capability spec: %w", err)
		}
	}
	// 空列表纪律：库里存的是 []，读出来也必须是 [] 而不是 null。
	if c.Spec.Next == nil {
		c.Spec.Next = []string{}
	}
	if c.Spec.Requires.Commands == nil {
		c.Spec.Requires.Commands = []string{}
	}
	if c.Spec.Requires.Values == nil {
		c.Spec.Requires.Values = []string{}
	}
	if len(c.Spec.Params) == 0 {
		c.Spec.Params = json.RawMessage(`{}`)
	}
	return nil
}

// GetCapability 按 name + version 取能力定义；未命中返回 ErrNotFound。
func (d *DB) GetCapability(ctx context.Context, namespaceID, name string, version int) (*CapabilityVersion, error) {
	return getCapabilityOn(ctx, d, namespaceID, name, version, CapabilityLive)
}

func (d *DB) GetCapabilityForSnapshot(ctx context.Context, namespaceID, name string, version int) (*CapabilityVersion, error) {
	return getCapabilityOn(ctx, d, namespaceID, name, version, CapabilityIncludingDeleted)
}

func getCapabilityOn(ctx context.Context, ex queryExec, namespaceID, name string, version int, vis CapabilityVisibility) (*CapabilityVersion, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	return scanCapabilityOn(ctx, ex,
		`SELECT `+capabilityColumns+` FROM capability_versions
		 WHERE namespace_id = ? AND name = ? AND version = ?`+capabilityVisibilitySQL(vis),
		namespaceID, name, version)
}

// GetCapabilityByID 按 ID 取能力定义；未命中返回 ErrNotFound。
func (d *DB) GetCapabilityByID(ctx context.Context, namespaceID, id string) (*CapabilityVersion, error) {
	return getCapabilityByIDOn(ctx, d, namespaceID, id, CapabilityLive)
}

// GetCapabilityByIDIncludingDeleted 按 ID 取能力定义（CapabilityIncludingDeleted）。
//
// #803：任务行钉住的是一份历史事实（capability_id + digest），软删只该拦住**新的触发解析**，
// 不该斩断已启动任务的 next 与 onFailure 契约。调用方必须已经持有一条真实任务 / attempt / 部署引用，
// 否则就是在用这条读法绕过软删的可见性语义。未命中（含命名空间不符）返回 ErrNotFound。
func (d *DB) GetCapabilityByIDIncludingDeleted(ctx context.Context, namespaceID, id string) (*CapabilityVersion, error) {
	return getCapabilityByIDOn(ctx, d, namespaceID, id, CapabilityIncludingDeleted)
}

// ListDeletedCapabilitiesByIDs 按 id 点名取**只剩软删行**的能力定义（#845）：历史 trace 仍要
// 显示它当初的 displayName，否则整跳只能塌成「能力已删除」。
//
// 与 GetCapabilityByIDIncludingDeleted 同一条判据：调用方必须持有真实的执行引用（这里是
// Trace 里 tasks[] 的 capability_id）。可见性入口（能力列表、创建、派发解析）仍按
// `deleted_at IS NULL` 过滤，删除语义不变。物理回收（PurgeDeletedCapabilities）之后这里
// 读不到任何行，调用方据此退回「能力已删除」。
func (d *DB) ListDeletedCapabilitiesByIDs(ctx context.Context, namespaceID string, ids []string) ([]*CapabilityVersion, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	out := []*CapabilityVersion{}
	for start := 0; start < len(ids); start += traceSummaryChunk {
		end := start + traceSummaryChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := append([]any{namespaceID}, anyArgs(chunk)...)
		rows, err := d.cachedQueryContext(ctx,
			`SELECT `+capabilityColumns+` FROM capability_versions
			  WHERE namespace_id = ?`+capabilityVisibilitySQL(CapabilityOnlyDeleted)+` AND id IN (`+placeholdersFor(len(chunk))+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("list deleted capabilities: %w", err)
		}
		for rows.Next() {
			var c CapabilityVersion
			if err := scanCapabilityRow(rows, &c); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan deleted capability: %w", err)
			}
			out = append(out, &c)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list deleted capabilities: %w", err)
		}
		rows.Close()
	}
	return out, nil
}

func getCapabilityByIDOn(ctx context.Context, ex queryExec, namespaceID, id string, vis CapabilityVisibility) (*CapabilityVersion, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	return scanCapabilityOn(ctx, ex,
		`SELECT `+capabilityColumns+` FROM capability_versions WHERE namespace_id = ? AND id = ?`+capabilityVisibilitySQL(vis),
		namespaceID, id)
}

// capabilityIdentity 是派发与身份核对只需要的那三列（不解码 spec 正文）。
type capabilityIdentity struct {
	Name    string
	Version int
	Digest  string
}

func getCapabilityIdentityByDigestOn(ctx context.Context, ex queryExec, namespaceID, digest string, vis CapabilityVisibility) (*capabilityIdentity, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	return scanCapabilityIdentityOn(ctx, ex,
		`SELECT name, version, digest FROM capability_versions WHERE namespace_id = ? AND digest = ?`+capabilityVisibilitySQL(vis),
		namespaceID, digest)
}

func getCapabilityIdentityByIDOn(ctx context.Context, ex queryExec, namespaceID, id string, vis CapabilityVisibility) (*capabilityIdentity, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	return scanCapabilityIdentityOn(ctx, ex,
		`SELECT name, version, digest FROM capability_versions WHERE namespace_id = ? AND id = ?`+capabilityVisibilitySQL(vis),
		namespaceID, id)
}

func scanCapabilityIdentityOn(ctx context.Context, ex queryExec, query string, args ...any) (*capabilityIdentity, error) {
	var id capabilityIdentity
	err := ex.queryRowContext(ctx, query, args...).Scan(&id.Name, &id.Version, &id.Digest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read capability identity: %w", err)
	}
	return &id, nil
}

func capabilitySpecOn(ctx context.Context, ex queryExec, capabilityID string, vis CapabilityVisibility) (*artifact.Spec, error) {
	var specJSON string
	err := ex.queryRowContext(ctx,
		`SELECT spec FROM capability_versions WHERE id = ?`+capabilityVisibilitySQL(vis), capabilityID).Scan(&specJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read capability spec: %w", err)
	}
	var spec artifact.Spec
	if trimmed := strings.TrimSpace(specJSON); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &spec); err != nil {
			return nil, fmt.Errorf("decode capability spec: %w", err)
		}
	}
	return &spec, nil
}

// SetCapabilityDisplayName 只更新 display_name（与 resource_version 令牌）。
//
// **不碰 digest / foldKey**：displayName 不参与内容身份，改它不产生新版本。
// This immutable-ID CAS delegates to the same mutable-exception transaction as UpdateCapability.
func (d *DB) SetCapabilityDisplayName(ctx context.Context, namespaceID, id, displayName string, expectedRV int64) error {
	if err := requireNamespace(namespaceID); err != nil {
		return err
	}
	if expectedRV <= 0 {
		return ErrResourceVersionRequired
	}
	return d.writeTx(ctx, "set capability display name", func(ex txExec) error {
		cur, err := getCapabilityByIDOn(ctx, ex, namespaceID, id, CapabilityLive)
		if err != nil {
			return err
		}
		if err := checkResourceRevision(expectedRV, cur.ID, cur.ResourceVersion); err != nil {
			return err
		}
		if _, err := updateCapabilityOn(ctx, ex, cur, CapabilityPatch{DisplayName: &displayName}); err != nil {
			return err
		}
		return ex.commit()
	})
}

// getPinnedCapabilityByIDOn retains execution facts, even after logical deletion.
// Callers must already own a real Task/attempt/deployment reference to this UID.
func getPinnedCapabilityByIDOn(ctx context.Context, ex queryExec, namespaceID, id string) (*CapabilityVersion, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	return scanCapabilityOn(ctx, ex, "SELECT "+capabilityColumns+" FROM capability_versions WHERE namespace_id = ? AND id = ?", namespaceID, id)
}

// ListCapabilities 列出命名空间内全部能力定义（与 ListCapabilitiesPage 同序：name 升序、同名内 version 降序；空列表返回 []）。
func (d *DB) ListCapabilities(ctx context.Context, namespaceID string) ([]*CapabilityVersion, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+capabilityColumns+` FROM capability_versions
		 WHERE namespace_id = ? AND `+capabilityLivePredicate+` ORDER BY name, version DESC`, namespaceID)
	if err != nil {
		return nil, fmt.Errorf("list capabilities: %w", err)
	}
	defer rows.Close()
	out := []*CapabilityVersion{}
	for rows.Next() {
		var c CapabilityVersion
		if err := scanCapabilityRow(rows, &c); err != nil {
			return nil, fmt.Errorf("scan capability row: %w", err)
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// ListCapabilityVersionsByName 列出一个名字的全部可见版本（version 降序；空列表返回 []）。
func (d *DB) ListCapabilityVersionsByName(ctx context.Context, namespaceID, name string) ([]*CapabilityVersion, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+capabilityColumns+` FROM capability_versions
		 WHERE namespace_id = ? AND name = ? AND `+capabilityLivePredicate+` ORDER BY version DESC`, namespaceID, name)
	if err != nil {
		return nil, fmt.Errorf("list capability versions by name: %w", err)
	}
	defer rows.Close()
	out := []*CapabilityVersion{}
	for rows.Next() {
		var c CapabilityVersion
		if err := scanCapabilityRow(rows, &c); err != nil {
			return nil, fmt.Errorf("scan capability row: %w", err)
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// ListCapabilitiesPage 是列表读取的 keyset 分页版（#377）：排序是**对外顺序**
// name ASC、同名内 version DESC，与 ListCapabilities 同一口径（#977 之前两条路径相反）。
//
// 翻页仍然必须在 SQL 里做：拿 ListCapabilities 的行在 Go 里切窗口再重排，
// 每页窗口和最终顺序对不上，页边界会同时丢行和重复行。`afterName == ""`
// 表示第一页；(namespace_id, name, version) 唯一，所以不需要额外的 id 破平局。
func (d *DB) ListCapabilitiesPage(ctx context.Context, namespaceID, afterName string, afterVersion, limit int) ([]*CapabilityVersion, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return nil, err
	}
	query := `SELECT ` + capabilityColumns + ` FROM capability_versions
	 WHERE namespace_id = ? AND ` + capabilityLivePredicate
	args := []any{namespaceID}
	if afterName != "" {
		query += ` AND (name > ? OR (name = ? AND version < ?))`
		args = append(args, afterName, afterName, afterVersion)
	}
	query += ` ORDER BY name, version DESC LIMIT ?`
	args = append(args, normalizePageLimit(limit))
	rows, err := d.cachedQueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list capabilities page: %w", err)
	}
	defer rows.Close()
	out := []*CapabilityVersion{}
	for rows.Next() {
		var c CapabilityVersion
		if err := scanCapabilityRow(rows, &c); err != nil {
			return nil, fmt.Errorf("scan capability row: %w", err)
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// NextCapabilityVersion 返回某 name 的下一个版本号（无定义时返回 1）。
//
// 写入路径不要用它来定版本（中间有窗口）；store 内部走 nextCapabilityVersionOn。
// 它保留给「只想看看下一个号是多少」的调用方与测试。
func (d *DB) NextCapabilityVersion(ctx context.Context, namespaceID, name string) (int, error) {
	if err := requireNamespace(namespaceID); err != nil {
		return 0, err
	}
	return nextCapabilityVersionOn(ctx, d, namespaceID, name)
}

// CapabilityNamespace 返回能力定义所属的命名空间 id（隔离校验共用）。
func (d *DB) CapabilityNamespace(ctx context.Context, capabilityID string) (string, error) {
	if capabilityID == "" {
		return "", ErrNotFound
	}
	var ns string
	err := d.QueryRowContext(ctx,
		`SELECT namespace_id FROM capability_versions WHERE id = ? AND `+capabilityLivePredicate, capabilityID).Scan(&ns)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup capability namespace: %w", err)
	}
	return ns, nil
}
