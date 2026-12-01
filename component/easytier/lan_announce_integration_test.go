// FORK(easytier-lan-announce): 行为集成测试（默认 skip）。
//
// 需要真实 overlay 才能验证「patch 后对端路由表含 mapped」。为避免把网络标识/地址/secret
// 写进仓库，全部由环境变量提供：
//
//	EASYTIER_IT_SECRET     overlay network secret
//	EASYTIER_IT_NETWORK    overlay network name (default example-overlay)
//	EASYTIER_IT_PEER       rendezvous peer URI (e.g. tcp://host:11010)
//	EASYTIER_IT_REAL_CIDR  真实 LAN 前缀（长度 >= 16）
//	EASYTIER_IT_IP_A       出口节点 overlay IPv4/24
//	EASYTIER_IT_IP_B       对端节点 overlay IPv4/24
//
// 本地跑法示例（secret 只在本机环境里）：
//
//	EASYTIER_IT_SECRET=... EASYTIER_IT_PEER=tcp://... EASYTIER_IT_REAL_CIDR=192.168.4.0/22 \
//	EASYTIER_IT_IP_A=10.144.0.9/24 EASYTIER_IT_IP_B=10.144.0.10/24 \
//	go test ./component/easytier -run TestLANAnnounceIntegration -v
package easytier

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"testing"
	"time"

	corehost "github.com/easytier/easytier/easytier-go"
)

func TestLANAnnounceIntegration(t *testing.T) {
	secret := os.Getenv("EASYTIER_IT_SECRET")
	network := os.Getenv("EASYTIER_IT_NETWORK")
	if network == "" {
		network = "example-overlay"
	}
	peer := os.Getenv("EASYTIER_IT_PEER")
	realCIDR := os.Getenv("EASYTIER_IT_REAL_CIDR")
	ipA := os.Getenv("EASYTIER_IT_IP_A")
	ipB := os.Getenv("EASYTIER_IT_IP_B")
	if secret == "" || peer == "" || realCIDR == "" || ipA == "" || ipB == "" {
		t.Skip("integration: set EASYTIER_IT_SECRET/PEER/REAL_CIDR/IP_A/IP_B to run")
	}
	real := netip.MustParsePrefix(realCIDR)
	base := netip.MustParsePrefix(DefaultMappedPrefix)
	mapped, err := MapLANPrefix(real, base)
	if err != nil {
		t.Fatalf("MapLANPrefix: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	hostA, err := corehost.New(ctx, corehost.Options{})
	if err != nil {
		t.Fatalf("host A: %v", err)
	}
	defer hostA.Close(context.Background())
	instA, err := hostA.CreateInstanceTOML(ctx, "it-announce-exit", "", integrationTOML(network, "it-announce-exit", "it-exit", ipA, secret, peer))
	if err != nil {
		t.Fatalf("instance A: %v", err)
	}
	defer instA.Close(context.Background())
	if err := instA.Start(ctx); err != nil {
		t.Fatalf("start A: %v", err)
	}
	if err := ReconcileProxyNetworks(ctx, instA, []ProxyNetworkSpec{{Real: real, Mapped: mapped}}, nil); err != nil {
		t.Fatalf("patch mapped proxy network: %v", err)
	}

	hostB, err := corehost.New(ctx, corehost.Options{})
	if err != nil {
		t.Fatalf("host B: %v", err)
	}
	defer hostB.Close(context.Background())
	instB, err := hostB.CreateInstanceTOML(ctx, "it-announce-peer", "", integrationTOML(network, "it-announce-peer", "it-peer", ipB, secret, peer))
	if err != nil {
		t.Fatalf("instance B: %v", err)
	}
	defer instB.Close(context.Background())
	if err := instB.Start(ctx); err != nil {
		t.Fatalf("start B: %v", err)
	}

	deadline := time.Now().Add(45 * time.Second)
	for {
		routes, routeErr := instB.ListRoute(ctx)
		if routeErr == nil {
			for _, route := range routes {
				for _, cidr := range route.ProxyCidrs {
					if cidr == mapped.String() {
						t.Logf("PASS: peer %q learned %s (route peer_id=%d host=%s)", route.Hostname, mapped, route.PeerId, route.Hostname)
						return
					}
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("peer did not learn mapped prefix %s within 45s (last err: %v)", mapped, routeErr)
		}
		time.Sleep(2 * time.Second)
	}
}

func integrationTOML(network, name, hostname, ipv4, secret, peer string) string {
	return fmt.Sprintf(`instance_name = %q
hostname = %q
ipv4 = %q
listeners = []
stun_servers_v6 = []

[network_identity]
network_name = %q
network_secret = %q

[[peer]]
uri = %q

[flags]
no_tun = true
bind_device = false
`, network, name, hostname, ipv4, secret, peer)
}
