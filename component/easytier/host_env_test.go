package easytier

import (
	"net"
	"net/netip"
	"reflect"
	"testing"
)

func testHostInterfaces() []hostInterface {
	return []hostInterface{
		{Name: "lo0", Flags: net.FlagUp, Prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/8")}},
		{Name: "en0", Flags: net.FlagUp, Prefixes: []netip.Prefix{
			netip.MustParsePrefix("192.168.4.10/22"),
			netip.MustParsePrefix("192.168.5.10/24"),
			netip.MustParsePrefix("169.254.1.1/16"),
			netip.MustParsePrefix("10.144.0.5/24"),
			netip.MustParsePrefix("2001:db8::1/64"),
			netip.MustParsePrefix("192.168.4.10/24"),
			netip.MustParsePrefix("203.0.113.7/24"),
			netip.MustParsePrefix("198.18.0.2/15"),
		}},
		{Name: "utun3", Flags: net.FlagUp, Prefixes: []netip.Prefix{netip.MustParsePrefix("100.64.0.1/32")}},
		{Name: "docker0", Flags: net.FlagUp, Prefixes: []netip.Prefix{netip.MustParsePrefix("172.17.0.1/16")}},
		{Name: "kube-ipvs0", Flags: net.FlagUp, Prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.6.10/32")}},
		{Name: "en1", Flags: 0, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.9.9.9/24")}},
	}
}

func TestSelectHostInterfaceIPv4s(t *testing.T) {
	want := []netip.Addr{
		netip.MustParseAddr("192.168.4.10"),
		netip.MustParseAddr("192.168.5.10"),
		netip.MustParseAddr("203.0.113.7"),
	}
	got := selectHostInterfaceIPv4s(testHostInterfaces(), "")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selectHostInterfaceIPv4s = %v, want %v", got, want)
	}
	if got := selectHostInterfaceIPv4s(testHostInterfaces(), "en0"); !reflect.DeepEqual(got, want) {
		t.Fatalf("en0 selection = %v, want %v", got, want)
	}
	if got := selectHostInterfaceIPv4s(testHostInterfaces(), "utun3"); len(got) != 0 {
		t.Fatalf("utun3 selection = %v, want empty", got)
	}
	if got := selectHostInterfaceIPv4s(testHostInterfaces(), "missing0"); len(got) != 0 {
		t.Fatalf("missing interface selection = %v, want empty", got)
	}
	if got := selectHostInterfaceIPv4s(testHostInterfaces(), "kube-ipvs0"); len(got) != 0 {
		t.Fatalf("kube-ipvs0 selection = %v, want empty", got)
	}
}

func TestHostEnvironmentSnapshot(t *testing.T) {
	original := listHostInterfaces
	t.Cleanup(func() { listHostInterfaces = original })

	listHostInterfaces = func() ([]hostInterface, error) { return testHostInterfaces(), nil }
	snapshot := HostEnvironmentSnapshot("en0", []string{"tcp://0.0.0.0:11010", "udp://0.0.0.0:11010", "tcp://[::]:11110", "TCP://0.0.0.0:11010"})
	want := selectHostInterfaceIPv4s(testHostInterfaces(), "en0")
	if !reflect.DeepEqual(snapshot.InterfaceIPv4s, want) {
		t.Fatalf("snapshot interface IPv4s = %v, want %v", snapshot.InterfaceIPv4s, want)
	}
	if !reflect.DeepEqual(snapshot.LocalIPs, want) {
		t.Fatalf("snapshot local IPs = %v, want %v", snapshot.LocalIPs, want)
	}
	if !reflect.DeepEqual(snapshot.ProtectedTCPPorts, []uint16{11010, 11110}) {
		t.Fatalf("protected TCP ports = %v", snapshot.ProtectedTCPPorts)
	}

	listHostInterfaces = func() ([]hostInterface, error) { return nil, net.ErrClosed }
	if got := HostEnvironmentSnapshot("", nil); len(got.InterfaceIPv4s) != 0 || len(got.LocalIPs) != 0 {
		t.Fatalf("error path snapshot = %+v, want empty", got)
	}
}
