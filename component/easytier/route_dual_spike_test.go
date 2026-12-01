package easytier

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

type blockingSpikePlane struct{ ctx context.Context }

func (p blockingSpikePlane) SendPacket(context.Context, []byte) error { return nil }
func (p blockingSpikePlane) ReceivePacket(ctx context.Context) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func routeOutput(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", "ip -4 route show | grep 10.250.99; echo ---; ip route get 10.250.99.6").CombinedOutput()
	if err != nil {
		t.Fatalf("ip route: %v (%s)", err, out)
	}
	return string(out)
}

// TestDualTunRouteDeterminism is the real three-sing-tun-instance behavior
// test (Linux root, default skip). It verifies: no proto-kernel route,
// deterministic metrics 1001/1002/1030, the lowest metric always wins, and
// the winner is unchanged when instances are recreated in reverse order.
func TestDualTunRouteDeterminism(t *testing.T) {
	if os.Getenv("EASYTIER_TUN_ROUTE_IT") != "1" {
		t.Skip("set EASYTIER_TUN_ROUTE_IT=1 and run as root on linux")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("requires linux root")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	plane := blockingSpikePlane{ctx: ctx}
	makeBridge := func(ip string) *TunBridge {
		bridge, err := StartTunBridge(ctx, TunDeviceOptions{Prefix: netip.MustParsePrefix(ip)}, plane)
		if err != nil {
			t.Fatalf("start tun %s: %v", ip, err)
		}
		time.Sleep(500 * time.Millisecond)
		return bridge
	}
	check := func(stage string, wantMetrics ...string) {
		routes := routeOutput(t)
		t.Logf("%s routes:\n%s", stage, routes)
		if strings.Contains(routes, "proto kernel") {
			t.Fatalf("%s: proto kernel route must not exist: %s", stage, routes)
		}
		for _, metric := range wantMetrics {
			if !strings.Contains(routes, "metric "+metric) {
				t.Fatalf("%s: missing metric %s: %s", stage, metric, routes)
			}
		}
		if !strings.Contains(routes, "10.250.99.1") {
			t.Fatalf("%s: lower metric .1 must win: %s", stage, routes)
		}
	}

	a := makeBridge("10.250.99.1/24")
	check("single", "1001")
	b := makeBridge("10.250.99.2/24")
	c := makeBridge("10.250.99.30/24")
	check("start A then B then C", "1001", "1002", "1030")
	_ = a.Close()
	_ = b.Close()
	_ = c.Close()
	time.Sleep(300 * time.Millisecond)

	c2 := makeBridge("10.250.99.30/24")
	b2 := makeBridge("10.250.99.2/24")
	a2 := makeBridge("10.250.99.1/24")
	check("start C then B then A", "1001", "1002", "1030")
	_ = a2.Close()
	_ = b2.Close()
	_ = c2.Close()
	fmt.Println("route determinism PASS")
}
