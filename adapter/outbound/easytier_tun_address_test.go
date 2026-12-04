//go:build !no_easytier

package outbound

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	corehost "github.com/easytier/easytier/easytier-go"
	"github.com/easytier/easytier/easytier-go/platform"
	"github.com/easytier/easytier/easytier-go/platform/netstd"
)

// withGuestOverlayPrefix swaps the ShowNodeInfo seam (the same pattern as
// tun_route.go's routeRunner) for the duration of one test.
func withGuestOverlayPrefix(t *testing.T, fn func(context.Context, *corehost.Instance) (netip.Prefix, error)) {
	t.Helper()
	previous := guestOverlayPrefix
	guestOverlayPrefix = fn
	t.Cleanup(func() { guestOverlayPrefix = previous })
}

func withTunAddressTiming(t *testing.T, poll, timeout time.Duration) {
	t.Helper()
	prevPoll, prevTimeout := tunAddressPollInterval, tunAddressWaitTimeout
	tunAddressPollInterval, tunAddressWaitTimeout = poll, timeout
	t.Cleanup(func() { tunAddressPollInterval, tunAddressWaitTimeout = prevPoll, prevTimeout })
}

// AC3: the host waits for the guest's DHCP address instead of failing when it
// is not there yet, tolerates transient RPC/parse errors, and times out with
// an actionable error.
func TestWaitGuestTunPrefix(t *testing.T) {
	withTunAddressTiming(t, 2*time.Millisecond, 200*time.Millisecond)
	address := netip.MustParsePrefix("10.199.0.7/24")

	t.Run("empty then address", func(t *testing.T) {
		calls := 0
		withGuestOverlayPrefix(t, func(context.Context, *corehost.Instance) (netip.Prefix, error) {
			calls++
			if calls < 3 {
				return netip.Prefix{}, fmt.Errorf("easytier: empty overlay IPv4 address")
			}
			return address, nil
		})
		got, err := waitGuestTunPrefix(context.Background(), nil)
		if err != nil || got != address {
			t.Fatalf("waitGuestTunPrefix = %s, %v; want %s", got, err, address)
		}
	})

	t.Run("rpc error then address", func(t *testing.T) {
		calls := 0
		withGuestOverlayPrefix(t, func(context.Context, *corehost.Instance) (netip.Prefix, error) {
			calls++
			if calls < 3 {
				return netip.Prefix{}, errors.New("guest rpc unavailable")
			}
			return address, nil
		})
		got, err := waitGuestTunPrefix(context.Background(), nil)
		if err != nil || got != address {
			t.Fatalf("waitGuestTunPrefix = %s, %v; want %s", got, err, address)
		}
	})

	t.Run("zero prefix without error is skipped", func(t *testing.T) {
		calls := 0
		withGuestOverlayPrefix(t, func(context.Context, *corehost.Instance) (netip.Prefix, error) {
			calls++
			if calls < 3 {
				return netip.Prefix{}, nil
			}
			return address, nil
		})
		got, err := waitGuestTunPrefix(context.Background(), nil)
		if err != nil || got != address {
			t.Fatalf("waitGuestTunPrefix = %s, %v; want %s", got, err, address)
		}
	})

	t.Run("timeout explains DHCP and peer reachability", func(t *testing.T) {
		withGuestOverlayPrefix(t, func(context.Context, *corehost.Instance) (netip.Prefix, error) {
			return netip.Prefix{}, errors.New("last: no address")
		})
		_, err := waitGuestTunPrefix(context.Background(), nil)
		if err == nil {
			t.Fatal("expected a timeout error")
		}
		for _, want := range []string{"DHCP", "peer", "last: no address"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("timeout error should mention %q, got: %v", want, err)
			}
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		withGuestOverlayPrefix(t, func(context.Context, *corehost.Instance) (netip.Prefix, error) {
			return netip.Prefix{}, errors.New("no address")
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := waitGuestTunPrefix(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	})
}

// AC3 (policy): reconcile must be a no-op when the observed address matches,
// when the guest cannot be read, or when it reports an unusable value.
// It must never touch the TUN in those cases (a real TUN needs root).
func TestReconcileGuestTunPrefixNoop(t *testing.T) {
	installed := netip.MustParsePrefix("10.199.0.7/24")
	newProxy := func() *EasyTier {
		return &EasyTier{
			Base:             NewBase(BaseOption{Name: "et-reconcile-test"}),
			ctx:              context.Background(),
			option:           EasyTierOption{Tun: true},
			tunPrefix:        installed,
			tunPrefixDynamic: true,
		}
	}

	withGuestOverlayPrefix(t, func(context.Context, *corehost.Instance) (netip.Prefix, error) {
		return installed, nil
	})
	if err := newProxy().reconcileGuestTunPrefix(nil); err != nil {
		t.Fatalf("unchanged address must be a no-op: %v", err)
	}

	withGuestOverlayPrefix(t, func(context.Context, *corehost.Instance) (netip.Prefix, error) {
		return netip.Prefix{}, errors.New("transient rpc error")
	})
	if err := newProxy().reconcileGuestTunPrefix(nil); err != nil {
		t.Fatalf("transient read error must not restart the instance: %v", err)
	}

	withGuestOverlayPrefix(t, func(context.Context, *corehost.Instance) (netip.Prefix, error) {
		return netip.Prefix{}, nil
	})
	if err := newProxy().reconcileGuestTunPrefix(nil); err != nil {
		t.Fatalf("an unusable poll result must be a no-op: %v", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	proxy := newProxy()
	proxy.ctx = cancelled
	if err := proxy.reconcileGuestTunPrefix(nil); err != nil {
		t.Fatalf("cancelled context must be a no-op: %v", err)
	}
}

// AC3 (real guest): the default guestOverlayPrefix implementation really reads
// the pinned WASI guest's DHCP address. Control plane only (no_tun = true), so
// this runs without root; with no peers DHCP falls back to the bootstrap subnet
// after ~2s (net-connect/research/easytier-tun-auto-address-design.md §2.5).
func TestWaitGuestTunPrefixRealGuest(t *testing.T) {
	if testing.Short() {
		t.Skip("starts the embedded guest (~3s)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	base := netstd.Services()
	host, err := corehost.New(ctx, corehost.Options{Platform: platform.Services{
		Sockets: base.Sockets, DNS: base.DNS, Environment: base.Environment,
	}})
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	defer host.Close(context.Background())

	toml := fmt.Sprintf(`
instance_name = "tun-address-real"
hostname = "tun-address-real"
dhcp = true
listeners = ["tcp://127.0.0.1:%d"]

[network_identity]
network_name = "tun-address-real-%d"
network_secret = "tun-address-real-secret"

[flags]
no_tun = true
bind_device = false
`, port, time.Now().UnixNano())
	instance, err := host.CreateInstanceTOML(ctx, "tun-address-real", "", toml)
	if err != nil {
		t.Fatalf("instance: %v", err)
	}
	defer instance.Close(context.Background())
	if err := instance.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	started := time.Now()
	prefix, err := waitGuestTunPrefix(ctx, instance)
	if err != nil {
		t.Fatalf("waitGuestTunPrefix: %v", err)
	}
	if !prefix.IsValid() || !prefix.Addr().Is4() || prefix.Bits() == 0 {
		t.Fatalf("unusable DHCP prefix %q", prefix)
	}
	info, err := instance.ShowNodeInfo(ctx)
	if err != nil {
		t.Fatalf("ShowNodeInfo: %v", err)
	}
	t.Logf("guest DHCP address %s after %s (ShowNodeInfo %q)", prefix, time.Since(started).Round(time.Millisecond), info.GetIpv4Addr())
}
