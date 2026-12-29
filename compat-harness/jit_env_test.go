package compat

import (
	"os"
	"slices"
	"strconv"
	"testing"

	musqlengine "github.com/samyfodil/musql/engine"
)

// MUSQL_JIT=0 turns the JIT off for an in-process A/B run
// (TestBenchColumnarVsC), MUSQL_FUSION=0 its fusion and register
// allocation, and MUSQL_WORKERS=n lets columnar scans use n
// goroutines (engine.WithWorkers). The engine itself reads no environment.
// envEngineOpts keeps them, for a test that reconfigures the engine to put
// back.
var envEngineOpts []musqlengine.Option

func init() {
	if os.Getenv("MUSQL_JIT") == "0" {
		envEngineOpts = append(envEngineOpts, musqlengine.WithoutJIT())
	}
	if os.Getenv("MUSQL_FUSION") == "0" {
		envEngineOpts = append(envEngineOpts, musqlengine.WithoutFusion())
	}
	if n, err := strconv.Atoi(os.Getenv("MUSQL_WORKERS")); err == nil && n > 1 {
		envEngineOpts = append(envEngineOpts, musqlengine.WithWorkers(n))
	}
	if len(envEngineOpts) > 0 {
		musqlengine.Configure(envEngineOpts...)
	}
}

// withAndWithoutJIT runs f with the engine as configured, then with the JIT
// off.
func withAndWithoutJIT(t *testing.T, f func(t *testing.T)) {
	t.Run("jit", f)
	t.Run("nojit", func(t *testing.T) {
		t.Setenv("MUSQL_JIT", "0") // for a worker process (differ)
		musqlengine.Configure(append(slices.Clone(envEngineOpts), musqlengine.WithoutJIT())...)
		defer musqlengine.Configure(envEngineOpts...)
		f(t)
	})
}
