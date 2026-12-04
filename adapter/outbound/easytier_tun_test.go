//go:build !no_easytier

package outbound

import (
	"net/netip"
	"strings"
	"testing"

	C "github.com/metacubex/mihomo/constant"
)

// TDD (red first): tun:true must work without a per-machine static ipv4.
// The guest obtains its overlay address through DHCP (RenderTOML emits
// dhcp = true when ipv4 is empty); the host TUN follows the address the guest
// actually gets. Spec: docs/easytier/tun-mode-spec.md + AC1 of
// net-connect/research/easytier-tun-auto-address-design.md.
func TestNewEasyTierTunWithoutIPv4RendersDHCP(t *testing.T) {
	C.SetHomeDir(t.TempDir())

	proxy, err := NewEasyTier(EasyTierOption{
		Name:          "et-tun-dhcp",
		NetworkName:   "n",
		NetworkSecret: "s",
		Peers:         []string{"tcp://192.0.2.1:11010"},
		StateDir:      "et-state-dhcp",
		Tun:           true,
	})
	if err != nil {
		t.Fatalf("tun without a static ipv4 must be accepted (DHCP): %v", err)
	}
	if !proxy.tunPrefixDynamic {
		t.Fatal("a tun instance without ipv4 must be on the dynamic-address path")
	}
	if proxy.tunPrefix.IsValid() {
		t.Fatalf("no static overlay prefix may be assumed, got %s", proxy.tunPrefix)
	}
	if !strings.Contains(proxy.configTOML, "no_tun = false") {
		t.Fatalf("tun mode must render no_tun = false:\n%s", proxy.configTOML)
	}
	if !strings.Contains(proxy.configTOML, "dhcp = true") {
		t.Fatalf("tun without ipv4 must render dhcp = true:\n%s", proxy.configTOML)
	}
}

// AC2: an explicitly malformed static address is still rejected; only its
// absence (DHCP) is allowed.
func TestNewEasyTierTunRejectsMalformedStaticIPv4(t *testing.T) {
	C.SetHomeDir(t.TempDir())

	option := EasyTierOption{
		Name:          "et-tun-bad-ip",
		NetworkName:   "n",
		NetworkSecret: "s",
		Peers:         []string{"tcp://192.0.2.1:11010"},
		Tun:           true,
	}
	for _, bad := range []string{"10.144.0.2", "fd00::/64"} {
		option.IPv4 = bad
		if _, err := NewEasyTier(option); err == nil {
			t.Fatalf("expected an error for malformed static ipv4 %q", bad)
		}
	}
}

// AC2: the guest ignores a static address for a DHCP-managed family, so the
// host TUN would silently use a different address than the overlay. Reject it.
func TestNewEasyTierTunRejectsDHCPWithStaticIPv4(t *testing.T) {
	C.SetHomeDir(t.TempDir())

	_, err := NewEasyTier(EasyTierOption{
		Name:          "et-tun-dhcp-ip",
		NetworkName:   "n",
		NetworkSecret: "s",
		Peers:         []string{"tcp://192.0.2.1:11010"},
		StateDir:      "et-state-dhcp-ip",
		Tun:           true,
		DHCP:          true,
		IPv4:          "10.144.0.2/24",
	})
	if err == nil {
		t.Fatal("expected an error for dhcp combined with a static ipv4 in tun mode")
	}
	if !strings.Contains(err.Error(), "ipv4") || !strings.Contains(err.Error(), "dhcp") {
		t.Fatalf("error should explain the dhcp/ipv4 conflict, got: %v", err)
	}
}

// AC2: metric validation may not depend on a prefix that is not known yet.
func TestNewEasyTierTunValidatesRouteMetricWithoutIPv4(t *testing.T) {
	C.SetHomeDir(t.TempDir())

	option := EasyTierOption{
		Name:          "et-tun-metric",
		NetworkName:   "n",
		NetworkSecret: "s",
		Peers:         []string{"tcp://192.0.2.1:11010"},
		Tun:           true,
	}
	for _, bad := range []int{-1, 65536} {
		option.TunRouteMetric = bad
		if _, err := NewEasyTier(option); err == nil || !strings.Contains(err.Error(), "tun-route-metric") {
			t.Fatalf("expected a tun-route-metric error for %d, got: %v", bad, err)
		}
	}
	option.TunRouteMetric = 5000
	if _, err := NewEasyTier(option); err != nil {
		t.Fatalf("a valid explicit tun-route-metric must be accepted without ipv4: %v", err)
	}
}

// AC4 (regression red line): a static ipv4 path keeps today's behaviour -
// parsed at construction, rendered as today, no dynamic flag.
func TestNewEasyTierTunStaticIPv4KeepsPrefix(t *testing.T) {
	C.SetHomeDir(t.TempDir())

	proxy, err := NewEasyTier(EasyTierOption{
		Name:          "et-tun-static",
		NetworkName:   "n",
		NetworkSecret: "s",
		Peers:         []string{"tcp://192.0.2.1:11010"},
		StateDir:      "et-state-static",
		Tun:           true,
		IPv4:          "10.144.0.2/24",
	})
	if err != nil {
		t.Fatalf("valid tun option rejected: %v", err)
	}
	if proxy.tunPrefixDynamic {
		t.Fatal("a static ipv4 must not take the dynamic-address path")
	}
	if want := netip.MustParsePrefix("10.144.0.2/24"); proxy.tunPrefix != want {
		t.Fatalf("static prefix = %s, want %s", proxy.tunPrefix, want)
	}
	if !strings.Contains(proxy.configTOML, "no_tun = false") {
		t.Fatalf("tun mode must render no_tun = false:\n%s", proxy.configTOML)
	}
	if strings.Contains(proxy.configTOML, "dhcp = true") {
		t.Fatalf("static tun mode must not render dhcp = true:\n%s", proxy.configTOML)
	}
	if strings.Contains(proxy.configTOML, "no_tun = true") {
		t.Fatalf("tun mode must not render no_tun = true:\n%s", proxy.configTOML)
	}

	// dynamic tun-routes parsing is shared with the DHCP path
	proxy, err = NewEasyTier(EasyTierOption{
		Name:          "et-tun-static-routes",
		NetworkName:   "n",
		NetworkSecret: "s",
		Peers:         []string{"tcp://192.0.2.1:11010"},
		StateDir:      "et-state-static-routes",
		Tun:           true,
		IPv4:          "10.144.0.2/24",
		TunRoutes:     []string{"10.0.0.1"},
	})
	_ = proxy
	if err == nil {
		t.Fatal("expected an error for a non-CIDR tun-routes entry")
	}
}

// AC7 (regression red line): tun disabled keeps upstream behaviour.
func TestNewEasyTierWithoutTunKeepsNoTunTrue(t *testing.T) {
	C.SetHomeDir(t.TempDir())

	proxy, err := NewEasyTier(EasyTierOption{
		Name:          "et-notun",
		NetworkName:   "n",
		NetworkSecret: "s",
		Peers:         []string{"tcp://192.0.2.1:11010"},
		StateDir:      "et-state-notun",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proxy.tunPrefixDynamic {
		t.Fatal("tun:false must not enter the dynamic-address path")
	}
	if !strings.Contains(proxy.configTOML, "no_tun = true") {
		t.Fatalf("default mode must keep no_tun = true:\n%s", proxy.configTOML)
	}
}
