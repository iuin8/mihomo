package outbound

import (
	"os"
	"strings"
	"testing"
)

// TestEasyTierHostEnvWatcherIsWiredInProduction guards the production wiring.
// The original fa.1206 regression had the watcher only referenced by its unit
// test, so this test deliberately inspects the outbound source, not the watcher
// package.
func TestEasyTierHostEnvWatcherIsWiredInProduction(t *testing.T) {
	source, err := os.ReadFile("easytier.go")
	if err != nil {
		t.Fatalf("read adapter/outbound/easytier.go: %v", err)
	}
	for _, needle := range []string{
		"StartHostEnvWatcher(",
		"host environment watcher started",
		"initial host environment pushed",
		"envWatcher.Stop()",
	} {
		if !strings.Contains(string(source), needle) {
			t.Fatalf("EasyTier production wiring is missing %q", needle)
		}
	}
}
