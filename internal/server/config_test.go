package server

import (
	"strings"
	"testing"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
)

// TestEventRetentionDaysEnvParsing 覆盖 ANOTIFY_EVENT_RETENTION_DAYS 的五种输入（契约 §1.3.1 / A1）。
//
// 语义：未设 / 空 → 30；"0" → 0（永久保留）；负数 → 0；非法 → 30；正常 → 原值。
//
// 只断言新增的两个字段：FromEnv 会读一堆别的 env（限流 / 缓存 TTL），
// 那些的默认值不是本任务的验收面，混进来只会让这条测试在别人改默认值时无辜变红。
func TestEventRetentionDaysEnvParsing(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"未设置", "", defaultEventRetentionDays},
		{"显式 0 = 永久保留", "0", 0},
		{"负数归一到永久保留", "-7", 0},
		{"非法值回落默认", "abc", defaultEventRetentionDays},
		{"正常值原样使用", "90", 90},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 空串等价于「未设置」：os.Getenv 对「未设」与「设为空」返回的都是 ""，
			// 用 t.Setenv 而不是 os.Unsetenv 才能让测试自己不污染别的用例（Cleanup 复位）。
			t.Setenv("ANOTIFY_EVENT_RETENTION_DAYS", c.raw)
			// 另一个旋钮显式钉住，否则外部环境里有 ANOTIFY_PENDING_MAX_AGE_SEC 时会串味。
			t.Setenv("ANOTIFY_PENDING_MAX_AGE_SEC", "")
			if got := FromEnv().EventRetentionDays; got != c.want {
				t.Errorf("ANOTIFY_EVENT_RETENTION_DAYS=%q → %d, want %d", c.raw, got, c.want)
			}
		})
	}
}

// TestPendingMaxAgeSecEnvParsing 覆盖 ANOTIFY_PENDING_MAX_AGE_SEC 的五种输入（契约 §1.3.1 / B1）。
//
// 语义：未设 / 空 → 120；"0" → 0（不启用）；负数 → 0（不启用）；非法 → 120；正常 → 原值。
func TestPendingMaxAgeSecEnvParsing(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"未设置", "", defaultPendingMaxAgeSec},
		{"显式 0 = 不启用", "0", 0},
		{"负数归一到不启用", "-1", 0},
		{"非法值回落默认", "twelve", defaultPendingMaxAgeSec},
		{"正常值原样使用", "300", 300},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("ANOTIFY_PENDING_MAX_AGE_SEC", c.raw)
			t.Setenv("ANOTIFY_EVENT_RETENTION_DAYS", "")
			if got := FromEnv().PendingMaxAgeSec; got != c.want {
				t.Errorf("ANOTIFY_PENDING_MAX_AGE_SEC=%q → %d, want %d", c.raw, got, c.want)
			}
		})
	}
}

// TestEventRetentionSecConversion 钉住 Config.EventRetentionSec() 的换算口径（契约 §1.3.1）。
//
// 关键不是 30*86400 这个算术，而是 **0 必须保持 0**：store 侧 0 = EventRetentionDisabled
// = 永久保留。任何「0 → 补成默认天数」的实现都会让「运维显式选择永久保留」变成
// 「不可逆地删 30 天前的事件」。
func TestEventRetentionSecConversion(t *testing.T) {
	cases := []struct {
		days int
		want int
	}{
		{0, 0},  // 永久保留：必须原样透传 0
		{-3, 0}, // 负数（直接写结构体的路径）也归一成 0
		{1, 86400},
		{30, 30 * 86400},
		{90, 90 * 86400},
	}
	for _, c := range cases {
		if got := (Config{EventRetentionDays: c.days}).EventRetentionSec(); got != c.want {
			t.Errorf("EventRetentionDays=%d → EventRetentionSec()=%d, want %d", c.days, got, c.want)
		}
	}
}

// TestRetentionAndBackpressureOverflowClamp 钉住两个「乘常数」旋钮的防溢出钳制。
//
// 为什么值得单独一条（#228 复审 MINOR）：两个字段都会被乘上常数再转成整数：
//
//	EventRetentionDays * 86400       → int
//	PendingMaxAgeSec   * time.Second → time.Duration（int64 纳秒）
//
// `strconv.Atoi` 在 64 位上能吃下到 9.2e18，乘完会**回绕**，而且回绕方向极其危险：
//
//	保留天数回绕成小正数  → cutoff = now - 小正数 → 一次删掉几乎全库（不可逆）；
//	背压阈值回绕成 ~290ms → 全站新事件立刻 503。
//
// 手滑多打几个 0 是最常见的事故来源，所以这里必须**确定性**地证明：超大输入不会
// 变成「很小的数」，而是回落到默认（解析层）或钳到上限（结构体直写路径）。
func TestRetentionAndBackpressureOverflowClamp(t *testing.T) {
	t.Run("解析层：超大天数钳到上限而不是回绕", func(t *testing.T) {
		// 这个值 × 86400 回绕后会变成约 169 秒 —— 也就是「保留期 = 3 分钟」。
		t.Setenv("ANOTIFY_EVENT_RETENTION_DAYS", "106751991167301")
		t.Setenv("ANOTIFY_PENDING_MAX_AGE_SEC", "")
		cfg := FromEnv()
		// 钳到上限而不是回落 30 天：填天文数字的人想的是「几乎永不删」，
		// 回落成 30 天等于加速删，方向反了（见 maxEventRetentionDays 注释）。
		if cfg.EventRetentionDays != maxEventRetentionDays {
			t.Fatalf("超大天数应钳到上限 %d，实际 %d", maxEventRetentionDays, cfg.EventRetentionDays)
		}
		if sec := cfg.EventRetentionSec(); sec != maxEventRetentionDays*86400 {
			t.Fatalf("EventRetentionSec 应是上限的秒数，实际 %d", sec)
		}
	})

	t.Run("解析层：超大背压秒数钳到上限", func(t *testing.T) {
		t.Setenv("ANOTIFY_PENDING_MAX_AGE_SEC", "9223372036854775807")
		t.Setenv("ANOTIFY_EVENT_RETENTION_DAYS", "")
		cfg := FromEnv()
		// 同理：填天文数字的人想的是「几乎不触发」，回落成 120 秒等于变严。
		if cfg.PendingMaxAgeSec != maxPendingMaxAgeSec {
			t.Fatalf("超大秒数应钳到上限 %d，实际 %d", maxPendingMaxAgeSec, cfg.PendingMaxAgeSec)
		}
		if d := cfg.PendingMaxAge(); d != time.Duration(maxPendingMaxAgeSec)*time.Second {
			t.Fatalf("PendingMaxAge 应是上限时长，实际 %v", d)
		}
	})

	t.Run("结构体直写路径也要钳住", func(t *testing.T) {
		// 绕过 FromEnv（测试/内嵌部署会这样写）：钳到上限，且绝不能变成负数或小数。
		big := Config{EventRetentionDays: 1 << 40, PendingMaxAgeSec: 1 << 40}
		if sec := big.EventRetentionSec(); sec != maxEventRetentionDays*86400 {
			t.Fatalf("超大天数应钳到上限 %d 秒，实际 %d", maxEventRetentionDays*86400, sec)
		}
		if d := big.PendingMaxAge(); d != time.Duration(maxPendingMaxAgeSec)*time.Second {
			t.Fatalf("超大秒数应钳到上限 %v，实际 %v", time.Duration(maxPendingMaxAgeSec)*time.Second, d)
		}
		// 钳位之后仍然必须是正数：负数会被 backpressure 当成「不启用」，
		// 正数极小则会让全站立刻 503 —— 两种回绕都不可接受。
		if big.EventRetentionSec() <= 0 || big.PendingMaxAge() <= 0 {
			t.Fatalf("钳位结果必须为正：sec=%d age=%v", big.EventRetentionSec(), big.PendingMaxAge())
		}
	})

	t.Run("0 与负数仍然是「不启用 / 永久保留」，不被钳位改写", func(t *testing.T) {
		c := Config{EventRetentionDays: 0, PendingMaxAgeSec: -5}
		if got := c.EventRetentionSec(); got != 0 {
			t.Fatalf("0 天必须是永久保留（0），实际 %d", got)
		}
		if got := c.PendingMaxAge(); got != 0 {
			t.Fatalf("负数必须是不启用（0），实际 %v", got)
		}
	})
}

// TestCapabilityGCIntervalEnvParsing 覆盖 ANOTIFY_CAPABILITY_GC_INTERVAL_SEC 的六种输入（issue 003）：
// 未设 / 空 / 非法 → 3600；"0" / 负数 → 0（禁用）；正数 → 原值；超大 → 钳到 1 天。
//
// 非法值回落默认而不是 0：`0` 是「关掉 tombstone 回收」这种不可逆方向的显式选择。
func TestCapabilityGCIntervalEnvParsing(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"未设置", "", 3600},
		{"显式 0 = 禁用", "0", 0},
		{"负数归一到禁用", "-900", 0},
		{"非法值回落默认", "hourly", 3600},
		{"正常值原样使用", "120", 120},
		{"超大值钳到上限 1 天", "9223372036854775807", 86400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("ANOTIFY_CAPABILITY_GC_INTERVAL_SEC", c.raw)
			if got := FromEnv().CapabilityGCIntervalSec; got != c.want {
				t.Errorf("ANOTIFY_CAPABILITY_GC_INTERVAL_SEC=%q → %d, want %d", c.raw, got, c.want)
			}
		})
	}
}

// TestCapabilityGCIntervalConversion 钉住 Config.CapabilityGCInterval() 的换算口径。
//
// 关键不是「秒 → Duration」这个算术，而是 **<=0 必须返回 0**：mux 用它决定要不要起
// goroutine（`if cfg.CapabilityGCInterval() > 0`）。负数若被换算成负 Duration，
// 判断仍然为假、行为碰巧正确；但 `time.NewTicker(负数)` 会 panic——所以这里显式钉住
// 「禁用就是 0」，让将来把判断写成 `!= 0` 的人立刻红。
func TestCapabilityGCIntervalConversion(t *testing.T) {
	cases := []struct {
		sec  int
		want time.Duration
	}{
		{0, 0},  // 未设置/显式禁用：不起 goroutine
		{-1, 0}, // 负数归一到禁用，不能是负 Duration
		{1, time.Second},
		{3600, time.Hour},
		{86400, 24 * time.Hour},
	}
	for _, c := range cases {
		if got := (Config{CapabilityGCIntervalSec: c.sec}).CapabilityGCInterval(); got != c.want {
			t.Errorf("CapabilityGCIntervalSec=%d → %v, want %v", c.sec, got, c.want)
		}
	}
}

// TestLeaseTTLEnvParsing 覆盖 ANOTIFY_LEASE_TTL（#661）：非法值不回落默认，而是哨兵 -1，
// 由 Validate 变成启动失败（缩小租约不报错，只是让长任务被判失联）。
func TestLeaseTTLEnvParsing(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{"未设置 = 默认 180s", "", 180 * time.Second},
		{"duration 形式", "120s", 120 * time.Second},
		{"分钟形式", "5m", 5 * time.Minute},
		{"纯数字按秒", "240", 240 * time.Second},
		{"零", "0", -1},
		{"负数", "-30s", -1},
		{"写错", "3 minutes", -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("ANOTIFY_LEASE_TTL", c.raw)
			if got := FromEnv().LeaseTTL; got != c.want {
				t.Errorf("ANOTIFY_LEASE_TTL=%q → %v, want %v", c.raw, got, c.want)
			}
		})
	}
}

// TestUpgradeStuckEnvParsing: ANOTIFY_UPGRADE_STUCK_SEC（#863）非法值走 -1 哨兵，启动即拒。
func TestUpgradeStuckEnvParsing(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"未设置 = 默认 60", "", 60},
		{"整数秒", "120", 120},
		{"上限内最大", "3600", 3600},
		{"零（不提供关闭）", "0", -1},
		{"负数", "-5", -1},
		{"超过上限（不静默截断）", "3601", -1},
		{"duration 写法不是单位秒（不静默按默认）", "2m", -1},
		{"写错", "sixty", -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("ANOTIFY_UPGRADE_STUCK_SEC", c.raw)
			cfg := FromEnv()
			if cfg.UpgradeStuckSec != c.want {
				t.Errorf("ANOTIFY_UPGRADE_STUCK_SEC=%q → %d, want %d", c.raw, cfg.UpgradeStuckSec, c.want)
			}
			err := cfg.Validate()
			if c.want < 0 && err == nil {
				t.Errorf("ANOTIFY_UPGRADE_STUCK_SEC=%q 必须在 Validate 里报错", c.raw)
			}
			if c.want > 0 && err != nil && strings.Contains(err.Error(), "ANOTIFY_UPGRADE_STUCK_SEC") {
				t.Errorf("合法值被 Validate 拒绝: %v", err)
			}
		})
	}
}

// TestLeaseTTLValidate 钉住「启动即拒」的几类错配：0、负数、低于下限、不足 3 个续租周期。
func TestLeaseTTLValidate(t *testing.T) {
	bad := []struct {
		name string
		ttl  time.Duration
	}{
		{"显式 0（哨兵）", -1},
		{"低于协议下限 60s", 59 * time.Second},
		{"负数", -time.Minute},
		// 生产中续租间隔固定 20s，所以「3 个续租周期」正好落在协议下限 60s 上：这条
		// 同时被两条判据拒绝。「只违反比例、不违反下限」的组合在 protocol 包单测里用
		// renew=45s 单独覆盖（续租间隔不是本旋钮，不可配）。
		{"恰好差一点到 3 个续租周期", 3*protocol.LeaseRenewInterval - time.Second},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			cfg := Config{MaxHops: defaultMaxHops, TraceTaskBudget: defaultTraceTaskBudget, LeaseTTL: c.ttl}
			if err := cfg.Validate(); err == nil {
				t.Fatalf("LeaseTTL=%v 必须被 Validate 拒绝", c.ttl)
			}
		})
	}
	good := []struct {
		name string
		ttl  time.Duration
		want time.Duration
	}{
		{"未配置 = 默认", 0, 180 * time.Second},
		{"协议下限", 60 * time.Second, 60 * time.Second},
		{"实测默认", 180 * time.Second, 180 * time.Second},
		{"更长也合法", time.Hour, time.Hour},
	}
	for _, c := range good {
		t.Run(c.name, func(t *testing.T) {
			cfg := Config{MaxHops: defaultMaxHops, TraceTaskBudget: defaultTraceTaskBudget, LeaseTTL: c.ttl}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("LeaseTTL=%v 应当合法，得到 %v", c.ttl, err)
			}
			if got := cfg.LeaseGrantTTL(); got != c.want {
				t.Fatalf("LeaseGrantTTL() = %v, want %v", got, c.want)
			}
		})
	}
}

// TestConfig_Pprof_OnlyExplicitTrue 钉住 ANOTIFY_PPROF 的**严格**解析（#624）。
//
// 旧实现是 `get("ANOTIFY_PPROF", "") != ""`：`=0` / `=false` / `=" "` 全都开 ——
// 一心想关掉 pprof 的运维反而把它打开了。现在的语义：
//
//	未设置 / 空 / 0 / false / no / off（大小写与首尾空白不敏感）→ 关
//	1 / true / yes / on                                       → 开
//	其它值                                                     → 启动即拒（Validate 报错带原值）
func TestConfig_Pprof_OnlyExplicitTrue(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"未设置 = 关", "", false},
		{"显式 0 = 关", "0", false},
		{"false = 关", "false", false},
		{"no = 关", "no", false},
		{"off = 关", "off", false},
		{"1 = 开", "1", true},
		{"true = 开", "true", true},
		{"大写 YES = 开", "YES", true},
		{"前导空白的 on = 开", " on", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("ANOTIFY_PPROF", c.raw)
			pinValidateNeutralEnv(t)
			cfg := FromEnv()
			if cfg.Pprof != c.want {
				t.Errorf("ANOTIFY_PPROF=%q → Pprof=%v, want %v", c.raw, cfg.Pprof, c.want)
			}
			// 合法取值不能被 Validate 拒（否则合法配置起不来）。
			if err := cfg.Validate(); err != nil {
				t.Errorf("ANOTIFY_PPROF=%q 是合法取值，Validate 却报错：%v", c.raw, err)
			}
		})
	}

	// 非法值：不静默当关，启动即拒，且报错里带 env 原值（否则运维只看得到"非法"）。
	for _, raw := range []string{"2", "enable"} {
		t.Run("非法值 "+raw+" 启动即拒", func(t *testing.T) {
			t.Setenv("ANOTIFY_PPROF", raw)
			pinValidateNeutralEnv(t)
			cfg := FromEnv()
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("ANOTIFY_PPROF=%q 必须被 Validate 拒绝", raw)
			}
			if !strings.Contains(err.Error(), raw) {
				t.Errorf("报错必须带 env 原值 %q，得到：%v", raw, err)
			}
		})
	}

	// 监听地址默认值也是一条验收（默认只绑回环：pprof 无鉴权，不能默认全接口）。
	t.Run("监听地址默认 127.0.0.1:6060", func(t *testing.T) {
		t.Setenv("ANOTIFY_PPROF_ADDR", "")
		if got := FromEnv().PprofAddr; got != "127.0.0.1:6060" {
			t.Errorf("ANOTIFY_PPROF_ADDR 未设置时默认值 = %q, want %q", got, "127.0.0.1:6060")
		}
	})
}

// TestConfig_PollAllowPrivate_Strict 钉住 ANOTIFY_POLL_ALLOW_PRIVATE 的严格解析（#620）。
//
// 旧实现是「不在 {"",0,false,off,no} 里就算开」：`=ture` / `=disable` / `=2` 都会把回环
// 逃生口打开。现在的语义与 ANOTIFY_PPROF 一致：只有 1/true/on/yes 算开，其余启动即拒（带原值）。
func TestConfig_PollAllowPrivate_Strict(t *testing.T) {
	for _, raw := range []string{"1", "true", "TRUE", " on", "yes"} {
		t.Run("开 "+raw, func(t *testing.T) {
			t.Setenv("ANOTIFY_POLL_ALLOW_PRIVATE", raw)
			pinValidateNeutralEnv(t)
			cfg := FromEnv()
			if !cfg.PollAllowPrivate {
				t.Fatalf("ANOTIFY_POLL_ALLOW_PRIVATE=%q → 关，want 开", raw)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("ANOTIFY_POLL_ALLOW_PRIVATE=%q 是合法取值，Validate 却报错：%v", raw, err)
			}
		})
	}
	for _, raw := range []string{"", "0", "false", "no", "off"} {
		t.Run("关 "+raw, func(t *testing.T) {
			t.Setenv("ANOTIFY_POLL_ALLOW_PRIVATE", raw)
			pinValidateNeutralEnv(t)
			if cfg := FromEnv(); cfg.PollAllowPrivate {
				t.Fatalf("ANOTIFY_POLL_ALLOW_PRIVATE=%q → 开，want 关", raw)
			}
		})
	}
	for _, raw := range []string{"ture", "disable", "n", "2"} {
		t.Run("拼错启动即拒 "+raw, func(t *testing.T) {
			t.Setenv("ANOTIFY_POLL_ALLOW_PRIVATE", raw)
			pinValidateNeutralEnv(t)
			cfg := FromEnv()
			if cfg.PollAllowPrivate {
				t.Fatalf("ANOTIFY_POLL_ALLOW_PRIVATE=%q 拼错却打开了逃生口", raw)
			}
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), raw) {
				t.Fatalf("ANOTIFY_POLL_ALLOW_PRIVATE=%q 必须启动即拒且带原值，得到 %v", raw, err)
			}
		})
	}
}

// pinValidateNeutralEnv 把 Validate 会看、但本条测试不关心的 env 钉成「未设置」。
//
// 为什么需要：FromEnv 会读一堆别的 env（预算 / 租约），外部环境里若有非法值，
// Validate 会先因它们报错，把这些用例变成"与本次改动无关的红"。
func pinValidateNeutralEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ANOTIFY_MAX_HOPS", "")
	t.Setenv("ANOTIFY_TRACE_TASK_BUDGET", "")
	t.Setenv("ANOTIFY_LEASE_TTL", "")
}

// TestSecureCookieDerivation 钉住「会话 Cookie 带不带 Secure」的推导（#624）。
//
// 判据只有一条：RP_ORIGIN 是显式的 https:// 且后面真有主机名。旧实现是
// `len(origin) > 8 && origin[:5] == "https"`：不 trim、不忽略大小写（`HTTPS://…`
// 反而拿不到 Secure），却会放 `httpsfoo.example` 这种非 URL 前缀过。
func TestSecureCookieDerivation(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		want   bool
	}{
		{"https + 主机名", "https://example.com", true},
		{"大写 HTTPS 也算", "HTTPS://Example.com", true},
		{"首尾空白被 trim", "  https://x  ", true},
		{"http 明文", "http://example.com", false},
		{"空串", "", false},
		{"只有协议头（https:// 本身 8 字符）", "https://", false},
	}
	for _, c := range cases {
		t.Run("origin "+c.name, func(t *testing.T) {
			if got := secureCookieFromOrigin(c.origin); got != c.want {
				t.Errorf("secureCookieFromOrigin(%q) = %v, want %v", c.origin, got, c.want)
			}
		})
	}

	// 回环判定：只在「非回环监听 + 非 https」时打 WARN，判反了会要么静默漏警、
	// 要么在开发机上天天吵。
	loopbackCases := []struct {
		name string
		addr string
		want bool
	}{
		{"127.0.0.1", "127.0.0.1:8080", true},
		{"127.0.0.0/8 里的其它地址", "127.1.2.3:8080", true},
		{"localhost", "localhost:8080", true},
		{"IPv6 回环", "[::1]:8080", true},
		{"空 host = 全接口", ":8080", false},
		{"0.0.0.0 = 全接口", "0.0.0.0:8080", false},
		{"IPv6 通配", "[::]:8080", false},
	}
	for _, c := range loopbackCases {
		t.Run("回环判定 "+c.name, func(t *testing.T) {
			if got := addrIsLoopback(c.addr); got != c.want {
				t.Errorf("addrIsLoopback(%q) = %v, want %v", c.addr, got, c.want)
			}
		})
	}
}
