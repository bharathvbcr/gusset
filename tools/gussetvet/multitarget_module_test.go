package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMultiTargetAndModuleWideR5 covers the seam between multi-target runs and
// the module-wide directive scan: each target is judged once, against its own
// export list, and packages nobody named are still scanned.
func TestMultiTargetAndModuleWideR5(t *testing.T) {
	shim := func(pkg, fn string) string {
		return "package " + pkg + "\n/*\n#cgo noescape " + fn + "\n#cgo nocallback " + fn +
			"\nvoid " + fn + "(void);\n*/\nimport \"C\"\nfunc F() { C." + fn + "() }\n"
	}
	bare := func(pkg, fn string) string {
		return "package " + pkg + "\n/*\n#cgo LDFLAGS: -lm\nvoid " + fn + "(void);\n*/\nimport \"C\"\nfunc F() { C." + fn + "() }\n"
	}
	module := func(t *testing.T, files map[string]string) string {
		t.Helper()
		root := t.TempDir()
		write(t, root, "go.mod", "module example.com/m\n\ngo 1.27\n")
		for name, src := range files {
			path := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Dir(path), filepath.Base(path), src)
		}
		return root
	}
	vet := func(root string, dirs ...string) (int, string) {
		args := make([]string, 0, len(dirs))
		for _, d := range dirs {
			args = append(args, filepath.Join(root, d))
		}
		var stdout, stderr strings.Builder
		code := realMain(args, &stdout, &stderr)
		return code, stdout.String() + stderr.String()
	}

	t.Run("each target uses its own list", func(t *testing.T) {
		root := module(t, map[string]string{
			"a/a.go": shim("a", "eng_a"), "a/exports.txt": "eng_a\n",
			"b/b.go": shim("b", "eng_b"), "b/exports.txt": "eng_b\n",
		})
		if code, out := vet(root, "a", "b"); code != 0 {
			t.Fatalf("clean targets failed:\n%s", out)
		}
	})

	t.Run("unnamed package is scanned", func(t *testing.T) {
		root := module(t, map[string]string{
			"a/a.go": shim("a", "eng_a"), "a/exports.txt": "eng_a\n",
			"c/c.go": bare("c", "eng_c"),
		})
		code, out := vet(root, "a")
		if code != 3 || !strings.Contains(out, "missing '#cgo noescape eng_c'") {
			t.Fatalf("exit %d, unannotated call in an unnamed package not reported:\n%s", code, out)
		}
	})

	t.Run("a violating target is reported once", func(t *testing.T) {
		root := module(t, map[string]string{
			"a/a.go": shim("a", "eng_a"), "a/exports.txt": "eng_a\n",
			"b/b.go": bare("b", "eng_b"), "b/exports.txt": "eng_b\n",
		})
		code, out := vet(root, "a", "b")
		if n := strings.Count(out, "missing '#cgo noescape eng_b'"); code != 3 || n != 1 {
			t.Fatalf("exit %d, violation reported %d times, want once:\n%s", code, n, out)
		}
	})

	t.Run("membership needs an actual list", func(t *testing.T) {
		src := "package a\n/*\n#include <math.h>\n#cgo noescape eng_a\n#cgo nocallback eng_a\n" +
			"#cgo noescape floor\n#cgo nocallback floor\nvoid eng_a(void);\n*/\nimport \"C\"\n" +
			"func F() { C.eng_a(); C.floor(1) }\n"
		root := module(t, map[string]string{"a/a.go": src})
		if code, out := vet(root, "a"); code != 0 {
			t.Fatalf("libc call reported against an inferred list:\n%s", out)
		}
		write(t, filepath.Join(root, "a"), "exports.txt", "eng_a\n")
		if code, out := vet(root, "a"); code != 3 || !strings.Contains(out, "unlisted C.floor") {
			t.Fatalf("exit %d, call missing from exports.txt not reported:\n%s", code, out)
		}
	})
}
