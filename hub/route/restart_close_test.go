//go:build !windows

package route

import (
	"errors"
	"sync/atomic"
	"testing"

	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/tunnel"
)

// closeRecordingProxy 记录 Close 次数；nil 的 C.Proxy 嵌入只提供其余方法。
type closeRecordingProxy struct {
	C.Proxy
	closes atomic.Int32
}

func (p *closeRecordingProxy) Close() error {
	p.closes.Add(1)
	return nil
}

type failingCloseProxy struct {
	C.Proxy
	closes atomic.Int32
}

func (p *failingCloseProxy) Close() error {
	p.closes.Add(1)
	return errors.New("close failed")
}

// TestRestartClosesOutboundsBeforeExec 是 exec 式重启的回归测试：syscall.Exec
// 不会关闭 outbound 持有的 OS 资源（EasyTier TUN 设备的 fd 会被新进程镜像继承，
// 旧 utun 继续持有 overlay 地址）。修复前 Close 次数为 0；修复后每个 proxy 恰好
// 一次，且发生在 exec 之前。Close 失败的 proxy 也必须被调用，且不阻断 exec。
func TestRestartClosesOutboundsBeforeExec(t *testing.T) {
	good := &closeRecordingProxy{}
	bad := &failingCloseProxy{}
	tunnel.UpdateProxies(map[string]C.Proxy{"good": good, "bad": bad}, nil)
	t.Cleanup(func() { tunnel.UpdateProxies(map[string]C.Proxy{}, nil) })

	oldExec := execRestart
	defer func() { execRestart = oldExec }()
	execCalled := false
	execRestart = func(string, []string, []string) error {
		execCalled = true
		if got := good.closes.Load(); got != 1 {
			t.Errorf("good proxy Close calls before exec = %d, want 1", got)
		}
		if got := bad.closes.Load(); got != 1 {
			t.Errorf("failing proxy Close calls before exec = %d, want 1", got)
		}
		return nil
	}

	restartExecutable("/bin/true")
	if !execCalled {
		t.Fatal("restart did not reach exec")
	}
	if got := good.closes.Load(); got != 1 {
		t.Fatalf("good proxy Close calls = %d, want exactly 1", got)
	}
	if got := bad.closes.Load(); got != 1 {
		t.Fatalf("failing proxy Close calls = %d, want exactly 1", got)
	}
}
