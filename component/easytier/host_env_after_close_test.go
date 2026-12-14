package easytier

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	corehost "github.com/easytier/easytier/easytier-go"
	"github.com/easytier/easytier/easytier-go/platform"
	"github.com/easytier/easytier/easytier-go/platform/netstd"
)

// TestUpdateEnvironmentAfterCloseIsRejected pins the versioned host environment
// contract from EasyTier #2932: an update aimed at a closing instance must fail
// instead of silently storing a snapshot the guest will never read.
// adapter/outbound/easytier.go depends on this ordering — it stops the watcher
// before closing the instance, so a late tick can only ever be a no-op error.
func TestUpdateEnvironmentAfterCloseIsRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	host, err := corehost.New(ctx, corehost.Options{Platform: netstd.Services()})
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	defer host.Close(context.Background())

	instance, err := host.CreateInstanceTOML(ctx, "env-after-close", "",
		interfaceCacheEpochTOML("env-after-close", "env-after-close", "10.144.0.251/24", interfaceCacheEpochFreePort(t)))
	if err != nil {
		t.Fatalf("instance: %v", err)
	}
	if err := instance.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := instance.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	snapshot := platform.EnvironmentSnapshot{InterfaceIPv4s: []netip.Addr{netip.MustParseAddr("192.0.2.20")}}
	err = instance.UpdateEnvironment(ctx, snapshot)
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("UpdateEnvironment after close = %v, want net.ErrClosed", err)
	}
}
