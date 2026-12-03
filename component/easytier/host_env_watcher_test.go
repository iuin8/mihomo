package easytier

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/easytier/easytier/easytier-go/platform"
)

func TestHostEnvWatcherAppliesChanges(t *testing.T) {
	originalInterval := hostEnvWatcherInterval
	originalSnapshot := hostEnvSnapshot
	hostEnvWatcherInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		hostEnvWatcherInterval = originalInterval
		hostEnvSnapshot = originalSnapshot
	})
	first := platform.EnvironmentSnapshot{InterfaceIPv4s: []netip.Addr{netip.MustParseAddr("10.250.99.10")}, LocalIPs: []netip.Addr{netip.MustParseAddr("10.250.99.10")}}
	second := platform.EnvironmentSnapshot{InterfaceIPv4s: []netip.Addr{netip.MustParseAddr("10.250.99.11")}, LocalIPs: []netip.Addr{netip.MustParseAddr("10.250.99.11")}}
	var calls atomic.Int32
	var reads atomic.Int32
	hostEnvSnapshot = func(string, []string) platform.EnvironmentSnapshot {
		if reads.Add(1) == 1 {
			return first
		}
		return second
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watcher := StartHostEnvWatcher(ctx, "test", "", nil, func(context.Context, platform.EnvironmentSnapshot) error {
		calls.Add(1)
		return nil
	})
	defer watcher.Stop()
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() == 0 {
		t.Fatal("watcher did not apply environment change")
	}
}
