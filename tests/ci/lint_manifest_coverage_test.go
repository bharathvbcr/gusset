package ci_test

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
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

// parseLintShList extracts whitespace-separated tokens from a top-level
// VAR="..." assignment in tools/ci/lint.sh.
func parseLintShList(lintSh, varName string) ([]string, error) {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(varName) + `="([^"]*)"`)
	m := re.FindStringSubmatch(lintSh)
	if m == nil {
		return nil, fmt.Errorf("tools/ci/lint.sh does not define %s=\"...\"", varName)
	}
	return strings.Fields(m[1]), nil
}

// manifestCoverageViolations checks that every non-testdata go.mod is listed in
// lintGoMods, every non-testdata Cargo.toml is either root Cargo.toml, a root
// workspace member, or listed in lintCargoManifests, and that neither list
// contains stale or duplicate entries.
func manifestCoverageViolations(
	goModsOnDisk, cargoTomlsOnDisk, workspaceMembers, lintGoMods, lintCargoManifests []string,
) []string {
	var probs []string

	goDiskSet := make(map[string]bool, len(goModsOnDisk))
	for _, p := range goModsOnDisk {
		goDiskSet[p] = true
	}
	lintGoSet := make(map[string]bool, len(lintGoMods))
	for _, p := range lintGoMods {
		if lintGoSet[p] {
			probs = append(probs, fmt.Sprintf("tools/ci/lint.sh GO_MODS lists %s more than once", p))
		}
		lintGoSet[p] = true
		if !goDiskSet[p] {
			probs = append(probs, fmt.Sprintf("tools/ci/lint.sh GO_MODS lists %s, which does not exist on disk", p))
		}
	}
	for _, p := range goModsOnDisk {
		if !lintGoSet[p] {
			probs = append(probs, fmt.Sprintf("unlisted Go module %s: register it in GO_MODS in tools/ci/lint.sh", p))
		}
	}

	wsMemberManifests := make(map[string]bool, len(workspaceMembers))
	for _, m := range workspaceMembers {
		wsMemberManifests[filepath.ToSlash(filepath.Join(m, "Cargo.toml"))] = true
	}

	cargoDiskSet := make(map[string]bool, len(cargoTomlsOnDisk))
	for _, p := range cargoTomlsOnDisk {
		cargoDiskSet[p] = true
	}
	lintCargoSet := make(map[string]bool, len(lintCargoManifests))
	for _, p := range lintCargoManifests {
		if lintCargoSet[p] {
			probs = append(probs, fmt.Sprintf("tools/ci/lint.sh STANDALONE_CARGO_MANIFESTS lists %s more than once", p))
		}
		lintCargoSet[p] = true
		if p == "Cargo.toml" {
			probs = append(probs, "tools/ci/lint.sh STANDALONE_CARGO_MANIFESTS should not list root Cargo.toml")
		}
		if wsMemberManifests[p] {
			probs = append(probs, fmt.Sprintf("tools/ci/lint.sh STANDALONE_CARGO_MANIFESTS lists %s, which is already a root Cargo workspace member", p))
		}
		if !cargoDiskSet[p] {
			probs = append(probs, fmt.Sprintf("tools/ci/lint.sh STANDALONE_CARGO_MANIFESTS lists %s, which does not exist on disk", p))
		}
	}
	for _, p := range cargoTomlsOnDisk {
		if p == "Cargo.toml" || wsMemberManifests[p] || lintCargoSet[p] {
			continue
		}
		probs = append(probs, fmt.Sprintf("unlisted Cargo manifest %s: add it to root Cargo.toml [workspace].members or register it in STANDALONE_CARGO_MANIFESTS in tools/ci/lint.sh", p))
	}

	sort.Strings(probs)
	return probs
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

func scanRepoManifests(t *testing.T, repoRoot string) (goMods, cargoTomls []string) {
	t.Helper()
	err := filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "target" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		switch d.Name() {
		case "go.mod":
			rel, err := filepath.Rel(repoRoot, p)
			if err != nil {
				return err
			}
			goMods = append(goMods, filepath.ToSlash(rel))
		case "Cargo.toml":
			rel, err := filepath.Rel(repoRoot, p)
			if err != nil {
				return err
			}
			cargoTomls = append(cargoTomls, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", repoRoot, err)
	}
	sort.Strings(goMods)
	sort.Strings(cargoTomls)
	return goMods, cargoTomls
}

func TestAllManifestsCoveredByWorkspaceOrLintSh(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	goModsOnDisk, cargoTomlsOnDisk := scanRepoManifests(t, repoRoot)

	cargoBytes, err := os.ReadFile(filepath.Join(repoRoot, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	workspaceMembers, err := parseWorkspaceMembers(string(cargoBytes))
	if err != nil {
		t.Fatal(err)
	}

	lintBytes, err := os.ReadFile(filepath.Join(repoRoot, "tools/ci/lint.sh"))
	if err != nil {
		t.Fatal(err)
	}
	lintSh := string(lintBytes)

	lintGoMods, err := parseLintShList(lintSh, "GO_MODS")
	if err != nil {
		t.Fatal(err)
	}
	lintCargoManifests, err := parseLintShList(lintSh, "STANDALONE_CARGO_MANIFESTS")
	if err != nil {
		t.Fatal(err)
	}

	for _, prob := range manifestCoverageViolations(
		goModsOnDisk, cargoTomlsOnDisk, workspaceMembers, lintGoMods, lintCargoManifests,
	) {
		t.Error(prob)
	}

	// Verify lint.sh pins --target-dir for the uniffi umbrella crate and keeps
	// gussetvet scoped to the root module.
	if !strings.Contains(lintSh, uniffiTargetDir) {
		t.Errorf("tools/ci/lint.sh does not pass %q when linting %s", uniffiTargetDir, uniffiManifest)
	}
	if !strings.Contains(lintSh, "step_gussetvet() { go run ./tools/gussetvet; }") {
		t.Error("tools/ci/lint.sh step_gussetvet must remain scoped to root internal/ffi (go run ./tools/gussetvet)")
	}
}

func TestPlantedManifestDriftIsCaught(t *testing.T) {
	baseGo := []string{"go.mod", "bench/r14/host/go.mod", "bench/seed/go/go.mod", "bench/seed/esc/go.mod"}
	baseCargo := []string{
		"Cargo.toml",
		"crates/gusset/Cargo.toml",
		"crates/gusset-example/Cargo.toml",
		"bench/seed/rs/Cargo.toml",
		"bench/r14/engine_a/Cargo.toml",
		"bench/r14/engine_b/Cargo.toml",
		"examples/uniffi_bindgen_go/rust/Cargo.toml",
		"fuzz/Cargo.toml",
	}
	baseWS := []string{"crates/gusset", "crates/gusset-example", "bench/seed/rs"}
	baseStandalone := []string{
		"bench/r14/engine_a/Cargo.toml",
		"bench/r14/engine_b/Cargo.toml",
		"examples/uniffi_bindgen_go/rust/Cargo.toml",
		"fuzz/Cargo.toml",
	}

	if probs := manifestCoverageViolations(baseGo, baseCargo, baseWS, baseGo, baseStandalone); len(probs) != 0 {
		t.Fatalf("clean baseline flagged: %v", probs)
	}

	cases := []struct {
		name       string
		goDisk     []string
		cargoDisk  []string
		ws         []string
		lintGo     []string
		lintCargo  []string
		wantSubstr string
	}{
		{
			name:       "unlisted go.mod",
			goDisk:     append(append([]string(nil), baseGo...), "bench/newmod/go.mod"),
			cargoDisk:  baseCargo,
			ws:         baseWS,
			lintGo:     baseGo,
			lintCargo:  baseStandalone,
			wantSubstr: "bench/newmod/go.mod",
		},
		{
			name:       "unlisted Cargo.toml",
			goDisk:     baseGo,
			cargoDisk:  append(append([]string(nil), baseCargo...), "bench/newcrate/Cargo.toml"),
			ws:         baseWS,
			lintGo:     baseGo,
			lintCargo:  baseStandalone,
			wantSubstr: "bench/newcrate/Cargo.toml",
		},
		{
			name:       "stale GO_MODS entry",
			goDisk:     baseGo,
			cargoDisk:  baseCargo,
			ws:         baseWS,
			lintGo:     append(append([]string(nil), baseGo...), "bench/deleted/go.mod"),
			lintCargo:  baseStandalone,
			wantSubstr: "bench/deleted/go.mod",
		},
		{
			name:       "stale STANDALONE_CARGO_MANIFESTS entry",
			goDisk:     baseGo,
			cargoDisk:  baseCargo,
			ws:         baseWS,
			lintGo:     baseGo,
			lintCargo:  append(append([]string(nil), baseStandalone...), "bench/deleted/Cargo.toml"),
			wantSubstr: "bench/deleted/Cargo.toml",
		},
		{
			name:       "workspace member duplicated in standalone list",
			goDisk:     baseGo,
			cargoDisk:  baseCargo,
			ws:         baseWS,
			lintGo:     baseGo,
			lintCargo:  append(append([]string(nil), baseStandalone...), "bench/seed/rs/Cargo.toml"),
			wantSubstr: "already a root Cargo workspace member",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probs := manifestCoverageViolations(c.goDisk, c.cargoDisk, c.ws, c.lintGo, c.lintCargo)
			if len(probs) == 0 {
				t.Fatalf("planted drift %q was not caught", c.name)
			}
			joined := strings.Join(probs, "\n")
			if !strings.Contains(joined, c.wantSubstr) {
				t.Errorf("problems %q do not mention %q", joined, c.wantSubstr)
			}
		})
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
	// binary earlier in the caller's PATH.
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

	// Create a minimal throwaway repo containing the 4 Go module dirs so
	// step_staticcheck can cd into each one and invoke our stub.
	tmpRepo := t.TempDir()
	for _, mod := range []string{"go.mod", "bench/r14/host/go.mod", "bench/seed/go/go.mod", "bench/seed/esc/go.mod"} {
		p := filepath.Join(tmpRepo, mod)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("module example\ngo 1.27\n"), 0o644); err != nil {
			t.Fatal(err)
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
