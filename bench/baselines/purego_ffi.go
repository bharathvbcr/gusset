package baselines

import (
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/ebitengine/purego"
)

type puregoFFI struct {
	handle uintptr
	spin   func(uint64) uint64
}

func cdylibPath() string {
	ext := ".so"
	if runtime.GOOS == "darwin" {
		ext = ".dylib"
	}
	return filepath.Join("rs", "target", "release", "libspin_cdylib"+ext)
}

func openPuregoFFI() (*puregoFFI, error) {
	libPath, err := filepath.Abs(cdylibPath())
	if err != nil {
		return nil, err
	}
	h, err := purego.Dlopen(libPath, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("purego.Dlopen(%s): %w (run `make bench-baselines` to build spin-cdylib)", libPath, err)
	}
	var spinFn func(uint64) uint64
	purego.RegisterLibFunc(&spinFn, h, "rs_spin")
	return &puregoFFI{handle: h, spin: spinFn}, nil
}

func (p *puregoFFI) Spin(iters uint64) uint64 {
	return p.spin(iters)
}

func (p *puregoFFI) Close() error {
	if p.handle != 0 {
		err := purego.Dlclose(p.handle)
		p.handle = 0
		return err
	}
	return nil
}
