package ffi_test

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func goListFiles(t *testing.T, goos, goarch, cgoEnabled string) (goFiles, cgoFiles []string) {
	t.Helper()
	cmd := exec.Command("go", "list", "-f", "{{.GoFiles}}\n{{.CgoFiles}}", ".")
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOOS=") || strings.HasPrefix(kv, "GOARCH=") || strings.HasPrefix(kv, "CGO_ENABLED=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"GOOS="+goos,
		"GOARCH="+goarch,
		"CGO_ENABLED="+cgoEnabled,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list (GOOS=%s GOARCH=%s CGO_ENABLED=%s) failed: %v\n%s", goos, goarch, cgoEnabled, err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		t.Fatalf("unexpected go list output for %s/%s: %q", goos, goarch, string(out))
	}
	parseList := func(s string) []string {
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(s), "["), "]"))
		if s == "" {
			return nil
		}
		return strings.Fields(s)
	}
	return parseList(lines[0]), parseList(lines[1])
}

func TestBuildTagsSelectUnsupportedOnNonLinuxDarwinTargets(t *testing.T) {
	unsupported := []struct {
		goos   string
		goarch string
	}{
		{"freebsd", "amd64"},
		{"openbsd", "amd64"},
		{"netbsd", "amd64"},
		{"illumos", "amd64"},
		{"solaris", "amd64"},
		{"aix", "ppc64"},
		{"windows", "amd64"},
	}

	for _, tc := range unsupported {
		t.Run(tc.goos+"/"+tc.goarch+"/cgo=1", func(t *testing.T) {
			goFiles, cgoFiles := goListFiles(t, tc.goos, tc.goarch, "1")
			if !slices.Contains(goFiles, "unsupported.go") {
				t.Errorf("expected unsupported.go in GoFiles, got %v", goFiles)
			}
			if slices.Contains(cgoFiles, "ffi.go") || len(cgoFiles) != 0 {
				t.Errorf("expected no CgoFiles on %s, got %v", tc.goos, cgoFiles)
			}
		})
	}

	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos+"/amd64/cgo=1", func(t *testing.T) {
			goFiles, cgoFiles := goListFiles(t, goos, "amd64", "1")
			if slices.Contains(goFiles, "unsupported.go") {
				t.Errorf("unexpected unsupported.go in GoFiles on %s with CGO_ENABLED=1: %v", goos, goFiles)
			}
			if !slices.Contains(cgoFiles, "ffi.go") {
				t.Errorf("expected ffi.go in CgoFiles on %s with CGO_ENABLED=1, got %v", goos, cgoFiles)
			}
		})

		t.Run(goos+"/amd64/cgo=0", func(t *testing.T) {
			goFiles, cgoFiles := goListFiles(t, goos, "amd64", "0")
			if !slices.Contains(goFiles, "unsupported.go") {
				t.Errorf("expected unsupported.go in GoFiles on %s with CGO_ENABLED=0, got %v", goos, goFiles)
			}
			if len(cgoFiles) != 0 {
				t.Errorf("expected no CgoFiles on %s with CGO_ENABLED=0, got %v", goos, cgoFiles)
			}
		})
	}
}
