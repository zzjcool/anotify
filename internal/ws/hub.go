// Package ws 是 v4 中枢 ↔ 节点的 WebSocket 接线层。
package ws

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/internal/inflight"
	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/store"
)

type Clock func() int64

// 会话层错误（供 G3 的 HTTP 层翻成 4xx/5xx；不冒充 store 哨兵）。
var (
	// ErrNodeOffline 表示目标节点当前没有已认证连接（不是「结果为空」）。
	ErrNodeOffline = errors.New("ws: 节点不在线")
	// ErrNoAttempt 表示任务没有可定位的执行 attempt（未 grant 或历史行不存在）。
	ErrNoAttempt = errors.New("ws: 没有可定位的执行 attempt")
	// ErrLogsTimeout 表示节点在期限内没有回 logs_response。
	ErrLogsTimeout = errors.New("ws: 等待日志回包超时")
	// ErrLogsCorrelation 表示回包的 requestId/taskId/attempt 与请求不匹配。
	ErrLogsCorrelation = errors.New("ws: 日志回包与请求不匹配")
	ErrLogsBusy        = errors.New("ws: 在飞日志请求已达上限")
	// ErrSessionClosed 表示连接已经关闭（写失败的直接原因）。
	ErrSessionClosed = errors.New("ws: 会话已关闭")
	// ErrSendCanceled 表示调用方在写帧**之前**就已取消/超时：帧没写出去，会话本身
	// 毫发无损。它与真实写失败必须可判别——调用方的取消不拥有拆会话的权力。
	ErrSendCanceled = errors.New("ws: 调用方在写帧前已取消")
	// errProtocolViolation 表示对端发了方向错误的帧（断开连接）。
	errProtocolViolation = errors.New("ws: 协议违例")
	errIdentityRejected  = errors.New("ws: 节点身份被拒") // 只有它和 store.ErrNotFound 配 1008
)

type Option func(*Hub)

// WithLogger 注入结构化 logger（默认 slog.Default()）。
func WithLogger(logger *slog.Logger) Option {
	return func(h *Hub) {
		if logger != nil {
			h.log = logger
		}
	}
}

// WithClock 注入秒级时钟（测试/回放用）。
func WithClock(now Clock) Option {
	return func(h *Hub) {
		if now != nil {
			h.now = now
		}
	}
}

// WithHelloTimeout 覆盖首帧 hello 的等待上限（默认 10s）。
func WithHelloTimeout(d time.Duration) Option {
	return func(h *Hub) {
		if d > 0 {
			h.helloTimeout = d
		}
	}
}

// WithUpgradeStuckAfter 覆盖「二进制已替换但进程没重连」的宽限期（默认 60s，#863）。
func WithUpgradeStuckAfter(d time.Duration) Option {
	return func(h *Hub) {
		if d > 0 {
			h.upgradeStuckAfter = d
		}
	}
}

// WithWriteTimeout 覆盖单帧写上限（默认 10s）。
func WithWriteTimeout(d time.Duration) Option {
	return func(h *Hub) {
		if d > 0 {
			h.writeTimeout = d
		}
	}
}

// logRequest 是一条在飞的 logs 请求（按 requestId 配对）。
//
// ch 容量 1 + 「交给 waiter 前先从 map 移除」保证每个请求最多被交付一次：
// 重复/晚到的回包只能命中「没有登记」分支，不会在 cap1 通道上阻塞读循环。
type logResponse struct {
	frame *protocol.LogsResponseFrame
	err   error
}

type logRequest struct {
	taskID  string
	attempt int
	nodeID  string
	ch      chan logResponse
}

const (
	MaxPendingLogRequests = 128
	logRequestTTL         = 2 * time.Minute
	configNudgeTTL        = 2 * time.Minute
)

type Hub struct {
	db     *store.DB
	router *route.Router
	log    *slog.Logger
	now    Clock

	helloTimeout      time.Duration
	writeTimeout      time.Duration
	upgradeStuckAfter time.Duration
	upgradeSweepMu    sync.Mutex
	upgradeSweptAt    time.Time

	mu       sync.Mutex
	sessions map[string]*Session // nodeID → session（同一节点只保留最新连接）
	logs     *inflight.Table[string, *logRequest]

	// config.changed 兜底补推：per-node 节流时刻（cfgNudgeAt）+ per-node 在飞闸门（cfgNudges）。
	cfgNudgeMu sync.Mutex
	cfgNudgeAt map[string]time.Time
	cfgNudges  *inflight.Table[string, struct{}]

	steer      slotSteer       // 「这台节点刚说过这个能力没槽」的调度建议（#681，见 steer.go）
	dispatched staleDispatches // 刚派出去的候选（#739，见 stale_dispatch.go）
	blocked    noCandidates    // 派不出去的任务的告警节奏（#722，见 dispatch_blocked.go）

	statsMu       sync.Mutex
	noCandidate   map[string]int64
	sessionTotals map[string]int64

	cursorMu sync.Mutex
	cursor   dispatchCursor
	sent     dispatchSends

	gate      sessionGate
	connsMu   sync.Mutex
	liveConns map[*websocket.Conn]struct{}

	cliCredMu    sync.Mutex
	cliCreds     map[string]*cliCredentialRecord
	cliCredLocks map[string]*sync.Mutex

	CLICredentialAckHook func(context.Context, string, *protocol.CLICredentialAckFrame)

	placementSyncEvery time.Duration
}

// NewHub 构造 Hub（不启动后台循环；调度由调用方驱动 DispatchOnce 或 RunDispatchLoop）。
func NewHub(db *store.DB, router *route.Router, opts ...Option) *Hub {
	h := &Hub{
		db: db, router: router, log: slog.Default(),
		now:                func() int64 { return store.Now() },
		helloTimeout:       10 * time.Second,
		writeTimeout:       10 * time.Second,
		upgradeStuckAfter:  60 * time.Second,
		placementSyncEvery: defaultPlacementSyncInterval,
		sessions:           map[string]*Session{},
		gate:               sessionGate{done: make(chan struct{})},
		liveConns:          map[*websocket.Conn]struct{}{},
		cliCreds:           map[string]*cliCredentialRecord{},
		cliCredLocks:       map[string]*sync.Mutex{},
	}
	for _, opt := range opts {
		opt(h)
	}
	h.logs = inflight.New[string, *logRequest](
		inflight.WithName("ws.logs"),
		inflight.WithMax(MaxPendingLogRequests),
		inflight.WithTTL(logRequestTTL),
		inflight.WithLogger(h.log),
	)
	h.cfgNudges = inflight.New[string, struct{}](
		inflight.WithName("ws.config_nudge"),
		inflight.WithTTL(configNudgeTTL),
		inflight.WithLogger(h.log),
	)
	return h
}

func (h *Hub) DB() *store.DB { return h.db }

func (h *Hub) Router() *route.Router { return h.router }

func (h *Hub) Now() int64 {
	if h.now == nil {
		return store.Now()
	}
	return h.now()
}

// ServeHTTP 把一条 HTTP 升级请求接成节点会话。
//
// 认证在**首帧 hello** 完成（协议规定的握手）：token 换成 nodes.token_hash 后，
// 会话身份固定；失败即断开（没有「匿名连接」这种状态）。
//
// 整条 handler 都在 sessionGate 里：WaitSessions 返回即「这条会话的 detach 库写已完成」（#948）。
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.gate.enter() {
		h.log.Warn("node stream rejected: hub is shutting down", "event", "ws.session.rejected")
		http.Error(w, "hub is shutting down", http.StatusServiceUnavailable)
		return
	}
	defer h.gate.exit()
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// 节点不是浏览器：不依赖 Origin。Node 身份由 hello token 决定。
		InsecureSkipVerify: true,
	})
	if err != nil {
		h.log.Warn("node stream upgrade failed", "err", err)
		return
	}
	if !h.trackConn(conn) {
		return
	}
	defer h.untrackConn(conn)
	sess := &Session{hub: h, conn: conn}
	// 库默认 32 KiB 在 18 个已部署能力时就超了（#600），与正式会话同口径。
	conn.SetReadLimit(protocol.FrameSoftLimit)
	if err := h.handshake(r.Context(), sess); err != nil {
		code, reason := handshakeClose(err)
		h.log.Warn("node handshake failed", "err", err, "close_code", int(code),
			"retryable", code != websocket.StatusPolicyViolation)
		_ = conn.Close(code, reason)
		return
	}
	h.attach(sess)
	h.log.Info("node connected", "node_id", sess.nodeID, "node", sess.nodeName)
	h.serveSession(r.Context(), sess)
}

// attach 注册会话：同一节点的新连接顶掉旧连接（旧连接随后写失败并 detach）。
func (h *Hub) attach(sess *Session) {
	h.mu.Lock()
	old := h.sessions[sess.nodeID]
	h.sessions[sess.nodeID] = sess
	h.mu.Unlock()
	h.countSession(sess.nodeID)
	if old != nil && old != sess {
		old.close(websocket.StatusPolicyViolation, "superseded by a newer connection")
	}
}

// detach 把会话从注册表移除并标记节点 offline（busy 账本保留：断连 != 进程已回收）。
//
// 只有**当前**会话的退出才改节点状态：同一节点的新连接顶掉旧连接时，旧读循环随后
// 退出，不能把刚上线的新会话又标成 offline。
func (h *Hub) detach(sess *Session) {
	h.mu.Lock()
	current := h.sessions[sess.nodeID]
	if current == sess {
		delete(h.sessions, sess.nodeID)
	}
	h.mu.Unlock()
	sess.closedFlag()
	if current != nil && current != sess { // 「有新会话在顶上」是唯一该跳过的情形；current==nil（自己退出/被 Revoke 先摘掉 #619）仍要照常落 offline+slots dead，否则节点一直停在 online
		// 被新连接顶掉的旧读循环：不唤醒日志 waiter（它们属于当前会话），
		// 也不把刚上线的新会话标 offline。
		return
	}
	// 断开即唤醒该节点上所有在飞的日志请求（真实错误，不是等超时）。
	h.wakeLogsForNode(sess.nodeID, ErrNodeOffline)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.db.MarkNodeOffline(ctx, sess.nodeID, h.Now()); err != nil && !errors.Is(err, store.ErrNotFound) { // ErrNotFound = 节点行已被删除（#619 的 DELETE 路径），没有状态可标，不是故障
		h.log.Warn("mark node offline failed", "node_id", sess.nodeID, "err", err)
	}
	if err := h.db.MarkInstancesDead(ctx, sess.nodeID); err != nil {
		h.log.Warn("mark instances dead failed", "node_id", sess.nodeID, "err", err)
	}
	h.log.Info("node disconnected", "node_id", sess.nodeID, "node", sess.nodeName)
}

// session 返回某节点当前的已认证会话；没有则 nil。
func (h *Hub) session(nodeID string) *Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[nodeID]
}

func (h *Hub) Online(nodeID string) bool { return h.session(nodeID) != nil }

func (h *Hub) Revoke(nodeID, reason string) bool { // #619：下行投递（dispatch / deploy / upgrade / logs）只认这张内存会话表——不关连接，旧凭证仍能收到 task.dispatch 的 params 与 namespaceVars
	if nodeID == "" {
		return false
	}
	h.mu.Lock()
	sess := h.sessions[nodeID]
	delete(h.sessions, nodeID) // 摘即 Online()==false（页面立刻离线），不等读循环回来；落库（offline + slots dead）仍归 detach，同一事实不两处写
	h.mu.Unlock()
	if sess == nil { // 幂等：没有会话就什么也不做
		return false
	}
	if strings.TrimSpace(reason) == "" {
		reason = "credential revoked"
	}
	h.log.Info("node session revoked",
		"node_id", nodeID, "node", sess.nodeName, "reason", reason)
	sess.revoke(websocket.StatusPolicyViolation, reason) // 1008 = 主体/凭证已作废（不是正常收工，也不是服务端故障）
	return true
}

// handshakeClose 把握手期错误翻成 (close code, reason)：close code 是节点唯一看得到的判据，
// 而节点侧只把 welcome 之前的 1008 当身份被拒的**终态**（#323 的登录风暴取向）。所以 1008 只给
// 身份错误；中枢自己的暂时性故障（单写者 SQLite 的 `database is locked`、写 welcome 失败）回
// 1013——否则一次 5s 的写锁等待就把节点永久踢下线（#590）；首帧不是 hello/解码失败回 1002。
// store.ErrNotFound 同样算身份类：握手路径上它只来自「节点行不在了」，锁等待/IO 不是它。
func handshakeClose(err error) (websocket.StatusCode, string) {
	switch {
	case errors.Is(err, errIdentityRejected), errors.Is(err, store.ErrNotFound):
		return websocket.StatusPolicyViolation, "handshake failed"
	case errors.Is(err, errProtocolViolation):
		return websocket.StatusProtocolError, "handshake failed: protocol"
	default:
		return websocket.StatusTryAgainLater, "handshake failed: retry"
	}
}

// handshake 完成首帧 hello 的认证与状态落库，然后回 welcome。
func (h *Hub) handshake(ctx context.Context, sess *Session) error {
	readCtx, cancel := context.WithTimeout(ctx, h.helloTimeout)
	_, data, err := sess.conn.Read(readCtx)
	cancel()
	if err != nil {
		return err
	}
	frame, err := protocol.Decode(data)
	if err != nil {
		return fmt.Errorf("%w: 首帧解码: %v", errProtocolViolation, err)
	}
	hello, ok := frame.(*protocol.HelloFrame)
	if !ok {
		return fmt.Errorf("%w: 首帧必须是 hello", errProtocolViolation)
	}
	if err := h.authenticate(ctx, sess, hello); err != nil {
		return err
	}
	if err := h.applyHello(ctx, sess, hello, true); err != nil {
		return err
	}
	if err := h.SyncPlacements(ctx, "", "", "node_hello"); err != nil {
		h.log.Debug("placement sync after hello failed", "err", err)
	}
	if err := h.sendWelcome(ctx, sess); err != nil {
		return err
	}
	if err := h.syncCLICredentialOnHello(ctx, sess, true); err != nil {
		return err
	}
	// 重放在 welcome 之后：节点先完成配置对齐，再收到「中枢希望它持有的部署」。
	return h.replayDeployments(ctx, sess)
}

// authenticate 把 hello.token 换成本次会话的固定身份。
//
// 只按 token hash 查库：请求体里的 name 必须与 token 所属节点一致，否则拒绝——
// 不允许「拿 A 的 token 报 B 的名字」。
func (h *Hub) authenticate(ctx context.Context, sess *Session, hello *protocol.HelloFrame) error {
	if strings.TrimSpace(hello.Token) == "" {
		return fmt.Errorf("%w: hello 缺少 token", errIdentityRejected)
	}
	if strings.TrimSpace(hello.Name) == "" {
		return fmt.Errorf("%w: hello 缺少 name", errIdentityRejected)
	}
	tokenHash := store.HashNodeToken(hello.Token)
	node, err := h.db.GetNodeByTokenHash(ctx, tokenHash)
	if err != nil {
		return err
	}
	if node.Name != hello.Name {
		return fmt.Errorf("%w: hello.name 与 token 所属节点不一致", errIdentityRejected)
	}
	sess.nodeID = node.ID
	sess.nodeName = node.Name
	sess.tokenHash = tokenHash
	sess.auth = store.NodeAuthorization{NodeID: node.ID, NodeTokenHash: tokenHash}
	return nil
}

// applyHello 落一次 hello 上报（facts/能力/ns/本机配置）并处理槽位事实。rehello 走同一
// 条路径：只更新事实，不假定旧占用已回收（旧 busy 只能被节点事实或 cancel.ack 清掉）。
func (h *Hub) applyHello(ctx context.Context, sess *Session, hello *protocol.HelloFrame, firstOfConn bool) error {
	// 会话纪元是「进程重连」的唯一判据：本连接的第一次 hello 才是新会话（同一连接的
	// rehello != 旧进程已死）；从未 hello 过的节点（last_seen_at 空）没有旧绑定可对账。
	prev, err := h.db.GetNode(ctx, sess.nodeID)
	if err != nil {
		return err
	}
	reconnected := firstOfConn && prev.LastSeenAt != nil
	sess.setProtocolFeatures(hello.ProtocolFeatures)
	if err := h.db.RecordHello(ctx, sess.nodeID, hello.Facts, hello.Capabilities,
		hello.Namespaces, hello.LocalVars, limitsToMap(hello.LocalLimits),
		hello.AgentVersion, hello.AgentCommit); err != nil {
		return err
	}
	if err := h.db.RecordNodeSupervisor(ctx, sess.nodeID, protocol.NormalizeSupervisor(hello.Supervisor)); err != nil {
		return err
	}
	if confirmed, err := h.db.RecordAgentUpgradeReconnected(ctx, sess.nodeID, hello.AgentVersion, reconnected, h.Now()); err != nil {
		return err
	} else if confirmed {
		h.log.Info("node upgrade confirmed by reconnect", "node_id", sess.nodeID,
			"version", hello.AgentVersion)
	}
	if err := h.db.UpdateNodeStatus(ctx, sess.nodeID, store.NodeStatusOnline); err != nil {
		return err
	}
	// 空数组 = 本机什么都没持有；缺省 = 没有新断言（不动任何行）。打回 pending 的行由
	// 紧随其后的 replayDeployments 重推（#797）。
	var held map[string]bool
	if hello.Capabilities != nil {
		held = make(map[string]bool, len(hello.Capabilities))
		for _, c := range hello.Capabilities {
			if c.Digest != "" {
				held[c.Digest] = true
			}
		}
	}
	if facts, err := h.db.ReconcileHeldDigestDeployments(ctx, sess.nodeID, held, h.Now()); err != nil {
		return err
	} else if facts.Reset > 0 || facts.Promoted > 0 {
		h.log.Info("deployments reconciled against node-held digests",
			"node_id", sess.nodeID, "reset_to_pending", facts.Reset, "promoted", facts.Promoted)
	}
	if hello.AppliedRevision != "" {
		revision, err := strconv.ParseInt(strings.TrimPrefix(hello.AppliedRevision, "rev-"), 10, 64)
		if err == nil && revision >= 0 {
			if err := h.db.RecordApplied(ctx, sess.nodeID, revision, hello.AppliedHash); err != nil {
				return err
			}
		}
	}
	return h.applyInstances(ctx, sess.nodeID, hello.Instances, reconnected)
}

// applyInstances 处理 hello / config.applied 附带的物理槽位事实（A3）。
//   - slot 必须 presence 且 ≥0（0 合法），缺失/负数/重复项不更新账本；
//   - 申报的 slot 集合 upsert 成真实槽位（「本机有几格」，不是「哪格空闲」）；
//   - Busy 三态原样交给 store.ReclaimStaleSlots/ReclaimLostExecutions：nil/缺 instances
//     都是未知，绝不折算成 idle；
//   - **时间只采样一次**：upsert（updated_at）与回收判据（ObservedAt）共用同一个 now，
//     否则窗口内的合法 idle 会被当成旧快照静默丢弃。
func (h *Hub) applyInstances(ctx context.Context, nodeID string, instances []protocol.HelloInstance, reconnected bool) error {
	if len(instances) == 0 {
		return nil
	}
	now := h.Now()
	specs := make([]store.InstanceSpec, 0, len(instances))
	observations := make([]store.SlotObservation, 0, len(instances))
	seen := map[int]bool{}
	for _, inst := range instances {
		if inst.Slot == nil || *inst.Slot < 0 || seen[*inst.Slot] {
			continue
		}
		seen[*inst.Slot] = true
		specs = append(specs, store.InstanceSpec{Slot: *inst.Slot})
		observations = append(observations, store.SlotObservation{
			Slot: *inst.Slot, Busy: inst.Busy,
			TaskID: inst.TaskID, Attempt: inst.Attempt, LeaseID: inst.LeaseID,
			AssignmentID: inst.AssignmentID, ProposedAttempt: inst.ProposedAttempt,
			ObservedAt: now,
		})
	}
	if len(specs) == 0 {
		return nil
	}
	// 同一个 now 贯穿「写槽位」与「回收旧绑定」：updated_at 是回收判据（见
	// store.UpsertInstancesAt），两处各采一次时钟会让窗口内的合法 idle 被当成旧快照丢掉。
	if _, err := h.db.UpsertInstancesAt(ctx, nodeID, specs, now); err != nil {
		return err
	}
	if _, err := h.db.ReclaimStaleSlots(ctx, nodeID, observations, now); err != nil {
		return err
	}
	lost, err := h.db.ReclaimLostExecutions(ctx, nodeID, reconnected, observations, now)
	if err != nil {
		return err
	}
	if lost.Executions > 0 || lost.Released > 0 || lost.Reservations > 0 || len(lost.Conflicts) > 0 {
		h.log.Warn("node lost in-flight slots; reclaimed without waiting for lease TTL",
			"node_id", nodeID, "reaped", lost.Executions, "released_without_fact", lost.Released,
			"reservations", lost.Reservations, "conflicts", len(lost.Conflicts),
			"requeued", len(lost.Requeued), "abandoned", len(lost.Abandoned),
			"cancelled", len(lost.Cancelled))
	}
	for _, taskID := range lost.Abandoned {
		h.dispatchTerminalOutcome(ctx, taskID)
	}
	for _, taskID := range lost.Cancelled {
		h.dispatchTerminalOutcome(ctx, taskID)
	}
	return nil
}

// sendWelcome 回 welcome（config.get 复用同形，D-I2）。
func (h *Hub) sendWelcome(ctx context.Context, sess *Session) error {
	cfg, err := h.db.GetNodeConfig(ctx, sess.nodeID)
	if err != nil {
		return err
	}
	namespaces, err := h.db.AuthorizedNamespaces(ctx, sess.nodeID)
	if err != nil {
		return err
	}
	limits, err := store.TypedMachineLimits(cfg.Limits)
	if err != nil {
		return err
	}
	return sess.Send(ctx, &protocol.WelcomeFrame{
		Type:           protocol.FrameWelcome,
		ConfigRevision: strconv.FormatInt(cfg.Revision, 10),
		NodeVars:       cfg.Vars,
		NodeLimits:     limits,
		Namespaces:     namespaces,
	})
}

// DispatchOnce 扫描一批可派发任务，为每条任务**稳定**记录一个候选（assignment）并把
// task.dispatch 推给在线节点（R1-C2）：候选走 store.ProposeTaskAssignment（未到期原样返回，
// 到期才换绑定；派发不授执行权）。ConfigRevision 与 welcome 同源（不是 resource_version）。
// 选点按预算余量排（#681，见 dispatchCandidates）。
//
// 【同一未到期候选只发一次（#792 ①）】未到期提案在每个 sweep 都被原样返回（Reused），
// 而派发循环是 250ms：照原样逐 tick 重发，节点每秒收到 4~5 条重复 dispatch（现场 1049 条
// 「已在执行，忽略重复 dispatch」）。所以 (task, assignment) 记住「刚发给哪个会话、什么时候」，
// 5s 窗口内不再重发，也不再为它跑候选查询；会话换了（重连）或窗口过了才补发一次——
// 补发的仍是同一 assignment/proposedAttempt/窗口，不 churn 绑定。
//
// 【扫描带游标（#792 ③）】只取「最老的 limit 条」时，前 100 条里落不了地的任务会把
// 后面可执行的新任务永久饿死；这里按 (created_at, id) 翻页、到底回到起点。
func (h *Hub) DispatchOnce(ctx context.Context, limit int) (int, error) {
	now := h.Now()
	tasks, err := h.dispatchBatch(ctx, now, limit)
	if err != nil {
		return 0, err
	}
	memo := &store.DispatchBudgetMemo{} // 一次 sweep 内共享：机器/能力侧读不变，在飞候选按任务重算
	return h.dispatchTasks(ctx, tasks, memo, now, map[string]string{}), nil
}

func (h *Hub) dispatchTasks(ctx context.Context, tasks []*store.Task, memo *store.DispatchBudgetMemo,
	now int64, configRevisions map[string]string) int {
	dispatched := 0
	for _, task := range tasks {
		if task.CancelRequestedAt != nil {
			continue
		}
		if h.dispatchFrameFresh(task, now) {
			continue
		}
		nodes, reasons, err := h.db.EligibleNodesForTask(ctx, task)
		if err != nil {
			h.log.Warn("eligible nodes failed", "task_id", task.ID, "err", err)
			continue
		}
		if len(nodes) == 0 {
			h.noteNoCandidate(ctx, task, reasons, now)
			continue
		}
		free, err := h.db.FreeSlotsByNode(ctx, nodeIDs(nodes))
		if err != nil {
			h.log.Warn("free slots failed", "task_id", task.ID, "err", err)
			continue
		}
		var budgets map[string]store.DispatchNodeBudget
		if len(nodes) > 1 { // 单候选时 dispatchCandidates 原样返回：预算表算完就丢，不查（#681 review）。
			read, berr := h.db.DispatchBudgetsMemoized(ctx, task, nodeIDs(nodes), now, memo)
			if berr != nil {
				h.log.Warn("dispatch budgets failed", "task_id", task.ID, "err", berr)
			} else {
				budgets = read
			}
		}
		nsVars := h.namespaceVarsFor(ctx, task)
		proposed := task.Attempt + 1
		candidates := h.dispatchCandidates(task, nodes, budgets, now)
		if task.RerunOf != "" {
			candidates = h.resumeCapableCandidates(ctx, task, candidates, now)
		}
		for _, node := range candidates { // node 来自 EligibleNodesForTask（nodeColumns 含 token_hash，每轮新读），下面的凭证比对不需要额外查询
			if free[node.ID] <= 0 {
				continue
			}
			sess := h.session(node.ID)
			if sess == nil {
				continue
			}
			if node.TokenHash != "" && node.TokenHash != sess.tokenHash { // 兜底（#619）：hello 时固定的哈希 ≠ 库里现值 ⇒ 凭证已作废——关会话并跳过；漏调 Revoke 的新入口也在这里被拦住
				h.log.Warn("dispatch skipped: session credential revoked",
					"task_id", task.ID, "node_id", node.ID)
				h.Revoke(node.ID, "credential rotated")
				continue
			}
			proposal, perr := h.db.ProposeTaskAssignment(ctx, store.AssignmentProposalInputs{
				TaskID: task.ID, NodeID: node.ID, ProposedAttempt: proposed, Now: now,
			})
			if perr != nil {
				h.log.Warn("propose assignment failed", "task_id", task.ID, "node_id", node.ID, "err", perr)
				continue
			}
			if proposal.NodeID != node.ID {
				// 未到期提案属于另一节点：本轮不换绑定（等它到期或对方报事实）。
				h.log.Debug("task already proposed to another node",
					"task_id", task.ID, "held_by", proposal.NodeID, "candidate", node.ID)
				continue
			}
			revision, ok := configRevisions[node.ID]
			if !ok {
				cfg, cerr := h.db.GetNodeConfig(ctx, node.ID)
				if cerr != nil {
					h.log.Warn("read node config failed", "node_id", node.ID, "err", cerr)
					continue
				}
				revision = strconv.FormatInt(cfg.Revision, 10)
				configRevisions[node.ID] = revision
			}
			frame := &protocol.TaskDispatchFrame{
				Type:            protocol.FrameTaskDispatch,
				TaskID:          task.ID,
				AssignmentID:    proposal.AssignmentID,
				ProposedAttempt: proposal.ProposedAttempt,
				Namespace:       h.namespaceSlug(ctx, task.NamespaceID),
				Capability: protocol.CapabilityRef{
					Name: task.Capability, Version: task.Version, Digest: task.Digest,
				},
				Params:                task.Params,
				NamespaceVars:         nsVars,
				NamespaceVarsRevision: strconv.FormatInt(task.NamespaceVarsRevision, 10),
				ConfigRevision:        revision,
				AssignmentExpiresAt:   timeUnix(proposal.ExpiresAt),
				Resume:                task.RerunOf != "",
			}
			if err := sess.Send(ctx, frame); err != nil {
				h.log.Warn("send dispatch failed", "task_id", task.ID, "node_id", node.ID, "err", err)
				h.detachSessionOnWriteFailure(sess, err)
				continue
			}
			h.noteDispatched(task.ID, node.ID, proposal.AssignmentID, proposal.ProposedAttempt, now)
			h.noteDispatchSent(task.ID, node.ID, proposal.AssignmentID, sess, now)
			memo.InvalidateNode(node.ID)
			if task.WaitingReason != "" {
				if _, cerr := h.db.SetTaskWaitingReason(ctx, task.ID, ""); cerr != nil {
					h.log.Warn("clear waiting reason failed", "task_id", task.ID, "err", cerr)
				}
				h.blocked.forget(task.ID)
			}
			dispatched++
			break
		}
	}
	return dispatched
}

// resumeCapableCandidates 只留下声明了 resume.precheck 的会话（#862）：旧节点会忽略
// task.dispatch.resume 直接执行入口脚本，把续跑任务派过去等于绕过能力自己声明的检查。
func (h *Hub) resumeCapableCandidates(ctx context.Context, task *store.Task, candidates []*store.Node, now int64) []*store.Node {
	out := make([]*store.Node, 0, len(candidates))
	reasons := make(map[string]string, len(candidates))
	for _, node := range candidates {
		sess := h.session(node.ID)
		if sess == nil {
			continue
		}
		if sess.supportsResumePreCheck() {
			out = append(out, node)
			continue
		}
		reasons[node.ID] = "resume_precheck_unsupported"
	}
	if len(out) == 0 && len(reasons) > 0 {
		h.noteNoCandidate(ctx, task, reasons, now)
	}
	return out
}

// dispatchCandidates 排本轮试点顺序（#681）：未到期的当前候选节点最前，然后「有余量 > 没余量」
// 「没刚被拒过 > 刚被拒过」；同档内超得少的先派（全满也照派，授权判据不动）。
func (h *Hub) dispatchCandidates(task *store.Task, nodes []*store.Node,
	budgets map[string]store.DispatchNodeBudget, now int64) []*store.Node {
	if len(nodes) < 2 {
		return nodes
	}
	live := ""
	if task.AssignmentID != "" && task.NodeID != nil && task.AssignmentExpiresAt != nil &&
		*task.AssignmentExpiresAt > now {
		live = *task.NodeID
	}
	type ranked struct {
		node *store.Node
		tier int
		over int
	}
	rank := func(n *store.Node) (tier, over int) {
		if n.ID == live {
			return -1, 0
		}
		admits, overBy := true, 0
		if b, ok := budgets[n.ID]; ok {
			admits, overBy = b.AdmitsOne(), b.OverBy()
		}
		steered := h.slotFullRecently(n.ID, task.NamespaceID, task.Capability, now)
		switch {
		case admits && !steered:
			return 0, overBy
		case admits:
			return 1, overBy
		case !steered:
			return 2, overBy
		default:
			return 3, overBy
		}
	}
	cands := make([]ranked, len(nodes))
	for i, n := range nodes {
		tier, over := rank(n)
		cands[i] = ranked{node: n, tier: tier, over: over}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].tier != cands[j].tier {
			return cands[i].tier < cands[j].tier
		}
		return cands[i].over < cands[j].over
	})
	out := make([]*store.Node, len(cands))
	for i, c := range cands {
		out[i] = c.node
	}
	return out
}

const UpgradeStuckSweepInterval = 5 * time.Second

// SweepStuckUpgrades 把「二进制已替换、但节点没在宽限期内以新版本重连」的升级标成
// stuck（#863）。节流在调用方（RunDispatchLoop）之外也生效：测试可以直接调用它。
func (h *Hub) SweepStuckUpgrades(ctx context.Context) (int, error) {
	grace := h.upgradeStuckAfter
	if grace <= 0 {
		return 0, nil
	}
	now := time.Now()
	h.upgradeSweepMu.Lock()
	if !h.upgradeSweptAt.IsZero() && now.Sub(h.upgradeSweptAt) < UpgradeStuckSweepInterval {
		h.upgradeSweepMu.Unlock()
		return 0, nil
	}
	h.upgradeSweptAt = now
	h.upgradeSweepMu.Unlock()

	stuck, err := h.db.SweepStuckAgentUpgrades(ctx, h.Now(), grace)
	if err != nil {
		return 0, err
	}
	for _, nodeID := range stuck {
		h.log.Warn("node upgrade stuck: binary replaced but process not restarted",
			"node_id", nodeID, "grace_sec", int(protocol.Seconds(grace)))
	}
	return len(stuck), nil
}

// RunDispatchLoop 按 interval 周期扫描派发，直到 ctx 结束。
func (h *Hub) RunDispatchLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastPlacementSync int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// 兜底补推 config.changed（#569）：写入口负责即时推送，这里补通知丢了的节点。
			h.nudgeStaleConfigs(ctx)
			if _, err := h.SweepStuckUpgrades(ctx); err != nil {
				h.log.Warn("upgrade stuck sweep failed", "err", err)
			}
			if _, err := h.DispatchOnce(ctx, 100); err != nil {
				h.log.Warn("dispatch sweep failed", "err", err)
			}
			if h.placementSyncEvery > 0 {
				now := h.Now()
				interval := int64((h.placementSyncEvery + time.Second - 1) / time.Second)
				if interval < 1 {
					interval = 1
				}
				if lastPlacementSync == 0 || now-lastPlacementSync >= interval {
					lastPlacementSync = now
					if err := h.SyncPlacements(ctx, "", "", "periodic"); err != nil {
						h.log.Debug("periodic placement sync failed", "err", err)
					}
				}
			}
		}
	}
}

// CancelTask 记录取消意图，并在任务仍在跑时按**完整历史绑定**把 task.cancel 推给
// 执行它的节点（taskId+attempt+leaseId+slot）。pending 的取消由 store 直接终结；
// running 的终态由 cancel.ack 裁定——这里不假装释放槽位。
func (h *Hub) CancelTask(ctx context.Context, namespaceID, taskID, reason string, graceSec int) error {
	if !protocol.IsTaskCancelReason(reason) {
		reason = string(protocol.CancelReasonUser)
	}
	if graceSec <= 0 {
		graceSec = int(protocol.Seconds(protocol.LeaseTermGrace))
	}
	if err := h.db.RequestCancel(ctx, taskID, reason, h.Now()); err != nil {
		return err
	}
	task, err := h.db.GetTask(ctx, namespaceID, taskID)
	if err != nil {
		return err
	}
	if task.Phase != store.TaskRunning || task.NodeID == nil || task.Attempt <= 0 {
		// 已经终结（pending 直接取消）或没有执行绑定：没有帧可发。
		return nil
	}
	attempt, err := h.db.GetTaskAttempt(ctx, taskID, task.Attempt)
	if err != nil {
		return err
	}
	sess := h.session(*task.NodeID)
	if sess == nil {
		// 节点离线：取消意图已落库，节点回来补报 cancel.ack 即可；不伪造回收。
		return nil
	}
	slot := attempt.Slot
	return sess.Send(ctx, &protocol.TaskCancelFrame{
		Type:     protocol.FrameTaskCancel,
		TaskID:   taskID,
		Attempt:  task.Attempt,
		LeaseID:  attempt.LeaseID,
		Slot:     &slot,
		Reason:   protocol.CancelReason(reason),
		GraceSec: graceSec,
	})
}

// DeployOutcome 是一次人工部署里单节点的结果。
type DeployOutcome struct {
	Deployment *store.Deployment
	RequestID  string
	// Sent 表示通知帧已经写进该节点的在线会话；false = 离线（pending 意图保留，
	// 重连时由 replayDeployments 重放）。
	Sent bool
}

// Deploy 执行一次**显式人工部署**：写 deployments 事实并通知在线节点。
//
// 它不做 install 自动部署、不做自收敛 reconcile、不把整份脚本塞进 WS（节点按
// digest 走受鉴权的 HTTP 内容通道取包体）。nodeIDs 为空时按现有部署策略选候选
// （EligibleNodes：在线 + ns 授权 + 配置 applied + 已有该 digest？——这里用
// 能力身份与 spec 判定的合格节点集合；没有候选就是诚实的空结果，不是错误）。
func (h *Hub) Deploy(ctx context.Context, namespaceID, name string, version int, nodeIDs []string) ([]DeployOutcome, error) {
	if version <= 0 {
		resolved, err := h.db.ResolveRef(ctx, namespaceID, name)
		if err != nil {
			return nil, err
		}
		version = resolved.Version
	}
	capability, err := h.db.GetCapability(ctx, namespaceID, name, version)
	if err != nil {
		return nil, err
	}
	namespace, err := h.db.GetNamespace(ctx, namespaceID)
	if err != nil {
		return nil, err
	}
	artifact, err := h.db.CurrentArtifact(ctx, namespaceID, capability.ID)
	if err != nil {
		return nil, err
	}
	targets := append([]string(nil), nodeIDs...)
	if len(targets) == 0 {
		// 省略目标 = 契约的「全部已授权、在线且未排空节点」。
		//
		// 必须用**部署**判据 DeployCandidateNodes，不能用派发判据 EligibleNodes：
		// 后者要求「这台机器已经 applied 过该 digest」，于是**首次**部署的候选恒为空 ——
		// deploy 回 200 但 deployed: []，能力永远停在 NotDeployed（真实死结）。
		candidates, err := h.db.DeployCandidateNodes(ctx, namespaceID)
		if err != nil {
			return nil, err
		}
		for _, node := range candidates {
			if h.session(node.ID) == nil {
				continue // 契约只把**在线且未排空**的节点当作省略目标的默认集合
			}
			targets = append(targets, node.ID)
		}
	}
	if len(targets) == 0 {
		return []DeployOutcome{}, nil
	}
	rows, err := h.db.CreateDeployments(ctx, namespaceID, capability.ID, artifact.Digest, targets)
	if err != nil {
		return nil, err
	}
	out := make([]DeployOutcome, 0, len(rows))
	for _, row := range rows {
		outcome := DeployOutcome{Deployment: row, RequestID: deployRequestID(row.ID)}
		sess := h.session(row.NodeID)
		if sess == nil {
			out = append(out, outcome)
			continue
		}
		frame := &protocol.CapabilityDeployFrame{
			Type:      protocol.FrameCapabilityDeploy,
			RequestID: outcome.RequestID,
			DeployRefs: protocol.DeployRefs{
				Namespace: namespace.Slug,
				Name:      row.Capability,
				Version:   row.Version,
				Digest:    row.Digest,
			},
		}
		if err := sess.Send(ctx, frame); err != nil {
			h.detachSessionOnWriteFailure(sess, err)
			out = append(out, outcome)
			continue
		}
		outcome.Sent = true
		out = append(out, outcome)
	}
	return out, nil
}

// replayDeployments 在节点（重）连后重放未完成的部署：只发 state=pending 的行（applied
// 不发、failed 不自动重试、也不自己建意图）。applied 行由 applyHello 的持有集对账打回
// pending（#797），所以这里同时是「节点本地 GC 掉了中枢还要的产物」的补推路径。
func (h *Hub) replayDeployments(ctx context.Context, sess *Session) error {
	authorized, err := h.db.AuthorizedNamespaces(ctx, sess.nodeID)
	if err != nil {
		return err
	}
	namespaces, err := h.db.ListNamespaces(ctx)
	if err != nil {
		return err
	}
	for _, namespace := range namespaces {
		if !namespaceAllowed(authorized, namespace.Slug) {
			continue
		}
		rows, err := h.db.ListDeployments(ctx, namespace.ID, store.DeploymentFilter{NodeID: sess.nodeID})
		if err != nil {
			h.log.Warn("list deployments failed", "node_id", sess.nodeID, "namespace", namespace.Slug, "err", err)
			continue
		}
		for _, row := range rows {
			if row.State != store.DeploymentPending {
				continue
			}
			frame := &protocol.CapabilityDeployFrame{
				Type:      protocol.FrameCapabilityDeploy,
				RequestID: deployRequestID(row.ID),
				DeployRefs: protocol.DeployRefs{
					Namespace: namespace.Slug,
					Name:      row.Capability,
					Version:   row.Version,
					Digest:    row.Digest,
				},
			}
			if err := sess.Send(ctx, frame); err != nil {
				return err
			}
		}
	}
	return nil
}

// LogsResult 是一次历史日志请求的结果。
type LogsResult struct {
	Frame *protocol.LogsResponseFrame
	// Empty 表示「没有可定位的历史 attempt」（previous 且没有上一次执行）：
	// 这是真空结果，不是「离线/档案过期」的错误成功。
	Empty bool
	// Structured 表示这是一条真实的逐条记录响应（success + lines 非 null）：
	// sequence/stream/text/at 来自节点真实采集，中枢不重编号/不补时间。
	Structured bool
}

// RequestLogs 向执行过目标 attempt 的节点要一次日志回包。attempt>0 = 指定历史 attempt；
// attempt==0 = 当前 attempt；previous=true 取「上一次执行」（没有 → Empty=true）。
// 节点按 task_attempts 的历史 node 定位，不拿当前节点冒充另一次执行。
// tailLines/sinceSeconds/afterSequence 是**节点侧**查询参数：中枢只转发，不拼 raw、不重编号、不二次过滤。
func (h *Hub) RequestLogs(ctx context.Context, namespaceID, taskID string, attempt int, previous bool, tailLines, sinceSeconds, afterSequence int, timeout time.Duration) (*LogsResult, error) {
	task, err := h.db.GetTask(ctx, namespaceID, taskID)
	if err != nil {
		return nil, err
	}
	if previous {
		prev, perr := h.db.PreviousTaskAttempt(ctx, taskID)
		if errors.Is(perr, store.ErrNotFound) {
			return &LogsResult{
				Frame: &protocol.LogsResponseFrame{Type: protocol.FrameLogsResponse, TaskID: taskID},
				Empty: true,
			}, nil
		}
		if perr != nil {
			return nil, perr
		}
		attempt = prev.Attempt
	}
	if attempt <= 0 {
		attempt = task.Attempt
	}
	if attempt <= 0 {
		return nil, ErrNoAttempt
	}
	historical, err := h.db.GetTaskAttempt(ctx, taskID, attempt)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNoAttempt
		}
		return nil, err
	}
	sess := h.session(historical.NodeID)
	if sess == nil {
		return nil, ErrNodeOffline
	}
	requestID := newRequestID("lreq")
	waiter := &logRequest{
		taskID: taskID, attempt: attempt, nodeID: historical.NodeID,
		ch: make(chan logResponse, 1),
	}
	if !h.logs.TryAcquire(requestID, waiter) {
		return nil, ErrLogsBusy
	}
	defer h.logs.Release(requestID)
	if err := sess.Send(ctx, &protocol.LogsRequestFrame{
		Type: protocol.FrameLogsRequest, TaskID: taskID, RequestID: requestID, Attempt: attempt,
		TailLines: tailLines, SinceSeconds: sinceSeconds, AfterSequence: afterSequence,
	}); err != nil {
		h.detachSessionOnWriteFailure(sess, err)
		return nil, err
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, ErrLogsTimeout
	case res := <-waiter.ch:
		if res.err != nil {
			return nil, res.err
		}
		if res.frame == nil {
			return nil, ErrLogsCorrelation
		}
		return &LogsResult{
			Frame:      res.frame,
			Structured: res.frame.Error == "" && res.frame.Lines != nil,
		}, nil
	}
}

// deliverLogs 把一条 logs_response 交给对应 waiter。
//
// 有界交付（R1-C5）：命中 waiter 时**先把它从登记表移除**再非阻塞投递（cap 1），
// 所以同一请求最多被交付一次；重复/晚到的回包只能走「没有登记」分支，绝不能在
// 读循环上阻塞一个 send。配对失败（requestId/taskId/attempt）交付一个明确错误，
// 不把 A 的日志安到 B 头上。
func (h *Hub) deliverLogs(sess *Session, frame *protocol.LogsResponseFrame) {
	waiter, ok := h.logs.Take(frame.RequestID)
	if !ok {
		h.log.Warn("logs response without request", "request_id", frame.RequestID, "task_id", frame.TaskID)
		return
	}
	if waiter.nodeID != sess.nodeID || waiter.taskID != frame.TaskID {
		h.log.Warn("logs response correlation mismatch",
			"request_id", frame.RequestID, "want_task", waiter.taskID, "got_task", frame.TaskID)
		h.deliverLogsOnce(waiter, logResponse{err: ErrLogsCorrelation})
		return
	}
	if err := validateLogsResponse(frame, waiter.attempt); err != nil {
		h.log.Warn("logs response invalid", "request_id", frame.RequestID,
			"want_attempt", waiter.attempt, "got_attempt", frame.Attempt, "err", err)
		h.deliverLogsOnce(waiter, logResponse{err: ErrLogsCorrelation})
		return
	}
	h.deliverLogsOnce(waiter, logResponse{frame: frame})
}

// deliverLogsOnce 向已从登记表移除的 waiter 做一次非阻塞交付。
//
// ch 容量 1 且 waiter 只可能被移除一次：这里永不阻塞；即使极端情况下通道已满，
// 也只是丢弃一条已经无主的回包，不会卡住读循环。
func (h *Hub) deliverLogsOnce(waiter *logRequest, res logResponse) {
	select {
	case waiter.ch <- res:
	default:
	}
}

// wakeLogsForNode 在会话断开时唤醒该节点所有在飞的日志请求（真实错误，不是等超时）。
func (h *Hub) wakeLogsForNode(nodeID string, err error) {
	pending := h.logs.TakeWhere(func(_ string, waiter *logRequest) bool {
		return waiter.nodeID == nodeID
	})
	for _, waiter := range pending {
		h.deliverLogsOnce(waiter, logResponse{err: err})
	}
}

// validateLogsResponse 严格校验一条 logs_response 的真实性与关联（R1-C5）。
//
//   - 成功：Attempt 必须是**实际**请求的 attempt；lines 必须是非 null 数组；每条
//     sequence ≥1 且严格递增、stream ∈ stdout/stderr、at 是 RFC3339Nano。
//   - 错误：错误码 ∈ 封闭集合；不得携带成功 lines；不得用一个错误声称别的
//     attempt（Attempt 为空或等于请求的 attempt，不伪造 latest）。
func validateLogsResponse(frame *protocol.LogsResponseFrame, wantAttempt int) error {
	if frame == nil {
		return ErrLogsCorrelation
	}
	if frame.Error != "" {
		if frame.Lines != nil {
			return ErrLogsCorrelation
		}
		if frame.Attempt != 0 && frame.Attempt != wantAttempt {
			return ErrLogsCorrelation
		}
		switch frame.Error {
		case protocol.LogsErrNoLocalArchive, protocol.LogsErrUnreadable, protocol.LogsErrIllegalRequest:
			return nil
		default:
			return ErrLogsCorrelation
		}
	}
	if frame.Attempt != wantAttempt {
		return ErrLogsCorrelation
	}
	if frame.Lines == nil {
		return ErrLogsCorrelation
	}
	last := 0
	for _, line := range *frame.Lines {
		if line.Sequence < 1 || line.Sequence <= last {
			return ErrLogsCorrelation
		}
		if line.Stream != protocol.LogStreamStdout && line.Stream != protocol.LogStreamStderr {
			return ErrLogsCorrelation
		}
		if _, terr := time.Parse(time.RFC3339Nano, line.At); terr != nil {
			return ErrLogsCorrelation
		}
		last = line.Sequence
	}
	return nil
}

// detachSessionOnWriteFailure 在写失败时立刻下线该会话（读循环随后也会退出）。
// 两类「不是写失败」的错误必须放过（否则调用方就间接拥有拆会话的权力）：ErrSessionClosed
// （连接本来就关了）；ErrSendCanceled（写之前就取消，**一帧都没写出去**，连接完好）。
// 真实写失败（写超时、EPIPE、协议层关闭）仍然关会话。
func (h *Hub) detachSessionOnWriteFailure(sess *Session, err error) {
	if errors.Is(err, ErrSessionClosed) || errors.Is(err, ErrSendCanceled) {
		return
	}
	sess.close(websocket.StatusInternalError, "write failed")
}

// namespaceVarsFor 取派发帧要携带的 ns 默认值：**只含该能力 requires.values 点名的名字**。
//
// 任务行上钉住的是接受时的完整 ns 快照（D2）；帧里只给被引用的键，避免把整份
// ns 默认值广播给节点。
func (h *Hub) namespaceVarsFor(ctx context.Context, task *store.Task) map[string]string {
	out := map[string]string{}
	capability, err := h.db.GetCapabilityByIDIncludingDeleted(ctx, task.NamespaceID, task.CapabilityID)
	if err != nil {
		return out
	}
	for _, name := range capability.Spec.Requires.Values {
		if !strings.HasPrefix(name, "vars.") {
			continue
		}
		key := strings.TrimPrefix(name, "vars.")
		if value, ok := task.NamespaceVars[key]; ok {
			out[key] = value
		}
	}
	return out
}

// namespaceSlug 把 ns id 翻成 wire 上的 ns 名（失败时退化为 id，仅供诊断）。
func (h *Hub) namespaceSlug(ctx context.Context, namespaceID string) string {
	namespace, err := h.db.GetNamespace(ctx, namespaceID)
	if err != nil {
		return namespaceID
	}
	return namespace.Slug
}

func limitsToMap(limits protocol.Limits) map[string]any {
	out := map[string]any{}
	if limits.Total != 0 {
		out["total"] = limits.Total
	}
	if len(limits.PerCapability) > 0 {
		perCapability := make(map[string]any, len(limits.PerCapability))
		for name, value := range limits.PerCapability {
			perCapability[name] = value
		}
		out["perCapability"] = perCapability
	}
	return out
}

func nodeIDs(nodes []*store.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, node := range nodes {
		out = append(out, node.ID)
	}
	return out
}

// namespaceAllowed 判断授权列表（可含 "*"）是否覆盖某 ns 名。
func namespaceAllowed(authorized []string, slug string) bool {
	for _, ns := range authorized {
		if ns == store.NamespaceWildcard || ns == slug {
			return true
		}
	}
	return false
}

// deployRequestID 是部署请求的稳定 id：同一次重放保持同一个值（部署行 id 派生）。
func deployRequestID(deploymentID string) string { return "dep_" + deploymentID }

// newRequestID 生成 `<prefix>_<base64url(12B)>` 形式的关联 id。
func newRequestID(prefix string) string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return prefix + "_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(buf)
}

// timeUnix 把秒级时刻转成 UTC 的 time.Time（wire 上的时间字段一律 UTC，不带本地时区）。
func timeUnix(sec int64) time.Time { return time.Unix(sec, 0).UTC() }
