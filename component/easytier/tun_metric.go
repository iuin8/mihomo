package easytier

import (
	"fmt"
	"net/netip"
)

// DefaultTunRouteMetricBase is the base of the deterministic, per-instance
// route metric: base + last octet of the overlay IPv4. Lower IPs win
// deterministically regardless of instance start/restart order.
const DefaultTunRouteMetricBase = 1000

// ResolveTunRouteMetric returns the explicit metric when set, otherwise a
// deterministic default derived from the overlay IPv4. An explicit metric must
// be positive; Linux treats a smaller metric as more preferred.
func ResolveTunRouteMetric(explicit int, prefix netip.Prefix) (int, error) {
	if explicit < 0 || explicit > 65535 {
		return 0, fmt.Errorf("easytier: tun-route-metric must be in 0..65535, got %d", explicit)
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
