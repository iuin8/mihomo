package easytier

import (
	"fmt"
	"net/netip"
)

// DefaultTunRouteMetricBase is the base of the deterministic, per-instance
// route metric: base + last octet of the overlay IPv4. Lower IPs win
// deterministically regardless of instance start/restart order.
const DefaultTunRouteMetricBase = 1000

// ValidateTunRouteMetric checks an explicit metric without requiring the
// overlay prefix. DHCP TUN instances do not know the address at construction
// time, so the range check must be available on its own; the auto-derived
// default is resolved later from the guest's actual address.
func ValidateTunRouteMetric(explicit int) error {
	if explicit < 0 || explicit > 65535 {
		return fmt.Errorf("easytier: tun-route-metric must be in 0..65535, got %d", explicit)
	}
	return nil
}

// ResolveTunRouteMetric returns the explicit metric when set, otherwise a
// deterministic default derived from the overlay IPv4. An explicit metric must
// be positive; Linux treats a smaller metric as more preferred.
func ResolveTunRouteMetric(explicit int, prefix netip.Prefix) (int, error) {
	if err := ValidateTunRouteMetric(explicit); err != nil {
		return 0, err
	}
	if explicit > 0 {
		return explicit, nil
	}
	if !prefix.IsValid() || !prefix.Addr().Is4() {
		return 0, fmt.Errorf("easytier: cannot derive tun-route-metric from non-IPv4 prefix %q", prefix)
	}
	last := prefix.Addr().As4()[3]
	return DefaultTunRouteMetricBase + int(last), nil
}
