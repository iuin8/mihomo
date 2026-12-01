// 运行时下发 proxy-networks。
//
// 背景（2026-10-12 实测 ✓）：`proxy-networks` 写进创建期的 TOML 并**不会**生效 ——
// guest 的 TOML 反序列化路径不调用 `add_proxy_cidr`，只有它的 CLI 与 config-patch RPC
// 那条路径才会（`easytier/src/core.rs` 的 `add_proxy_network_to_config` →
// `peers/route/peer_ospf_route` 的入口）。后果是：本节点公告不出去，对端学不到路由，
// 于是"借某个节点出公网"这件事静默失败。
//
// 这里做一次**对账**：创建期照旧声明（TOML 是权威描述），启动后再用 guest 自己的
// config-patch RPC 应用一次。guest 按 cidr 去重，所以重复应用是幂等的；将来 guest
// 修好 TOML 路径后，这一步退化为无害的 no-op。
//
// FORK(easytier-proxy-networks)
package easytier

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	apiconfig "github.com/easytier/easytier/easytier-go/proto/api/config"
	"github.com/easytier/easytier/easytier-go/proto/common"
)

// configPatcher 是 EasyTier 实例的运行时配置面；*corehost.Instance 天然满足该接口。
type configPatcher interface {
	PatchConfig(ctx context.Context, patch *apiconfig.InstanceConfigPatch) error
}

// ProxyNetworkSpec 是一条 proxy-network：Real 是真实网段，Mapped 非零时表示
// 公告给对端的映射网段（长度必须与 Real 相等）。
type ProxyNetworkSpec struct {
	Real   netip.Prefix
	Mapped netip.Prefix // 零值 = 不映射，公告 Real
}

// ParseProxyNetworkSpecs 解析 `proxy-networks` 条目：`real` 或 `real->mapped`。
// 只接受 IPv4 网段形式（"1.2.3.0/24"），并要求映射前后长度相等。
func ParseProxyNetworkSpecs(networks []string) ([]ProxyNetworkSpec, error) {
	specs := make([]ProxyNetworkSpec, 0, len(networks))
	for _, network := range networks {
		realPart, mappedPart, hasMapped := strings.Cut(network, "->")
		real, err := parseProxyNetworkPrefix(strings.TrimSpace(realPart))
		if err != nil {
			return nil, fmt.Errorf("easytier: proxy-network %q: %w", network, err)
		}
		spec := ProxyNetworkSpec{Real: real}
		if hasMapped {
			mapped, err := parseProxyNetworkPrefix(strings.TrimSpace(mappedPart))
			if err != nil {
				return nil, fmt.Errorf("easytier: proxy-network %q mapped: %w", network, err)
			}
			if mapped.Bits() != real.Bits() {
				return nil, fmt.Errorf("easytier: proxy-network %q: mapped length %d != real length %d", network, mapped.Bits(), real.Bits())
			}
			spec.Mapped = mapped
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

func parseProxyNetworkPrefix(raw string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(raw)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("is not a CIDR: %w", err)
	}
	prefix = prefix.Masked()
	if !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("is not IPv4")
	}
	return prefix, nil
}

// toIpv4Inet 把 IPv4 前缀转成 guest proto 的 Ipv4Inet（网络地址 + 前缀长度）。
func toIpv4Inet(prefix netip.Prefix) *common.Ipv4Inet {
	prefix = prefix.Masked()
	addr := prefix.Addr().As4()
	return &common.Ipv4Inet{
		Address:       &common.Ipv4Addr{Addr: uint32(addr[0])<<24 | uint32(addr[1])<<16 | uint32(addr[2])<<8 | uint32(addr[3])},
		NetworkLength: uint32(prefix.Bits()),
	}
}

func proxyNetworkAddPatches(specs []ProxyNetworkSpec) []*apiconfig.ProxyNetworkPatch {
	patches := make([]*apiconfig.ProxyNetworkPatch, 0, len(specs))
	for _, spec := range specs {
		patch := &apiconfig.ProxyNetworkPatch{
			Action: apiconfig.ConfigPatchAction_ADD,
			Cidr:   toIpv4Inet(spec.Real),
		}
		if spec.Mapped.IsValid() {
			patch.MappedCidr = toIpv4Inet(spec.Mapped)
		}
		patches = append(patches, patch)
	}
	return patches
}

// ParseProxyNetworks 把配置里的 CIDR 字符串转成 guest 的 patch 条目。
// 保留旧签名：`real` 与 `real->mapped` 都接受；映射条目会带上 MappedCidr。
func ParseProxyNetworks(networks []string) ([]*apiconfig.ProxyNetworkPatch, error) {
	specs, err := ParseProxyNetworkSpecs(networks)
	if err != nil {
		return nil, err
	}
	return proxyNetworkAddPatches(specs), nil
}

// ApplyProxyNetworks 让运行中的实例真正公告这些网段。空列表是 no-op，不产生任何 RPC。
//
// 失败会原样返回 —— 用户显式配了 `proxy-networks` 却静默不生效，正是这个字段以前的病，
// 不能再重复一次。调用方（outbound 的 init）据此让出站启动失败并说明原因。
func ApplyProxyNetworks(ctx context.Context, instance configPatcher, networks []string) error {
	if len(networks) == 0 {
		return nil
	}
	if instance == nil {
		return fmt.Errorf("easytier: apply proxy-networks without an instance")
	}
	patches, err := ParseProxyNetworks(networks)
	if err != nil {
		return err
	}
	if err := instance.PatchConfig(ctx, &apiconfig.InstanceConfigPatch{ProxyNetworks: patches}); err != nil {
		return fmt.Errorf("easytier: apply proxy-networks %v: %w", networks, err)
	}
	return nil
}

// ReconcileProxyNetworks 把运行中的实例对齐到 desired：
// managed 里已经不在 desired 的 Real 发 REMOVE，desired 全部发 ADD。
//
// 这是自动公告（LANAnnouncer）唯一允许的 patch 入口：变化时先撤旧 real 再挂新映射，
// 不 Clear —— 避免误删同一实例上其它手动/独立来源的公告。空 desired+空 managed = no-op。
func ReconcileProxyNetworks(ctx context.Context, instance configPatcher, desired, managed []ProxyNetworkSpec) error {
	if instance == nil {
		return fmt.Errorf("easytier: reconcile proxy-networks without an instance")
	}
	desiredReal := make(map[netip.Prefix]struct{}, len(desired))
	for _, spec := range desired {
		desiredReal[spec.Real] = struct{}{}
	}
	patches := make([]*apiconfig.ProxyNetworkPatch, 0, len(desired)+len(managed))
	for _, old := range managed {
		if _, keep := desiredReal[old.Real]; keep {
			continue
		}
		patches = append(patches, &apiconfig.ProxyNetworkPatch{
			Action: apiconfig.ConfigPatchAction_REMOVE,
			Cidr:   toIpv4Inet(old.Real),
		})
	}
	patches = append(patches, proxyNetworkAddPatches(desired)...)
	if len(patches) == 0 {
		return nil
	}
	if err := instance.PatchConfig(ctx, &apiconfig.InstanceConfigPatch{ProxyNetworks: patches}); err != nil {
		return fmt.Errorf("easytier: reconcile proxy-networks (desired %v, managed %v): %w", desired, managed, err)
	}
	return nil
}
