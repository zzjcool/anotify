package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/internal/backoff"
	"github.com/zzjcool/anotify/internal/protocol"
)

// ErrAuthRejected 是节点身份被中枢拒绝（握手 401/403）：**终态**，不重连。
var ErrAuthRejected = errors.New("hub: 节点身份被拒绝")

// ErrOffline 表示当前没有可用连接（帧没发出去；调用方保留事实等重连）。
var ErrOffline = errors.New("hub: 与中枢的连接不可用")

// ErrCheckTimeout 是一次性预检（Check）在调用方给的期限内没收到 welcome：**终态**，不重试。
//
// 预检不新增超时 flag：`anode serve --check` 用固定的 10s ctx deadline，到期即此错误。
var ErrCheckTimeout = errors.New("hub: 预检未在期限内收到 welcome")

// nodeDownlinkReadLimit 是下行帧读上限（4 × 协议软上限，与投递上限无关；调小会让合法帧读越界，#919）。
const nodeDownlinkReadLimit = 4 * protocol.FrameSoftLimit

// writeTimeout 是单帧写超时（慢网络不阻塞其它发送方无限期）。
const writeTimeout = 10 * time.Second

// 保活参数（keepalive）：**空闲连接必须自己发帧**。
//
// 中间层（cloudflared / nginx / 负载均衡）对**无数据**的 WebSocket 有 idle
// timeout（实测经 cloudflared ~126s），到点直接关连接：现场表现为「每两分钟断
// 一次、1 秒后又连上」，派发偶尔撞上 `no_online_node`。ping 既保活（30s 远小于
// 任何常见 idle timeout），也是最便宜的半开连接探测：回不了 pong 就断开重连。
const (
	pingInterval = 30 * time.Second
	pingTimeout  = 10 * time.Second
)

// 硬心跳（frame heartbeat）：**读循环卡在隧道里时唯一的自救手段**。keepalive 的 ping 只在
// 控制帧还能收发时有效；隧道把**下行业务帧**丢掉而连接不报错时（#661）Read 会永久阻塞。
// 判据 = 「等回执的上行帧，它**配对的那条**回执 N 内没来」，N = 2×LeaseRenewInterval（40s）。
// 业务拒绝是显式否定（accepted=false，见 protocol.LeaseReject*），不是链路故障（#791）。
const (
	defaultHeartbeatTimeout  = 2 * protocol.LeaseRenewInterval
	defaultHeartbeatInterval = defaultHeartbeatTimeout / 4
)

// Handler 是节点对配置/部署帧的处理入口（由 internal/node 实现）。
//
// N2B 的执行/运维/emit 帧通过下面的可选接口接线：只实现 Handler 的节点（N2A
// 的配置/部署闭包）仍然可用，未接线的下行帧忽略而不是伪造。
type Handler interface {
	// Hello 返回本次连接的第一帧（每次重连都重新取当前事实）。
	Hello() protocol.HelloFrame
	// ApplyWelcome 合并并（必要时）落盘；nil 帧 = 幂等无需回报。
	ApplyWelcome(welcome protocol.WelcomeFrame) (*protocol.ConfigAppliedFrame, error)
	// AppliedState 返回当前生效的 (revision, hash)，config.get 用。
	AppliedState() (revision, hash string)
	// HandleDeploy 处理一条显式部署；返回 nil = 不回执（不应发生）。
	HandleDeploy(ctx context.Context, frame *protocol.CapabilityDeployFrame) *protocol.CapabilityDeployedFrame
}

// ExecHandler 是执行子协议入口（runner 实现）。
type ExecHandler interface {
	HandleDispatch(frame *protocol.TaskDispatchFrame)
	HandleLeaseGrant(frame *protocol.LeaseGrantFrame)
	HandleLeaseAck(frame *protocol.LeaseAckFrame)
	HandleResultAck(frame *protocol.ResultAckFrame)
	HandleCancel(frame *protocol.TaskCancelFrame)
}

// OpsHandler 是保留运维帧入口（ops 实现）。Upgrade 自己负责 ack：替换成功后先 ack 实际
// 版本再触发重启，顺序不能反（ack 丢了中枢永远不知道升没升上去）。
type OpsHandler interface {
	HandleUpgrade(ctx context.Context, frame *protocol.UpgradeFrame, send func(any) error)
	HandleLogsRequest(ctx context.Context, frame *protocol.LogsRequestFrame) *protocol.LogsResponseFrame
}

// EmitAckHandler 是 task.emit.ack 的配对入口（emit 网关实现）。
type EmitAckHandler interface {
	HandleEmitAck(frame *protocol.TaskEmitAckFrame)
}

type CLICredentialHandler interface {
	HandleCLICredential(frame *protocol.CLICredentialFrame) *protocol.CLICredentialAckFrame
}

type AuthRejectedHandler interface {
	HandleAuthRejected()
}

// SessionHandler 在每次连接建立（hello 已发）后收到通知：重发未确认的事实。
type SessionHandler interface {
	SessionUp()
}

// DialFunc 是 websocket.Dial 的可注入形状（测试用假中枢/假失败）。
type DialFunc func(ctx context.Context, url string, opts *websocket.DialOptions) (*websocket.Conn, *http.Response, error)

// SleepFunc 是退避等待的可注入形状（测试不真等）。
type SleepFunc func(ctx context.Context, d time.Duration) error

// Client 是节点到中枢的 WS 通道（配置 + 执行 + 运维 + emit 共用一条连接）。
type Client struct {
	ServerURL string
	Token     string
	Handler   Handler

	Dial      DialFunc
	Sleep     SleepFunc
	Backoff   backoff.Backoff
	ReadLimit int64
	Clock     clock.Clock
	Logf      func(format string, args ...any)

	// HeartbeatTimeout 是「等回执的帧最多等多久」（0 = 2×LeaseRenewInterval）。
	HeartbeatTimeout time.Duration
	// HeartbeatInterval 是判定周期（0 = HeartbeatTimeout/4）。
	HeartbeatInterval time.Duration

	writeMu    sync.Mutex
	conn       *websocket.Conn
	generation atomic.Uint64 // changes invalidate sends queued for an earlier connection

	// lastFrame / await* 是硬心跳的时刻（unixnano；0 = 本会话没有；每个等回执的上行帧一个槽）。
	lastFrame   atomic.Int64
	awaitRenew  atomic.Int64
	awaitResult atomic.Int64
}

// New 校验 server 形状并装配客户端。
func New(serverURL, token string, handler Handler) (*Client, error) {
	if handler == nil {
		return nil, errors.New("hub: 缺少 Handler")
	}
	if _, err := StreamURL(serverURL); err != nil {
		return nil, err
	}
	return &Client{ServerURL: serverURL, Token: token, Handler: handler,
		Backoff: backoff.Backoff{Opts: ReconnectBackoff()}}, nil
}

// Check 做一次性身份预检：连接 → hello → 等到 welcome → 返回（`anode serve --check` 的实现，
// v4.1 契约 §4）。只确认「中枢可达 + 身份被接受」，不应用配置、不写盘、不上报 applied。
// **不重连、不重试、不 sleep、不 backoff**：调用方给的 ctx deadline（CLI 固定 10s）就是上限。
// 诊断约定（CLI 据此分 kind）：401/403 或 welcome 前的 close 1008 → ErrAuthRejected；ctx 到期
// → ErrCheckTimeout；其它原样返回（归入 timeout 诊断，detail 带真实原因）。
func Check(ctx context.Context, serverURL, token string, hello protocol.HelloFrame) error {
	streamURL, err := StreamURL(serverURL)
	if err != nil {
		return err
	}
	data, err := protocol.Encode(hello)
	if err != nil {
		return err
	}
	opts := &websocket.DialOptions{HTTPHeader: http.Header{}}
	if token != "" {
		opts.HTTPHeader.Set(protocol.EmitAuthHeader, protocol.EmitAuthScheme+" "+token)
	}
	conn, resp, err := websocket.Dial(ctx, streamURL, opts)
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return fmt.Errorf("%w: HTTP %d", ErrAuthRejected, resp.StatusCode)
		}
		return checkContextErr(ctx, fmt.Errorf("hub: 预检连接 %s: %w", streamURL, err))
	}
	// 一次性预检：不做优雅关闭（Close 会等对端回 close 帧，最多 5s；预检拿到答案就退出）。
	defer conn.CloseNow()
	conn.SetReadLimit(nodeDownlinkReadLimit)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		return checkContextErr(ctx, fmt.Errorf("hub: 预检写 hello: %w", err))
	}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			// welcome 之前收到 close 1008 = 中枢拒绝这次握手（令牌/名字不被接受）。
			// ctx 已结束时不把 close 语义当结论：到期/取消优先。
			if ctx.Err() == nil {
				if status := websocket.CloseStatus(err); status == websocket.StatusPolicyViolation {
					return fmt.Errorf("%w: 中枢在 welcome 之前以 close %d 断开", ErrAuthRejected, status)
				}
			}
			return checkContextErr(ctx, fmt.Errorf("hub: 预检读帧: %w", err))
		}
		frame, err := protocol.Decode(data)
		if err != nil {
			return fmt.Errorf("hub: 预检收到坏帧: %w", err)
		}
		if _, ok := frame.(*protocol.WelcomeFrame); ok {
			return nil
		}
		// welcome 之前的其它帧与身份无关（未知帧/保留帧）：丢弃继续等。
	}
}

// checkContextErr 把「到期/取消」翻译成预检诊断；其它失败原样返回。
func checkContextErr(ctx context.Context, err error) error {
	switch ctxErr := ctx.Err(); {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		return fmt.Errorf("%w: %v", ErrCheckTimeout, ctxErr)
	case ctxErr != nil:
		return ctxErr
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %v", ErrCheckTimeout, err)
	default:
		return err
	}
}

// Run 连接中枢并保持配置同步，直到 ctx 结束或**身份被拒**。
//
// 断线/连接失败按有界指数退避重连（backoff.Reconnect：1s 起、×2、封顶 30s、无抖动）。终态只有身份类：401/403 与
// welcome 之前的 close 1008（token 未知/name 不符/节点已删）；其余 close code（1013/1011/
// 1006）是中枢暂时不行，退避重连即可（#590）。每次连接（含重连）都重发 hello 全量对齐。
func (c *Client) Run(ctx context.Context) error {
	if c.Handler == nil {
		return errors.New("hub: 缺少 Handler")
	}
	if _, err := StreamURL(c.ServerURL); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := c.runSession(ctx)
		if err == nil {
			err = errors.New("hub: 连接结束")
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrAuthRejected) {
			if h, ok := c.Handler.(AuthRejectedHandler); ok {
				h.HandleAuthRejected()
			}
			return err
		}
		delay := c.Backoff.Next()
		c.logf("hub: %v；%s 后重连", err, delay)
		if sleepErr := c.sleep(ctx, delay); sleepErr != nil {
			return sleepErr
		}
	}
}

// Send 把一帧写到当前连接（并发安全）。
//
// 离线返回 ErrOffline（调用方保留事实等重连重发）；不阻塞、不排队、不重放。
func (c *Client) Send(frame any) error {
	data, err := protocol.Encode(frame)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn == nil {
		return ErrOffline
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, data); err != nil {
		return fmt.Errorf("hub: 写帧: %w", err)
	}
	c.noteAwaitAck(frame)
	return nil
}

// SendGuarded is the task.result write fence. guard only inspects state: it runs
// under writeMu, after the connection check, immediately before Write; false/nil
// means locally rejected (no bytes), not a network failure. Cancellation fences
// admission but cannot retract an admitted write (that write keeps the original
// deadline/network cap). No runner/attempt lock is held during the network write.
func (c *Client) SendGuarded(ctx context.Context, frame any, guard func() bool) (bool, error) {
	generation := c.generation.Load()
	data, err := protocol.Encode(frame)
	if err != nil {
		return false, err
	}
	// Capture the original deadline and network cap before queuing. Later lease
	// renewal cannot extend this snapshot, and queue time consumes the same cap.
	admissionCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if generation != c.generation.Load() {
		return false, nil
	}
	if c.conn == nil {
		return false, ErrOffline
	}
	if admissionCtx.Err() != nil || guard == nil || !guard() {
		return false, nil
	}
	if admissionCtx.Err() != nil { // Caller cancellation during guard still precedes admission.
		return false, nil
	}
	// The guard/caller check is the admission fence: a trusted result ACK may cancel the
	// attempt while Write returns, which must not close the shared stream. WithoutCancel
	// strips deadlines too, so restore the captured minimum; connection Close still
	// interrupts IO and the server finally validates bytes.
	deadline, _ := admissionCtx.Deadline() // WithTimeout always supplies one.
	writeCtx, stopWrite := context.WithDeadline(context.WithoutCancel(admissionCtx), deadline)
	defer stopWrite()
	if err := c.conn.Write(writeCtx, websocket.MessageText, data); err != nil {
		return false, fmt.Errorf("hub: 写 guarded 帧: %w", err)
	}
	c.noteAwaitAck(frame)
	return true, nil
}

// runSession 是一次「连上 → 收发 → 断开」的生命周期。
func (c *Client) runSession(ctx context.Context) error {
	streamURL, err := StreamURL(c.ServerURL)
	if err != nil {
		return err
	}
	conn, resp, err := c.dial(ctx, streamURL)
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return fmt.Errorf("%w: HTTP %d", ErrAuthRejected, resp.StatusCode)
		}
		return fmt.Errorf("hub: 连接 %s: %w", streamURL, err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "anode session end")
	limit := c.ReadLimit
	if limit <= 0 {
		limit = nodeDownlinkReadLimit
	}
	conn.SetReadLimit(limit)
	c.setConn(conn)
	defer c.clearConn(conn)
	c.resetHeartbeat()

	// 保活 + 硬心跳：都与本会话同生共死（连接一断，两个循环也随之结束）。
	pingCtx, stopPing := context.WithCancel(ctx)
	defer stopPing()
	go c.keepalive(pingCtx, conn)      // goroutine-owner: runSession(pingCtx 取消)
	go c.watchHeartbeat(pingCtx, conn) // goroutine-owner: runSession(pingCtx 取消)

	if err := c.Send(c.Handler.Hello()); err != nil {
		return err
	}
	if h, ok := c.Handler.(SessionHandler); ok {
		h.SessionUp()
	}
	// welcomed 之前收到 close 1008 = 中枢拒绝这次握手：身份拒绝是终态（重连只会制造
	// 登录风暴，与 401/403 同一取向）。welcome 之后（含被新连接顶掉的会话）保持
	// 可重连：那已经不是「身份不被接受」。
	welcomed := false
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if !welcomed && ctx.Err() == nil {
				if status := websocket.CloseStatus(err); status == websocket.StatusPolicyViolation {
					return fmt.Errorf("%w: welcome 之前被 close %d 断开", ErrAuthRejected, status)
				}
			}
			return fmt.Errorf("hub: 读取帧: %w", err)
		}
		frame, err := protocol.Decode(data)
		if err != nil {
			// 一条坏帧不掀整条连接（与协议包「unknown type 不断连」同一取向）。
			c.logf("hub: 忽略坏帧: %v", err)
			continue
		}
		if _, ok := frame.(*protocol.WelcomeFrame); ok {
			welcomed = true
		}
		if !welcomed {
			if _, ok := frame.(*protocol.CLICredentialFrame); ok {
				c.logf("hub: welcome 之前的 cli.credential 帧已忽略")
				continue
			}
		}
		c.noteInbound(frame)
		c.dispatch(ctx, conn, frame)
	}
}

// keepalive 定期发 ping（见 pingInterval）；发不出去/收不到 pong 就关连接，读循环随即退出，
// 交给外层退避重连——重连策略只有一处（runSession 的调用方）。
func (c *Client) keepalive(ctx context.Context, conn *websocket.Conn) {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, pingTimeout)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				c.logf("hub: ping 失败（连接已死，重连）: %v", err)
				_ = conn.Close(websocket.StatusPolicyViolation, "ping timeout")
				return
			}
		}
	}
}

// noteInbound 记录「收到一帧」，并只清掉这条帧对应的等待槽（按帧类型配对）。
func (c *Client) noteInbound(frame any) {
	c.lastFrame.Store(c.now().UnixNano())
	if slot := c.replySlot(frame); slot != nil {
		slot.Store(0)
	}
}

func (c *Client) now() time.Time { return clock.OrReal(c.Clock).Now() }

// noteAwaitAck 登记等待起点（不覆盖已有值：判据是「最早那个没回执的请求等了多久」）。
func (c *Client) noteAwaitAck(frame any) {
	if slot := c.awaitSlot(frame); slot != nil {
		slot.CompareAndSwap(0, c.now().UnixNano())
	}
}

// awaitSlot / replySlot 只按帧类型配对（#791）；task.emit 有独立的 30s 有界等待，具体 task/attempt 绑定由 runner 判定。
func (c *Client) awaitSlot(frame any) *atomic.Int64 {
	switch frame.(type) {
	case *protocol.LeaseRenewFrame:
		return &c.awaitRenew
	case *protocol.TaskResultFrame:
		return &c.awaitResult
	}
	return nil
}

func (c *Client) replySlot(frame any) *atomic.Int64 {
	switch frame.(type) {
	case *protocol.LeaseAckFrame:
		return &c.awaitRenew
	case *protocol.ResultAckFrame:
		return &c.awaitResult
	}
	return nil
}

// resetHeartbeat 复位所有时刻：上一代的「等回执」不能跨会话生效。
func (c *Client) resetHeartbeat() {
	c.lastFrame.Store(0)
	for _, slot := range []*atomic.Int64{&c.awaitRenew, &c.awaitResult} {
		slot.Store(0)
	}
}

func (c *Client) oldestWait() int64 {
	var oldest int64
	for _, slot := range []*atomic.Int64{&c.awaitRenew, &c.awaitResult} {
		if at := slot.Load(); at != 0 && (oldest == 0 || at < oldest) {
			oldest = at
		}
	}
	return oldest
}

// watchHeartbeat 是读循环的硬超时：等回执超时即断开重连。只在「有等待回执的上行帧」
// 时计时——空闲连接本来就没有下行帧，拿它判死会把每条空闲连接每 40s 掐一次。
func (c *Client) watchHeartbeat(ctx context.Context, conn *websocket.Conn) {
	timeout := c.HeartbeatTimeout
	if timeout <= 0 {
		timeout = defaultHeartbeatTimeout
	}
	interval := c.HeartbeatInterval
	if interval <= 0 {
		interval = timeout / 4
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			waiting := c.oldestWait()
			if waiting == 0 {
				continue
			}
			waited := c.now().Sub(time.Unix(0, waiting))
			if waited < timeout {
				continue
			}
			last := c.lastFrame.Load()
			lastText := "本会话还没收到任何帧"
			if last > 0 {
				lastText = fmt.Sprintf("最后收到帧于 %s 前",
					c.now().Sub(time.Unix(0, last)).Truncate(time.Millisecond))
			}
			c.logf("hub: 超过 %s 没收到配对回执（等回执已 %s，%s），主动断开重连",
				timeout, waited.Truncate(time.Millisecond), lastText)
			// CloseNow 而不是 Close：Close 要等对端的 close 帧（握手期 5s 级），
			// 而这里的判据就是「对端不说话」——等它只会把重连推迟到判据失效之后。
			_ = conn.CloseNow()
			return
		}
	}
}

// dispatch 分派一条下行帧：慢操作（部署 GET、日志读盘、升级下载、取消收尾）放 goroutine，
// 一个慢 HTTP 不能卡住同一条连接上的 lease.ack / result.ack / emit.ack 读取。
func (c *Client) dispatch(ctx context.Context, conn *websocket.Conn, frame any) {
	switch f := frame.(type) {
	case *protocol.WelcomeFrame:
		// 收到 welcome = 握手真正完成，退避从此刻重置。
		c.Backoff.Reset()
		applied, err := c.Handler.ApplyWelcome(*f)
		if err != nil {
			// 落盘失败不回报 config.applied（写成功前不切生效值）；连接保留，
			// 下一次 config.changed / hello 会再对齐。
			c.logf("hub: 应用 welcome 失败: %v", err)
			return
		}
		if applied != nil {
			c.sendAsync(applied)
		}
	case *protocol.ConfigChangedFrame:
		rev, hash := c.Handler.AppliedState()
		c.sendAsync(protocol.ConfigGetFrame{
			Type:            protocol.FrameConfigGet,
			AppliedRevision: rev,
			AppliedHash:     hash,
		})
	case *protocol.CapabilityDeployFrame:
		if h, ok := c.Handler.(interface {
			HandleDeploy(context.Context, *protocol.CapabilityDeployFrame) *protocol.CapabilityDeployedFrame
		}); ok {
			go func() { // goroutine-owner: dispatch(conn 关闭后 Send 失败即退出)
				ack := h.HandleDeploy(ctx, f)
				if ack == nil {
					return
				}
				if err := c.Send(ack); err != nil {
					c.logf("hub: 发送 capability.deployed 失败: %v", err)
				}
			}()
		}
	case *protocol.TaskDispatchFrame:
		if h, ok := c.Handler.(ExecHandler); ok {
			h.HandleDispatch(f)
		}
	case *protocol.LeaseGrantFrame:
		if h, ok := c.Handler.(ExecHandler); ok {
			h.HandleLeaseGrant(f)
		}
	case *protocol.LeaseAckFrame:
		if h, ok := c.Handler.(ExecHandler); ok {
			h.HandleLeaseAck(f)
		}
	case *protocol.ResultAckFrame:
		if h, ok := c.Handler.(ExecHandler); ok {
			h.HandleResultAck(f)
		}
	case *protocol.TaskCancelFrame:
		if h, ok := c.Handler.(ExecHandler); ok {
			h.HandleCancel(f)
		}
	case *protocol.TaskEmitAckFrame:
		if h, ok := c.Handler.(EmitAckHandler); ok {
			h.HandleEmitAck(f)
		}
	case *protocol.CLICredentialFrame:
		if h, ok := c.Handler.(CLICredentialHandler); ok {
			ack := h.HandleCLICredential(f)
			if ack == nil {
				return
			}
			if err := c.Send(ack); err != nil {
				c.logf("hub: 发送 cli.credential.ack 失败: %v", err)
			}
		} else {
			c.logf("hub: 未接线 cli.credential 帧（忽略）")
		}
	case *protocol.UpgradeFrame:
		if h, ok := c.Handler.(OpsHandler); ok {
			go h.HandleUpgrade(ctx, f, c.Send) // goroutine-owner: dispatch(conn 关闭后 Send 失败即退出)
		} else {
			c.logf("hub: 未接线 upgrade 帧（忽略）")
		}
	case *protocol.LogsRequestFrame:
		if h, ok := c.Handler.(OpsHandler); ok {
			go func() { // goroutine-owner: dispatch(conn 关闭后 Send 失败即退出)
				resp := h.HandleLogsRequest(ctx, f)
				if resp == nil {
					return
				}
				if err := c.Send(resp); err != nil {
					c.logf("hub: 发送 logs_response 失败: %v", err)
				}
			}()
		}
	case *protocol.UnknownFrame:
		c.logf("hub: 忽略未知帧 %q", f.Type)
	default:
		// 其它下行帧（config.applied 等）不由节点接收。
	}
}

// sendAsync 在独立 goroutine 里发一帧（读循环不因写超时停摆）。
func (c *Client) sendAsync(frame any) {
	go func() { // goroutine-owner: sendAsync(conn 关闭后 Send 失败即退出)
		if err := c.Send(frame); err != nil {
			c.logf("hub: 发送 %T 失败: %v", frame, err)
		}
	}()
}

func (c *Client) setConn(conn *websocket.Conn) {
	c.writeMu.Lock()
	c.conn = conn
	c.generation.Add(1)
	c.writeMu.Unlock()
}

func (c *Client) clearConn(conn *websocket.Conn) {
	c.writeMu.Lock()
	if c.conn == conn {
		c.conn = nil
		c.generation.Add(1)
	}
	c.writeMu.Unlock()
}

func (c *Client) dial(ctx context.Context, streamURL string) (*websocket.Conn, *http.Response, error) {
	dial := c.Dial
	if dial == nil {
		dial = websocket.Dial
	}
	opts := &websocket.DialOptions{HTTPHeader: http.Header{}}
	if c.Token != "" {
		opts.HTTPHeader.Set(protocol.EmitAuthHeader, protocol.EmitAuthScheme+" "+c.Token)
	}
	return dial(ctx, streamURL, opts)
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	return backoff.SleepCtx(ctx, d)
}

func (c *Client) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}
