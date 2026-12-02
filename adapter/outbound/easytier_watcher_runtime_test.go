package outbound

import (
	"context"
	"testing"
	"time"

	C "github.com/metacubex/mihomo/constant"
)

func TestEasyTierStartsHostEnvWatcher(t *testing.T) {
	C.SetHomeDir(t.TempDir())
	proxy, err := NewEasyTier(EasyTierOption{
		Name:          "et-watcher",
		NetworkName:   "watcher-it",
		NetworkSecret: "placeholder-secret",
		Peers:         []string{"tcp://192.0.2.1:11010"},
		StateDir:      "et-watcher-state",
	})
	if err != nil {
		t.Fatalf("NewEasyTier: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := proxy.ensureStarted(ctx); err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	proxy.mu.Lock()
	watcher := proxy.envWatcher
	proxy.mu.Unlock()
	if watcher == nil {
		t.Fatal("production init did not start the host environment watcher")
	}
}
