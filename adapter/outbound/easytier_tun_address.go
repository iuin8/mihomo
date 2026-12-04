//go:build !no_easytier

// FORK(easytier-tun-dhcp): TUN 模式不要求 per-machine 静态 ipv4。
//
// 两种地址来源（SDD: net-connect/research/easytier-tun-auto-address-design.md）：
//   - 静态 ipv4：构造期解析，行为与以前完全一致（AC4 回归红线）；
//   - DHCP（ipv4 为空）：guest 在实例内分配 overlay 地址（先 peer 公告子网，
//     无公告时 ~2 轮后退到 bootstrap 10.126.126.0/24），ShowNodeInfo().Ipv4Addr
//     以 addr/len 上报 —— **guest 是唯一真源**，host TUN 只投影它。
//
// 因此这里有两件事：
//  1. init 时轮询到第一个合法地址（bootstrap ~2-3s；15s deadline）；
//  2. serve() 每 2s 对账；地址变化（bootstrap → peer 子网、DHCP 冲突重分配）
//     时 new-before-old 热替换 TUN/egress（不重启实例）。
//
// 不加 DHCP 事件、不改 guest/wasm/ABI：Instance.Events() 没有 DHCP 变体，
// 轮询 ShowNodeInfo 是唯一观察面（实测 7.1s 从 bootstrap 迁到 peer 子网）。
package outbound

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/metacubex/mihomo/component/easytier"
	"github.com/metacubex/mihomo/log"

	corehost "github.com/easytier/easytier/easytier-go"
)

// tunAddressReconcile 是运行期对账周期。guest 的 DHCP reconcile 在有路由时
// 是 5-10s，2s 足以在地址迁移后一个短窗口内完成 TUN 投影。
const tunAddressReconcile = 2 * time.Second

// 轮询与 deadline 用 var：单测要缩短到毫秒级（仿 tun_route.go 的 overlayRouteAddressWait）。
var (
	tunAddressPollInterval = 250 * time.Millisecond
	tunAddressWaitTimeout  = 15 * time.Second
)

// guestOverlayPrefix 读取 guest 当前的 overlay IPv4 前缀。做成包级变量是测试
// seam（仿 tun_route.go 的 routeRunner）：单测用 fake 覆盖，真实路径走
// ShowNodeInfo（addr/len，与 TunPrefix 的 CIDR 语法天然一致）。
var guestOverlayPrefix = func(ctx context.Context, instance *corehost.Instance) (netip.Prefix, error) {
	info, err := instance.ShowNodeInfo(ctx)
	if err != nil {
		return netip.Prefix{}, err
	}
	return easytier.TunPrefix(info.GetIpv4Addr())
}

// waitGuestTunPrefix 轮询 guest，直到 DHCP 分配出合法的 overlay IPv4 前缀。
// 实例 Start 之后地址不是立刻可用的（bootstrap 实测 ~2-3s），RPC/解析错误在
// 地址就绪前都是瞬态的，所以都只记录在超时错误里。
func waitGuestTunPrefix(ctx context.Context, instance *corehost.Instance) (netip.Prefix, error) {
	deadline := time.NewTimer(tunAddressWaitTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(tunAddressPollInterval)
	defer ticker.Stop()

	var lastErr error
	for {
		prefix, err := guestOverlayPrefix(ctx, instance)
		if err != nil {
			lastErr = err
		} else if prefix.IsValid() && prefix.Addr().Is4() {
			return prefix, nil
		}
		select {
		case <-ctx.Done():
			return netip.Prefix{}, ctx.Err()
		case <-deadline.C:
			return netip.Prefix{}, fmt.Errorf("easytier: guest did not assign a DHCP overlay IPv4 within %s; check that a peer is reachable (last error: %v)", tunAddressWaitTimeout, lastErr)
		case <-ticker.C:
		}
	}
}

// reconcileGuestTunPrefix 对比 guest 当前地址与已安装的 TUN 地址；只有确实变化
// 且新地址可用时才热替换。读取失败/地址暂不可用都只是本 tick 跳过，绝不据此
// 重启实例（DHCP 在冲突/迁移期间可能短暂没有地址）。
func (e *EasyTier) reconcileGuestTunPrefix(instance *corehost.Instance) error {
	if e == nil || e.ctx == nil || e.ctx.Err() != nil {
		return nil
	}
	prefix, err := guestOverlayPrefix(e.ctx, instance)
	if err != nil {
		log.Debugln("[EasyTier](%s) overlay address poll failed: %v", e.Name(), err)
		return nil
	}
	if !prefix.IsValid() || !prefix.Addr().Is4() {
		return nil
	}
	e.mu.Lock()
	current := e.tunPrefix
	e.mu.Unlock()
	if prefix == current {
		return nil
	}
	return e.replaceTunPrefix(instance, prefix)
}

// replaceTunPrefix 用新地址重建 TUN 与 overlay egress（new-before-old）。
//
// 顺序是刻意的：先建新设备（新地址 + 新网段路由），再发布新 egress，再在
// e.mu 下交换字段，最后清旧 egress/关旧 bridge。反过来的话会有一段"宿主栈
// 出向指向旧地址、设备却是新地址"的窗口；旧设备路由也由旧 bridge 的清理函数
// 随后摘除（darwin 的 takeOverDarwinRoute 已在装新路由时夺回同一网段）。
//
// 失败（设备建不出来等）向上返回，由 serve() 变成实例重启原因，走既有
// loop() 的 shutdown+backoff 自愈，绝不留下静默失配。
func (e *EasyTier) replaceTunPrefix(instance *corehost.Instance, prefix netip.Prefix) error {
	metric, err := easytier.ResolveTunRouteMetric(e.option.TunRouteMetric, prefix)
	if err != nil {
		return err
	}
	bridge, err := easytier.StartTunBridge(e.ctx, easytier.TunDeviceOptions{
		Prefix:    prefix,
		MTU:       e.option.MTU,
		Routes:    e.tunRoutes,
		Metric:    metric,
		MetricSet: e.option.TunRouteMetric != 0,
	}, instance)
	if err != nil {
		return fmt.Errorf("easytier: rebuild TUN for overlay address %s: %w", prefix, err)
	}
	egress := easytier.NewPlaneEgress(e.ctx, instance, prefix)
	easytier.PublishOverlayEgress(egress)

	e.mu.Lock()
	previous := e.tunPrefix
	oldBridge, oldEgress := e.tunBridge, e.overlayEgress
	e.tunBridge, e.overlayEgress, e.tunPrefix = bridge, egress, prefix
	e.mu.Unlock()

	easytier.ClearOverlayEgress(oldEgress)
	if oldBridge != nil {
		_ = oldBridge.Close()
	}
	log.Infoln("[EasyTier](%s) overlay address changed %s -> %s; TUN rebuilt", e.Name(), previous, prefix)
	return nil
}
