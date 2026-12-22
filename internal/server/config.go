// Package server 装配 HTTP 服务：路由、中间件、静态资源（CDN 缓存分级）。
package server

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
	"github.com/zzjcool/anotify/internal/route"
	"github.com/zzjcool/anotify/internal/store"
)

const (
	defaultEventRetentionDays = 30
	defaultPendingMaxAgeSec   = 120
	defaultAgentBinPath       = "/app/anode"
	maxEventRetentionDays     = 36500
	maxPendingMaxAgeSec       = 7 * 86400
	defaultMaxHops            = route.DefaultMaxHops
	defaultTraceTaskBudget    = route.DefaultTraceTaskBudget
	registrationFirstUserOnly = "first-user-only"
	registrationOpen          = "open"
	registrationInvite        = "invite"
	registrationClosed        = "closed"
	defaultRegistration       = registrationFirstUserOnly
)

// Config 服务配置（全部可用环境变量覆盖）。
type Config struct {
	Addr                    string
	LocalSocket             string
	localSocketDefault      bool
	DBPath                  string
	CDNPrefix               string
	StaticDir               string
	RPDisplay               string
	RPID                    string
	RPOrigin                string
	TrustProxy              bool
	LogLevel                string
	LogFormat               string
	Pprof                   bool
	PprofAddr               string
	MetricsToken            string
	pprofInvalid            string
	pollAllowPrivateInvalid string
	BootID                  string
	HookRatePerMin          int
	HookRatePerIPPerMin     int
	SessionCacheTTL         time.Duration
	APIKeyCacheTTL          time.Duration
	AgentBin                string
	EventRetentionDays      int
	EventRetentionDaysSet   bool
	PendingMaxAgeSec        int
	MaxHops                 int
	TraceTaskBudget         int
	StatsIntervalSec        int
	ArtifactSpoolDir        string
	ArtifactGCIntervalSec   int
	CapabilityGCIntervalSec int
	LeaseTTL                time.Duration
	Registration            string
	// PollAllowPrivate 是 poll 源「能否访问回环目标」的部署级开关（#620），默认 false。
	PollAllowPrivate bool
	UpgradeStuckSec  int
}

const (
	defaultUpgradeStuckSec = 60
	upgradeStuckMaxSec     = 3600
)

// UpgradeStuckAfter 把配置换成 hub 要的宽限期（未填 / 非法哨兵 → 默认）。
func (c Config) UpgradeStuckAfter() time.Duration {
	sec := c.UpgradeStuckSec
	if sec <= 0 {
		sec = defaultUpgradeStuckSec
	}
	return time.Duration(sec) * time.Second
}

// upgradeStuckFromEnv 读 ANOTIFY_UPGRADE_STUCK_SEC（#863）：1..3600 的整数秒；写错 / 0 /
// 负数 / 超上限 → -1 哨兵，由 Validate 拦在启动那一刻（口径同 leaseTTLFromEnv）。
// 静默按默认跑会让「替换完没重启」的结论来得莫名其妙；这是谎报的唯一出口，不提供关闭。
func upgradeStuckFromEnv(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > upgradeStuckMaxSec {
		return -1
	}
	return n
}

// hookRateLimits 把两个字段归宿成最终额度（perToken, perIP）。
//
// 为什么要单开一个 helper：Config 不只由 FromEnv 构造（测试、内嵌部署会直接写结构体），
// 字段零值必须等同“用默认”，否则漏填就把防线关掉了。
// 保留负数原样返回：那是“关闭该维度”的信号，不能在解析层被吃掉。
func (c Config) hookRateLimits() (perToken, perIP int) {
	return hookRateOrDefault(c.HookRatePerMin, defaultHookRatePerMin),
		hookRateOrDefault(c.HookRatePerIPPerMin, defaultHookRatePerIPPerMin)
}

// hookRateOrDefault：0/未填 → 默认值；负数原样透传（= 关闭信号的载体）。
func hookRateOrDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// hookRateFromEnv 读取一个 hook 限流额度环境变量。
//
// 语义（契约 §2.2）：
//   - 未设置 / 空 / "0" / 非法值 → def（宁愿用默认，也不能因为写错一个 env 把防线关掉）；
//   - 负数（如 "-1"）或 "off"/"false"/"disable" → 负数（关闭该维度，由 newRateLimiters 打 WARN）；
//   - 正数 → 原值。
func hookRateFromEnv(key string, def int) int {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "", "0":
		return def
	case "off", "false", "disable", "disabled", "none":
		return -1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n == 0 {
		// 非法值不关闭限流：宁可少一个可配项，也不能让手滑变成降级。
		return def
	}
	return n
}

// retentionDaysFromEnv 读取 ANOTIFY_EVENT_RETENTION_DAYS（events 保留天数，#229）。
//
// 语义（契约 §1.3.1）：
//   - 未设置 / 空    → def（30 天）
//   - "0"            → 0 = **永久保留**（不清理）
//   - 负数           → 0（同样归一到永久保留）
//   - 非数字（手滑） → def（30 天）
//
// 负数与非法值都不在这里报错、也不在这里打日志：解析层只负责给出一个**确定的数**，
// 「负数被解释成永久保留」这类需要留痕的判断交给接线层（mux.go）打 WARN。
// 理由：FromEnv 在每次进程启动（以及测试）里都会被调用，把留痕塞进解析层会让同一条
// 告警出现在它不该出现的地方，而真正的运维可见性靠启动日志那一次就够。
//
// 非法值刻意回落默认而不是 0：0 是「永久保留」这种不可逆方向的显式选择，
// 一个拼写错误绝不能把保留期变成永久。
func retentionDaysFromEnv(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def // 手滑不改变默认策略
	}
	if n <= 0 {
		return 0 // "0" 是显式选择永久保留；负数一并归一
	}
	if n > maxEventRetentionDays {
		return maxEventRetentionDays // 溢出保护：钳到上限，理由见 maxEventRetentionDays 的注释
	}
	return n
}

// envBoolEnabled 严格解析布尔开关，返回「开不开」与「非法输入」（原值，非空 = 非法，交给 Validate 启动即拒）。
//
// 只认 1/true/on/yes：拼错必须落在关而不是开 ——「不在黑名单里就算开」正是 #620 的原始缺陷
// （`ANOTIFY_POLL_ALLOW_PRIVATE=ture` 反而打开了回环逃生口）。#624 把同一条严格性带进 ANOTIFY_PPROF。
func envBoolEnabled(key string) (on bool, invalid string) {
	raw := os.Getenv(key)
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false", "no", "off":
		return false, ""
	case "1", "true", "yes", "on":
		return true, ""
	}
	return false, raw
}

// retentionDaysSetFromEnv 报告保留期 env 是否被**显式设置**（非空）。
//
// 判据必须与 retentionDaysFromEnv 的入口判断逐字一致（都是 `TrimSpace != ""`）：
// 两个函数一旦漂移，就会出现「解析层认为没配（回落 30）而接线层认为配了（去播种 30）」
// 或者反过来的组合，而两种都表现为静默的错值。
//
// 空串等价于「未设置」：os.Getenv 对「未设」与「设为空」都返回 ""，用数值猜
// （== 默认值）则会把「显式写 30」误判成「没配」。
func retentionDaysSetFromEnv(key string) bool {
	return strings.TrimSpace(os.Getenv(key)) != ""
}

// pendingMaxAgeFromEnv 读取 ANOTIFY_PENDING_MAX_AGE_SEC（派发背压阈值，#228）。
//
// 语义（契约 §1.3.1）：未设置 / 空 → def（120）；"0" → 0（**不启用**）；
// 负数 → 0（不启用）；非数字 → def（120）。
//
// 0 与负数都归一到「不启用」而不是「阈值为 0 秒 = 永远超阈」：后者会把全站新事件
// 挡在门外，是本旋钮最危险的失效方向。运维写 -1 的意图几乎必然是「关掉它」。
func pendingMaxAgeFromEnv(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def // 手滑不改变默认保护
	}
	if n <= 0 {
		return 0
	}
	if n > maxPendingMaxAgeSec {
		return maxPendingMaxAgeSec // 溢出保护：钳到上限，理由见 maxEventRetentionDays 的注释
	}
	return n
}

// StatsInterval 把配置换成 lease 层要的周期。
//
// 三种取值对应三种语义，别合并：
//
//	0（未设置） → 0   = lease 用默认值 6h
//	> 0         → 秒数
//	-1          → **禁用**（ANOTIFY_STATS_INTERVAL_SEC 为 0 或负数时的显式选择）
func (c Config) StatsInterval() time.Duration {
	switch {
	case c.StatsIntervalSec > 0:
		return time.Duration(c.StatsIntervalSec) * time.Second
	case c.StatsIntervalSec == 0:
		return 0 // 用默认
	default:
		return -1 // 禁用
	}
}

// statsIntervalFromEnv 读取 ANOTIFY_STATS_INTERVAL_SEC（#265）。
//
// 未设置/非数字 → 0（用默认）；0 或负数 → -1（禁用）；正数 → 原值（上限 7 天）。
func statsIntervalFromEnv(key string) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0 // 手滑不改变默认策略
	}
	if n <= 0 {
		return -1 // 显式禁用
	}
	const maxSec = 7 * 24 * 3600
	if n > maxSec {
		return maxSec // 溢出/误配保护：再长就等于"不维护"了
	}
	return n
}

// ArtifactSpoolPath 归一化产物托管根（空 → DBPath 同目录的 artifacts/）。
//
// 归一化只在这里做一次：config 的零值必须等同「用默认」（测试与内嵌部署会直接
// 构造 Config），handler 与 mux 都调这个方法，不各自猜。
func (c Config) ArtifactSpoolPath() string {
	if strings.TrimSpace(c.ArtifactSpoolDir) != "" {
		return strings.TrimSpace(c.ArtifactSpoolDir)
	}
	dir := filepath.Dir(strings.TrimSpace(c.DBPath))
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "artifacts")
}

func defaultLocalSocketPath(dbPath string) string {
	dir := filepath.Dir(strings.TrimSpace(dbPath))
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, "anotify.sock")
}

func localSocketFromEnv(dbPath string) (string, bool) {
	raw, ok := os.LookupEnv("ANOTIFY_LOCAL_SOCKET")
	if !ok {
		return defaultLocalSocketPath(dbPath), true
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "-" {
		return "-", false
	}
	return trimmed, false
}

func (c Config) LocalSocketPath() string {
	raw := strings.TrimSpace(c.LocalSocket)
	if raw == "-" {
		return ""
	}
	if raw == "" || c.localSocketDefault {
		return defaultLocalSocketPath(c.DBPath)
	}
	return raw
}

// ArtifactGCInterval 把配置换算成 GC 周期：<=0 = 禁用（不启 goroutine）。
//
// 与 StatsInterval 的区别：这里 0 与「未设置」都是禁用，因为默认值已经由
// artifactGCIntervalFromEnv 填成 300 —— 直接构造 Config 的调用方（测试）拿到的是
// 明确的「不启动」，不会凭空多一条后台循环。
func (c Config) ArtifactGCInterval() time.Duration {
	if c.ArtifactGCIntervalSec <= 0 {
		return 0
	}
	return time.Duration(c.ArtifactGCIntervalSec) * time.Second
}

// CapabilityGCInterval 把配置换算成 tombstone 回收周期：<=0 = 禁用（不启 goroutine）。
//
// 与 ArtifactGCInterval 逐字同构：0 与「未设置」都是禁用，因为默认值已经由
// capabilityGCIntervalFromEnv 填成 3600 —— 直接构造 Config 的调用方（测试、内嵌部署）
// 拿到的是明确的「不启动」，不会凭空多一条后台循环。
func (c Config) CapabilityGCInterval() time.Duration {
	if c.CapabilityGCIntervalSec <= 0 {
		return 0
	}
	return time.Duration(c.CapabilityGCIntervalSec) * time.Second
}

// capabilityGCIntervalFromEnv 读 ANOTIFY_CAPABILITY_GC_INTERVAL_SEC（issue 003）。
//
// 未设置/非法 → 3600（默认 1 小时）；"0"/负数 → 0（禁用）；正数 → 原值（上限 1 天）。
//
// 非法值回落默认而不是 0：`0` 是「关掉回收」这种不可逆方向（tombstone 只增不减）的
// 显式选择，一个拼写错误绝不能替运维做出这个决定。
func capabilityGCIntervalFromEnv(key string) int {
	const defSec = 3600
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return defSec
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return defSec // 手滑不改变默认策略（与 artifactGCIntervalFromEnv 同原则）
	}
	if n <= 0 {
		return 0 // 显式禁用
	}
	const maxSec = 24 * 3600
	if n > maxSec {
		return maxSec
	}
	return n
}

// artifactGCIntervalFromEnv 读 ANOTIFY_ARTIFACT_GC_INTERVAL_SEC（#332）。
//
// 未设置/非法 → 300（默认 5 分钟）；"0"/负数 → 0（禁用）；正数 → 原值（上限 7 天）。
func artifactGCIntervalFromEnv(key string) int {
	const defSec = 300
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return defSec
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return defSec // 手滑不改变默认策略（与 retentionDaysFromEnv 同原则）
	}
	if n <= 0 {
		return 0 // 显式禁用
	}
	const maxSec = 7 * 24 * 3600
	if n > maxSec {
		return maxSec
	}
	return n
}

// EventRetentionSec 把天数换成 store.RetentionOptions.EventRetentionSec 的口径（秒）。
//
// 0 保持 0（= store.EventRetentionDisabled = **永久保留**），**不要**在这里把它变成
// 「保留 0 秒」或某个正数默认值：store 侧 <= 0 的含义是「跳过整个 events 阶段」，
// 补成默认值会让「不配置就不删 events」这条保证失效。
// 负数同样归一到 0（FromEnv 已经归一过，这里是防直接写结构体的调用方）。
func (c Config) EventRetentionSec() int {
	if c.EventRetentionDays <= 0 {
		return 0
	}
	const secPerDay = 24 * 60 * 60
	days := c.EventRetentionDays
	// 直接写 Config 结构体的调用方（测试、内嵌部署）可能绕过 FromEnv 的钳制，
	// 所以这里再钳一次。超出上限按上限算（而不是归零）：归零 = 永久保留，
	// 那不是「配了个很大的数」的人想要的语义。
	if days > maxEventRetentionDays {
		days = maxEventRetentionDays
	}
	return days * secPerDay
}

// PendingMaxAge 把秒换成 time.Duration 并**钳位**（防 time.Duration 溢出）。
//
// 为什么不在 mux.go 里直接 time.Duration(sec) * time.Second：那是一次乘法，
// int64 纳秒上限约 9.22e9 秒，超大值会回绕成很小的数 → 全站立刻开始 503。
// 钳到 maxPendingMaxAgeSec（7 天）：超过这个量级已经不是背压，是长期停机。
func (c Config) PendingMaxAge() time.Duration {
	n := c.PendingMaxAgeSec
	if n <= 0 {
		return 0
	}
	if n > maxPendingMaxAgeSec {
		n = maxPendingMaxAgeSec
	}
	return time.Duration(n) * time.Second
}

// LeaseGrantTTL 归一化 `ANOTIFY_LEASE_TTL`：0（未配置 / 直接构造 Config）= 协议默认；
// 归一化只在这个方法里做一次，mux/测试都调它，不各自猜零值语义。
func (c Config) LeaseGrantTTL() time.Duration {
	if c.LeaseTTL == 0 {
		return protocol.DefaultLeaseTTL
	}
	return c.LeaseTTL
}

// registrationFromEnv 读 ANOTIFY_REGISTRATION：空 → def，其余归一后交给 Validate 判值域
// （安全策略不做「非法值回落默认」——手滑的正确方向是拒绝启动，不是换回默认值）。
func registrationFromEnv(key, def string) string {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if raw == "" {
		return def
	}
	return raw
}

// registrationMode 归一到生效值（未设置 / 空 = 默认）。
func (c Config) registrationMode() string {
	if raw := strings.ToLower(strings.TrimSpace(c.Registration)); raw != "" {
		return raw
	}
	return defaultRegistration
}

// RegistrationPolicy 把配置换成 store 的注册闸门；未知取值一律 first-user-only（fail-closed）。
func (c Config) RegistrationPolicy() store.RegistrationPolicy {
	if c.registrationMode() == registrationOpen {
		return store.RegistrationOpen
	}
	return store.RegistrationFirstUserOnly
}

// leaseTTLFromEnv 读 ANOTIFY_LEASE_TTL（#661）。与同文件其它 *_from_env 不同，这里
// 是「写错就拒」：未设置/空 → def（180s）；"180s"/"3m"/"180"（纯数字按秒）→ 原值；
// 其它（含 0 / 负数 / 写错）→ -1 哨兵，由 Validate 带着原值报错。缩小的租约是**静默**
// 的危险（隧道抽一下任务就被判失联），而手滑的值往往正好比默认小。
func leaseTTLFromEnv(key string, def time.Duration) time.Duration {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return -1
		}
		return d
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return -1
}

// cacheTTLFromEnv 读取一个缓存 TTL 环境变量。
//
// 语义：
//   - 未设置 / 空 / "0"        → def（默认值）
//   - "off"/"false"/"disable"/"-1" → -1（关闭该缓存；调用方据此走完整校验路径）
//   - 其它 → 按 Go duration 解析（"500ms"/"2m"），解析不了再按「纯整数秒」解析
//   - 仍然解析不了（手滑）      → def
//
// 非法值回落到默认而不是关闭缓存：写错一个 env 不该把性能优化整个关掉；
// 缓存本身不承担正确性（失效有同步钩子 + TTL 上界），所以保守方向是「照常开」。
func cacheTTLFromEnv(key string, def time.Duration) time.Duration {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "", "0":
		return def
	case "off", "false", "disable", "disabled", "none", "-1":
		return -1
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	// 纯数字按秒（"30" == 30s），排障时不用记单位。
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return def
}

// FromEnv 从环境变量加载配置。
func FromEnv() Config {
	dbPath := get("ANOTIFY_DB", "./anotify.db")
	cfg := Config{
		Addr:      get("ANOTIFY_ADDR", ":8080"),
		DBPath:    dbPath,
		CDNPrefix: get("ANOTIFY_CDN_PREFIX", ""),
		// 默认空 → 使用 embed 内嵌前端（生产单二进制）；
		// 开发期显式设 ANOTIFY_STATIC=./web 走本地目录。
		StaticDir:    get("ANOTIFY_STATIC", ""),
		RPDisplay:    get("ANOTIFY_RP_DISPLAY", "Anotify"),
		RPID:         get("ANOTIFY_RP_ID", "localhost"),
		RPOrigin:     get("ANOTIFY_RP_ORIGIN", "http://localhost:8080"),
		TrustProxy:   get("ANOTIFY_TRUST_PROXY", "") != "",
		LogLevel:     get("ANOTIFY_LOG_LEVEL", "info"),
		LogFormat:    get("ANOTIFY_LOG_FORMAT", "json"),
		BootID:       bootIDFromEnv(),
		PprofAddr:    get("ANOTIFY_PPROF_ADDR", "127.0.0.1:6060"),
		MetricsToken: get("ANOTIFY_METRICS_TOKEN", ""),

		// 自助注册策略（#574）：默认 first-user-only，非法值由 Validate 拦在启动那一刻。
		Registration: registrationFromEnv("ANOTIFY_REGISTRATION", defaultRegistration),

		// hooks 入口双维度限流（issue #245）：每 token 600/min、每 IP 1200/min 为默认。
		HookRatePerMin:      hookRateFromEnv("ANOTIFY_HOOK_RATE_PER_MIN", defaultHookRatePerMin),
		HookRatePerIPPerMin: hookRateFromEnv("ANOTIFY_HOOK_RATE_PER_IP_PER_MIN", defaultHookRatePerIPPerMin),

		// 鉴权热路径缓存（#241 / #227）：0=用默认、负数=关缓存。
		SessionCacheTTL: cacheTTLFromEnv("ANOTIFY_SESSION_CACHE_TTL", 0),
		APIKeyCacheTTL:  cacheTTLFromEnv("ANOTIFY_APIKEY_CACHE_TTL", 0),

		// 自带 agent 二进制（CONTRACT-agent-upgrade §2）：未配置时用容器内默认路径。
		AgentBin: get("ANOTIFY_AGENT_BIN", defaultAgentBinPath),

		// events 保留期（#229，默认 30 天，0 = 永久保留）与派发背压阈值
		// （#228，默认 120 秒，0 = 不启用）。
		//
		// 保留期的**生效值**在 store 的 system_config（#005）：这两个字段只负责
		// 「解析出一个候选值 + 它是否被显式设置」，接线层（mux.go）在空库首次启动时
		// 用它播种一次，之后运行期改保留期走 PUT /v1/system/config。
		EventRetentionDays:    retentionDaysFromEnv("ANOTIFY_EVENT_RETENTION_DAYS", defaultEventRetentionDays),
		EventRetentionDaysSet: retentionDaysSetFromEnv("ANOTIFY_EVENT_RETENTION_DAYS"),
		PendingMaxAgeSec:      pendingMaxAgeFromEnv("ANOTIFY_PENDING_MAX_AGE_SEC", defaultPendingMaxAgeSec),
		StatsIntervalSec:      statsIntervalFromEnv("ANOTIFY_STATS_INTERVAL_SEC"),

		// 运行产物托管目录与字节 GC 周期（#332）。默认目录 = DBPath 同目录 artifacts/。
		ArtifactSpoolDir:      get("ANOTIFY_ARTIFACT_SPOOL_DIR", ""),
		ArtifactGCIntervalSec: artifactGCIntervalFromEnv("ANOTIFY_ARTIFACT_GC_INTERVAL_SEC"),

		// 已删能力（tombstone）物理回收周期（issue 003）：默认 1 小时，0 = 禁用。
		CapabilityGCIntervalSec: capabilityGCIntervalFromEnv("ANOTIFY_CAPABILITY_GC_INTERVAL_SEC"),

		// 租约时长（#661）：默认 180s，非法值由 Validate 拦在启动那一刻。
		LeaseTTL: leaseTTLFromEnv("ANOTIFY_LEASE_TTL", protocol.DefaultLeaseTTL),

		UpgradeStuckSec: upgradeStuckFromEnv("ANOTIFY_UPGRADE_STUCK_SEC", defaultUpgradeStuckSec),

		// 派发预算（CONTRACT.md A7）：非法值由 Validate 拦在启动那一刻。
		MaxHops:         positiveIntFromEnv("ANOTIFY_MAX_HOPS", defaultMaxHops),
		TraceTaskBudget: positiveIntFromEnv("ANOTIFY_TRACE_TASK_BUDGET", defaultTraceTaskBudget),
	}
	cfg.LocalSocket, cfg.localSocketDefault = localSocketFromEnv(dbPath)
	// 布尔开关要在字面量之外赋值：它们有两个出口（开/关 + 非法哨兵），且只认 1/true/on/yes（#624 / #620）。
	cfg.Pprof, cfg.pprofInvalid = envBoolEnabled("ANOTIFY_PPROF")
	cfg.PollAllowPrivate, cfg.pollAllowPrivateInvalid = envBoolEnabled("ANOTIFY_POLL_ALLOW_PRIVATE")
	return cfg
}

// positiveIntFromEnv 读一个**必须为正整数**的额度环境变量。
//
// 与同文件里其它 *_from_env 的区别（那些都是「写错了回落默认」）：
//   - 未设置 / 空 → def（正常的「我没配」）；
//   - 其它任何解析不了 / <= 0 的值 → 0（一个**哨兵**，表示「配置非法」），
//     由 Validate() 变成启动失败。
//
// 为什么用 0 当哨兵而不是在这里报错：FromEnv 的签名是「只读 env，不返回错误」，
// 而校验失败必须在进程启动时**一次说清**（cmd/server 只调一次 Validate）。
// 0 永远不会是合法值（预算是正数），所以它不会与合法配置混淆。
func positiveIntFromEnv(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0 // 哨兵：配置非法（Validate 会带着原值报错）
	}
	return n
}

// bootIDFromEnv 取 ANOTIFY_BOOT_ID，未设则随机生成 8 字节（16 位十六进制）。
func bootIDFromEnv() string {
	if v := os.Getenv("ANOTIFY_BOOT_ID"); v != "" {
		return v
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 拿不到随机数不该阻止启动：退化成固定值，身份校验会失效但服务可用。
		return "unknown"
	}
	return hex.EncodeToString(b[:])
}

// Validate 校验关键配置。
func (c Config) Validate() error {
	if sock := c.LocalSocketPath(); sock != "" {
		if err := validateLocalSocketPath(sock); err != nil {
			return fmt.Errorf("ANOTIFY_LOCAL_SOCKET 非法（当前 %q）：%w", c.LocalSocket, err)
		}
	}
	// 布尔开关（#624 / #620）：看不懂的取值**启动即拒**，不静默当关。
	//
	// 为什么不能静默：`ANOTIFY_PPROF=ture` 下服务能起来，运维却以为采样窗口已打开；
	// `ANOTIFY_POLL_ALLOW_PRIVATE=ture` 更糟 —— 拼错必须落在关（#620 的原始缺陷就是反过来）。
	// 带上原值才能一眼看到自己配了什么；*Invalid 只由 FromEnv 填，手写配置字面量不会误报。
	for _, it := range []struct{ key, invalid string }{
		{"ANOTIFY_PPROF", c.pprofInvalid},
		{"ANOTIFY_POLL_ALLOW_PRIVATE", c.pollAllowPrivateInvalid},
	} {
		if it.invalid != "" {
			return fmt.Errorf("%s 取值非法（当前 %q）：只接受 1/true/yes/on 或 0/false/no/off", it.key, it.invalid)
		}
	}
	// 派发预算必须是正整数（契约 §2）：非法值**启动即失败**，不静默用默认。
	// 报错带上 env 里的原值，否则运维只会看到「必须是正整数」却不知道自己配了什么。
	for _, it := range []struct {
		key string
		got int
	}{
		{"ANOTIFY_MAX_HOPS", c.MaxHops},
		{"ANOTIFY_TRACE_TASK_BUDGET", c.TraceTaskBudget},
	} {
		if it.got <= 0 {
			return fmt.Errorf("%s 必须是正整数（当前 %q）", it.key, os.Getenv(it.key))
		}
	}
	// 租约时长（#661）：低于协议下限 / 与续租间隔不成比例都**启动即拒**。
	// 带上 env 里的原值，否则运维只会看到「低于下限」却不知道自己配了什么。
	if err := protocol.ValidateLeaseTTL(c.LeaseGrantTTL(), protocol.LeaseRenewInterval); err != nil {
		return fmt.Errorf("ANOTIFY_LEASE_TTL 非法（当前 %q）：%w", os.Getenv("ANOTIFY_LEASE_TTL"), err)
	}
	if c.UpgradeStuckSec < 0 {
		return fmt.Errorf("ANOTIFY_UPGRADE_STUCK_SEC 取值非法（当前 %q）：只接受 1..%d 的整数秒",
			os.Getenv("ANOTIFY_UPGRADE_STUCK_SEC"), upgradeStuckMaxSec)
	}
	// 自助注册策略（#574）：值域外的取值启动即拒；invite 单独报「尚未实现」。
	switch c.registrationMode() {
	case registrationFirstUserOnly, registrationOpen:
	case registrationInvite:
		return fmt.Errorf("ANOTIFY_REGISTRATION=invite 尚未实现（邀请表随 #574 第 2 步落地）；"+
			"请用 %q（空库首注册，默认）或 %q", registrationFirstUserOnly, registrationOpen)
	default:
		return fmt.Errorf("ANOTIFY_REGISTRATION 非法（当前 %q）：只接受 %q / %q",
			c.registrationMode(), registrationFirstUserOnly, registrationOpen)
	}
	return nil
}

func get(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
