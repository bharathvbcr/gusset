package alternatives

import (
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"

	"github.com/ebitengine/purego"
)

// PureGoSpin runs the exact integer arithmetic loop of rs_spin in pure Go with
// zero allocations and no FFI boundary crossing.
func PureGoSpin(iters uint64) uint64 {
	var acc uint64
	for i := uint64(0); i < iters; i++ {
		acc += (i * i) ^ bits.RotateLeft64(acc, 7)
	}
	return acc
}

// PuregoClient holds a pre-registered purego function binding against the
// libffibench shared library (cdylib).
type PuregoClient struct {
	lib  uintptr
	spin func(uint64) uint64
}

// DefaultSharedLibPath returns the expected path to libffibench.{so,dylib}
// relative to the bench/alternatives directory (or FFIBENCH_LIB_PATH if set).
func DefaultSharedLibPath() string {
	if p := os.Getenv("FFIBENCH_LIB_PATH"); p != "" {
		return p
	}
	ext := "so"
	if runtime.GOOS == "darwin" {
		ext = "dylib"
	}
	return filepath.Join("..", "seed", "rs", "target", "release", "libffibench."+ext)
}

// OpenPurego loads libffibench via purego.Dlopen and pre-registers rs_spin once.
func OpenPurego(libPath string) (*PuregoClient, error) {
	if libPath == "" {
		libPath = DefaultSharedLibPath()
	}
	abs, err := filepath.Abs(libPath)
	if err != nil {
		return nil, fmt.Errorf("purego: resolve %q: %w", libPath, err)
	}
	lib, err := purego.Dlopen(abs, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("purego: dlopen %q: %w", abs, err)
	}
	c := &PuregoClient{lib: lib}
	purego.RegisterLibFunc(&c.spin, lib, "rs_spin")
	return c, nil
}

// Spin calls the pre-registered rs_spin symbol with zero allocations.
func (c *PuregoClient) Spin(iters uint64) uint64 {
	return c.spin(iters)
}

// Close closes the loaded shared library handle.
func (c *PuregoClient) Close() error {
	if c == nil || c.lib == 0 {
		return nil
	}
	err := purego.Dlclose(c.lib)
	c.lib = 0
	return err
}
