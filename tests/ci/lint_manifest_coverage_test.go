package ci_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// parseWorkspaceMembers extracts the string entries of [workspace] members = [...]
// from a Cargo.toml file.
func parseWorkspaceMembers(cargoToml string) ([]string, error) {
	lines := strings.Split(cargoToml, "\n")
	inWorkspace := false
	inMembers := false
	var members []string
	quoted := regexp.MustCompile(`"([^"]+)"`)

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inWorkspace = line == "[workspace]"
			inMembers = false
			continue
		}
		if !inWorkspace {
			continue
		}
		if strings.HasPrefix(line, "members") && strings.Contains(line, "=") {
			inMembers = true
			rhs := line[strings.Index(line, "=")+1:]
			for _, m := range quoted.FindAllStringSubmatch(rhs, -1) {
				members = append(members, filepath.ToSlash(m[1]))
			}
			if strings.Contains(rhs, "]") {
				inMembers = false
			}
			continue
		}
		if inMembers {
			for _, m := range quoted.FindAllStringSubmatch(line, -1) {
				members = append(members, filepath.ToSlash(m[1]))
			}
			if strings.Contains(line, "]") {
				inMembers = false
			}
		}
	}
	if len(members) == 0 {
		return nil, fmt.Errorf("no [workspace] members found in Cargo.toml")
	}
	return members, nil
}

// gobinPathPrecedenceViolations checks that tools/ci/lint.sh prepends $gobin
// ahead of $PATH rather than appending it.
func gobinPathPrecedenceViolations(lintSh string) []string {
	var probs []string
	appendRe := regexp.MustCompile(`(?m)^\s*(?:export\s+)?PATH="\$PATH:\$gobin"`)
	prependRe := regexp.MustCompile(`(?m)PATH="\$gobin:\$PATH"`)
	if appendRe.MatchString(lintSh) {
		probs = append(probs, `tools/ci/lint.sh appends $gobin to PATH (PATH="$PATH:$gobin"); prepend it so pinned Go linters shadow stale system binaries`)
	}
	if !prependRe.MatchString(lintSh) {
		probs = append(probs, `tools/ci/lint.sh does not prepend $gobin to PATH (expected PATH="$gobin:$PATH")`)
	}
	return probs
}

func TestBenchSeedRsConsolidatedIntoRootWorkspace(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	cargoBytes, err := os.ReadFile(filepath.Join(repoRoot, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	members, err := parseWorkspaceMembers(string(cargoBytes))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(members, "bench/seed/rs") {
		t.Errorf("root Cargo.toml [workspace].members = %v, missing bench/seed/rs", members)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "bench/seed/rs/Cargo.lock")); !os.IsNotExist(err) {
		t.Errorf("bench/seed/rs/Cargo.lock should not exist once consolidated into the root workspace")
	}

	// Verify lint.sh delegates multi-manifest Go/Cargo linting to cigate.
	lintBytes, err := os.ReadFile(filepath.Join(repoRoot, "tools/ci/lint.sh"))
	if err != nil {
		t.Fatal(err)
	}
	lintSh := string(lintBytes)
	for _, step := range []string{"go-vet", "gussetvet", "staticcheck", "govulncheck", "cargo-clippy", "cargo-fmt", "cargo-deny"} {
		if !strings.Contains(lintSh, "run_cigate lint") || !strings.Contains(lintSh, step) {
			t.Errorf("tools/ci/lint.sh does not delegate %s to cigate", step)
		}
	}
}

func TestLintShPrependsGobinToPath(t *testing.T) {
	lintBytes, err := os.ReadFile("../../tools/ci/lint.sh")
	if err != nil {
		t.Fatal(err)
	}
	lintSh := string(lintBytes)

	if probs := gobinPathPrecedenceViolations(lintSh); len(probs) != 0 {
		t.Errorf("tools/ci/lint.sh PATH precedence check failed: %v", probs)
	}

	// Planted violation: appending $gobin after $PATH must be caught.
	planted := "gobin=$(go env GOBIN)\nPATH=\"$PATH:$gobin\"\n"
	if probs := gobinPathPrecedenceViolations(planted); len(probs) == 0 {
		t.Fatal("planted PATH=\"$PATH:$gobin\" was not caught")
	}

	// Behavioral verification: a pinned binary in $gobin must win over a stale
	// binary earlier in the caller's PATH across all 4 Go modules.
	versionsBytes, err := os.ReadFile("../../tools/ci/versions.env")
	if err != nil {
		t.Fatal(err)
	}
	verMatch := regexp.MustCompile(`(?m)^STATICCHECK_VERSION=v?([^\s]+)`).FindStringSubmatch(string(versionsBytes))
	if verMatch == nil {
		t.Fatal("could not read STATICCHECK_VERSION from tools/ci/versions.env")
	}
	pinnedVer := verMatch[1]

	fakeGobin := t.TempDir()
	fakeSys := t.TempDir()
	marker := filepath.Join(t.TempDir(), "invoked.txt")

	pinnedStub := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = -version ]; then echo \"staticcheck (%s)\"; exit 0; fi\necho pinned >> %q\nexit 0\n", pinnedVer, marker)
	staleStub := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo \"staticcheck (0.0.1-stale)\"; exit 0; fi\necho stale >&2\nexit 1\n"

	if err := os.WriteFile(filepath.Join(fakeGobin, "staticcheck"), []byte(pinnedStub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeSys, "staticcheck"), []byte(staleStub), 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a minimal git-tracked throwaway repo containing all 4 Go module
	// dirs so cigate discovers each one and invokes our stub.
	tmpRepo := t.TempDir()
	for _, mod := range []string{"go.mod", "bench/r14/host/go.mod", "bench/seed/go/go.mod", "bench/seed/esc/go.mod"} {
		p := filepath.Join(tmpRepo, mod)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("module example\n\ngo 1.27\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = tmpRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	scriptAbs, err := filepath.Abs("../../tools/ci/lint.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", scriptAbs, "staticcheck")
	cmd.Env = append(os.Environ(),
		"LINT_ROOT="+tmpRepo,
		"GOBIN="+fakeGobin,
		"PATH="+fakeSys+":"+os.Getenv("PATH"),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("lint.sh staticcheck failed to prefer $gobin over stale system binary: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "staticcheck PASS") {
		t.Fatalf("expected staticcheck PASS in output:\n%s", out)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("pinned staticcheck stub was never invoked: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if len(lines) != 4 {
		t.Errorf("expected pinned staticcheck stub to run for all 4 Go modules, ran %d times", len(lines))
	}
}
