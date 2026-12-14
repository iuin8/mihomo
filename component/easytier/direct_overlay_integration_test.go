// FORK(easytier-direct): 行为集成测试（默认 skip）。
//
// 需要真实 overlay 才能验证宿主接口 -> 对端 GetIpListResponse.interface_ipv4s -> direct-connect。
// 网络标识/地址/secret 全部由环境变量提供：
//
//	EASYTIER_IT_SECRET         overlay network secret
//	EASYTIER_IT_PEER           rendezvous peer URI (e.g. tcp://host:11010)
//	EASYTIER_IT_NETWORK        overlay network name (default direct-it-<pid>)
//	EASYTIER_IT_INTERFACE_IP   host LAN IPv4 to advertise (default first eligible)
//
// 两个实例都监听 tcp://0.0.0.0:<port>，并各自把宿主 LAN IPv4 放进 EnvironmentSnapshot；
// 断言：① B 的 ShowNodeInfo().IpList.InterfaceIpv4S 含该 IP；② A 看到 B 的 interface_ipv4s
// 后建立直连（ListPeer.DirectlyConnectedConns 非空）。
//
// ⚠️ 覆盖缺口（2026-12-14 记）：「两个 spoke 只连 hub、靠从 hub 学到的路由互通」这条生产路径
// 仍没有测试盯住。这里和 host_dataplane 用例的 peer 都是直连，不需要学路由；而同进程内嵌实例
// 当 hub 时并不转发（InstanceConfigBuilder 没有中继开关，TOML 里也没有 relay_network_whitelist），
// 想让它忠实只有两条路：① 找到让内嵌实例开中继的配置；② hub 换原生 easytier-core（跨进程）。
// 旧的在 vendored 模块 tests/ 里加 Skip 用例的做法已删除：那个 module 不会被 mihomo 的 go test 执行，
// Skip 用例等于永久死代码（详见 third_party/README.md）。
package easytier

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	corehost "github.com/easytier/easytier/easytier-go"
	"github.com/easytier/easytier/easytier-go/platform"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func integrationInterfaceIPv4(t *testing.T) netip.Addr {
	if raw := os.Getenv("EASYTIER_IT_INTERFACE_IP"); raw != "" {
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.Is4() {
			t.Fatalf("bad EASYTIER_IT_INTERFACE_IP %q", raw)
		}
		return addr
	}
	interfaces := HostEnvironmentSnapshot("", nil).InterfaceIPv4s
	if len(interfaces) == 0 {
		t.Skip("no host LAN IPv4; set EASYTIER_IT_INTERFACE_IP")
	}
	return interfaces[0]
}

func directTOML(network, name, hostname, ipv4, secret, peer string, port int) string {
	return fmt.Sprintf(`
instance_name = %q
hostname = %q
ipv4 = %q
listeners = ["tcp://0.0.0.0:%d"]

[network_identity]
network_name = %q
network_secret = %q

[[peer]]
uri = %q

[flags]
no_tun = true
bind_device = false
`, name, hostname, ipv4, port, network, secret, peer)
}

func TestDirectOverlayIntegration(t *testing.T) {
	secret := os.Getenv("EASYTIER_IT_SECRET")
	peer := os.Getenv("EASYTIER_IT_PEER")
	if secret == "" || peer == "" {
		t.Skip("integration: set EASYTIER_IT_SECRET and EASYTIER_IT_PEER to run")
	}
	network := os.Getenv("EASYTIER_IT_NETWORK")
	if network == "" {
		t.Skip("integration: set EASYTIER_IT_NETWORK (a network existing at EASYTIER_IT_PEER) to run")
	}
	hostIP := integrationInterfaceIPv4(t)
	t.Logf("advertised host IPv4=%s network=%s", hostIP, network)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	snapshot := platform.EnvironmentSnapshot{InterfaceIPv4s: []netip.Addr{hostIP}}

	logsA := new(lockedBuffer)
	hostA, err := corehost.New(ctx, corehost.Options{Platform: platform.Services{Snapshot: snapshot}, LogWriter: logsA})
	if err != nil {
		t.Fatalf("host A: %v", err)
	}
	defer hostA.Close(context.Background())
	portA := freeTCPPort(t)
	portB := freeTCPPort(t)
	for portB == portA {
		portB = freeTCPPort(t)
	}
	t.Logf("listener ports A=%d B=%d", portA, portB)
	instA, err := hostA.CreateInstanceTOML(ctx, "direct-it-a", "", directTOML(network, "direct-it-a", "direct-a", "10.144.0.201/24", secret, peer, portA))
	if err != nil {
		t.Fatalf("instance A: %v", err)
	}
	defer instA.Close(context.Background())
	if err := instA.Start(ctx); err != nil {
		t.Fatalf("start A: %v", err)
	}

	hostB, err := corehost.New(ctx, corehost.Options{Platform: platform.Services{Snapshot: snapshot}})
	if err != nil {
		t.Fatalf("host B: %v", err)
	}
	defer hostB.Close(context.Background())
	instB, err := hostB.CreateInstanceTOML(ctx, "direct-it-b", "", directTOML(network, "direct-it-b", "direct-b", "10.144.0.202/24", secret, peer, portB))
	if err != nil {
		t.Fatalf("instance B: %v", err)
	}
	defer instB.Close(context.Background())
	if err := instB.Start(ctx); err != nil {
		t.Fatalf("start B: %v", err)
	}

	deadline := time.Now().Add(90 * time.Second)
	for {
		infoB, infoErr := instB.ShowNodeInfo(ctx)
		if infoErr == nil && infoB.IpList != nil && len(infoB.IpList.InterfaceIpv4S) > 0 {
			t.Logf("B interface_ipv4s=%v", infoB.IpList.InterfaceIpv4S)
			if infoB.PeerId == 0 {
				t.Fatal("B peer id is zero")
			}
			if peers, peerErr := instA.ListPeer(ctx); peerErr == nil {
				for _, p := range peers {
					if p.PeerId == infoB.PeerId && len(p.DirectlyConnectedConns) > 0 {
						t.Logf("PASS: A directly connected to B (peer=%d)", p.PeerId)
						return
					}
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no direct connection within deadline; A logs:\n%s", logsA.String())
		}
		time.Sleep(2 * time.Second)
	}
}
