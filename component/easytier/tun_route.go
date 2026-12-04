// FORK(easytier-tun): 让"回给 overlay 对端的包"能进隧道（macOS 必需的回程路由）。
//
// Linux 现在也用 /32 设备地址并自己装带 metric 的路由（避免同机多实例的 proto kernel 漂移）；
// macOS 不派生，必须自己装 ——
// 而 sing-tun 的 Inet4RouteAddress 在 darwin **没有任何消费者**（它只被 Linux 的 auto-route 规则
// 与 redirect 规则读取），所以指望它装路由是错的。
//
// 不装这条路由的后果（实测 ✓）：mihomo 的 TUN 栈为投喂进来的包产生应答，
// 应答的目的地址是 overlay 对端（如 10.144.0.1），内核找不到 overlay 网段的路由 →
// 走默认路由出物理网卡 → 对端永远收不到，表现为 delay 测试一直 Timeout。
//
// 接口名不能用创建时请求的名字：macOS 的 utun 由内核分配编号（本次实测同一个进程
// 先后拿到过 utun1025 与 utun4），所以**按地址反查接口**。
package easytier

import (
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/metacubex/mihomo/log"
)

const overlayRouteAddressPoll = 100 * time.Millisecond

// overlayRouteAddressWait 是等待设备地址就绪的上限（设备刚创建时地址可能还没配上）。
// 变量而非常量：测试要把它缩短到毫秒级。
var overlayRouteAddressWait = 3 * time.Second

// routeRunner 是执行 route(8) 的唯一入口。做成变量是为了让测试能模拟
// "该网段已有路由、但指向别的接口"这一场景（真实环境里需要 root 才能复现）。
var routeRunner = func(args ...string) ([]byte, error) {
	return exec.Command(args[0], args[1:]...).CombinedOutput()
}

// routeInterfaceFor 查询某网段当前由哪块接口承载；第二个返回值为 false 表示当前没有该网段的路由。
func routeInterfaceFor(network string) (string, bool) {
	output, err := routeRunner("route", "-n", "get", "-net", network)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(output), "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "interface:"); ok {
			if name = strings.TrimSpace(name); name != "" {
				return name, true
			}
		}
	}
	return "", false
}

// takeOverDarwinRoute 保证 network 由 name 这块接口承载。
//
// FORK(easytier-tun, 2026-10-16):**这里以前是 bug 的所在地** ✗✓。darwin 的 `route add` 在该网段
// 已有路由时**直接失败**，而调用方只记一句 Warn 就继续 ⇒ 旧设备消失后路由仍然指着它，
// overlay 回程流量进黑洞（实测:`10.144/24 → utun1025` 指着已停用节点的设备，家侧借网一直 Timeout ✗）。
// ⇒ 现在先查它指向谁:不是本设备就删掉再装；已经是本设备就什么都不做（幂等 ✓）。
//
// 作用域（回答"会不会误删有用的路由" ✗✓）:`network` 只可能是**本节点自己的 overlay 网段**
// （ensureOverlayRoute 传 prefix.Masked()）或**调用方在 tun-routes 里显式 pin 的前缀** ——
// 这两类路由按定义就该由本设备承载，绝不会碰到默认路由或其它网段 ✓。
// 唯一的竞争情形是"同一台机器上还有另一个 easytier 节点" ✗（两者都声明同一 overlay 网段）⇒
// 后启动者接管，这正是 SOP 里"一机一节点"的原因 ✓。
//
// 失败安全:**不做"恢复原来那条"** ✗✓。这里的 previous 按构造一定是**同一个 mihomo 里的另一个
// easytier 节点**(或上一个世代的设备)留下的 —— 恢复它等于把"路由指向非本节点设备"这个 bug
// 重新装回去 ✗(线上实测过:那条路由指着已停用节点的 utun1025 ✗)。所以失败时只上报错误,
// 让调用方记 Warn;路由的缺位由本节点**下一次 start** 重新安装来收敛 ✓。
func takeOverDarwinRoute(network, name string) error {
	if previous, held := routeInterfaceFor(network); held {
		if previous == name {
			return nil // 已经对了:幂等，别做多余动作
		}
		log.Warnln("[EasyTier] route %s is held by %s, taking it over for %s", network, previous, name)
		if output, err := routeRunner("route", "-n", "delete", "-net", network); err != nil {
			log.Warnln("[EasyTier] delete stale route %s failed: %v (%s)", network, err, output)
		}
	}
	if output, err := routeRunner("route", "-n", "add", "-net", network, "-interface", name); err != nil {
		return fmt.Errorf("route %s via %s: %w (%s)", network, name, err, output)
	}
	return nil
}

// ensureOverlayRoute 在 darwin 上把 overlay 网段 pin 到设备所在接口，返回清理函数。
// 其他平台（Linux 自动派生）不做任何事，也不应干预内核的路由管理。
func ensureOverlayRoute(prefix netip.Prefix, address netip.Addr, metric int) (func(), error) {
	noop := func() {}
	if !prefix.IsValid() || !address.IsValid() {
		return noop, nil
	}
	name, err := findInterfaceByAddress(address)
	if err != nil {
		return noop, err
	}
	network := prefix.Masked().String()
	if runtime.GOOS == "linux" {
		if metric <= 0 {
			return noop, nil
		}
		args := []string{"ip", "route", "replace", network, "dev", name, "metric", strconv.Itoa(metric)}
		if output, err := routeRunner(args...); err != nil {
			return noop, fmt.Errorf("easytier: add overlay route %s via %s metric %d: %w (%s)", network, name, metric, err, output)
		}
		log.Infoln("[EasyTier] overlay route %s installed on %s metric %d (return path for overlay peers)", network, name, metric)
		return func() {
			if output, err := routeRunner("ip", "route", "del", network, "dev", name, "metric", strconv.Itoa(metric)); err != nil {
				log.Debugln("[EasyTier] remove overlay route %s via %s metric %d failed: %v (%s)", network, name, metric, err, output)
			}
		}, nil
	}
	if runtime.GOOS != "darwin" {
		return noop, nil
	}
	if err := takeOverDarwinRoute(network, name); err != nil {
		return noop, fmt.Errorf("easytier: add overlay route %s via %s: %w", network, name, err)
	}
	log.Infoln("[EasyTier] overlay route %s installed on %s (return path for overlay peers)", network, name)
	return func() { removeDarwinRouteIfOurs(network, name) }, nil
}

// removeDarwinRouteIfOurs 只在路由仍由 name 承载时删除它。
//
// FORK(easytier-tun-dhcp): new-before-old 热替换期间，旧设备的清理与新设备的安装可能
// 针对**同一个网段**（DHCP 冲突重分配只换主机地址）。旧 bridge 的 cleanup 晚于新路由
// 安装运行；若它按网段无脑删除，就会把新设备刚装好的路由删掉 ⇒ overlay 回程进黑洞。
// 所以清理前必须确认 owner 还是自己（这也是 shutdown 与同机另一实例接管时该有的语义）。
func removeDarwinRouteIfOurs(network, name string) {
	if current, held := routeInterfaceFor(network); held && current != name {
		log.Debugln("[EasyTier] keep route %s on %s (no longer ours)", network, current)
		return
	}
	if output, err := routeRunner("route", "-n", "delete", "-net", network, "-interface", name); err != nil {
		log.Debugln("[EasyTier] remove overlay route %s via %s failed: %v (%s)", network, name, err, output)
	}
}

// ensurePinnedRoute 把 tun-routes 的前缀真的 pin 到设备接口上，返回清理函数。
//
// 为什么不能只靠 sing-tun 的 Inet4RouteAddress：那个字段只在 Linux 的 auto-route / redirect
// 规则里被消费，而本 fork 用 AutoRoute=false（绝不抢默认路由），所以两条路都不走 ⇒ 字段等于没设。
// 而 tun-routes 的语义是"这些前缀的包必须从这块设备出去"，两侧内核都不会自己派生（它们不在接口网段里）。
func ensurePinnedRoute(prefix netip.Prefix, address netip.Addr, metric int) (func(), error) {
	noop := func() {}
	if !prefix.IsValid() || !address.IsValid() {
		return noop, nil
	}
	name, err := findInterfaceByAddress(address)
	if err != nil {
		return noop, err
	}
	network := prefix.Masked().String()
	var del []string
	switch runtime.GOOS {
	case "linux":
		if metric <= 0 {
			return noop, nil
		}
		// replace:幂等，设备重建/重启后不会因"已存在"而失败；metric 让同机多实例
		// 对同一前缀的 pin 也能确定优先，而不是按插入顺序。
		if output, err := routeRunner("ip", "route", "replace", network, "dev", name, "metric", strconv.Itoa(metric)); err != nil {
			return noop, fmt.Errorf("easytier: pin route %s via %s metric %d: %w (%s)", network, name, metric, err, output)
		}
		del = []string{"ip", "route", "del", network, "dev", name, "metric", strconv.Itoa(metric)}
	case "darwin":
		// 同 ensureOverlayRoute:已有路由如果指着别的接口，必须夺回来（否则 pin 形同虚设 ✗）。
		if err := takeOverDarwinRoute(network, name); err != nil {
			return noop, fmt.Errorf("easytier: pin route %s via %s: %w", network, name, err)
		}
		del = []string{"route", "-n", "delete", "-net", network, "-interface", name}
	default:
		return noop, nil
	}
	log.Infoln("[EasyTier] pinned route %s installed on %s", network, name)
	if runtime.GOOS == "darwin" {
		// 同 removeDarwinRouteIfOurs:DHCP 同子网换地址时，旧 cleanup 不得删新路由。
		return func() { removeDarwinRouteIfOurs(network, name) }, nil
	}
	return func() {
		if output, err := routeRunner(del...); err != nil {
			log.Debugln("[EasyTier] remove pinned route %s via %s failed: %v (%s)", network, name, err, output)
		}
	}, nil
}

// findInterfaceByAddress 轮询直到某块接口持有该地址。
func findInterfaceByAddress(address netip.Addr) (string, error) {
	deadline := time.Now().Add(overlayRouteAddressWait)
	for {
		if name, ok := interfaceByAddress(address); ok {
			return name, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("easytier: no interface holds %s yet", address)
		}
		time.Sleep(overlayRouteAddressPoll)
	}
}

func interfaceByAddress(address netip.Addr) (string, bool) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", false
	}
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			if err != nil {
				continue
			}
			if prefix.Addr().Unmap() == address.Unmap() {
				return iface.Name, true
			}
		}
	}
	return "", false
}
