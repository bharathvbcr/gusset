package ci_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// From #196: every repository path a specs/*/data-model.md cites in backticks
// must exist, so the data model cannot keep naming a file after it moves.
// (The hardcoded-home-path guard #196 also carried is #199's
// TestSpecsHaveNoHardcodedLocalPaths in ci_local_test.go.)

var repoFileExtensions = map[string]bool{
	".rs":   true,
	".go":   true,
	".h":    true,
	".c":    true,
	".md":   true,
	".txt":  true,
	".yaml": true,
	".yml":  true,
	".toml": true,
	".sh":   true,
	".json": true,
	".pc":   true,
	".in":   true,
}

func looksLikeRepoPath(tok string) bool {
	if tok == "" || strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, ".") {
		return false
	}
	if strings.ContainsAny(tok, " \t*+()[]=:#,\"'") {
		return false
	}
	if strings.HasSuffix(tok, "/") {
		return true
	}
	return repoFileExtensions[filepath.Ext(tok)]
}

// dataModelPathProblems verifies that every backticked repository file or
// directory path in src exists under repoRoot. It returns the list of missing
// path diagnostics and the number of candidate paths checked.
func dataModelPathProblems(relPath, src, repoRoot string) ([]string, int) {
	var problems []string
	checked := 0
	inFence := false
	for i, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range backticked.FindAllStringSubmatch(line, -1) {
			tok := m[1]
			if !looksLikeRepoPath(tok) {
				continue
			}
			checked++
			full := filepath.Join(repoRoot, filepath.FromSlash(tok))
			if _, err := os.Stat(full); err != nil {
				problems = append(problems, fmt.Sprintf("%s:%d: referenced path %q does not exist", relPath, i+1, tok))
			}
		}
	}
	return problems, checked
}

func TestSpecDataModelPathsExist(t *testing.T) {
	files, err := filepath.Glob("../../specs/*/data-model.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no specs/*/data-model.md files found; the check examined nothing")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel("../..", f)
		if err != nil {
			rel = f
		}
		problems, checked := dataModelPathProblems(filepath.ToSlash(rel), string(b), "../..")
		if checked == 0 {
			t.Errorf("%s: no repository paths were checked; the extractor no longer matches data-model.md", rel)
		}
		for _, p := range problems {
			t.Error(p)
		}
	}
}

func TestPlantedDataModelPathsAreCaught(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"crates/gusset/src/ffi/mod.rs",
		"crates/gusset/src/ffi/alloc.rs",
		"stats.go",
		"internal/isolate/wire.go",
	} {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const validDoc = "# Data Model\n" +
		"| `AbiLayout` | `crates/gusset/src/ffi/mod.rs` | `#[repr(C)]` |\n" +
		"| `AllocStats` | `crates/gusset/src/ffi/alloc.rs`, `stats.go` | `errors.Is`, `*gusset.Error`, `encoding/json` |\n" +
		"| `Caller` | `internal/isolate/`, `internal/isolate/wire.go` | `gusset.MaxBufferBytes/3*4 + 64 KiB`, `GUSSET_RING_*` |\n"
	problems, checked := dataModelPathProblems("specs/001/data-model.md", validDoc, root)
	if len(problems) != 0 {
		t.Fatalf("valid paths were refused: %v", problems)
	}
	if checked != 5 {
		t.Fatalf("checked %d paths, want 5", checked)
	}

	const plantedDoc = "# Data Model\n" +
		"| `AbiLayout` | `crates/gusset/src/ffi/fields.rs` |\n" +
		"| `AllocStats` | `crates/gusset/src/alloc.rs`, `stats.go` |\n" +
		"| `Caller` | `internal/missing/` |\n"
	problems, checked = dataModelPathProblems("specs/001/data-model.md", plantedDoc, root)
	if checked != 4 {
		t.Fatalf("checked %d paths on planted doc, want 4", checked)
	}
	if len(problems) != 3 {
		t.Fatalf("planted broken paths: got %d problems (%v), want 3", len(problems), problems)
	}
	for i, want := range []string{
		"crates/gusset/src/ffi/fields.rs",
		"crates/gusset/src/alloc.rs",
		"internal/missing/",
	} {
		if !strings.Contains(problems[i], want) {
			t.Errorf("problem[%d] = %q, want it to name %q", i, problems[i], want)
		}
	}
}
