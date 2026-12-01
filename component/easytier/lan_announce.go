// FORK(easytier-lan-announce): 自动检测本机 LAN 并映射公告到保留前缀。
//
// 需求：客户端 LAN 变化时，把「真实 LAN -> 10.146.0.0/16 内等长前缀」通过 guest 的
// config-patch 公告出去；家侧只需一条 IP-CIDR,10.146.0.0/16,et-mac 静态规则即可自动
// 路由到客户端出口。guest 侧行为已由 spike 实测（2026-12-01）：
//   - ProxyNetworkPatch{Cidr:real, MappedCidr:mapped} 被接受，对端 ListRoute 学到 mapped；
//   - 对端 dial mapped 时，exit 侧 guest 日志 real_dst=real / mapped_dst=mapped，
//     并通过 host ABI 拨真实地址，端到端 200 + 真实回包。
//
// 设计约束（见 fork-internal design doc §5）：
//   - 排除接口类型（lo/utun/tun/tap/Meta/easytier*/docker*/br-*/veth*/tailscale*/wg*）；
//   - 排除 loopback/link-local、overlay 10.144.0.0/24、real 落在 mapped 基前缀内、长度 < min-prefix；
//   - 不按家侧/办公公告前缀排除（异地同前缀 LAN 是正常情况，mapped 前缀独立）；
//   - 30s 重检测，变化后 2s 去抖再 patch；失败保留旧值、下个周期重试；Close 停 ticker。
package easytier

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/component/iface"
)

const (
	// DefaultMappedPrefix 是保留的映射基前缀：真实 LAN 的等长前缀落在它内部。
	DefaultMappedPrefix = "10.146.0.0/16"
	// DefaultLANInterval 是 LAN 重检测周期。
	DefaultLANInterval = 30 * time.Second
	// DefaultLANMinPrefix 是真实 LAN 前缀长度下限。
	DefaultLANMinPrefix = 16
	// lanPatchDebounce 是检测到变化后 wait-and-confirm 的时间，避免 LAN 抖动时来回 patch。
	lanPatchDebounce = 2 * time.Second
)

var overlayLANPrefix = netip.MustParsePrefix("10.144.0.0/24")

// lanDetectTimeout 限制「查默认路由」的探测时间；UDP connect 不发包，只让内核选路。
var lanDetectTimeout = 300 * time.Millisecond

// ParseAutoMappedBase 解析并校验保留映射基前缀（默认 10.146.0.0/16）。
func ParseAutoMappedBase(value string) (netip.Prefix, error) {
	if strings.TrimSpace(value) == "" {
		value = DefaultMappedPrefix
	}
	prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("easytier: proxy-networks-auto-mapped %q is not a CIDR: %w", value, err)
	}
	prefix = prefix.Masked()
	if !prefix.Addr().Is4() || prefix.Bits() != 16 {
		return netip.Prefix{}, fmt.Errorf("easytier: proxy-networks-auto-mapped %q must be an IPv4 /16", value)
	}
	if prefix.Overlaps(overlayLANPrefix) {
		return netip.Prefix{}, fmt.Errorf("easytier: proxy-networks-auto-mapped %q overlaps the overlay %s", value, overlayLANPrefix)
	}
	return prefix, nil
}

// MapLANPrefix 把真实 LAN 前缀映射到保留 /16 内的等长前缀（只改前缀，host bits 原样保留）。
// guest 的翻译规则 = (mapped_ip & mapped_hostmask) | real_network，因此两者长度必须相等。
func MapLANPrefix(real, base netip.Prefix) (netip.Prefix, error) {
	if !real.IsValid() || !real.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("easytier: LAN prefix %q is not IPv4", real)
	}
	real = real.Masked()
	if real.Bits() < DefaultLANMinPrefix {
		return netip.Prefix{}, fmt.Errorf("easytier: LAN prefix %s length must be >= %d", real, DefaultLANMinPrefix)
	}
	if !base.IsValid() || !base.Addr().Is4() || base.Bits() != 16 {
		return netip.Prefix{}, fmt.Errorf("easytier: mapped base %q must be an IPv4 /16", base)
	}
	base = base.Masked()
	if real.Overlaps(base) {
		return netip.Prefix{}, fmt.Errorf("easytier: LAN prefix %s overlaps the mapped base %s", real, base)
	}
	mapped := netip.PrefixFrom(base.Addr(), real.Bits())
	if !base.Contains(mapped.Addr()) {
		return netip.Prefix{}, fmt.Errorf("easytier: mapped prefix %s is outside %s", mapped, base)
	}
	return mapped, nil
}

// lanInterfaceExcluded 判断接口名是否属于 SDD 要求排除的虚拟/隧道接口。
func lanInterfaceExcluded(name string) bool {
	lower := strings.ToLower(name)
	if lower == "lo" || strings.HasPrefix(lower, "lo") {
		return true
	}
	for _, prefix := range []string{"utun", "tun", "tap", "meta", "easytier", "docker", "br-", "bridge", "veth", "tailscale", "wg", "kube-", "cali", "nodelocaldns"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// usableLANPrefix 返回不可用原因（空串 = 可用）。
func usableLANPrefix(prefix netip.Prefix, minPrefix int, base netip.Prefix, exclude []netip.Prefix) string {
	prefix = prefix.Masked()
	addr := prefix.Addr()
	switch {
	case !prefix.IsValid() || !addr.Is4():
		return "not IPv4"
	case prefix.Bits() < minPrefix:
		return fmt.Sprintf("prefix length %d < min %d", prefix.Bits(), minPrefix)
	case addr.IsLoopback():
		return "loopback"
	case addr.IsLinkLocalUnicast():
		return "link-local"
	case addr.IsMulticast() || addr.IsUnspecified():
		return "multicast/unspecified"
	case prefix.Overlaps(overlayLANPrefix):
		return "overlay " + overlayLANPrefix.String()
	case prefix.Overlaps(base):
		return "inside mapped base " + base.String()
	}
	for _, blocked := range exclude {
		if blocked.IsValid() && prefix.Overlaps(blocked) {
			return "excluded " + blocked.String()
		}
	}
	return ""
}

// LANDetector 是检测面接口（测试注入假实现）。
type LANDetector interface {
	Detect(ctx context.Context) (netip.Prefix, error)
}

// DefaultDetector 实现 SDD §5.2：显式接口 → dialer.DefaultInterface → interface-name → 默认路由。
type DefaultDetector struct {
	Interface         string
	FallbackInterface string
	MinPrefix         int
	Base              netip.Prefix
	Exclude           []netip.Prefix

	// 测试注入点；nil 时走真实的 iface/默认路由探测。
	listInterfaces   func() (map[string]*iface.Interface, error)
	defaultRouteAddr func() netip.Addr
}

func (d *DefaultDetector) interfaces() (map[string]*iface.Interface, error) {
	if d.listInterfaces != nil {
		return d.listInterfaces()
	}
	return iface.Interfaces()
}

func (d *DefaultDetector) defaultAddr() netip.Addr {
	if d.defaultRouteAddr != nil {
		return d.defaultRouteAddr()
	}
	return defaultRouteSource()
}

func (d *DefaultDetector) minPrefix() int {
	if d.MinPrefix < DefaultLANMinPrefix {
		return DefaultLANMinPrefix
	}
	return d.MinPrefix
}

func (d *DefaultDetector) prefixForInterface(ifaceObj *iface.Interface) (netip.Prefix, string) {
	if ifaceObj == nil || ifaceObj.Flags&net.FlagUp == 0 || lanInterfaceExcluded(ifaceObj.Name) {
		return netip.Prefix{}, "interface excluded or down"
	}
	for _, prefix := range ifaceObj.Addresses {
		if reason := usableLANPrefix(prefix, d.minPrefix(), d.Base, d.Exclude); reason == "" {
			return prefix.Masked(), ""
		}
	}
	return netip.Prefix{}, "no usable IPv4 prefix"
}

// Detect 返回当前 LAN 前缀。显式接口优先，其次 dialer.DefaultInterface / interface-name，
// 最后回退到默认路由源地址命中的接口；全部不可用才报错。
func (d *DefaultDetector) Detect(_ context.Context) (netip.Prefix, error) {
	interfaces, err := d.interfaces()
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("easytier: list interfaces: %w", err)
	}
	// 显式 -interface 是硬约束：配错就报错（下个 tick 重试），不要静默换成别的接口。
	if d.Interface != "" {
		ifaceObj, ok := interfaces[d.Interface]
		if !ok {
			return netip.Prefix{}, fmt.Errorf("easytier: proxy-networks-auto-interface %q not found", d.Interface)
		}
		prefix, reason := d.prefixForInterface(ifaceObj)
		if !prefix.IsValid() {
			return netip.Prefix{}, fmt.Errorf("easytier: proxy-networks-auto-interface %q is not usable: %s", d.Interface, reason)
		}
		return prefix, nil
	}
	var candidates []string
	if name := strings.TrimSpace(dialer.DefaultInterface.Load()); name != "" {
		candidates = append(candidates, name)
	}
	if d.FallbackInterface != "" {
		candidates = append(candidates, d.FallbackInterface)
	}
	for _, name := range candidates {
		if ifaceObj, ok := interfaces[name]; ok {
			if prefix, _ := d.prefixForInterface(ifaceObj); prefix.IsValid() {
				return prefix, nil
			}
		}
	}

	// 默认路由源地址命中的接口（TUN 起来之前/之后都适用）。
	if addr := d.defaultAddr(); addr.IsValid() {
		if ifaceObj, err := iface.ResolveInterfaceByAddr(addr); err == nil {
			if prefix, _ := d.prefixForInterface(ifaceObj); prefix.IsValid() {
				return prefix, nil
			}
		}
	}

	// 最后兜底：所有可用接口里确定性的第一个（SDD 允许多地址取主 IPv4）。
	names := make([]string, 0, len(interfaces))
	for name := range interfaces {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if ifaceObj, ok := interfaces[name]; ok {
			if prefix, _ := d.prefixForInterface(ifaceObj); prefix.IsValid() {
				return prefix, nil
			}
		}
	}
	return netip.Prefix{}, fmt.Errorf("easytier: no eligible IPv4 LAN prefix (explicit=%q fallback=%q)", d.Interface, d.FallbackInterface)
}

// defaultRouteSource 返回内核为默认路由选择的源地址。UDP connect 只做路由选择，不发包。
func defaultRouteSource() netip.Addr {
	for _, target := range []string{"1.1.1.1:53", "223.5.5.5:53", "8.8.8.8:53"} {
		conn, err := net.DialTimeout("udp4", target, lanDetectTimeout)
		if err != nil {
			continue
		}
		udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
		_ = conn.Close()
		if !ok {
			continue
		}
		if addr, ok := netip.AddrFromSlice(udpAddr.IP); ok && addr.Is4() && !addr.IsUnspecified() {
			return addr.Unmap()
		}
	}
	return netip.Addr{}
}

// LANAnnounceOptions 是自动公告循环的依赖注入面（测试可用假 detector/apply）。
type LANAnnounceOptions struct {
	Detector LANDetector
	Base     netip.Prefix
	Interval time.Duration
	Debounce time.Duration
	Apply    func(ctx context.Context, desired, managed []ProxyNetworkSpec) error
	Infof    func(format string, args ...any)
	Warnf    func(format string, args ...any)
}

// LANAnnouncer 按周期重检测 LAN，只在真实前缀变化时 patch；变化后先去抖再应用。
type LANAnnouncer struct {
	options LANAnnounceOptions

	mu         sync.Mutex
	lastReal   netip.Prefix
	lastMapped netip.Prefix
	lastWarn   string

	cancel context.CancelFunc
	done   chan struct{}
}

// NewLANAnnouncer 创建公告循环；Start 会同步做一次检测。
func NewLANAnnouncer(options LANAnnounceOptions) *LANAnnouncer {
	if options.Interval <= 0 {
		options.Interval = DefaultLANInterval
	}
	if options.Debounce <= 0 {
		options.Debounce = lanPatchDebounce
	}
	if options.Infof == nil {
		options.Infof = func(string, ...any) {}
	}
	if options.Warnf == nil {
		options.Warnf = func(string, ...any) {}
	}
	return &LANAnnouncer{options: options, done: make(chan struct{})}
}

// Start 先同步执行一次检测（失败只告警），再启动周期循环。
func (a *LANAnnouncer) Start(parent context.Context) {
	if a == nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	a.mu.Lock()
	if a.cancel != nil { // 只允许启动一次，避免重复 close(done)
		a.mu.Unlock()
		cancel()
		return
	}
	a.cancel = cancel
	a.mu.Unlock()
	a.tick(ctx)
	go a.loop(ctx)
}

// Stop 停止循环并等待 goroutine 退出；可重复调用。
func (a *LANAnnouncer) Stop() {
	if a == nil {
		return
	}
	a.mu.Lock()
	cancel := a.cancel
	a.cancel = nil
	a.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-a.done
}

// Current 返回最近一次成功公告的 real/mapped。
func (a *LANAnnouncer) Current() (real, mapped netip.Prefix, ok bool) {
	if a == nil {
		return netip.Prefix{}, netip.Prefix{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastReal, a.lastMapped, a.lastReal.IsValid()
}

func (a *LANAnnouncer) loop(ctx context.Context) {
	defer close(a.done)
	ticker := time.NewTicker(a.options.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.tick(ctx)
		}
	}
}

func (a *LANAnnouncer) tick(ctx context.Context) {
	if a == nil || a.options.Detector == nil || a.options.Apply == nil {
		return
	}
	real, err := a.options.Detector.Detect(ctx)
	if err != nil {
		a.warnOnce("probe:"+err.Error(), "LAN announce: detect LAN: %v", err)
		return
	}
	mapped, err := MapLANPrefix(real, a.options.Base)
	if err != nil {
		a.warnOnce("map:"+err.Error(), "LAN announce: %v", err)
		return
	}

	a.mu.Lock()
	if a.lastReal == real {
		a.mu.Unlock()
		return
	}
	oldReal := a.lastReal
	oldMapped := a.lastMapped
	a.mu.Unlock()

	// 2s 去抖：只在「已有旧值的变化」上做 wait-and-confirm，首次检测直接应用。
	if oldReal.IsValid() {
		if !a.waitDebounce(ctx) {
			return
		}
		confirmed, err := a.options.Detector.Detect(ctx)
		if err != nil || confirmed != real {
			return
		}
		mapped, err = MapLANPrefix(confirmed, a.options.Base)
		if err != nil {
			a.warnOnce("map:"+err.Error(), "LAN announce: %v", err)
			return
		}
		real = confirmed
	}
	desired := []ProxyNetworkSpec{{Real: real, Mapped: mapped}}
	var managed []ProxyNetworkSpec
	if oldReal.IsValid() {
		managed = append(managed, ProxyNetworkSpec{Real: oldReal, Mapped: oldMapped})
	}
	if err := a.options.Apply(ctx, desired, managed); err != nil {
		a.warnOnce("apply:"+err.Error(), "LAN announce: apply %s -> %s: %v", real, mapped, err)
		return
	}

	a.mu.Lock()
	a.lastReal = real
	a.lastMapped = mapped
	a.lastWarn = ""
	a.mu.Unlock()
	if oldReal.IsValid() {
		a.options.Infof("LAN announce: changed: %s [%s] -> %s [%s]", oldReal, oldMapped, real, mapped)
	} else {
		a.options.Infof("LAN announce: real=%s mapped=%s", real, mapped)
	}
}

func (a *LANAnnouncer) waitDebounce(ctx context.Context) bool {
	timer := time.NewTimer(a.options.Debounce)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (a *LANAnnouncer) warnOnce(key, format string, args ...any) {
	a.mu.Lock()
	duplicate := a.lastWarn == key
	if !duplicate {
		a.lastWarn = key
	}
	a.mu.Unlock()
	if !duplicate {
		a.options.Warnf(format, args...)
	}
}
