//go:build gusset_cdylib && (linux || darwin)

package ffi

import (
	"runtime"
	"strings"
	"testing"
)

func TestResolveLibPath(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("GUSSET_LIB_PATH", "")
		got := resolveLibPath()
		want := "libgusset.so"
		if runtime.GOOS == "darwin" {
			want = "libgusset.dylib"
		}
		if got != want {
			t.Fatalf("resolveLibPath() = %q, want %q", got, want)
		}
	})

	t.Run("explicit GUSSET_LIB_PATH", func(t *testing.T) {
		const custom = "/opt/custom/libgusset.so"
		t.Setenv("GUSSET_LIB_PATH", custom)
		if got := resolveLibPath(); got != custom {
			t.Fatalf("resolveLibPath() = %q, want %q", got, custom)
		}
	})
}

func TestLoadLibrary_MissingFileFailsClosed(t *testing.T) {
	_, err := loadLibrary("/nonexistent/path/to/libgusset.so")
	if err == nil {
		t.Fatal("loadLibrary accepted a nonexistent shared library")
	}
	if !strings.Contains(err.Error(), "GUSSET_LIB_PATH") {
		t.Fatalf("error %q does not mention GUSSET_LIB_PATH", err)
	}
}

func TestLoadLibrary_MissingSymbolFailsClosed(t *testing.T) {
	candidate := "libc.so.6"
	if runtime.GOOS == "darwin" {
		candidate = "/usr/lib/libSystem.B.dylib"
	}
	_, err := loadLibrary(candidate)
	if err == nil {
		t.Fatalf("loadLibrary(%q) succeeded despite missing Gusset symbols", candidate)
	}
	if !strings.Contains(err.Error(), "gusset_abi_layout") {
		t.Fatalf("error %q does not name the missing symbol gusset_abi_layout", err)
	}
}

func TestLoadedLibrary_All17SymbolsResolved(t *testing.T) {
	if lib == nil {
		t.Fatal("init did not load shared library")
	}
	syms := map[string]uintptr{
		"gusset_abi_layout":   lib.abiLayout,
		"gusset_abi_fields":   lib.abiFields,
		"gusset_init":         lib.initFn,
		"gusset_shutdown":     lib.shutdown,
		"gusset_handle_open":  lib.handleOpen,
		"gusset_handle_close": lib.handleClose,
		"gusset_submit":       lib.submit,
		"gusset_take":         lib.take,
		"gusset_cancel":       lib.cancel,
		"gusset_cancel_all":   lib.cancelAll,
		"gusset_status_free":  lib.statusFree,
		"gusset_alloc_stats":  lib.allocStats,
		"gusset_drain_logs":   lib.drainLogs,
		"gusset_buf_alloc":    lib.bufAlloc,
		"gusset_buf_free":     lib.bufFree,
		"gusset_handle_ring":  lib.handleRing,
		"gusset_ring_release": lib.ringRelease,
	}
	if len(syms) != 17 {
		t.Fatalf("expected 17 symbols, got %d", len(syms))
	}
	for name, addr := range syms {
		if addr == 0 {
			t.Errorf("symbol %s resolved to 0", name)
		}
	}
}
