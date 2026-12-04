package sourcespec

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync/atomic"
)

const pollAllowedHostMax = 20

var pollAllowPrivateTargets atomic.Bool

// SetPollAllowPrivateTargets 由进程入口按 ANOTIFY_POLL_ALLOW_PRIVATE 设置；测试用同一个
// 开关指向本地服务，必须在 Cleanup 里恢复 false（默认值就是判据本身）。
func SetPollAllowPrivateTargets(on bool) { pollAllowPrivateTargets.Store(on) }

// PollPrivateTargetsAllowed 报告部署是否打开了回环逃生口。
func PollPrivateTargetsAllowed() bool { return pollAllowPrivateTargets.Load() }

// TargetBlockReason 判一个 IP 在**当前部署策略**下能否 dial：空串 = 放行，非空 = 拒绝原因。
//
// allowLoopback 由调用方按 scheme 决定：只有 http（测试形态）能传 true，https 永远传 false
// ——「https 私网目标无论配置如何都被拒」是 #620 的硬判据。
func TargetBlockReason(ip net.IP, allowLoopback bool) string {
	kind := BlockedIPKind(ip)
	if kind == "" {
		return ""
	}
	if allowLoopback && PollPrivateTargetsAllowed() && ip.IsLoopback() {
		return ""
	}
	return kind
}

// BlockedIPKind 是非公网 IP 的唯一分类器：写入期、解析后、dial 时共用同一份判断。
//
// 判据是**反向**的（#620）：先认「明确不能去」的段（含能嵌入内网 IPv4 的过渡前缀），
// 再要求 ip.IsGlobalUnicast()。以前是正向列举几类私网，于是 NAT64 / 6to4 / Teredo
// 包着 169.254.169.254 时被当成公网放行。
func BlockedIPKind(ip net.IP) string {
	if ip == nil {
		return ""
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return "无法识别"
	}
	return blockedAddrKind(addr.Unmap())
}

func blockedAddrKind(addr netip.Addr) string {
	for _, embedded := range embeddedIPv4s(addr) {
		if kind := blockedAddrKind(embedded); kind != "" {
			return "嵌入 " + kind + " IPv4"
		}
	}
	table := blockedV6Prefixes
	if addr.Is4() {
		table = blockedV4Prefixes
	}
	for _, entry := range table {
		if entry.prefix.Contains(addr) {
			return entry.kind
		}
	}
	if !addr.IsGlobalUnicast() {
		return "非全局单播"
	}
	return ""
}

var (
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	native64Local  = netip.MustParsePrefix("64:ff9b:1::/48")
	sixTo4Prefix   = netip.MustParsePrefix("2002::/16")
	teredoPrefix   = netip.MustParsePrefix("2001::/32")
)

var blockedV4Prefixes = []struct {
	prefix netip.Prefix
	kind   string
}{
	{netip.MustParsePrefix("0.0.0.0/8"), "本网络"},
	{netip.MustParsePrefix("10.0.0.0/8"), "私网"},
	{netip.MustParsePrefix("100.64.0.0/10"), "运营商级 NAT"},
	{netip.MustParsePrefix("127.0.0.0/8"), "环回"},
	{netip.MustParsePrefix("169.254.0.0/16"), "链路本地"},
	{netip.MustParsePrefix("172.16.0.0/12"), "私网"},
	{netip.MustParsePrefix("192.0.0.0/24"), "保留"},
	{netip.MustParsePrefix("192.0.2.0/24"), "文档"},
	{netip.MustParsePrefix("192.88.99.0/24"), "6to4 中继"},
	{netip.MustParsePrefix("192.168.0.0/16"), "私网"},
	{netip.MustParsePrefix("198.18.0.0/15"), "基准测试"},
	{netip.MustParsePrefix("198.51.100.0/24"), "文档"},
	{netip.MustParsePrefix("203.0.113.0/24"), "文档"},
	{netip.MustParsePrefix("224.0.0.0/4"), "多播"},
	{netip.MustParsePrefix("240.0.0.0/4"), "保留"},
}

var blockedV6Prefixes = []struct {
	prefix netip.Prefix
	kind   string
}{
	{netip.MustParsePrefix("::/128"), "未指定"},
	{netip.MustParsePrefix("::1/128"), "环回"},
	{nat64WellKnown, "NAT64"},
	{native64Local, "本地 NAT64"},
	{netip.MustParsePrefix("100::/64"), "丢弃前缀"},
	{teredoPrefix, "Teredo"},
	{netip.MustParsePrefix("2001:db8::/32"), "文档"},
	{sixTo4Prefix, "6to4"},
	{netip.MustParsePrefix("fc00::/7"), "私网"},
	{netip.MustParsePrefix("fe80::/10"), "链路本地"},
	{netip.MustParsePrefix("fec0::/10"), "站点本地"},
	{netip.MustParsePrefix("ff00::/8"), "多播"},
}

func embeddedIPv4s(addr netip.Addr) []netip.Addr {
	if !addr.Is6() {
		return nil
	}
	b := addr.As16()
	switch {
	case nat64WellKnown.Contains(addr) || native64Local.Contains(addr):
		return []netip.Addr{v4Of(b[12], b[13], b[14], b[15])}
	case sixTo4Prefix.Contains(addr):
		return []netip.Addr{v4Of(b[2], b[3], b[4], b[5])}
	case teredoPrefix.Contains(addr):
		return []netip.Addr{v4Of(b[4], b[5], b[6], b[7]), v4Of(^b[12], ^b[13], ^b[14], ^b[15])}
	}
	return nil
}

func v4Of(a, b, c, d byte) netip.Addr { return netip.AddrFrom4([4]byte{a, b, c, d}) }

// SecretHostAllowed 判定凭据能不能发往 host：凭据自己声明的 allowedHosts（判据）与源的
// config.secretAllowedHosts（收窄）取交集，任一为空 = 一把也不发（fail closed）。
//
// 判据必须来自凭据记录而不是源（#620）：url 与 secretRef 是同一个人写的，让他自己声明
// 「凭据能发到哪」等于自己给自己授权；源只能把凭据已声明的集合收窄，写大没有用。
func SecretHostAllowed(credentialAllowed, sourceAllowed []string, host string) bool {
	want := canonicalHost(host)
	if want == "" {
		return false
	}
	return containsHost(credentialAllowed, want) && containsHost(sourceAllowed, want)
}

func containsHost(allowed []string, want string) bool {
	for _, entry := range allowed {
		if canonicalHost(entry) == want {
			return true
		}
	}
	return false
}

func canonicalHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// NormalizeSecretHosts 归一化一组主机名（小写、去重、排序）并校验形状，写侧共用这一份。
func NormalizeSecretHosts(hosts []string) ([]string, error) {
	if len(hosts) > pollAllowedHostMax {
		return nil, fmt.Errorf("最多 %d 项，得到 %d", pollAllowedHostMax, len(hosts))
	}
	seen := make(map[string]struct{}, len(hosts))
	out := make([]string, 0, len(hosts))
	for _, host := range hosts {
		norm := canonicalHost(host)
		if err := checkSecretHost(norm); err != nil {
			return nil, fmt.Errorf("%q 不合法：%v", host, err)
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	sort.Strings(out)
	return out, nil
}

func normalizeSecretHosts(raw json.RawMessage) ([]string, error) {
	var hosts []string
	if err := json.Unmarshal(raw, &hosts); err != nil {
		return nil, errors.New("必须是主机名数组（如 [\"api.github.com\"]）")
	}
	return NormalizeSecretHosts(hosts)
}

func checkSecretHost(host string) error {
	if host == "" {
		return errors.New("不能为空")
	}
	if len(host) > 253 {
		return errors.New("最长 253 字节")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if strings.ContainsAny(host, " \t/:@?#[]*") {
		return errors.New("只写主机名（不带 scheme、端口、路径、通配）")
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return errors.New("标签必须在 1..63 字节内")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("标签不能以 - 开头或结尾")
		}
		for _, r := range label {
			ok := r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
			if !ok {
				return errors.New("只允许字母数字与 - _ .")
			}
		}
	}
	return nil
}
