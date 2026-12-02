package easytier

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/metacubex/mihomo/log"

	"github.com/easytier/easytier/easytier-go/platform"
)

// HostEnvWatcher polls the host environment snapshot and applies changes to the
// running EasyTier instance. The baseline is a 30s poll; event-driven sources
// can be added later without changing the update ABI.
type HostEnvWatcher struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// hostEnvWatcherInterval is a variable so tests can shorten it.
var hostEnvWatcherInterval = 30 * time.Second

// hostEnvSnapshot is replaceable in tests.
var hostEnvSnapshot = HostEnvironmentSnapshot

// StartHostEnvWatcher starts a watcher for one EasyTier instance. It never
// reloads or restarts the instance; it only calls UpdateEnvironment.
func StartHostEnvWatcher(
	parent context.Context,
	interfaceName string,
	listeners []string,
	apply func(context.Context, platform.EnvironmentSnapshot) error,
) *HostEnvWatcher {
	ctx, cancel := context.WithCancel(parent)
	watcher := &HostEnvWatcher{cancel: cancel, done: make(chan struct{})}
	last := hostEnvSnapshot(interfaceName, listeners)
	go func() {
		defer close(watcher.done)
		ticker := time.NewTicker(hostEnvWatcherInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			next := hostEnvSnapshot(interfaceName, listeners)
			if sameEnvironment(last, next) {
				continue
			}
			if err := apply(ctx, next); err != nil {
				log.Warnln("[EasyTier] environment update failed: %v", err)
				continue
			}
			log.Infoln("[EasyTier] environment updated: interface_ipv4s=%v", next.InterfaceIPv4s)
			last = next
		}
	}()
	return watcher
}

func sameEnvironment(left, right platform.EnvironmentSnapshot) bool {
	return slices.Equal(left.InterfaceIPv4s, right.InterfaceIPv4s) &&
		slices.Equal(left.LocalIPs, right.LocalIPs) &&
		slices.Equal(left.ProtectedTCPPorts, right.ProtectedTCPPorts)
}

// Stop stops the watcher and waits for its goroutine to exit. Safe on nil.
func (watcher *HostEnvWatcher) Stop() {
	if watcher == nil || watcher.cancel == nil {
		return
	}
	watcher.cancel()
	<-watcher.done
}

var _ = fmt.Sprintf
var _ = netip.Addr{}
