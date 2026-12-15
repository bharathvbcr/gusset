package transportbench

import (
	"fmt"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/ebitengine/purego"
)

var (
	puregoOnce sync.Once
	puregoSpin func(uint64) uint64
	puregoErr  error
)

func loadPurego() (func(uint64) uint64, error) {
	puregoOnce.Do(func() {
		ext := ".so"
		if runtime.GOOS == "darwin" {
			ext = ".dylib"
		}
		libPath, err := filepath.Abs(filepath.Join("rs", "target", "release", "libtransportbench"+ext))
		if err != nil {
			puregoErr = err
			return
		}
		handle, err := purego.Dlopen(libPath, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			puregoErr = fmt.Errorf("purego dlopen %s: %w", libPath, err)
			return
		}
		purego.RegisterLibFunc(&puregoSpin, handle, "tb_spin")
	})
	return puregoSpin, puregoErr
}

// SpinPurego calls the native Rust cdylib through purego without cgo.
func SpinPurego(iters uint64) (uint64, error) {
	fn, err := loadPurego()
	if err != nil {
		return 0, err
	}
	return fn(iters), nil
}
