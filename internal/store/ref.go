package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// 本文件是 P2.2 的**引用层**：link 的一端不存 capability_versions.id，而存一个引用。
//
// 引用写法（设计 typed-pipeline §3.2）：
//
//	analyze        跟随 latest —— 升级自动生效
//	analyze@1      钉死那一版 —— 渐进发布 / 隔离 / 回滚
//
// 为什么不能存 id：id 里嵌了 content_hash8，且**每一版一个 id**。升级之后
// 「原来那条 link」还指着旧 id，于是升级永远不生效；反过来，想让升级生效就得
// 让派发去猜「这个 id 对应的名字的最新版是谁」——那等于把引用语义藏进两处。
// 存引用之后，「是哪一版」只剩一个问题，答案只看引用本身。
//
// 解析只有一处（本文件的 ResolveRef）：route 的 plan 与 store 的配置期校验都走它，
// 否则「保存时说指向 v3、派发时却解析到 v4」这种分歧无法自圆。

// RefVersionSep 是引用里「名字」与「版本」的分隔符（设计 §3.2 的 `name@version`）。
const RefVersionSep = '@'

// FormatRef 把 (name, version) 拼成**钉死**引用（`name@version`）。
//
// 存量 link 一律是钉死引用（P2.2 搬迁时 id → name@version，保住「升级不动线」的既有行为），
// 入口边之外的所有既有 link 都是这个形态。
func FormatRef(name string, version int) string {
	return name + string(RefVersionSep) + strconv.Itoa(version)
}

// SplitRef 把引用拆成 (名字, 版本, 是否钉死)。
//
// 不钉死时 version=0、pinned=false，name=原字符串。
//
// 为什么从**最后**一个 '@' 拆：能力名里允许出现 '@'（仓库没有对名字做字符集限制），
// 而版本号一定是纯数字。只有「最后一个 '@' 之后是正整数」才当成钉死引用，
// 否则整串就是名字——这样 `weird@name` 仍然是一个合法的名字引用，
// 不会因为拼写习惯被静默解析到别的地方去。
func SplitRef(ref string) (name string, version int, pinned bool) {
	ref = strings.TrimSpace(ref)
	i := strings.LastIndexByte(ref, RefVersionSep)
	if i <= 0 || i == len(ref)-1 {
		return ref, 0, false
	}
	v, err := strconv.Atoi(ref[i+1:])
	if err != nil || v <= 0 {
		return ref, 0, false
	}
	return ref[:i], v, true
}

// RefName 返回引用的名字部分（链路环检测/图快照只关心名字）。
func RefName(ref string) string {
	name, _, _ := SplitRef(ref)
	return name
}

// RefMatches 判定引用是否指向 (name, version)：名字必须相同，
// 钉死引用还要求版本相同（跟随 latest 的引用对任何版本都算「同一个能力」）。
//
// 用途：预案体检（「这条边装了吗」）与图快照比对——判断的是**意图**是否一致，
// 不是「此刻解析到同一版」。
func RefMatches(ref, name string, version int) bool {
	gotName, gotVer, pinned := SplitRef(ref)
	if gotName != name {
		return false
	}
	return !pinned || gotVer == version
}

// ErrRefUnresolved 表示**引用本身就不成立**（空串 / 空名字）：这是调用方的形状错误，
// 不是「查不到」。
//
// 与 ErrNotFound 的分工：ResolveRef 查不到名字/版本时返回 ErrNotFound（那是数据事实，
// handler 翻 404、配置期翻 ErrEdgeRejected）；只有「引用是空的」这种明显写错的情况
// 才走这个哨兵，文案里能立刻看出是参数问题。
var ErrRefUnresolved = errors.New("store: link ref unresolved")

// GetCapabilityLatest 取某个名字的**最高版本**（= latest）；未命中返回 ErrNotFound。
//
// 这是「跟随 latest」这条引用语义的唯一实现：`name` 型 link 每次派发都调它，
// 所以升级（新版本写入）之后下一次派发就解析到新版本——这正是 P2.2 要的效果。
func (d *DB) GetCapabilityLatest(ctx context.Context, namespaceID, name string) (*CapabilityVersion, error) {
	return getCapabilityLatestOn(ctx, d, namespaceID, name)
}

// getCapabilityLatestOn 是 GetCapabilityLatest 的 ex 版（事务内外共用一份 SQL）。
func getCapabilityLatestOn(ctx context.Context, ex queryExec, namespaceID, name string) (*CapabilityVersion, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	return scanCapabilityOn(ctx, ex,
		`SELECT `+capabilityColumns+` FROM capability_versions
		 WHERE namespace_id = ? AND name = ? AND deleted_at IS NULL ORDER BY version DESC LIMIT 1`, namespaceID, name)
}

// ResolveRef 把引用解析成能力定义。
//
//   - `name`       → 该名字的 latest（每次派发重新解析 = 升级自动生效）
//   - `name@ver`   → 那一版（钉死 = 升级不影响）
//
// 解析不到返回 ErrNotFound（handler 翻 404，配置期翻 ErrEdgeRejected）。
func (d *DB) ResolveRef(ctx context.Context, namespaceID, ref string) (*CapabilityVersion, error) {
	return resolveRefOn(ctx, d, namespaceID, ref)
}

// ResolveRefs 一次解析多个引用（#962：能力列表的 `status.resolved.next[]` 逐条解析是 N 条查）。
//
// 解析语义与 ResolveRef 逐条一致：`name` 取该名字的 latest，`name@ver` 取钉死版本；
// 解析不到的引用不出现在返回的 map 里（= ErrNotFound）。
func (d *DB) ResolveRefs(ctx context.Context, namespaceID string, refs []string) (map[string]*CapabilityVersion, error) {
	out := make(map[string]*CapabilityVersion, len(refs))
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	args := make([]any, 0, len(refs)+1)
	args = append(args, namespaceID)
	for _, ref := range refs {
		name, _, _ := SplitRef(ref)
		if name == "" {
			continue
		}
		args = append(args, name)
	}
	if len(args) == 1 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)-1), ",")
	rows, err := d.queryContext(ctx,
		`SELECT `+capabilityColumns+` FROM capability_versions
		  WHERE namespace_id = ? AND name IN (`+placeholders+`) AND deleted_at IS NULL`, args...)
	if err != nil {
		return nil, fmt.Errorf("resolve refs: %w", err)
	}
	defer rows.Close()
	latest := map[string]*CapabilityVersion{}
	byNameVersion := map[string]map[int]*CapabilityVersion{}
	for rows.Next() {
		var c CapabilityVersion
		if err := scanCapabilityRow(rows, &c); err != nil {
			return nil, fmt.Errorf("resolve refs: %w", err)
		}
		row := c
		if cur := latest[row.Name]; cur == nil || row.Version > cur.Version {
			latest[row.Name] = &row
		}
		if byNameVersion[row.Name] == nil {
			byNameVersion[row.Name] = map[int]*CapabilityVersion{}
		}
		byNameVersion[row.Name][row.Version] = &row
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolve refs: %w", err)
	}
	for _, ref := range refs {
		name, version, pinned := SplitRef(ref)
		if name == "" {
			continue
		}
		var hit *CapabilityVersion
		if pinned {
			hit = byNameVersion[name][version]
		} else {
			hit = latest[name]
		}
		if hit != nil {
			out[ref] = hit
		}
	}
	return out, nil
}

// resolveRefOn 是 ResolveRef 的 ex 版：事务内的引用解析必须走它，
// 否则「同一次提交里刚建的那个能力」在边校验阶段是看不见的。
func resolveRefOn(ctx context.Context, ex queryExec, namespaceID, ref string) (*CapabilityVersion, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	name, version, pinned := SplitRef(ref)
	if name == "" {
		return nil, fmt.Errorf("%w: empty ref", ErrRefUnresolved)
	}
	if !pinned {
		return getCapabilityLatestOn(ctx, ex, namespaceID, name)
	}
	return getCapabilityOn(ctx, ex, namespaceID, name, version)
}
