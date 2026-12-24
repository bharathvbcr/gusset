// Package analyzers provides composable golang.org/x/tools/go/analysis passes
// enforcing Gusset's FFI runtime contract rules (R1, R4, R5, and static R6/R16).
package analyzers

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// DefaultExports is Gusset's canonical 17-symbol C ABI export list
// (internal/ffi/exports.txt). Used as a fallback when no -exports flag
// and no local exports.txt file is present.
var DefaultExports = []string{
	"gusset_abi_fields",
	"gusset_abi_layout",
	"gusset_alloc_stats",
	"gusset_buf_alloc",
	"gusset_buf_free",
	"gusset_cancel",
	"gusset_cancel_all",
	"gusset_drain_logs",
	"gusset_handle_close",
	"gusset_handle_open",
	"gusset_handle_ring",
	"gusset_init",
	"gusset_ring_release",
	"gusset_shutdown",
	"gusset_status_free",
	"gusset_submit",
	"gusset_take",
}

var (
	cfgMu          sync.RWMutex
	exportsFileCfg string
	explicitSyms   []string
	r1TargetDir    string
)

// SetExports configures the active export symbol list programmatically
// (for example, from tests or embedded drivers). Passing nil clears the override.
func SetExports(syms []string) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if syms == nil {
		explicitSyms = nil
		return
	}
	explicitSyms = append([]string(nil), syms...)
}

// SetExportsFile sets the path to an exports.txt file shared across analyzers.
func SetExportsFile(path string) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	exportsFileCfg = path
}

// SetR1TargetDir restricts R1 export wrapper coverage checks to a specific
// package directory when non-empty.
func SetR1TargetDir(dir string) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if dir == "" {
		r1TargetDir = ""
		return
	}
	if abs, err := filepath.Abs(dir); err == nil {
		r1TargetDir = abs
	} else {
		r1TargetDir = dir
	}
}

// ReadExports reads an exports.txt file: one C symbol per line, ignoring blank
// lines and '#' comments. Returns an error if the file cannot be read or
// contains zero symbols.
func ReadExports(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	defer f.Close()

	var out []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		l := strings.TrimSpace(scanner.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		out = append(out, l)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no exports listed in %s; nothing was checked", path)
	}
	return out, nil
}

// resolveExports determines the export symbol set for a package located in pkgDir.
// Precedence:
//  1. flagVal (from -exports flag on the analyzer)
//  2. exportsFileCfg (from SetExportsFile)
//  3. explicitSyms (from SetExports)
//  4. <pkgDir>/exports.txt if it exists
//  5. <moduleRoot>/internal/ffi/exports.txt if it exists
//  6. DefaultExports (Gusset's 17 built-in exports)
func resolveExports(flagVal, pkgDir string) (map[string]bool, []string, error) {
	cfgMu.RLock()
	fileCfg := exportsFileCfg
	symsCfg := explicitSyms
	cfgMu.RUnlock()

	chosenFile := flagVal
	if chosenFile == "" {
		chosenFile = fileCfg
	}
	if chosenFile != "" {
		syms, err := ReadExports(chosenFile)
		if err != nil {
			return nil, nil, err
		}
		return toSet(syms), syms, nil
	}
	if len(symsCfg) > 0 {
		return toSet(symsCfg), symsCfg, nil
	}
	if pkgDir != "" {
		localList := filepath.Join(pkgDir, "exports.txt")
		if _, err := os.Stat(localList); err == nil {
			syms, err := ReadExports(localList)
			if err != nil {
				return nil, nil, err
			}
			return toSet(syms), syms, nil
		}
		if modRoot, err := findModuleRoot(pkgDir); err == nil {
			ffiList := filepath.Join(modRoot, "internal", "ffi", "exports.txt")
			if _, err := os.Stat(ffiList); err == nil {
				syms, err := ReadExports(ffiList)
				if err == nil {
					return toSet(syms), syms, nil
				}
			}
		}
	}
	return toSet(DefaultExports), DefaultExports, nil
}

func toSet(syms []string) map[string]bool {
	m := make(map[string]bool, len(syms))
	for _, s := range syms {
		s = strings.TrimSpace(s)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		m[s] = true
	}
	return m
}

func findModuleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		}
		if filepath.Dir(d) == d {
			return "", os.ErrNotExist
		}
	}
}

// CrossFreeAllowed reports whether path is one of the explicitly allowlisted
// negative-test probe files permitted to call C.free or store Go pointers into
// C memory (tests/cgoprobe/probe.go and tests/cgoprobe/crossfree.go).
func CrossFreeAllowed(path string) bool {
	slashed := filepath.ToSlash(filepath.Clean(path))
	return strings.HasSuffix(slashed, "/tests/cgoprobe/probe.go") ||
		strings.HasSuffix(slashed, "/tests/cgoprobe/crossfree.go") ||
		slashed == "tests/cgoprobe/probe.go" ||
		slashed == "tests/cgoprobe/crossfree.go"
}
