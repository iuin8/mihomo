package easytier

import (
	"errors"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"
)

// 接口反查：本机必然持有 127.0.0.1，而未分配的地址必然查不到。
func TestInterfaceByAddress(t *testing.T) {
	if _, ok := interfaceByAddress(netip.MustParseAddr("127.0.0.1")); !ok {
		t.Fatal("loopback address must resolve to an interface")
	}
	if name, ok := interfaceByAddress(netip.MustParseAddr("203.0.113.7")); ok {
		t.Fatalf("unassigned address must not resolve, got %q", name)
	}
}

// 契约：Linux 用显式 metric 装 overlay 路由（不再依赖 proto kernel）；两侧地址没配上都必须报错。
func TestEnsureOverlayRoute(t *testing.T) {
	original := overlayRouteAddressWait
	overlayRouteAddressWait = 50 * time.Millisecond
	t.Cleanup(func() { overlayRouteAddressWait = original })

	if cleanup, err := ensureOverlayRoute(netip.Prefix{}, netip.Addr{}, 1001); err != nil || cleanup == nil {
		t.Fatalf("invalid prefix must be a no-op, got cleanup=%v err=%v", cleanup != nil, err)
	}

	if _, err := ensureOverlayRoute(netip.MustParsePrefix("10.250.99.0/24"), netip.MustParseAddr("203.0.113.7"), 1001); err == nil {
		t.Fatal("must report an error when no interface holds the address")
	}

	if runtime.GOOS != "linux" {
		return
	}
	var calls []string
	previous := routeRunner
	t.Cleanup(func() { routeRunner = previous })
	routeRunner = func(args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		return nil, nil
	}
	cleanup, err := ensureOverlayRoute(netip.MustParsePrefix("10.250.99.0/24"), netip.MustParseAddr("127.0.0.1"), 1001)
	if err != nil {
		t.Fatalf("ensureOverlayRoute: %v", err)
	}
	cleanup()
	if len(calls) != 2 || !strings.Contains(calls[0], "ip route replace 10.250.99.0/24 dev lo metric 1001") ||
		!strings.Contains(calls[1], "ip route del 10.250.99.0/24 dev lo metric 1001") {
		t.Fatalf("unexpected route commands: %v", calls)
	}
}

func TestTunAddressPrefixIsHostRoute(t *testing.T) {
	for _, raw := range []string{"10.144.0.1/24", "192.168.4.10/22"} {
		prefix := tunAddressPrefix(netip.MustParsePrefix(raw))
		if prefix.Bits() != 32 || prefix.Addr() != netip.MustParsePrefix(raw).Addr() {
			t.Fatalf("tunAddressPrefix(%s) = %s, want /32", raw, prefix)
		}
	}
	if got := tunAddressPrefix(netip.MustParsePrefix("2001:db8::1/64")); got.Bits() != 64 {
		t.Fatalf("IPv6 prefix must be unchanged, got %s", got)
	}
}

func TestResolveTunRouteMetric(t *testing.T) {
	prefix := netip.MustParsePrefix("10.250.99.2/24")
	metric, err := ResolveTunRouteMetric(0, prefix)
	if err != nil || metric != DefaultTunRouteMetricBase+2 {
		t.Fatalf("auto metric = %d, %v", metric, err)
	}
	explicit := 42
	metric, err = ResolveTunRouteMetric(explicit, prefix)
	if err != nil || metric != 42 {
		t.Fatalf("explicit metric = %d, %v", metric, err)
	}
	if metric, err := ResolveTunRouteMetric(0, prefix); err != nil || metric != DefaultTunRouteMetricBase+2 {
		t.Fatalf("zero metric must select auto, got %d, %v", metric, err)
	}
	if _, err := ResolveTunRouteMetric(65536, prefix); err == nil {
		t.Fatal("oversized metric must be rejected")
	}
	if _, err := ResolveTunRouteMetric(0, netip.Prefix{}); err == nil {
		t.Fatal("invalid prefix must be rejected")
	}
}

// AC2: DHCP TUN instances validate the explicit metric at construction, when
// the overlay prefix is still unknown.
func TestValidateTunRouteMetric(t *testing.T) {
	for _, valid := range []int{0, 1, 65535} {
		if err := ValidateTunRouteMetric(valid); err != nil {
			t.Fatalf("ValidateTunRouteMetric(%d) = %v, want nil", valid, err)
		}
	}
	for _, invalid := range []int{-1, 65536} {
		if err := ValidateTunRouteMetric(invalid); err == nil {
			t.Fatalf("ValidateTunRouteMetric(%d) must be rejected", invalid)
		}
	}
}

// 契约：tun-routes 的 pin 必须**真的装**。地址还没配上时必须报错——静默成功就是"配了等于没配"，
// 那正是 Inet4RouteAddress 那个坑（AutoRoute=false 时它在任何平台都没有消费者）。
func TestEnsurePinnedRoute(t *testing.T) {
	original := overlayRouteAddressWait
	overlayRouteAddressWait = 50 * time.Millisecond
	t.Cleanup(func() { overlayRouteAddressWait = original })

	// 非 linux/darwin 平台按设计是 no-op。
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("pinned route install is a no-op on %s", runtime.GOOS)
	}

	// 未分配的地址 ⇒ 找不到接口 ⇒ 必须报错，而不是返回一个什么都不做的 cleanup。
	if _, err := ensurePinnedRoute(netip.MustParsePrefix("1.1.1.1/32"), netip.MustParseAddr("203.0.113.7"), 1001); err == nil {
		t.Fatal("must report an error when no interface holds the address")
	}

	// 无效前缀/地址 ⇒ 明确 no-op（不改内核路由表）。
	if cleanup, err := ensurePinnedRoute(netip.Prefix{}, netip.MustParseAddr("127.0.0.1"), 1001); err != nil || cleanup == nil {
		t.Fatalf("invalid prefix must be a no-op, got cleanup=%v err=%v", cleanup != nil, err)
	}

	if runtime.GOOS == "linux" {
		var calls []string
		previous := routeRunner
		t.Cleanup(func() { routeRunner = previous })
		routeRunner = func(args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(args, " "))
			return nil, nil
		}
		cleanup, err := ensurePinnedRoute(netip.MustParsePrefix("198.19.0.0/16"), netip.MustParseAddr("127.0.0.1"), 1001)
		if err != nil {
			t.Fatalf("ensurePinnedRoute: %v", err)
		}
		cleanup()
		if len(calls) != 2 || !strings.Contains(calls[0], "ip route replace 198.19.0.0/16 dev lo metric 1001") ||
			!strings.Contains(calls[1], "ip route del 198.19.0.0/16 dev lo metric 1001") {
			t.Fatalf("unexpected pinned route commands: %v", calls)
		}
	}
}

// ── 2026-10-16:路由**夺回**契约 ✗✓ ─────────────────────────────────────────────
//
// 线上实测:两个节点都往同一个 overlay 网段装路由 ⇒ 先到者占住；后来者的 `route add` 失败、
// 只记一句 Warn 就继续 ⇒ 先到者一停，路由仍指着它的设备，overlay 回程流量进黑洞
// （症状:家侧借网一直 Timeout ✗）。下面这些用例锁住"必须夺回来"与"已经对就一个多余动作都不做"。

// recordRunner 记录调用序列，用于断言行为（真实环境复现这一幕需要 root）。
func recordRunner(t *testing.T, getOutput string, getErr error, failAdd bool) *[]string {
	t.Helper()
	calls := &[]string{}
	previous := routeRunner
	t.Cleanup(func() { routeRunner = previous })
	routeRunner = func(args ...string) ([]byte, error) {
		*calls = append(*calls, strings.Join(args, " "))
		switch {
		case len(args) >= 3 && args[2] == "get":
			return []byte(getOutput), getErr
		case failAdd && len(args) >= 3 && args[2] == "add":
			return []byte("add net 10.144.0.0: gateway utun1026: File exists"), errors.New("exit status 1")
		default:
			return nil, nil
		}
	}
	return calls
}

// 该网段已被**别的**接口占着（今天线上就是这个状态）⇒ 必须先删再装，且指向新设备。
func TestTakeOverDarwinRouteTakesOverFromAnotherInterface(t *testing.T) {
	calls := recordRunner(t, "   route to: 10.144.0.0\ninterface: utun1025\n", nil, false)

	if err := takeOverDarwinRoute("10.250.99.0/24", "utun1026"); err != nil {
		t.Fatalf("takeOverDarwinRoute: %v", err)
	}
	if len(*calls) != 3 ||
		!strings.Contains((*calls)[0], "get") ||
		!strings.Contains((*calls)[1], "delete") ||
		!strings.Contains((*calls)[2], "add") ||
		!strings.Contains((*calls)[2], "-interface utun1026") {
		t.Fatalf("期望 get→delete→add(指向新接口)，实际: %s", strings.Join(*calls, " | "))
	}
}

// 路由已经指向本设备 ⇒ 幂等:只查询，不做任何增删。
func TestTakeOverDarwinRouteIsIdempotent(t *testing.T) {
	calls := recordRunner(t, "interface: utun1026\n", nil, false)

	if err := takeOverDarwinRoute("10.250.99.0/24", "utun1026"); err != nil {
		t.Fatalf("takeOverDarwinRoute: %v", err)
	}
	if len(*calls) != 1 || !strings.Contains((*calls)[0], "get") {
		t.Fatalf("期望只查询一次，实际: %s", strings.Join(*calls, " | "))
	}
}

// 当前没有该网段的路由 ⇒ 直接装，不要先删。
func TestTakeOverDarwinRouteAddsWhenAbsent(t *testing.T) {
	calls := recordRunner(t, "", errors.New("exit status 1"), false)

	if err := takeOverDarwinRoute("10.250.99.0/24", "utun1026"); err != nil {
		t.Fatalf("takeOverDarwinRoute: %v", err)
	}
	if len(*calls) != 2 || !strings.Contains((*calls)[0], "get") || !strings.Contains((*calls)[1], "add") {
		t.Fatalf("期望 get→add，实际: %s", strings.Join(*calls, " | "))
	}
}

// 装不上必须报错（调用方据此记 Warn），不能假装成功。
func TestTakeOverDarwinRouteReportsAddFailure(t *testing.T) {
	recordRunner(t, "", errors.New("exit status 1"), true)

	if err := takeOverDarwinRoute("10.250.99.0/24", "utun1026"); err == nil {
		t.Fatal("期望返回错误，实际 nil")
	}
}

// 解析器要认得 route(8) 的真实输出形状（含前导空格与其它字段）。
func TestRouteInterfaceForParses(t *testing.T) {
	recordRunner(t, "   route to: 10.144.0.0\n  destination: 10.144.0.0\n    interface: utun1025\n", nil, false)

	name, ok := routeInterfaceFor("10.250.99.0/24")
	if !ok || name != "utun1025" {
		t.Fatalf("期望 utun1025/true，实际 %q/%v", name, ok)
	}
}

// recordRunnerFailingAddFor 与 recordRunner 相同，但**只让指向 failInterface 的那条 add 失败**，
// 用来构造"夺回失败"的场景。
func recordRunnerFailingAddFor(t *testing.T, getOutput string, failInterface string) *[]string {
	t.Helper()
	calls := &[]string{}
	previous := routeRunner
	t.Cleanup(func() { routeRunner = previous })
	routeRunner = func(args ...string) ([]byte, error) {
		*calls = append(*calls, strings.Join(args, " "))
		if len(args) >= 3 && args[2] == "get" {
			return []byte(getOutput), nil
		}
		if len(args) >= 3 && args[2] == "add" && strings.Contains(strings.Join(args, " "), "-interface "+failInterface) {
			return []byte("add net 10.144.0.0: gateway " + failInterface + ": File exists"), errors.New("exit status 1")
		}
		return nil, nil
	}
	return calls
}

// 夺回失败时**不做恢复** ✗✓ —— 原来的 owner 按构造是同一个 mihomo 里另一个 easytier 节点
// （或上一代设备）留下的路由，恢复它就是把"路由指向非本节点设备"这个 bug 装回去 ✗。
// 该用例把这个决定钉住:失败后序列只到 add(新,失败) 为止，不得再动内核路由表。
func TestTakeOverDarwinRouteDoesNotRestoreOnFailure(t *testing.T) {
	calls := recordRunnerFailingAddFor(t, "interface: utun1025\n", "utun1026")

	err := takeOverDarwinRoute("10.250.99.0/24", "utun1026")
	if err == nil {
		t.Fatal("夺回失败必须回报错误给调用方（它据此记 Warn）")
	}
	joined := strings.Join(*calls, " | ")
	if len(*calls) != 3 ||
		!strings.Contains((*calls)[0], "get") ||
		!strings.Contains((*calls)[1], "delete") ||
		!strings.Contains((*calls)[2], "-interface utun1026") {
		t.Fatalf("期望 get→delete→add(新,失败) 即止，实际: %s", joined)
	}
}

// FORK(easytier-tun-dhcp): DHCP 同子网换地址 ⇒ new-before-old 热替换。旧 bridge 的
// cleanup 必须只删仍属于自己的路由；路由已被新设备接管时删除会把新路由删掉。
func TestRemoveDarwinRouteIfOursKeepsRouteOwnedByAnotherDevice(t *testing.T) {
	calls := recordRunner(t, "interface: utun1026\n", nil, false)
	removeDarwinRouteIfOurs("10.144.0.0/24", "utun1025")
	if len(*calls) != 1 || !strings.Contains((*calls)[0], "get") {
		t.Fatalf("moved route must only be read, never deleted: %s", strings.Join(*calls, " | "))
	}
}

func TestRemoveDarwinRouteIfOursDeletesOwnRoute(t *testing.T) {
	calls := recordRunner(t, "interface: utun1025\n", nil, false)
	removeDarwinRouteIfOurs("10.144.0.0/24", "utun1025")
	if len(*calls) != 2 ||
		!strings.Contains((*calls)[0], "get") ||
		!strings.Contains((*calls)[1], "delete") ||
		!strings.Contains((*calls)[1], "-interface utun1025") {
		t.Fatalf("expected get->delete for our own route: %s", strings.Join(*calls, " | "))
	}
}
