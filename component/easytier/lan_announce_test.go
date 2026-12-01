package easytier

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metacubex/mihomo/component/dialer"
	"github.com/metacubex/mihomo/component/iface"
)

func TestParseAutoMappedBase(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "10.146.0.0/16", false},
		{"10.146.0.0/16", "10.146.0.0/16", false},
		{"10.146.7.9/16", "10.146.0.0/16", false},
		{"10.146.0.0/24", "", true},
		{"::/16", "", true},
		{"10.144.0.0/16", "", true}, // overlaps overlay 10.144.0.0/24
		{"not-a-cidr", "", true},
	}
	for _, tt := range tests {
		got, err := ParseAutoMappedBase(tt.in)
		if tt.wantErr {
			if err == nil {
				t.Fatalf("ParseAutoMappedBase(%q) = %s, want error", tt.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseAutoMappedBase(%q): %v", tt.in, err)
		}
		if got.String() != tt.want {
			t.Fatalf("ParseAutoMappedBase(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}

func TestMapLANPrefix(t *testing.T) {
	base := netip.MustParsePrefix(DefaultMappedPrefix)
	tests := []struct {
		real    string
		want    string
		wantErr bool
	}{
		{"192.168.4.0/22", "10.146.0.0/22", false},
		{"192.168.6.193/22", "10.146.0.0/22", false},
		{"192.168.31.0/24", "10.146.0.0/24", false},
		{"172.16.0.0/16", "10.146.0.0/16", false},
		{"10.0.4.0/31", "10.146.0.0/31", false}, // SDD 只约束 >=16
		{"172.16.0.0/15", "", true},
		{"10.146.0.0/16", "", true},
	}
	for _, tt := range tests {
		got, err := MapLANPrefix(netip.MustParsePrefix(tt.real), base)
		if tt.wantErr {
			if err == nil {
				t.Fatalf("MapLANPrefix(%s) = %s, want error", tt.real, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("MapLANPrefix(%s): %v", tt.real, err)
		}
		if got.String() != tt.want {
			t.Fatalf("MapLANPrefix(%s) = %s, want %s", tt.real, got, tt.want)
		}
	}
	if _, err := MapLANPrefix(netip.MustParsePrefix("192.168.4.0/22"), netip.MustParsePrefix("10.146.0.0/24")); err == nil {
		t.Fatal("MapLANPrefix with non-/16 base must fail")
	}
}

func TestUsableLANPrefix(t *testing.T) {
	base := netip.MustParsePrefix(DefaultMappedPrefix)
	exclude := []netip.Prefix{netip.MustParsePrefix("10.8.0.0/16")}
	tests := []struct {
		prefix string
		skip   bool
	}{
		{"127.0.0.1/8", true},
		{"169.254.3.4/16", true},
		{"10.144.0.8/24", true},
		{"10.0.4.0/8", true},
		{"10.146.1.0/24", true},
		{"10.8.9.0/24", true},
		{"192.168.4.0/22", false},
		{"192.168.31.0/24", false},
	}
	for _, tt := range tests {
		reason := usableLANPrefix(netip.MustParsePrefix(tt.prefix), DefaultLANMinPrefix, base, exclude)
		if got := reason != ""; got != tt.skip {
			t.Fatalf("usableLANPrefix(%s) = %q, want skip=%v", tt.prefix, reason, tt.skip)
		}
	}
}

func TestLANInterfaceExcluded(t *testing.T) {
	excluded := []string{"lo0", "lo", "utun1024", "tun0", "utun0", "tap0", "Meta", "easytier0", "docker0", "br-abc", "veth1", "tailscale0", "wg0"}
	for _, name := range excluded {
		if !lanInterfaceExcluded(name) {
			t.Fatalf("lanInterfaceExcluded(%q) = false, want true", name)
		}
	}
	if lanInterfaceExcluded("en0") {
		t.Fatal("lanInterfaceExcluded(en0) = true, want false")
	}
}

func fakeInterface(name string, up bool, prefixes ...string) *iface.Interface {
	i := &iface.Interface{Name: name}
	if up {
		i.Flags |= net.FlagUp
	}
	for _, prefix := range prefixes {
		i.Addresses = append(i.Addresses, netip.MustParsePrefix(prefix))
	}
	return i
}

func TestDefaultDetectorSelection(t *testing.T) {
	oldDefault := dialer.DefaultInterface.Load()
	defer dialer.DefaultInterface.Store(oldDefault)
	dialer.DefaultInterface.Store("")

	interfaces := map[string]*iface.Interface{
		"lo0":       fakeInterface("lo0", true, "127.0.0.1/8"),
		"utun1024":  fakeInterface("utun1024", true, "198.18.0.1/30"),
		"en0":       fakeInterface("en0", true, "192.168.6.193/22", "fe80::1/64"),
		"en1":       fakeInterface("en1", true, "192.168.77.1/24"),
		"bridge100": fakeInterface("bridge100", true, "192.168.64.1/24"),
	}
	list := func() (map[string]*iface.Interface, error) { return interfaces, nil }
	base := netip.MustParsePrefix(DefaultMappedPrefix)

	detector := &DefaultDetector{Base: base, MinPrefix: DefaultLANMinPrefix, listInterfaces: list, defaultRouteAddr: func() netip.Addr {
		return netip.MustParseAddr("192.168.6.193")
	}}
	if got, err := detector.Detect(context.Background()); err != nil || got.String() != "192.168.4.0/22" {
		t.Fatalf("default-route detect = %s, %v", got, err)
	}

	// 显式接口优先；配错是硬错误（不静默换接口）。
	detector.Interface = "en1"
	if got, err := detector.Detect(context.Background()); err != nil || got.String() != "192.168.77.0/24" {
		t.Fatalf("explicit interface detect = %s, %v", got, err)
	}
	detector.Interface = "en9"
	if _, err := detector.Detect(context.Background()); err == nil {
		t.Fatal("missing explicit interface must fail, not fall back")
	}

	// interface-name（FallbackInterface）优先于默认路由。
	detector.Interface = ""
	detector.FallbackInterface = "en1"
	detector.defaultRouteAddr = func() netip.Addr { return netip.MustParseAddr("198.18.0.1") }
	if got, err := detector.Detect(context.Background()); err != nil || got.String() != "192.168.77.0/24" {
		t.Fatalf("interface-name detect = %s, %v", got, err)
	}

	// 没有 interface-name、默认路由指向被排除的 utun 时，回退到可用物理接口。
	detector.FallbackInterface = ""
	if got, err := detector.Detect(context.Background()); err != nil || got.String() != "192.168.4.0/22" {
		t.Fatalf("fallback detect = %s, %v", got, err)
	}

	// 全部接口被排除 ⇒ 报错（不能静默公告 127/utun）。
	detector.listInterfaces = func() (map[string]*iface.Interface, error) {
		return map[string]*iface.Interface{"lo0": interfaces["lo0"], "utun1024": interfaces["utun1024"]}, nil
	}
	if _, err := detector.Detect(context.Background()); err == nil {
		t.Fatal("detect with no eligible interface must fail")
	}
}

type fakeDetector struct {
	mu     sync.Mutex
	prefix netip.Prefix
	err    error
	calls  int
}

func (f *fakeDetector) Detect(context.Context) (netip.Prefix, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.prefix, f.err
}

func (f *fakeDetector) set(prefix string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prefix = netip.MustParsePrefix(prefix)
	f.err = nil
}

type announceCall struct {
	desired []ProxyNetworkSpec
	managed []ProxyNetworkSpec
}

func TestLANAnnouncerLifecycle(t *testing.T) {
	detector := &fakeDetector{prefix: netip.MustParsePrefix("192.168.4.0/22")}
	calls := make(chan announceCall, 8)
	announcer := NewLANAnnouncer(LANAnnounceOptions{
		Detector: detector,
		Base:     netip.MustParsePrefix(DefaultMappedPrefix),
		Interval: 20 * time.Millisecond,
		Debounce: 10 * time.Millisecond,
		Apply: func(_ context.Context, desired, managed []ProxyNetworkSpec) error {
			calls <- announceCall{desired: desired, managed: managed}
			return nil
		},
	})
	announcer.Start(context.Background())
	defer announcer.Stop()

	first := receiveAnnounce(t, calls)
	if len(first.desired) != 1 || first.desired[0].Real.String() != "192.168.4.0/22" || first.desired[0].Mapped.String() != "10.146.0.0/22" || len(first.managed) != 0 {
		t.Fatalf("first announce = %+v", first)
	}
	real, mapped, ok := announcer.Current()
	if !ok || real.String() != "192.168.4.0/22" || mapped.String() != "10.146.0.0/22" {
		t.Fatalf("Current = %s %s %v", real, mapped, ok)
	}

	// 同值 no-op。
	time.Sleep(150 * time.Millisecond)
	select {
	case extra := <-calls:
		t.Fatalf("idempotent tick announced again: %+v", extra)
	default:
	}

	// 变化：去抖后 Remove 旧 real + Add 新映射。
	detector.set("10.0.7.0/24")
	change := receiveAnnounce(t, calls)
	if len(change.managed) != 1 || change.managed[0].Real.String() != "192.168.4.0/22" {
		t.Fatalf("change managed = %+v", change.managed)
	}
	if len(change.desired) != 1 || change.desired[0].Real.String() != "10.0.7.0/24" || change.desired[0].Mapped.String() != "10.146.0.0/24" {
		t.Fatalf("change desired = %+v", change.desired)
	}
}

func TestLANAnnouncerDebounceSuppressesFlap(t *testing.T) {
	detector := &fakeDetector{prefix: netip.MustParsePrefix("192.168.4.0/22")}
	calls := make(chan announceCall, 8)
	announcer := NewLANAnnouncer(LANAnnounceOptions{
		Detector: detector,
		Base:     netip.MustParsePrefix(DefaultMappedPrefix),
		Interval: 20 * time.Millisecond,
		Debounce: 400 * time.Millisecond,
		Apply: func(_ context.Context, desired, managed []ProxyNetworkSpec) error {
			calls <- announceCall{desired: desired, managed: managed}
			return nil
		},
	})
	announcer.Start(context.Background())
	defer announcer.Stop()
	_ = receiveAnnounce(t, calls) // 首次 A

	// 抖动：B 出现 150ms 后回到 A，去抖期内应撤销变化。
	detector.set("10.0.7.0/24")
	time.Sleep(150 * time.Millisecond)
	detector.set("192.168.4.0/22")
	time.Sleep(700 * time.Millisecond)
	select {
	case extra := <-calls:
		t.Fatalf("debounce did not suppress flap: %+v", extra)
	default:
	}
}

func TestLANAnnouncerFailureRetries(t *testing.T) {
	detector := &fakeDetector{prefix: netip.MustParsePrefix("192.168.4.0/22")}
	var attempts atomic.Int32
	done := make(chan struct{})
	var once sync.Once
	announcer := NewLANAnnouncer(LANAnnounceOptions{
		Detector: detector,
		Base:     netip.MustParsePrefix(DefaultMappedPrefix),
		Interval: 20 * time.Millisecond,
		Debounce: 10 * time.Millisecond,
		Apply: func(context.Context, []ProxyNetworkSpec, []ProxyNetworkSpec) error {
			if attempts.Add(1) == 1 {
				return errors.New("transient")
			}
			once.Do(func() { close(done) })
			return nil
		},
	})
	announcer.Start(context.Background())
	defer announcer.Stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("announcer did not retry after apply failure")
	}
	if attempts.Load() < 2 {
		t.Fatalf("attempts = %d, want >= 2", attempts.Load())
	}
}

func TestLANAnnouncerStopStopsTicker(t *testing.T) {
	detector := &fakeDetector{prefix: netip.MustParsePrefix("192.168.4.0/22")}
	var attempts atomic.Int32
	announcer := NewLANAnnouncer(LANAnnounceOptions{
		Detector: detector,
		Base:     netip.MustParsePrefix(DefaultMappedPrefix),
		Interval: 10 * time.Millisecond,
		Debounce: 10 * time.Millisecond,
		Apply: func(context.Context, []ProxyNetworkSpec, []ProxyNetworkSpec) error {
			attempts.Add(1)
			return errors.New("always fail")
		},
	})
	announcer.Start(context.Background())
	time.Sleep(80 * time.Millisecond)
	announcer.Stop()
	afterStop := attempts.Load()
	time.Sleep(100 * time.Millisecond)
	if got := attempts.Load(); got != afterStop {
		t.Fatalf("ticker kept running after Stop: %d -> %d", afterStop, got)
	}
	announcer.Stop() // 可重复调用
}

func receiveAnnounce(t *testing.T, calls <-chan announceCall) announceCall {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for announce apply")
		return announceCall{}
	}
}

// 保留 sort 的接口排序契约直觉：测试里不依赖 map 迭代序。
var _ = sort.Strings
