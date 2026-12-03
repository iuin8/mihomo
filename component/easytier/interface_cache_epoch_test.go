package easytier

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	corehost "github.com/easytier/easytier/easytier-go"
	"github.com/easytier/easytier/easytier-go/platform"
	"github.com/easytier/easytier/easytier-go/platform/netstd"
)

// interfaceCacheEpochTOML is a no-TUN/no-bind single-node instance; the test
// only observes the node IP list (the same path peer GetIpList uses).
func interfaceCacheEpochTOML(network, name, ipv4 string, port int) string {
	return fmt.Sprintf(`
instance_name = %q
hostname = %q
ipv4 = %q
listeners = ["tcp://0.0.0.0:%d"]

[network_identity]
network_name = %q
network_secret = "interface-cache-epoch-test"

[flags]
no_tun = true
bind_device = false
`, name, name, ipv4, port, network)
}

func interfaceCacheEpochFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func interfaceCacheEpochIPv4s(t *testing.T, ctx context.Context, inst *corehost.Instance) []string {
	t.Helper()
	info, err := inst.ShowNodeInfo(ctx)
	if err != nil {
		return nil
	}
	var addresses []string
	if info.IpList == nil {
		return nil
	}
	for _, address := range info.IpList.InterfaceIpv4S {
		value := address.GetAddr()
		addresses = append(addresses, fmt.Sprintf("%d.%d.%d.%d", byte(value>>24), byte(value>>16), byte(value>>8), byte(value)))
	}
	return addresses
}

// TestInterfaceAddrCacheFollowsEnvironmentEpoch guards the 2026-12-03 P2
// defect: a host environment update must invalidate the connector interface
// address cache immediately, not after the 60s TTL. Before the fix the node
// IP list keeps the old address for ~60s; the test deadline is 5s.
func TestInterfaceAddrCacheFollowsEnvironmentEpoch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	first := netip.MustParseAddr("192.0.2.10")
	second := netip.MustParseAddr("192.0.2.11")
	snapshot := platform.EnvironmentSnapshot{
		InterfaceIPv4s: []netip.Addr{first},
		LocalIPs:       []netip.Addr{first},
	}
	base := netstd.Services()
	host, err := corehost.New(ctx, corehost.Options{Platform: platform.Services{
		Sockets: base.Sockets, DNS: base.DNS, Environment: base.Environment, Snapshot: snapshot,
	}})
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	defer host.Close(context.Background())

	port := interfaceCacheEpochFreePort(t)
	inst, err := host.CreateInstanceTOML(ctx, "interface-cache-epoch", "", interfaceCacheEpochTOML("interface-cache-epoch", "interface-cache-epoch", "10.144.0.250/24", port))
	if err != nil {
		t.Fatalf("instance: %v", err)
	}
	defer inst.Close(context.Background())
	if err := inst.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}

	waitList := func(want netip.Addr, deadline time.Duration) time.Duration {
		t.Helper()
		started := time.Now()
		for {
			if got := interfaceCacheEpochIPv4s(t, ctx, inst); len(got) == 1 && got[0] == want.String() {
				return time.Since(started)
			}
			if time.Since(started) > deadline {
				t.Fatalf("node IP list did not become [%s] within %s (last=%v)", want, deadline, interfaceCacheEpochIPv4s(t, ctx, inst))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	// Warm the interface address cache with the initial environment snapshot.
	waitList(first, 10*time.Second)
	t.Logf("warmed node IP list with %s", first)

	updated := platform.EnvironmentSnapshot{
		InterfaceIPv4s: []netip.Addr{second},
		LocalIPs:       []netip.Addr{second},
	}
	if err := inst.UpdateEnvironment(ctx, updated); err != nil {
		t.Fatalf("UpdateEnvironment: %v", err)
	}
	latency := waitList(second, 5*time.Second)
	t.Logf("node IP list followed environment update in %s", latency)
}
