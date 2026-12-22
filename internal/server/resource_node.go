package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/store"
	"github.com/zzjcool/anotify/internal/timefmt"
	"github.com/zzjcool/anotify/internal/ws"
)

// Node 资源域（cluster-scoped）+ 节点配置子资源 + 身份令牌（无命名空间）
// —— 契约：api-conventions §7.4 / config.md §4（W4 / W5）/ WIRE-HANDOFF W4、W5。
//
// 路由（全部 session 包裹，会话鉴权由 serverDeps.session 提供）：
//
//	GET    /v1/nodes                        NodeList（无 namespace；空列表 []）
//	POST   /v1/nodes                        登记离线 Node（metadata.name 必填；**不签 token**）
//	POST   /v1/nodes/config/batch           逐节点 CAS 批量写配置（可部分成功）
//	GET    /v1/nodes/{name}                 单个 Node；?namespace=X 时附 ns 上下文
//	PATCH  /v1/nodes/{name}                 改 spec（namespaces/vars/limits/tags），要 metadata.resourceVersion
//	DELETE /v1/nodes/{name}?resourceVersion= 删除（唯一 CAS 承载是 query）
//	POST   /v1/nodes/{name}/tokens          签发 / 轮换身份令牌 → NodeToken（明文只返回这一次）
//	GET    /v1/nodes/{name}/config          节点默认值 wrapper（W5，不是独立 kind）
//	PUT    /v1/nodes/{name}/config          全量替换默认值（namespaces/vars/limits），要 metadata.resourceVersion
//	POST   /v1/nodes/{name}/drain           动作：置 draining
//	POST   /v1/nodes/{name}/upgrade         动作：下发 agent 升级帧
//
// 三条与 store 的分工不能越界：
//
//   - **Node.spec 与 config 子资源是同一份事实/同一个底层版本**（config.md §4.1）：
//     两者都走 store 的名字版 CAS 入口（UpdateNode / PutNodeConfigByName /
//     DeleteNodeByName），本文件不自己算 resourceVersion、不自己开事务。
//   - **令牌明文只出现在 tokens 动作的响应体里一次**：Node / config / 读端点全部用
//     显式投影（从不 marshal store.Node），所以 token_hash 结构上就没有出口。
//   - **status 只放可以从事实算出来的值**（nodes / node_configs / node_instances / 活连接）：
//     `online` 是派生事实（有没有已认证 WS 会话），`draining` 是落库的运维意图（#868）。
//     控制台靠这两个 boolean 区分在线 / 离线 / 排空中，不投影就只能显示「未知」。

// 本域的 kind 字面量（NodeToken 是动作文档，不是资源）。
const (
	kindNode          = "Node"
	kindNodeList      = "NodeList"
	kindNodeToken     = "NodeToken"
	kindNodeCLIAccess = "NodeCLIAccess"
)

// nodeUpgradeSource 是「中枢自带 agent 二进制」（升级源）在资源层的只读投影。
//
// 为什么是接口而不是直接读 *agentBinary：升级源由装配层（mux.go / W-asm）在启动时
// 载入一次并缓存字节 + 哈希，本域只需要「目标版本」与「内容 sha256」两个事实。
// **未注入 = 这个部署没带二进制**（合法部署形态），POST /upgrade 回 501
// agent_binary_unavailable，与 GET /v1/node/binary 的 501 同语义。
type nodeUpgradeSource interface {
	// TargetVersion 是本次下发的目标版本（= 中枢自己的版本）。
	TargetVersion() string
	// SHA256 是二进制内容的 sha256（64 位小写十六进制，不带 "sha256:" 前缀）。
	SHA256() string
}

// nodeAPI 是 Node 资源域的 handler 集合（全部端点共用同一份运行期依赖）。
type nodeAPI struct {
	d *serverDeps
	// upgrade 由装配层注入（setUpgradeSource）；nil = 未启用自升级。
	upgrade     nodeUpgradeSource
	cliMu       sync.Mutex
	cliAccounts map[string]*nodeCLIAccessAccount
}

func newNodeAPI(d *serverDeps) *nodeAPI {
	return &nodeAPI{d: d, cliAccounts: map[string]*nodeCLIAccessAccount{}}
}

// notifyConfigChanged 推 config.changed（#569）：中枢只写库，节点要靠它才会 config.get → apply。
// create 不调：新节点刚铸出 id，还没有任何会话，推了也是 no-op。
func (a *nodeAPI) notifyConfigChanged(ctx context.Context, nodeID string) {
	if a == nil || a.d == nil || a.d.Hub == nil || nodeID == "" {
		return
	}
	notifyCtx, notifyStop := compensationContext(ctx)
	defer notifyStop()
	if err := a.d.Hub.NotifyConfigChanged(notifyCtx, nodeID); err != nil {
		a.d.logger().Warn("node config changed notify failed",
			"event", "api.nodes.config_notify_failed", "node_id", nodeID, "err", err)
	}
}

// setUpgradeSource 注入升级源（装配层专用；不注入 = 功能未启用）。
//
// 用未导出方法而不是构造参数：newNodeAPI 的签名是冻结契约，装配层在构造之后补这一句
// 即可（`api := newNodeAPI(deps); api.setUpgradeSource(bin)`）。
func (a *nodeAPI) setUpgradeSource(src nodeUpgradeSource) { a.upgrade = src }

// register 把本域全部路由挂到 mux 上（全部 session 包裹）。
//
// 方法维度交给 ServeMux 的 "METHOD /path" 模式：错误方法由 mux 直接回 405，
// 不需要每个 handler 再抄一遍 methodNotAllowed。
func (a *nodeAPI) register(mux *http.ServeMux) {
	if mux == nil || a == nil || a.d == nil {
		return
	}
	route := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, noStore(a.d.session(h)))
	}
	route("GET "+nodesPath, a.list)
	route("POST "+nodesPath, a.create)
	// 字面量段 "config" 比 "*/{name}" 更具体，ServeMux 优先匹配它，与 {name} 路由不冲突。
	route("POST "+nodesPath+"/config/batch", a.configBatch)
	route("GET "+nodesPath+"/{name}", a.get)
	route("PATCH "+nodesPath+"/{name}", a.patch)
	route("DELETE "+nodesPath+"/{name}", a.delete)
	route("POST "+nodesPath+"/{name}/tokens", a.issueToken)
	route("GET "+nodesPath+"/{name}/cli-access", a.cliAccessGet)
	route("PUT "+nodesPath+"/{name}/cli-access", a.cliAccessPut)
	route("POST "+nodesPath+"/{name}/cli-access/rotate", a.cliAccessRotate)
	route("GET "+nodesPath+"/{name}/config", a.configGet)
	route("PUT "+nodesPath+"/{name}/config", a.configPut)
	// Node 文档的 YAML 读/写面（IA 重构 ②，实现见 `resource_node_yaml.go`）。
	// 与 config 子资源同一份底层事实、同一个 CAS；YAML 只是另一种序列化。
	route("GET "+nodesPath+"/{name}/yaml", a.yamlGet)
	route("PUT "+nodesPath+"/{name}/yaml", a.yamlPut)
	route("POST "+nodesPath+"/{name}/drain", a.drain)
	route("POST "+nodesPath+"/{name}/undrain", a.undrain)
	route("POST "+nodesPath+"/{name}/slots/{slot}/reclaim", a.reclaimSlot)
	route("POST "+nodesPath+"/{name}/upgrade", a.upgradeNode)
}

// nodesPath 是 Node 集合的根路径（cluster-scoped：路径里没有 namespace）。
const nodesPath = "/v1/nodes"

// ---------- wire 形状 ----------

// nodeSpec 是 Node.spec（中枢说的期望 / 授权）。
//
// namespaces 是**授权**列表（与本机申报取交集，只能收紧）；vars/limits 是机器级默认值；
// tags 沿用现有 tags（v4 不引 labels）。
type nodeSpec struct {
	Namespaces []string          `json:"namespaces"`
	Vars       map[string]string `json:"vars"`
	Limits     map[string]any    `json:"limits"`
	Tags       []string          `json:"tags"`
}

// nodeSpecPatch 是写请求里的 spec：指针/可空形态用以区分「没给」与「给了空值」。
//
// merge-patch 语义（§3.4）：nil = 这一项不动；显式空对象/空数组 = 清空。
type nodeSpecPatch struct {
	Namespaces *[]string         `json:"namespaces"`
	Vars       map[string]string `json:"vars"`
	Limits     map[string]any    `json:"limits"`
	Tags       *[]string         `json:"tags"`
}

// nodeCapacity 是 status.capacity（anode.md §3.6 的内置机器事实，wire 上是字符串）。
type nodeCapacity struct {
	CPU string `json:"cpu"`
}

// nodeInstanceRef 是 status.instances[] 的一条只读诊断投影。
//
// id 是 store 的实例身份（`nins_…`），**不是** wire 上的 slot（§7.4 明确）。
// task 为 null = 该槽此刻空闲；busy 与 task 是同一事实的两个读法，都给是刻意的。
type nodeInstanceRef struct {
	ID   string  `json:"id"`
	Task *string `json:"task"`
	Busy bool    `json:"busy"`
}

type nodeUpgradePhase struct {
	Phase string `json:"phase"`
	At    string `json:"at"`
}

type nodeUpgradeStatus struct {
	Status      string             `json:"status"`
	Phase       string             `json:"phase,omitempty"`
	Phases      []nodeUpgradePhase `json:"phases"`
	FromVersion string             `json:"fromVersion,omitempty"`
	ToVersion   string             `json:"toVersion,omitempty"`
	Error       string             `json:"error,omitempty"`
	Message     string             `json:"message,omitempty"`
	StartedAt   string             `json:"startedAt,omitempty"`
	UpdatedAt   string             `json:"updatedAt,omitempty"`
}

// nodeStatus 是 Node.status（只从事实派生，不落库）。
//
// 只有 store 行里真实存在的字段；取不到的省略（omitempty）。localVars/nodeVars/
// machineVars/effectiveNamespaces/instances 恒出现（空给 `{}` / `[]`）——它们是
// 「配置长什么样」的答案，缺省与"没有"必须可区分。
type nodeStatus struct {
	// online 是派生事实（有无已认证 WS 会话）；draining 是落库的运维意图（#868），两者总输出。
	// drainedAt / drainedBy 只在排空中出现（人工置的操作人/时间）。
	Online    bool   `json:"online"`
	Draining  bool   `json:"draining"`
	DrainedAt string `json:"drainedAt,omitempty"`
	DrainedBy string `json:"drainedBy,omitempty"`

	HostIP   string        `json:"hostIP,omitempty"`
	Hostname string        `json:"hostname,omitempty"`
	OS       string        `json:"os,omitempty"`
	Arch     string        `json:"arch,omitempty"`
	Capacity *nodeCapacity `json:"capacity,omitempty"`
	WorkRoot string        `json:"workRoot,omitempty"`
	HomeDir  string        `json:"homeDir,omitempty"`

	// 机器级配置：本机快照 / 节点默认值 / 两者合并（local 压住 node）。
	LocalVars   map[string]string `json:"localVars"`
	NodeVars    map[string]string `json:"nodeVars"`
	MachineVars map[string]string `json:"machineVars"`

	// 两个版本是不同的事实（C18）：configRevision 是配置生效版本（中枢生成），
	// appliedRevision/appliedHash 是节点回报的那一版。
	ConfigRevision  string `json:"configRevision"`
	AppliedRevision string `json:"appliedRevision"`
	AppliedHash     string `json:"appliedHash"`

	EffectiveNamespaces []string          `json:"effectiveNamespaces"`
	AgentVersion        string            `json:"agentVersion,omitempty"`
	TargetVersion       string            `json:"targetVersion,omitempty"`
	Instances           []nodeInstanceRef `json:"instances"`
	LastSeenAt          string            `json:"lastSeenAt,omitempty"`

	Supervisor string             `json:"supervisor,omitempty"`
	Upgrade    *nodeUpgradeStatus `json:"upgrade,omitempty"`

	// 只有 GET /v1/nodes/{name}?namespace=X 才出现（§7.4：有效值必须带 ns 上下文，
	// 不存在一份覆盖全部 ns 的扁平 effectiveVars）。
	NamespaceVars map[string]string             `json:"namespaceVars,omitempty"`
	EffectiveVars map[string]store.EffectiveVar `json:"effectiveVars,omitempty"`
}

// nodeReadContext 标记本次读的命名空间上下文（与 status.namespaceVars/effectiveVars 配套）。
type nodeReadContext struct {
	Namespace string `json:"namespace"`
}

// nodeReadEnvelope 是 Node 信封；?namespace= 时多一个顶层 context。
//
// 顶层多一个键是**契约明文要求**（§7.4「并标 context.namespace」）：它不属于
// metadata/spec/status 任何一段，塞进 status 会让"哪个 ns"和"这个 ns 的值"混在一起。
type nodeReadEnvelope struct {
	apiEnvelope
	Context *nodeReadContext `json:"context,omitempty"`
}

// nodeConfigWrapper 是节点默认值子资源（W5：**不是独立 kind**，所以没有 apiVersion/kind/spec）。
//
// configRevision / appliedRevision / appliedHash 只读（UI 不提交，也不当 CAS 令牌）。
type nodeConfigWrapper struct {
	Metadata        nodeConfigMeta    `json:"metadata"`
	Namespaces      []string          `json:"namespaces"`
	Vars            map[string]string `json:"vars"`
	Limits          map[string]any    `json:"limits"`
	ConfigRevision  string            `json:"configRevision"`
	AppliedRevision string            `json:"appliedRevision"`
	AppliedHash     string            `json:"appliedHash"`
}

// nodeConfigMeta 是配置子资源的 metadata（只有 CAS 令牌，没有 name/uid/timestamp）。
type nodeConfigMeta struct {
	ResourceVersion string `json:"resourceVersion"`
}

// nodeTokenDoc 是 POST /v1/nodes/{name}/tokens 的动作响应（W4）。
//
// **不是资源**：无 GET / list / DELETE。token 是明文，只在这个响应里出现一次；
// 之后库里只有 sha256，任何读端点都不可能再回显它。
type nodeTokenDoc struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Node       nodeTokenTarget `json:"node"`
	Token      string          `json:"token"`
}

// nodeTokenTarget 是 NodeToken.node（只有名字：令牌不绑 namespace，§7.4）。
type nodeTokenTarget struct {
	Name string `json:"name"`
}

// nodeConfigBatchRequest 是 POST /v1/nodes/config/batch 的请求体（config.md §4.4）。
type nodeConfigBatchRequest struct {
	Updates []nodeConfigBatchUpdate `json:"updates"`
}

// nodeConfigBatchUpdate 是一台节点的更新：name + CAS 令牌 + 可选的三个可写字段。
//
// 三个字段都是**可选**（`?`）：省略 = 这一项不动（沿用当前值）。这一点很重要——
// 只改 vars 的批量编辑若把省略的 namespaces 当成空列表，就是一次静默的权限扩张。
type nodeConfigBatchUpdate struct {
	Name       string            `json:"name"`
	Metadata   json.RawMessage   `json:"metadata"`
	Vars       map[string]string `json:"vars"`
	Limits     map[string]any    `json:"limits"`
	Namespaces *[]string         `json:"namespaces"`
}

// nodeConfigBatchItem 是逐台结果：成功给 config wrapper，失败给 Status 文档。
//
// 失败项只回 Status（code/reason/message/details），**不带**任何凭证值或原始配置值
// （config.md §4.4：错误里不得带原始凭证值）。
type nodeConfigBatchItem struct {
	Name   string             `json:"name"`
	OK     bool               `json:"ok"`
	Config *nodeConfigWrapper `json:"config,omitempty"`
	Error  *statusDoc         `json:"error,omitempty"`
}

// nodeConfigBatchResponse 是批量响应（items 恒为数组）。
type nodeConfigBatchResponse struct {
	Items []nodeConfigBatchItem `json:"items"`
}

// ---------- 读端点 ----------

// list 处理 GET /v1/nodes（`limit`/`continue` keyset 分页，排序键 (name, id)）。
//
// Node 是 cluster 对象：没有 namespace 参数、没有 ns 授权，只有会话鉴权。
func (a *nodeAPI) list(w http.ResponseWriter, r *http.Request) {
	if err := rejectUnknownQuery(r, "limit", "continue"); err != nil {
		writeAPIError(w, err)
		return
	}
	limit, err := pageLimit(r, pageLimitClamp)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	// cluster 级列表：binding 不绑 ns，但仍是独立作用域（跨列表游标一律 400）。
	binding := "nodes|cluster"
	afterName, afterID, err := pageAfterNameID(r, binding)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	nodes, err := a.d.DB.ListNodesPage(r.Context(), afterName, afterID, limit+1)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	nodes, cont := pageCut(nodes, limit, binding, func(n *store.Node) []string {
		return []string{n.Name, n.ID}
	})
	facts, err := a.pageNodeFacts(r.Context(), nodes)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	items := make([]nodeReadEnvelope, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		env, err := a.envelopeFromFacts(r.Context(), n, "", facts.configs[n.ID], facts.instances[n.ID], facts.namespaces[n.ID])
		if err != nil {
			writeAPIError(w, err)
			return
		}
		items = append(items, env)
	}
	writeList(w, http.StatusOK, kindNodeList, listMeta{Continue: cont}, items)
}

// `?namespace=X` 时额外给 status.namespaceVars + status.effectiveVars 并标 context.namespace：
// 有效值必须带 ns 上下文（config.md §2.3），因为 local > node > namespace 是**逐键**解析，
// 同一台机器在不同 ns 下的结果可以不同。缺省不带 → 只给机器级事实。
func (a *nodeAPI) get(w http.ResponseWriter, r *http.Request) {
	n, err := a.nodeByName(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	// `?namespace=` **出现即校验**（哪怕值是空串）：显式问「这个 ns 的有效值」却给了
	// 空值，必须报 400 而不是静默退回「只有机器级事实」——后者会让前端以为拿到了
	// 某个 ns 的解析结果。跨 ns 汇总("*")在单对象路径上没有定义；
	// 未登录 401 / ns 不存在 404 都由同一份收口给出（namespace_scope.go）。
	nsID := ""
	if r.URL.Query().Has("namespace") {
		if nsID, err = a.d.authorizeQueryNamespace(r); err != nil {
			writeAPIError(w, err)
			return
		}
	}
	env, err := a.readEnvelope(r.Context(), n, nsID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

// ---------- 创建 / 更新 / 删除 ----------

// create 处理 POST /v1/nodes：登记一台**离线**节点。
//
// 令牌不在这里发（W4 顺序固定：先登记 → 再 POST /tokens）：store.CreateNode 一定会
// 生成明文令牌，本端点**丢弃**它，只落 sha256（结构上无法泄漏）。
//
// spec 里的可写字段（namespaces/vars/limits/tags）会被接受并立即生效，而不是静默
// 忽略——静默忽略会让调用方以为配置生效了。配置项在 CreateNode **之前**校验，
// 避免"节点建好了但配置被拒"留下半个对象。
func (a *nodeAPI) create(w http.ResponseWriter, r *http.Request) {
	var in nodeSpecPatch
	meta, err := decodeWriteEnvelope(r, kindNode, &in)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	name, err := requireMetaName(meta)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if msg := store.ValidateNodeName(name); msg != "" {
		writeAPIError(w, errStatus(http.StatusBadRequest, reasonValueInvalid, msg))
		return
	}
	if err := nodeValidateConfigInput(in.Namespaces, in.Vars, in.Limits); err != nil {
		writeAPIError(w, err)
		return
	}
	if err := nodeValidateTags(in.Tags); err != nil {
		writeAPIError(w, err)
		return
	}

	n := &store.Node{Name: name}
	if in.Tags != nil {
		n.Tags = append([]string{}, (*in.Tags)...)
	}
	// 明文令牌被丢弃（`_`）：本端点不签凭证，token 只能从 /tokens 拿。
	if _, err := a.d.DB.CreateNode(r.Context(), n); err != nil {
		writeAPIError(w, err)
		return
	}
	if in.Namespaces != nil || in.Vars != nil || in.Limits != nil {
		cfg := &store.NodeConfig{Vars: in.Vars, Limits: in.Limits}
		if in.Namespaces != nil {
			cfg.Namespaces = append([]string{}, (*in.Namespaces)...)
		}
		// 与 config 子资源同一个入口 / 同一个底层版本（config.md §4.1）：
		// 新节点的 node_configs 还没有行 → 当前令牌是 rv1:<uid>:1。
		if err := a.d.DB.PutNodeConfigByName(r.Context(), name, cfg,
			store.ResourceVersion(n.ID, n.ResourceVersion)); err != nil {
			writeAPIError(w, err)
			return
		}
	}
	syncPlacementAfterWrite(a.d, r.Context(), "", "", "node_create")
	env, err := a.readEnvelope(r.Context(), n, "")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusCreated, env)
}

// patch 处理 PATCH /v1/nodes/{name}：merge-patch spec（namespaces/vars/limits/tags）。
//
// CAS 令牌只在 body 的 metadata.resourceVersion（缺失 400 / 旧值 409 +
// details.current）；Node.spec 与 config 子资源共享同一个底层版本，所以一次 PATCH
// 改 tags 也会 bump 同一个 rv（store.UpdateNode 的既有事实，不是本文件决定的）。
func (a *nodeAPI) patch(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	var in nodeSpecPatch
	meta, err := decodeWriteEnvelope(r, kindNode, &in)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := nodeCheckPathName(meta, name); err != nil {
		writeAPIError(w, err)
		return
	}
	rv, err := casTokenFromMeta(meta)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := nodeValidateTags(in.Tags); err != nil {
		writeAPIError(w, err)
		return
	}
	patch := store.NodePatch{Tags: in.Tags, Namespaces: in.Namespaces, Vars: in.Vars, Limits: in.Limits}
	n, err := a.d.DB.UpdateNode(r.Context(), name, patch, rv)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	a.notifyConfigChanged(r.Context(), n.ID)
	syncPlacementAfterWrite(a.d, r.Context(), "", "", "node_patch")
	env, err := a.readEnvelope(r.Context(), n, "")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

// delete 处理 DELETE /v1/nodes/{name}?resourceVersion=。
//
// 没有请求体：CAS 令牌的唯一承载是 query（§3.4 / W1）。删除只删该对象（槽位 / 节点
// 配置 / 部署随 FK 级联），不级联改引用方。
func (a *nodeAPI) delete(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	rv, err := casTokenFromQuery(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	n, err := a.nodeByName(r.Context(), name) // 先取 id：删除之后就没有名字可查了，而关会话要用 id；取不到即 404，与删除本身的未命中语义一致（ErrNotFound → 404 node_not_found）
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := a.d.DB.DeleteNodeByName(r.Context(), name, rv); err != nil {
		writeAPIError(w, err)
		return
	}
	a.clearNodeCLIAccess(n.ID)
	syncPlacementAfterWrite(a.d, r.Context(), "", "", "node_delete")
	a.revokeSession(n.ID, "node deleted") // 删成功后必须关掉还挂着的会话（#619）：否则节点页仍显示在线、中枢继续往已删节点投 task.dispatch，TCP 也一直 ESTABLISHED
	w.WriteHeader(http.StatusNoContent)
}

func (a *nodeAPI) revokeSession(nodeID, reason string) { // 通知 Hub 立刻关掉该节点当前的已认证会话（#619）；只在库写**成功**后调：写失败时旧凭证仍有效，先断只会误踢正常节点
	if a.d.Hub == nil || nodeID == "" { // Hub 未接线（仅测试构造可能的 nil）时静默跳过
		return
	}
	a.d.Hub.Revoke(nodeID, reason)
}

// ---------- 身份令牌（W4） ----------

// issueToken 处理 POST /v1/nodes/{name}/tokens：签发 / 轮换节点身份凭证。
//
// 顺序与语义（W4）：
//   - 节点不存在 → 404（**不隐式创建**节点，也不隐式选 ns）；
//   - 每次 POST = 显式轮换：旧令牌立刻失效，且该节点**现有会话立即被关闭**
//     （Hub.Revoke，1008 credential rotated）；只在新令牌重连后才回到在线；
//   - 明文只在这个响应里出现**一次**，之后任何读端点都不会回显；
//   - body 可为 `{}` / 空（本端点没有可写字段）。
func (a *nodeAPI) issueToken(w http.ResponseWriter, r *http.Request) {
	if err := nodeRejectNonEmptyBody(r, "tokens"); err != nil {
		writeAPIError(w, err)
		return
	}
	n, err := a.nodeByName(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	token, hash, err := store.NewNodeToken()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := a.d.DB.SetNodeTokenHash(r.Context(), n.ID, hash); err != nil {
		writeAPIError(w, err)
		return
	}
	a.revokeSession(n.ID, "credential rotated") // 库写成功 ⇒ 旧凭证已作废，立刻关旧会话（#619）：只改库不断连接时旧连接照样收 task.dispatch（含 params/namespaceVars）
	// 只记 id：令牌绝不进日志（日志会被收集、转发、贴进工单）。
	a.d.logger().Info("node token issued",
		"event", "api.nodes.token_issued", "node_id", n.ID)
	writeJSON(w, http.StatusOK, nodeTokenDoc{
		APIVersion: apiVersionV1,
		Kind:       kindNodeToken,
		Node:       nodeTokenTarget{Name: n.Name},
		Token:      token,
	})
}

// ---------- 配置子资源（W5） ----------

// configGet 处理 GET /v1/nodes/{name}/config。
//
// 没有配置行时给默认形状（namespaces=["*"]、vars/limits 空、revision 0、
// resourceVersion=1）——首次 PUT 必须能带一个合法的前置条件。
func (a *nodeAPI) configGet(w http.ResponseWriter, r *http.Request) {
	n, err := a.nodeByName(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	cfg, err := a.d.DB.GetNodeConfig(r.Context(), n.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nodeConfigWrap(n, cfg))
}

// configPut 处理 PUT /v1/nodes/{name}/config：**全量替换** namespaces/vars/limits。
//
// 只接 metadata.resourceVersion + 三个可写字段；configRevision / appliedRevision /
// appliedHash 是只读派生字段（提交它们 → 400 unknown_field，而不是静默忽略：
// 静默忽略会让人以为"我把 revision 设成 7 了"）。
//
// 省略某个可写字段 = 用缺省值（namespaces→[]（默认拒绝）、vars/limits→{}）：PUT 是全量替换，
// 只有 PATCH 才是 merge。只改部分字段的调用方应该用 POST /config/batch（那里省略=不动）。
func (a *nodeAPI) configPut(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	var in nodeConfigPUT
	if err := nodeDecodeConfigStrictJSON(r, &in); err != nil {
		writeAPIError(w, err)
		return
	}
	meta := objectMeta{}
	if !isEmptyJSON(in.Metadata) {
		var merr error
		if meta, merr = decodeObjectMeta(in.Metadata, map[string]bool{"resourceVersion": true}); merr != nil {
			writeAPIError(w, merr)
			return
		}
	}
	rv, err := casTokenFromMeta(meta)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	n, err := a.nodeByName(r.Context(), name)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	cfg := &store.NodeConfig{Vars: in.Vars, Limits: in.Limits}
	if in.Namespaces != nil {
		cfg.Namespaces = append([]string{}, (*in.Namespaces)...)
	}
	if err := a.d.DB.PutNodeConfigByName(r.Context(), name, cfg, rv); err != nil {
		writeAPIError(w, err)
		return
	}
	a.notifyConfigChanged(r.Context(), n.ID)
	syncPlacementAfterWrite(a.d, r.Context(), "", "", "node_config")
	// 回读一次拿 applied_*（节点回报的事实）：写入口只写中枢默认值，不碰 applied_*，
	// 用入参拼响应会把 appliedRevision 谎报成 0。
	fresh, err := a.d.DB.GetNodeConfig(r.Context(), n.ID)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nodeConfigWrap(n, fresh))
}

// configBatch 处理 POST /v1/nodes/config/batch（config.md §4.4）。
//
// 逐节点：各自 CAS、各自 revision+1、**逐台原子**；一台失败不连坐其它台
// （不是 Playbook 的整包原子规则）。因此请求本身只有两类结果：
//   - 请求体本身不合法（未知字段 / 坏 JSON） → 400，一台都不写；
//   - 请求体合法 → 200 + items[]，逐台 ok / Status。
//
// 省略的字段 = 不动（沿用当前值）：只改 vars 的批量编辑绝不能被解释成
// "把 namespaces 重置成别的值"（那是权限变更，不可接受）。
func (a *nodeAPI) configBatch(w http.ResponseWriter, r *http.Request) {
	var in nodeConfigBatchRequest
	if err := nodeDecodeConfigStrictJSON(r, &in); err != nil {
		writeAPIError(w, err)
		return
	}
	items := make([]nodeConfigBatchItem, 0, len(in.Updates))
	anyOK := false
	for _, upd := range in.Updates {
		item, err := a.putOneConfig(r.Context(), upd)
		if err != nil {
			doc := errorToStatusDoc(err)
			if doc.Code >= http.StatusInternalServerError {
				logInternal(w, err)
			}
			items = append(items, nodeConfigBatchItem{
				Name:  strings.TrimSpace(upd.Name),
				OK:    false,
				Error: doc,
			})
			continue
		}
		anyOK = true
		items = append(items, nodeConfigBatchItem{Name: strings.TrimSpace(upd.Name), OK: true, Config: item})
	}
	if anyOK {
		syncPlacementAfterWrite(a.d, r.Context(), "", "", "node_config_batch")
	}
	writeJSON(w, http.StatusOK, nodeConfigBatchResponse{Items: items})
}

// putOneConfig 是批量里的一台：读当前值 → 覆盖给了的字段 → 带 CAS 写回。
func (a *nodeAPI) putOneConfig(ctx context.Context, upd nodeConfigBatchUpdate) (*nodeConfigWrapper, error) {
	name := strings.TrimSpace(upd.Name)
	if name == "" {
		return nil, errStatus(http.StatusBadRequest, reasonBadRequest, "updates[].name is required")
	}
	meta := objectMeta{}
	if !isEmptyJSON(upd.Metadata) {
		var merr error
		if meta, merr = decodeObjectMeta(upd.Metadata, map[string]bool{"resourceVersion": true}); merr != nil {
			return nil, merr
		}
	}
	rv, err := casTokenFromMeta(meta)
	if err != nil {
		return nil, err
	}
	n, err := a.nodeByName(ctx, name)
	if err != nil {
		return nil, err
	}
	cfg, err := a.d.DB.GetNodeConfig(ctx, n.ID)
	if err != nil {
		return nil, err
	}
	if upd.Namespaces != nil {
		cfg.Namespaces = append([]string{}, (*upd.Namespaces)...)
	}
	if upd.Vars != nil {
		cfg.Vars = upd.Vars
	}
	if upd.Limits != nil {
		cfg.Limits = upd.Limits
	}
	if err := a.d.DB.PutNodeConfigByName(ctx, name, cfg, rv); err != nil {
		return nil, err
	}
	a.notifyConfigChanged(ctx, n.ID)
	wrapper := nodeConfigWrap(n, cfg)
	return &wrapper, nil
}

// ---------- 动作端点 ----------

// nodeDrainActor 把 drain 的会话用户解析成排空审计里的用户名快照；解析不到为空，
// 不回落 user id：契约声明的是用户名，一个 id 不是用户名（#868 review r1）。
func (a *nodeAPI) nodeDrainActor(ctx context.Context) string {
	uid := strings.TrimSpace(requestUserID(ctx))
	if uid == "" {
		return ""
	}
	if u, err := a.d.DB.GetUserByID(uid); err == nil && u != nil {
		return strings.TrimSpace(u.Username)
	}
	return ""
}

// drain 处理 POST /v1/nodes/{name}/drain：置排空（不再接新任务，已在跑的继续到租约结束）。
//
// store 只写 nodes.draining（SetNodeDraining），不动连接态，所以重连的 hello 不会把它冲掉（#868）；
// 重复 drain 幂等（200，且不改 drainedAt / drainedBy）。
func (a *nodeAPI) drain(w http.ResponseWriter, r *http.Request) {
	if err := nodeRejectNonEmptyBody(r, "drain"); err != nil {
		writeAPIError(w, err)
		return
	}
	n, err := a.nodeByName(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	actorID := requestActor(r.Context())
	changed, err := a.d.DB.SetNodeDraining(r.Context(), n.ID, true, a.nodeDrainActor(r.Context()))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if changed {
		syncPlacementAfterWrite(a.d, r.Context(), "", "", "node_drain")
		a.d.logger().Info("node drained",
			"event", "api.nodes.drain", "node", n.Name, "node_id", n.ID, "actor", actorID)
	}
	if n, err = a.nodeByName(r.Context(), r.PathValue("name")); err != nil {
		writeAPIError(w, err)
		return
	}
	env, err := a.readEnvelope(r.Context(), n, "")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

// undrain 只清 draining、不动连接态（#868）：离线节点也能解除，重连的 hello 自己回 online。
//
// 没在排空中的节点回 409 node_not_draining（不静默 no-op）。
func (a *nodeAPI) undrain(w http.ResponseWriter, r *http.Request) {
	if err := nodeRejectNonEmptyBody(r, "undrain"); err != nil {
		writeAPIError(w, err)
		return
	}
	name := r.PathValue("name")
	n, err := a.nodeByName(r.Context(), name)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	changed, err := a.d.DB.SetNodeDraining(r.Context(), n.ID, false, "")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if !changed {
		writeAPIError(w, errStatus(http.StatusConflict, "node_not_draining", "node is not draining"))
		return
	}
	syncPlacementAfterWrite(a.d, r.Context(), "", "", "node_undrain")
	a.d.logger().Info("node undrained",
		"event", "api.nodes.undrain", "node", n.Name, "node_id", n.ID,
		"actor", requestActor(r.Context()))
	if n, err = a.nodeByName(r.Context(), name); err != nil {
		writeAPIError(w, err)
		return
	}
	env, err := a.readEnvelope(r.Context(), n, "")
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeEnvelope(w, http.StatusOK, env)
}

// upgradeNode 处理 POST /v1/nodes/{name}/upgrade：把「去哪拿、拿到后该是什么」推给节点。
//
// 顺序（agent-upgrade.md §4 / CONTRACT.md:1185）：
//  1. 节点不存在 404；
//  2. 装配缺 hub → 500（部署错误，不是调用方错误）；
//  3. 节点不在线 → 409 `node_offline`（没有下发对象，与「有没有二进制」无关）；
//  4. 服务端没有升级源 → 501 `agent_binary_unavailable`；
//  5. `agent_version == 目标版本` 且未 `force` → 200 `{"status":"up_to_date"}`，**不写**
//     `agent_upgrade=sent`、不推 upgrade 帧（已最新的节点不该被多重启一次：agent 侧
//     apply 不比较字节，收到帧就 Restart）；
//  6. 否则写 sent + 推帧 → 200 `{"status":"sent"}`。
//
// `force` 支持 body `{"force":true}` 与 query `?force=1|true`（v3 两种都认；
// curl 用 query 更顺手，控制台用 body）。脏构建（`dev` / 含 `dirty`）**永不判最新**：
// 同一版本号可以对应任意多次不同构建，按版本号判等会让「点了升级却没发生」成为常态。
//
// body 的 version 可选：不给就用中枢自己的版本（二进制就是那次构建的产物，
// 版本与内容必须同源，否则节点会拿「版本对不上」的包）。
func (a *nodeAPI) upgradeNode(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Version string `json:"version"`
		Force   bool   `json:"force"`
	}
	if err := nodeDecodeOptionalJSON(r, &in); err != nil {
		writeAPIError(w, err)
		return
	}
	n, err := a.nodeByName(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if a.d.Hub == nil {
		writeAPIError(w, errStatus(http.StatusInternalServerError, reasonInternal, "node hub is not wired"))
		return
	}
	// 离线先判：没有连接就没有下发对象，这一步与「服务端带没带二进制」无关。
	if !a.d.Hub.Online(n.ID) {
		writeAPIError(w, errStatus(http.StatusConflict, "node_offline", "node has no live connection"))
		return
	}
	if a.upgrade == nil {
		writeAPIError(w, errStatus(http.StatusNotImplemented, "agent_binary_unavailable",
			"this deployment does not carry an agent binary (ANOTIFY_AGENT_BIN)"))
		return
	}
	version := strings.TrimSpace(in.Version)
	if version == "" {
		version = strings.TrimSpace(a.upgrade.TargetVersion())
	}
	sha := strings.TrimSpace(a.upgrade.SHA256())
	if version == "" || sha == "" {
		writeAPIError(w, errStatus(http.StatusNotImplemented, "agent_binary_unavailable",
			"agent binary is not loaded"))
		return
	}
	force := in.Force || nodeForceFromQuery(r)
	if !force && isUniqueVersion(version) && strings.TrimSpace(n.AgentVersion) == version {
		// 已最新：只回事实，不写 sent、不推帧。
		writeJSON(w, http.StatusOK, map[string]any{"status": "up_to_date", "targetVersion": version})
		return
	}
	err = a.d.Hub.RequestUpgrade(r.Context(), n.ID, version, sha, protocol.NodeBinaryPath)
	if errors.Is(err, ws.ErrNodeOffline) {
		// 查库与推帧之间掉线是正常竞态：仍报 409（不假装已下发）。
		writeAPIError(w, errStatus(http.StatusConflict, "node_offline", "node has no live connection"))
		return
	}
	if err != nil {
		writeAPIError(w, err)
		return
	}
	a.d.logger().Info("agent upgrade dispatched",
		"event", "api.nodes.upgrade_sent", "node_id", n.ID,
		"target_version", version, "sha256", sha, "force", force)
	// 动作回执（W1 明确：动作 POST 不套 CAS，也不需要伪装成资源信封）。
	writeJSON(w, http.StatusOK, map[string]any{"status": "sent", "targetVersion": version})
}

// nodeForceFromQuery 读 `?force=`（true / 1 为真，与 v3 的两种写法一致）。
func nodeForceFromQuery(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("force"))) {
	case "true", "1":
		return true
	}
	return false
}

// ---------- 内部工具 ----------

// nodeByName 取节点（空名 / 不存在 → 404，不打日志、不回显"这台机器存在吗"的差别）。
func (a *nodeAPI) nodeByName(ctx context.Context, raw string) (*store.Node, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return nil, errStatus(http.StatusBadRequest, reasonBadRequest, "node name is required")
	}
	return a.d.DB.GetNodeByName(ctx, name)
}

type nodeReadFacts struct {
	configs    map[string]*store.NodeConfig
	instances  map[string][]*store.NodeInstance
	namespaces map[string][]string
}

func (a *nodeAPI) pageNodeFacts(ctx context.Context, nodes []*store.Node) (*nodeReadFacts, error) {
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n != nil {
			ids = append(ids, n.ID)
		}
	}
	configs, err := a.d.DB.GetNodeConfigs(ctx, ids)
	if err != nil {
		return nil, err
	}
	instances, err := a.d.DB.ListInstancesByNodes(ctx, ids)
	if err != nil {
		return nil, err
	}
	namespaces, err := a.d.DB.AuthorizedNamespacesBatch(ctx, ids)
	if err != nil {
		return nil, err
	}
	return &nodeReadFacts{configs: configs, instances: instances, namespaces: namespaces}, nil
}

// readEnvelope 组装一台节点的完整信封（metadata + spec + status）。
//
// nsID 非空时额外给 ns 上下文（status.namespaceVars / status.effectiveVars +
// 顶层 context.namespace）。
func (a *nodeAPI) readEnvelope(ctx context.Context, n *store.Node, nsID string) (nodeReadEnvelope, error) {
	cfg, err := a.d.DB.GetNodeConfig(ctx, n.ID)
	if err != nil {
		return nodeReadEnvelope{}, err
	}
	insts, err := a.d.DB.ListInstances(ctx, n.ID)
	if err != nil {
		return nodeReadEnvelope{}, err
	}
	effective, err := a.d.DB.AuthorizedNamespaces(ctx, n.ID)
	if err != nil {
		return nodeReadEnvelope{}, err
	}
	return a.envelopeFromFacts(ctx, n, nsID, cfg, insts, effective)
}

func (a *nodeAPI) envelopeFromFacts(ctx context.Context, n *store.Node, nsID string,
	cfg *store.NodeConfig, insts []*store.NodeInstance, effective []string) (nodeReadEnvelope, error) {

	targetVersion := ""
	if a.upgrade != nil {
		targetVersion = strings.TrimSpace(a.upgrade.TargetVersion())
	}
	status := nodeStatus{
		Online:              a.d.Hub != nil && a.d.Hub.Online(n.ID),
		Draining:            n.Draining,
		HostIP:              n.Facts.HostIP,
		Hostname:            n.Facts.Hostname,
		OS:                  n.Facts.OS,
		Arch:                n.Facts.Arch,
		WorkRoot:            n.Facts.WorkRoot,
		HomeDir:             n.Facts.HomeDir,
		LocalVars:           nodeNonNilStringMap(cfg.LocalVars),
		NodeVars:            nodeNonNilStringMap(cfg.Vars),
		MachineVars:         nodeMergeMachineVars(cfg.LocalVars, cfg.Vars),
		ConfigRevision:      strconv.FormatInt(cfg.Revision, 10),
		AppliedRevision:     strconv.FormatInt(cfg.AppliedRevision, 10),
		AppliedHash:         cfg.AppliedHash,
		EffectiveNamespaces: nodeNonNilStrings(effective),
		AgentVersion:        n.AgentVersion,
		TargetVersion:       targetVersion,
		Instances:           nodeInstanceRefs(insts),
		Supervisor:          n.Supervisor,
		Upgrade:             nodeUpgradeDoc(n.AgentUpgrade),
	}
	if n.Facts.CPU > 0 {
		status.Capacity = &nodeCapacity{CPU: strconv.Itoa(n.Facts.CPU)}
	}
	if n.LastSeenAt != nil {
		status.LastSeenAt = timefmt.UnixOrEmpty(*n.LastSeenAt)
	}
	// 契约只在排空中投影审计（api/resource.yaml · NodeStatus.drainedAt/drainedBy）：
	// CreateNode / 手工 SQL 能造出「draining=false + 排空列非空」的行，按 n.Draining 收口。
	if n.Draining {
		status.DrainedBy = n.DrainedBy
		if n.DrainedAt != nil {
			status.DrainedAt = timefmt.UnixOrEmpty(*n.DrainedAt)
		}
	}

	env := nodeReadEnvelope{apiEnvelope: newEnvelope(kindNode, objectMeta{
		Name:              n.Name,
		UID:               n.ID,
		ResourceVersion:   store.ResourceVersion(n.ID, cfg.ResourceVersion),
		CreationTimestamp: timefmt.UnixOrEmpty(n.CreatedAt),
	}, nodeSpec{
		Namespaces: nodeNonNilStrings(cfg.Namespaces),
		Vars:       nodeNonNilStringMap(cfg.Vars),
		Limits:     nodeNonNilAnyMap(cfg.Limits),
		Tags:       nodeNonNilStrings(n.Tags),
	}, status)}

	if nsID != "" {
		nsCfg, err := a.d.DB.GetNamespaceConfig(ctx, nsID)
		if err != nil {
			return nodeReadEnvelope{}, err
		}
		names := nodeUnionVarNames(cfg.LocalVars, cfg.Vars, nsCfg.Vars)
		effVars, err := a.d.DB.EffectiveVars(ctx, n.ID, nsID, names)
		if err != nil {
			return nodeReadEnvelope{}, err
		}
		status.NamespaceVars = nodeNonNilStringMap(nsCfg.Vars)
		status.EffectiveVars = effVars
		env.Status = status
		// context.namespace 是**对外名字**（slug）：客户端在 query 里写的就是它，
		// 回显 store 的 ns_ id 会让「同一个命名空间在 URL 与响应里叫两个名字」。
		env.Context = &nodeReadContext{Namespace: a.d.namespaceDisplay(ctx, nsID)}
	}
	return env, nil
}

func nodeUpgradeDoc(up store.AgentUpgrade) *nodeUpgradeStatus {
	if up.Status == "" {
		return nil
	}
	out := &nodeUpgradeStatus{
		Status:      up.Status,
		Phase:       up.Phase,
		Phases:      []nodeUpgradePhase{},
		FromVersion: up.FromVersion,
		ToVersion:   up.TargetVersion,
		Error:       up.Error,
		Message:     up.Message,
		UpdatedAt:   timefmt.UnixOrEmpty(up.At),
	}
	if up.StartedAt > 0 {
		out.StartedAt = timefmt.UnixOrEmpty(up.StartedAt)
	}
	for _, phase := range up.Phases {
		out.Phases = append(out.Phases, nodeUpgradePhase{Phase: phase.Phase, At: timefmt.UnixOrEmpty(phase.At)})
	}
	return out
}

// nodeConfigWrap 把 store 的配置行投影成 wire wrapper（W5）。
func nodeConfigWrap(n *store.Node, cfg *store.NodeConfig) nodeConfigWrapper {
	return nodeConfigWrapper{
		Metadata:        nodeConfigMeta{ResourceVersion: store.ResourceVersion(n.ID, cfg.ResourceVersion)},
		Namespaces:      nodeNonNilStrings(cfg.Namespaces),
		Vars:            nodeNonNilStringMap(cfg.Vars),
		Limits:          nodeNonNilAnyMap(cfg.Limits),
		ConfigRevision:  strconv.FormatInt(cfg.Revision, 10),
		AppliedRevision: strconv.FormatInt(cfg.AppliedRevision, 10),
		AppliedHash:     cfg.AppliedHash,
	}
}

// nodeConfigPUT 是 PUT config 的请求体（W5：只接四个键）。
type nodeConfigPUT struct {
	Metadata   json.RawMessage   `json:"metadata"`
	Namespaces *[]string         `json:"namespaces"`
	Vars       map[string]string `json:"vars"`
	Limits     map[string]any    `json:"limits"`
}

// nodeCheckPathName 校验 body 的 metadata.name（给了就必须与路径一致，§3.2）。
func nodeCheckPathName(meta objectMeta, pathName string) error {
	if meta.Name == "" || pathName == "" || meta.Name == pathName {
		return nil
	}
	return errStatus(http.StatusBadRequest, reasonNameImmutable,
		"metadata.name is immutable and must match the path")
}

func nodeValidateTags(tags *[]string) error {
	if tags == nil {
		return nil
	}
	if err := store.ValidateNodeTags(*tags); err != nil {
		msg := strings.TrimPrefix(err.Error(), store.ErrConfigInvalid.Error()+": ")
		return &apiError{
			Code:    http.StatusBadRequest,
			Reason:  reasonValueInvalid,
			Message: msg,
			Details: &statusDetails{Causes: []statusCause{{
				Reason:  reasonValueInvalid,
				Field:   "spec.tags",
				Message: msg,
			}}},
		}
	}
	return nil
}

// nodeValidateConfigInput 在落库前校验可写配置（避免"节点建好了但配置被拒"）。
func nodeValidateConfigInput(namespaces *[]string, vars map[string]string, limits map[string]any) error {
	if namespaces != nil {
		if err := store.ValidateConfigNamespaces(*namespaces); err != nil {
			return err
		}
	}
	if vars != nil {
		if err := store.ValidateVars(vars); err != nil {
			return err
		}
	}
	if limits != nil {
		if err := store.ValidateLimits(limits); err != nil {
			return err
		}
	}
	return nil
}

// nodeDecodeConfigStrictJSON 解码配置写请求，并把 `status` 识别为**只读字段**。
//
// 为什么单独一层：config wrapper（PUT /v1/nodes/{name}/config 与批量）没有 spec/status
// 结构，`status` 不在 dst 里，strict 解码会把它报成 `unknown_field`。但契约 E6 与 S1
// 都规定「写 status → 400 status_not_writable」（信封路径与 ns/system 配置也是后者）。
// 同一个客户端错误在两个入口给两个 reason，调用方只能把它当未知错误。
//
// 判据同时覆盖两种承载：顶层 `status`（单台）与 `updates[].status`（批量）。
func nodeDecodeConfigStrictJSON(r *http.Request, dst any) error {
	raw, err := readJSONBody(r, writeBodyLimit)
	if err != nil {
		return err
	}
	if writeStatusKeyPresent(raw) {
		return errStatus(http.StatusBadRequest, reasonStatusNotWritable, "status is read-only")
	}
	return decodeJSONBody(raw, dst, bodyJSONPreset{})
}

// writeStatusKeyPresent 在写请求体里找 `status`：顶层键或 `updates[]` 每一项的顶层键。
//
// 只看对象顶层的键：spec 深处的同名键不属于写语义（那里由文档层 / 严格解码判）。
func writeStatusKeyPresent(raw []byte) bool {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return false // 坏 JSON 交给 strict 解码报可理解的 400
	}
	if _, ok := top["status"]; ok {
		return true
	}
	var updates []json.RawMessage
	if rawUpdates, ok := top["updates"]; ok {
		if err := json.Unmarshal(rawUpdates, &updates); err != nil {
			return false
		}
	}
	for _, item := range updates {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(item, &obj); err != nil {
			continue
		}
		if _, ok := obj["status"]; ok {
			return true
		}
	}
	return false
}

// nodeDecodeOptionalJSON 解码**可选** body（空 body / `null` / `{}` 都当"没给"）。
func nodeDecodeOptionalJSON(r *http.Request, dst any) error {
	raw, err := readJSONBody(r, jsonBodyLimit)
	if err != nil {
		return err
	}
	return decodeJSONBody(raw, dst, bodyJSONPreset{optional: true})
}

// nodeRejectNonEmptyBody 拒绝带内容的动作 body（tokens / drain 没有可写字段）。
//
// 允许 `{}`（W4：tokens 动作可接受空 body）与完全空 body；其它内容一律 400——
// 一个字段都不认的端点上"看起来收下了但没生效"是最难查的静默失败。
func nodeRejectNonEmptyBody(r *http.Request, action string) error {
	raw, err := readJSONBody(r, 1<<16)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return errStatus(http.StatusBadRequest, reasonUnknownField,
		"POST "+action+" takes no writable field (empty body or {})")
}

// nodeInstanceRefs 把槽位行投影成 status.instances（恒 `[]`）。
func nodeInstanceRefs(insts []*store.NodeInstance) []nodeInstanceRef {
	out := make([]nodeInstanceRef, 0, len(insts))
	for _, in := range insts {
		if in == nil {
			continue
		}
		ref := nodeInstanceRef{ID: in.ID, Task: in.BusyTask}
		if in.BusyTask != nil && *in.BusyTask != "" {
			ref.Busy = true
		}
		out = append(out, ref)
	}
	return out
}

// nodeMergeMachineVars 是「local > node」逐键合并的机器级结果（config.md §2.3）。
func nodeMergeMachineVars(local, node map[string]string) map[string]string {
	out := make(map[string]string, len(local)+len(node))
	for k, v := range node {
		out[k] = v
	}
	for k, v := range local {
		out[k] = v
	}
	return out
}

// nodeUnionVarNames 收集三层里出现过的全部名字（排序，保证请求确定）。
func nodeUnionVarNames(layers ...map[string]string) []string {
	seen := make(map[string]struct{}, 8)
	for _, layer := range layers {
		for k := range layer {
			seen[k] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// nodeNonNilStrings 保证 JSON 是 `[]` 而不是 `null`（不变量 I9 / I12）。
func nodeNonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// nodeNonNilStringMap 保证 JSON 是 `{}` 而不是 `null`。
func nodeNonNilStringMap(v map[string]string) map[string]string {
	if v == nil {
		return map[string]string{}
	}
	return v
}

// nodeNonNilAnyMap 保证 JSON 是 `{}` 而不是 `null`。
func nodeNonNilAnyMap(v map[string]any) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	return v
}

type nodeCLIAccessSpec struct {
	Enabled    bool     `json:"enabled"`
	Scopes     []string `json:"scopes"`
	Namespaces []string `json:"namespaces"`
}

type nodeCLIAccessStatus struct {
	CredentialIssued  bool   `json:"credentialIssued"`
	CredentialVersion int64  `json:"credentialVersion"`
	RotatedAt         string `json:"rotatedAt,omitempty"`
	LastUsedAt        string `json:"lastUsedAt,omitempty"`
}

type nodeCLIAccessEnvelope struct {
	APIVersion string              `json:"apiVersion"`
	Kind       string              `json:"kind"`
	Metadata   objectMeta          `json:"metadata"`
	Spec       nodeCLIAccessSpec   `json:"spec"`
	Status     nodeCLIAccessStatus `json:"status"`
}

type nodeCLIAccessAccount struct {
	Enabled           bool
	Scopes            []string
	Namespaces        []string
	CredentialHash    string
	CredentialVersion int64
	RotatedAt         int64
	LastUsedAt        *int64
	ResourceVersion   int64
}

func defaultNodeCLIAccessAccount() *nodeCLIAccessAccount {
	return &nodeCLIAccessAccount{
		Scopes:          []string{},
		Namespaces:      []string{},
		ResourceVersion: 1,
	}
}

func cloneNodeCLIAccessAccount(in *nodeCLIAccessAccount) *nodeCLIAccessAccount {
	if in == nil {
		return defaultNodeCLIAccessAccount()
	}
	out := *in
	out.Scopes = append([]string{}, in.Scopes...)
	out.Namespaces = append([]string{}, in.Namespaces...)
	if in.LastUsedAt != nil {
		v := *in.LastUsedAt
		out.LastUsedAt = &v
	}
	return &out
}

func (a *nodeAPI) snapshotNodeCLIAccess(nodeID string) *nodeCLIAccessAccount {
	a.cliMu.Lock()
	defer a.cliMu.Unlock()
	if a.cliAccounts == nil {
		a.cliAccounts = map[string]*nodeCLIAccessAccount{}
	}
	if acct := a.cliAccounts[nodeID]; acct != nil {
		return cloneNodeCLIAccessAccount(acct)
	}
	return defaultNodeCLIAccessAccount()
}

func (a *nodeAPI) clearNodeCLIAccess(nodeID string) {
	a.cliMu.Lock()
	defer a.cliMu.Unlock()
	delete(a.cliAccounts, nodeID)
}

func (a *nodeAPI) applyNodeCLIAccess(nodeID, uid string, rev int64, mutate func(*nodeCLIAccessAccount) error) (*nodeCLIAccessAccount, error) {
	a.cliMu.Lock()
	defer a.cliMu.Unlock()
	if a.cliAccounts == nil {
		a.cliAccounts = map[string]*nodeCLIAccessAccount{}
	}
	cur := defaultNodeCLIAccessAccount()
	if existing := a.cliAccounts[nodeID]; existing != nil {
		cur = cloneNodeCLIAccessAccount(existing)
	}
	if uid != nodeID || rev != cur.ResourceVersion {
		return nil, &store.ResourceVersionConflictError{
			CurrentResourceVersion: store.ResourceVersion(nodeID, cur.ResourceVersion),
		}
	}
	if err := mutate(cur); err != nil {
		return nil, err
	}
	cur.ResourceVersion++
	a.cliAccounts[nodeID] = cur
	return cloneNodeCLIAccessAccount(cur), nil
}

func (a *nodeAPI) rotateNodeCLIAccess(nodeID string, now int64) (*nodeCLIAccessAccount, error) {
	a.cliMu.Lock()
	defer a.cliMu.Unlock()
	if a.cliAccounts == nil {
		a.cliAccounts = map[string]*nodeCLIAccessAccount{}
	}
	cur := defaultNodeCLIAccessAccount()
	if existing := a.cliAccounts[nodeID]; existing != nil {
		cur = cloneNodeCLIAccessAccount(existing)
	}
	if !cur.Enabled {
		return nil, errStatus(http.StatusConflict, "cli_access_disabled", "cli access is disabled")
	}
	_, hash, err := newNodeCLIAccessCredential()
	if err != nil {
		return nil, err
	}
	cur.CredentialHash = hash
	cur.CredentialVersion++
	cur.RotatedAt = now
	cur.ResourceVersion++
	a.cliAccounts[nodeID] = cur
	return cloneNodeCLIAccessAccount(cur), nil
}

func parseNodeCLIAccessResourceVersion(token string) (string, int64, error) {
	parts := strings.Split(token, ":")
	if len(parts) != 3 || parts[0] != "rv1" || parts[1] == "" || strings.ContainsAny(parts[1], " \t\r\n\x00") {
		return "", 0, errStatus(http.StatusBadRequest, reasonResourceVersionInvalid, "metadata.resourceVersion is malformed")
	}
	rev, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || rev <= 0 || strconv.FormatInt(rev, 10) != parts[2] {
		return "", 0, errStatus(http.StatusBadRequest, reasonResourceVersionInvalid, "metadata.resourceVersion is malformed")
	}
	return parts[1], rev, nil
}

func nodeCLIAccessValueInvalid(field, message string) error {
	return &apiError{
		Code:    http.StatusBadRequest,
		Reason:  reasonValueInvalid,
		Message: message,
		Details: &statusDetails{Causes: []statusCause{{
			Reason:  reasonValueInvalid,
			Field:   field,
			Message: message,
		}}},
	}
}

func validateNodeCLIAccessScopes(in []string, enabled bool) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for i, raw := range in {
		if raw != auth.ScopeConsoleRead && raw != auth.ScopeConsoleWrite {
			return nil, nodeCLIAccessValueInvalid("spec.scopes["+strconv.Itoa(i)+"]",
				"scope must be console:read or console:write")
		}
		if seen[raw] {
			continue
		}
		seen[raw] = true
		out = append(out, raw)
	}
	if enabled && len(out) == 0 {
		return nil, nodeCLIAccessValueInvalid("spec.scopes", "enabled cli access requires at least one scope")
	}
	return out, nil
}

func (a *nodeAPI) validateNodeCLIAccessNamespaces(ctx context.Context, in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for i, raw := range in {
		field := "spec.namespaces[" + strconv.Itoa(i) + "]"
		s := strings.TrimSpace(raw)
		if s == "" || s == store.AllNamespaces || strings.Contains(s, "*") {
			return nil, nodeCLIAccessValueInvalid(field, "namespace must be an explicit existing name")
		}
		ns, err := namespaceBySlugOrIDOn(ctx, a.d.DB, s)
		if err != nil {
			if errors.Is(err, store.ErrNamespaceNotFound) {
				return nil, nodeCLIAccessValueInvalid(field, "namespace does not exist")
			}
			return nil, err
		}
		if ns == nil || ns.Slug == "" {
			return nil, nodeCLIAccessValueInvalid(field, "namespace does not exist")
		}
		if seen[ns.Slug] {
			continue
		}
		seen[ns.Slug] = true
		out = append(out, ns.Slug)
	}
	return out, nil
}

func (a *nodeAPI) cliAccessEnvelope(n *store.Node, acct *nodeCLIAccessAccount) nodeCLIAccessEnvelope {
	status := nodeCLIAccessStatus{
		CredentialIssued:  acct.CredentialHash != "",
		CredentialVersion: acct.CredentialVersion,
		RotatedAt:         timefmt.UnixOrEmpty(acct.RotatedAt),
	}
	if acct.LastUsedAt != nil {
		status.LastUsedAt = timefmt.UnixOrEmpty(*acct.LastUsedAt)
	}
	return nodeCLIAccessEnvelope{
		APIVersion: apiVersionV1,
		Kind:       kindNodeCLIAccess,
		Metadata: objectMeta{
			Name:            n.Name,
			ResourceVersion: store.ResourceVersion(n.ID, acct.ResourceVersion),
		},
		Spec: nodeCLIAccessSpec{
			Enabled:    acct.Enabled,
			Scopes:     nodeNonNilStrings(acct.Scopes),
			Namespaces: nodeNonNilStrings(acct.Namespaces),
		},
		Status: status,
	}
}

func (a *nodeAPI) cliAccessGet(w http.ResponseWriter, r *http.Request) {
	if err := rejectUnknownQuery(r); err != nil {
		writeAPIError(w, err)
		return
	}
	n, err := a.nodeByName(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	acct := a.snapshotNodeCLIAccess(n.ID)
	writeEnvelope(w, http.StatusOK, a.cliAccessEnvelope(n, acct))
}

func (a *nodeAPI) cliAccessPut(w http.ResponseWriter, r *http.Request) {
	if err := rejectUnknownQuery(r); err != nil {
		writeAPIError(w, err)
		return
	}
	var in nodeCLIAccessSpec
	meta, err := decodeWriteEnvelope(r, kindNodeCLIAccess, &in)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if err := nodeCheckPathName(meta, name); err != nil {
		writeAPIError(w, err)
		return
	}
	rv, err := casTokenFromMeta(meta)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	uid, rev, err := parseNodeCLIAccessResourceVersion(rv)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	n, err := a.nodeByName(r.Context(), name)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	scopes, err := validateNodeCLIAccessScopes(in.Scopes, in.Enabled)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	namespaces, err := a.validateNodeCLIAccessNamespaces(r.Context(), in.Namespaces)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	acct, err := a.applyNodeCLIAccess(n.ID, uid, rev, func(acct *nodeCLIAccessAccount) error {
		acct.Enabled = in.Enabled
		acct.Scopes = append([]string{}, scopes...)
		acct.Namespaces = append([]string{}, namespaces...)
		if !acct.Enabled {
			acct.CredentialHash = ""
			return nil
		}
		if acct.CredentialHash == "" {
			_, hash, gerr := newNodeCLIAccessCredential()
			if gerr != nil {
				return gerr
			}
			acct.CredentialHash = hash
			acct.CredentialVersion++
			acct.RotatedAt = taskNowSeconds(a.d)
		}
		return nil
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	a.d.logger().Info("node cli access updated",
		"event", "api.nodes.cli_access_updated",
		"node", n.Name, "node_id", n.ID,
		"enabled", acct.Enabled,
		"scopes", strings.Join(acct.Scopes, ","),
		"namespaces", strings.Join(acct.Namespaces, ","),
		"credential_version", acct.CredentialVersion,
		"actor", auth.AuditActor(r.Context()))
	writeEnvelope(w, http.StatusOK, a.cliAccessEnvelope(n, acct))
}

func (a *nodeAPI) cliAccessRotate(w http.ResponseWriter, r *http.Request) {
	if err := rejectUnknownQuery(r); err != nil {
		writeAPIError(w, err)
		return
	}
	if err := nodeRejectNonEmptyBody(r, "cli-access/rotate"); err != nil {
		writeAPIError(w, err)
		return
	}
	n, err := a.nodeByName(r.Context(), r.PathValue("name"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	acct, err := a.rotateNodeCLIAccess(n.ID, taskNowSeconds(a.d))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	a.d.logger().Info("node cli access rotated",
		"event", "api.nodes.cli_access_rotated",
		"node", n.Name, "node_id", n.ID,
		"credential_version", acct.CredentialVersion,
		"actor", auth.AuditActor(r.Context()))
	writeEnvelope(w, http.StatusOK, a.cliAccessEnvelope(n, acct))
}
