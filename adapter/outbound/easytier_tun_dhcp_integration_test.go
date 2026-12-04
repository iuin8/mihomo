//go:build integration && !no_easytier

// FORK(easytier-tun-dhcp): root-gated end-to-end acceptance for the DHCP TUN
// address (AC5/AC6 of net-connect/research/easytier-tun-auto-address-design.md).
//
// Requires a real TUN device; run explicitly as root, e.g.
//
//	sudo go test -tags integration ./adapter/outbound -run TestTunDHCP -v
//
// It must fail (not skip) when the device cannot be created, same gate as
// component/easytier/tun_bridge_integration_test.go.
package outbound

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	C "github.com/metacubex/mihomo/constant"

	corehost "github.com/easytier/easytier/easytier-go"
	"github.com/easytier/easytier/easytier-go/platform"
	"github.com/easytier/easytier/easytier-go/platform/netstd"
)

func tunDHCPFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// staticNodeTOML is the A-side anchor: a static overlay address on a local listener.
func staticNodeTOML(network, secret, ipv4 string, port int) string {
	return fmt.Sprintf(`
instance_name = "tun-dhcp-it-a"
hostname = "tun-dhcp-it-a"
ipv4 = %q
listeners = ["tcp://127.0.0.1:%d"]

[network_identity]
network_name = %q
network_secret = %q

[flags]
no_tun = true
bind_device = false
`, ipv4, port, network, secret)
}

func startStaticNode(t *testing.T, network, secret string, ipv4 string, port int) (*corehost.Host, *corehost.Instance) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	base := netstd.Services()
	host, err := corehost.New(ctx, corehost.Options{Platform: platform.Services{Sockets: base.Sockets, DNS: base.DNS, Environment: base.Environment}})
	if err != nil {
		t.Fatalf("static host: %v", err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	instance, err := host.CreateInstanceTOML(ctx, "tun-dhcp-it-a", "", staticNodeTOML(network, secret, ipv4, port))
	if err != nil {
		t.Fatalf("static instance: %v", err)
	}
	t.Cleanup(func() { _ = instance.Close(context.Background()) })
	if err := instance.Start(ctx); err != nil {
		t.Fatalf("static start: %v", err)
	}
	return host, instance
}

// interfaceAddresses maps interface name -> IPv4 addresses.
func interfaceAddresses(t *testing.T) map[string][]netip.Prefix {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("net.Interfaces: %v", err)
	}
	out := make(map[string][]netip.Prefix, len(interfaces))
	for _, iface := range interfaces {
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err == nil && prefix.Addr().Is4() {
				out[iface.Name] = append(out[iface.Name], prefix)
			}
		}
	}
	return out
}

func interfaceHolding(t *testing.T, address netip.Addr) string {
	t.Helper()
	name, _ := interfaceHoldingAddress(t, address)
	return name
}

func interfaceHoldingAddress(t *testing.T, address netip.Addr) (string, netip.Prefix) {
	t.Helper()
	for name, prefixes := range interfaceAddresses(t) {
		for _, prefix := range prefixes {
			if prefix.Addr() == address {
				return name, prefix
			}
		}
	}
	return "", netip.Prefix{}
}

// waitInterfaceHoldingAddress allows for the device address becoming visible
// shortly after the TUN is created (tun_route.go polls for the same reason).
func waitInterfaceHoldingAddress(t *testing.T, address netip.Addr, timeout time.Duration) (string, netip.Prefix) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if name, prefix := interfaceHoldingAddress(t, address); name != "" {
			return name, prefix
		}
		if time.Now().After(deadline) {
			t.Fatalf("no interface holds %s within %s", address, timeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitRouteDeviceFor allows for the overlay route to be installed by the
// bridge goroutine after StartTunBridge returns.
func waitRouteDeviceFor(t *testing.T, network netip.Prefix, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if route := routeDeviceFor(t, network); route == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not routed via %q within %s", network, want, timeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitAddressGone allows the old bridge cleanup to run after the swap.
func waitAddressGone(t *testing.T, address netip.Addr, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if holder := interfaceHolding(t, address); holder == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("old address %s is still held after %s", address, timeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// routeDeviceFor returns the device currently carrying network (e.g. 10.199.0.0/24).
func routeDeviceFor(t *testing.T, network netip.Prefix) string {
	t.Helper()
	if runtime.GOOS == "darwin" {
		output, err := exec.Command("route", "-n", "get", "-net", network.Masked().String()).CombinedOutput()
		if err != nil {
			return ""
		}
		for _, line := range strings.Split(string(output), "\n") {
			if name, ok := strings.CutPrefix(strings.TrimSpace(line), "interface:"); ok {
				return strings.TrimSpace(name)
			}
		}
		return ""
	}
	probe := network.Masked().Addr().Next()
	output, err := exec.Command("ip", "route", "get", probe.String()).CombinedOutput()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(output))
	for index, field := range fields {
		if field == "dev" && index+1 < len(fields) {
			return fields[index+1]
		}
	}
	return ""
}

func proxyTunPrefix(proxy *EasyTier) netip.Prefix {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return proxy.tunPrefix
}

func proxyInstanceID(proxy *EasyTier) string {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return proxy.instanceID
}

func waitPrefixIn(t *testing.T, ctx context.Context, proxy *EasyTier, network netip.Prefix, timeout time.Duration) netip.Prefix {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		prefix := proxyTunPrefix(proxy)
		if prefix.IsValid() && network.Contains(prefix.Addr()) {
			return prefix
		}
		if time.Now().After(deadline) {
			t.Fatalf("TUN prefix did not move into %s within %s (last %s)", network, timeout, prefix)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context ended while waiting for %s: %v", network, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// AC5: a DHCP tun node joining a static anchor gets the anchor's overlay subnet,
// the TUN holds it as /32 and the overlay route follows that device.
func TestTunDHCPJoinsStaticAnchor(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root/CAP_NET_ADMIN to create a TUN device; run with sudo")
	}
	C.SetHomeDir(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	network := fmt.Sprintf("tun-dhcp-it-%d", time.Now().UnixNano())
	secret := "tun-dhcp-it-secret"
	port := tunDHCPFreePort(t)
	startStaticNode(t, network, secret, "10.199.0.1/24", port)

	proxy, err := NewEasyTier(EasyTierOption{
		Name:          "et-dhcp-it",
		NetworkName:   network,
		NetworkSecret: secret,
		Peers:         []string{fmt.Sprintf("tcp://127.0.0.1:%d", port)},
		StateDir:      "et-dhcp-it-state",
		Tun:           true,
	})
	if err != nil {
		t.Fatalf("NewEasyTier: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	if err := proxy.ensureStarted(ctx); err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}

	prefix := waitPrefixIn(t, ctx, proxy, netip.MustParsePrefix("10.199.0.0/24"), 60*time.Second)
	if prefix.Bits() != 24 {
		t.Fatalf("overlay prefix = %s, want a /24 from the anchor", prefix)
	}
	name, onDevice := waitInterfaceHoldingAddress(t, prefix.Addr(), 10*time.Second)
	if onDevice.Bits() != 32 {
		t.Fatalf("TUN address %s is /%d, want /32 device address", onDevice, onDevice.Bits())
	}
	waitRouteDeviceFor(t, netip.MustParsePrefix("10.199.0.0/24"), name, 10*time.Second)
	t.Logf("PASS AC5: iface=%s addr=%s route=10.199.0.0/24 dev %s instance_id=%s", name, onDevice, name, proxyInstanceID(proxy))
}

// AC6: a node that bootstrapped on 10.126.126.0/24 must migrate to the peer's
// 10.198.0.0/24, swapping the host TUN in place (no instance restart).
func TestTunDHCPMigratesToPeerSubnet(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("needs root/CAP_NET_ADMIN to create a TUN device; run with sudo")
	}
	C.SetHomeDir(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	network := fmt.Sprintf("tun-dhcp-it-%d", time.Now().UnixNano())
	secret := "tun-dhcp-it-secret"
	port := tunDHCPFreePort(t) // nothing listens here until A starts

	proxy, err := NewEasyTier(EasyTierOption{
		Name:          "et-dhcp-it",
		NetworkName:   network,
		NetworkSecret: secret,
		Peers:         []string{fmt.Sprintf("tcp://127.0.0.1:%d", port)},
		StateDir:      "et-dhcp-it-state",
		Tun:           true,
	})
	if err != nil {
		t.Fatalf("NewEasyTier: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	if err := proxy.ensureStarted(ctx); err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}
	bootstrap := waitPrefixIn(t, ctx, proxy, netip.MustParsePrefix("10.126.126.0/24"), 60*time.Second)
	oldName, oldDevice := waitInterfaceHoldingAddress(t, bootstrap.Addr(), 10*time.Second)
	if oldDevice.Bits() != 32 {
		t.Fatalf("bootstrap address %s is /%d, want /32 device address", oldDevice, oldDevice.Bits())
	}
	instanceID := proxyInstanceID(proxy)
	if instanceID == "" {
		t.Fatal("instance id is empty")
	}
	t.Logf("bootstrap: iface=%s addr=%s instance_id=%s; starting static anchor 10.198.0.1/24", oldName, oldDevice, instanceID)

	startStaticNode(t, network, secret, "10.198.0.1/24", port)

	migrated := waitPrefixIn(t, ctx, proxy, netip.MustParsePrefix("10.198.0.0/24"), 90*time.Second)
	newName, newDevice := waitInterfaceHoldingAddress(t, migrated.Addr(), 10*time.Second)
	if newDevice.Bits() != 32 {
		t.Fatalf("migrated address %s is /%d, want /32 device address", newDevice, newDevice.Bits())
	}
	if newName == oldName {
		t.Fatalf("TUN device was not rebuilt (still %s)", newName)
	}
	waitAddressGone(t, bootstrap.Addr(), 10*time.Second)
	waitRouteDeviceFor(t, netip.MustParsePrefix("10.198.0.0/24"), newName, 10*time.Second)
	if got := proxyInstanceID(proxy); got != instanceID {
		t.Fatalf("instance restarted during address migration (%s -> %s)", instanceID, got)
	}
	t.Logf("PASS AC6: %s/%s -> %s/%s, route dev %s, instance_id unchanged", oldName, bootstrap, newName, migrated, newName)
}
