package easytier

import (
	"net"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/metacubex/mihomo/log"

	"github.com/easytier/easytier/easytier-go/platform"
)

// hostInterface is the subset of net.Interface needed to build the host
// environment snapshot; split out so selection is unit-testable.
type hostInterface struct {
	Name     string
	Flags    net.Flags
	Prefixes []netip.Prefix
}

// fakeIPv4Prefix is mihomo's fake-ip TUN range; it is never a LAN target.
var fakeIPv4Prefix = netip.MustParsePrefix("198.18.0.0/15")

// listHostInterfaces is replaceable in tests. The default reads the host's
// interfaces; errors are tolerated (relay fallback still works).
var listHostInterfaces = func() ([]hostInterface, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	result := make([]hostInterface, 0, len(interfaces))
	for _, iface := range interfaces {
		entry := hostInterface{Name: iface.Name, Flags: iface.Flags}
		addrs, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}
		for _, raw := range addrs {
			prefix, parseErr := netip.ParsePrefix(raw.String())
			if parseErr == nil {
				entry.Prefixes = append(entry.Prefixes, prefix)
			}
		}
		result = append(result, entry)
	}
	return result, nil
}

// HostEnvironmentSnapshot reports host facts to the EasyTier guest.
// InterfaceIPv4s/LocalIPs are the LAN addresses used as direct-connect
// candidates and local-IP guards; ProtectedTCPPorts is this instance's own
// TCP listener port set (so two instances on the same host do not reject each
// other's listeners). The snapshot is taken at instance creation; dynamic
// updates arrive via the host ABI (TakeEnvironmentUpdate, ABI v1) and the
// host watcher.
func HostEnvironmentSnapshot(interfaceName string, listeners []string) platform.EnvironmentSnapshot {
	interfaces, err := listHostInterfaces()
	if err != nil {
		log.Debugln("[EasyTier] enumerate host interfaces: %v", err)
		return platform.EnvironmentSnapshot{ProtectedTCPPorts: listenerTCPPorts(listeners)}
	}
	addresses := selectHostInterfaceIPv4s(interfaces, interfaceName)
	if interfaceName != "" && len(addresses) == 0 {
		log.Warnln("[EasyTier] interface-name %q matched no usable LAN IPv4; direct-connect candidates empty (listening instances may fail to start; dialers fall back to relay)", interfaceName)
	}
	return platform.EnvironmentSnapshot{
		InterfaceIPv4s:    addresses,
		LocalIPs:          addresses,
		ProtectedTCPPorts: listenerTCPPorts(listeners),
	}
}

// selectHostInterfaceIPv4s keeps usable, host-reachable LAN IPv4 addresses.
// interfaceName, when set, restricts the result to that interface (the same
// interface EasyTier is told to bind with interface-name). Without it, the
// default-route interface is tried first, then the remaining interfaces in
// deterministic name order.
func selectHostInterfaceIPv4s(interfaces []hostInterface, interfaceName string) []netip.Addr {
	eligible := make([]hostInterface, 0, len(interfaces))
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || lanInterfaceExcluded(iface.Name) {
			continue
		}
		if interfaceName != "" && iface.Name != interfaceName {
			continue
		}
		eligible = append(eligible, iface)
	}
	if interfaceName == "" {
		orderDefaultRouteFirst(eligible)
	} else {
		sort.SliceStable(eligible, func(i, j int) bool { return eligible[i].Name < eligible[j].Name })
	}

	seen := make(map[netip.Addr]struct{})
	addresses := make([]netip.Addr, 0, len(eligible))
	for _, iface := range eligible {
		for _, prefix := range iface.Prefixes {
			addr := prefix.Addr()
			if !addr.Is4() || addr.IsLoopback() || addr.IsLinkLocalUnicast() ||
				addr.IsUnspecified() || addr.IsMulticast() {
				continue
			}
			if overlayLANPrefix.Contains(addr) || fakeIPv4Prefix.Contains(addr) {
				continue
			}
			if _, ok := seen[addr]; ok {
				continue
			}
			seen[addr] = struct{}{}
			addresses = append(addresses, addr)
		}
	}
	return addresses
}

// orderDefaultRouteFirst puts the interface owning the default-route source
// address first, leaving the rest in name order.
func orderDefaultRouteFirst(interfaces []hostInterface) {
	sort.SliceStable(interfaces, func(i, j int) bool { return interfaces[i].Name < interfaces[j].Name })
	source := defaultRouteSource()
	if !source.IsValid() {
		return
	}
	for index, iface := range interfaces {
		for _, prefix := range iface.Prefixes {
			if prefix.Contains(source) {
				if index > 0 {
					interfaces[0], interfaces[index] = interfaces[index], interfaces[0]
				}
				return
			}
		}
	}
}

// listenerTCPPorts extracts unique TCP port numbers from EasyTier listener URLs.
func listenerTCPPorts(listeners []string) []uint16 {
	seen := make(map[uint16]struct{})
	ports := make([]uint16, 0, len(listeners))
	for _, listener := range listeners {
		parsed, err := url.Parse(strings.TrimSpace(listener))
		if err != nil || !strings.EqualFold(parsed.Scheme, "tcp") {
			continue
		}
		port := parsed.Port()
		if port == "" {
			continue
		}
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			continue
		}
		value := uint16(number)
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		ports = append(ports, value)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	return ports
}
