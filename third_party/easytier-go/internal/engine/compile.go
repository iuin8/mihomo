package engine

import (
	"context"
	"sync"

	"github.com/easytier/easytier/easytier-go/internal/artifact"
	"github.com/easytier/easytier/easytier-go/internal/contextutil"
	"github.com/metacubex/wazero"
)

// Every Host compiles the same embedded core. FORK: the fork runs the
// interpreter engine, whose compilation only decodes and validates the module
// (no machine code is generated), so there is no compilation cache to share.
// The lock still serializes compilation: decoding the core is memory hungry.
var coreCompilation sync.Mutex

func newRuntime(ctx context.Context) wazero.Runtime {
	// FORK: 解释器运行时——避免 wazero JIT 生成的可执行页被 macOS 代码签名策略判非法。
	return wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
}

// compileCore returns the core compiled in runtime and a function that drops
// this Host's reference to it once the module has been instantiated.
func compileCore(ctx context.Context, runtime wazero.Runtime) (wazero.CompiledModule, func(), error) {
	coreCompilation.Lock()
	defer coreCompilation.Unlock()
	compiled, err := runtime.CompileModule(ctx, artifact.Core())
	if err != nil {
		return nil, nil, err
	}
	return compiled, func() {
		_ = compiled.Close(contextutil.WithoutCancel(ctx))
	}, nil
}
