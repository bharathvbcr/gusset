package ci_test

import (
	"regexp"
	"strings"
	"testing"
)

// Expanded PR platform safety gates:
//   - musl runs both x86_64-unknown-linux-musl (ubuntu-latest) and
//     aarch64-unknown-linux-musl (ubuntu-24.04-arm) with debug + release Rust
//     workspace tests and the full Go suite under GUSSET_REQUIRE_LEAK_PROFILE=1.
//   - cross includes aarch64-unknown-linux-musl in its toolchain targets.
//   - cgocheck2, memlimit, and race run on both ubuntu-latest and macos-latest
//     with llvm-tools installed for Mach-O LTO stripping.
//   - macOS runs make alloc-gate without noisy latency comparisons.

func TestExpandedPlatformSafetyMatrix(t *testing.T) {
	lines := workflows(t)["matrix.yml"]
	if len(lines) == 0 {
		t.Fatal("matrix.yml missing")
	}
	for _, p := range platformMatrixProblems(lines) {
		t.Error(p)
	}
}

func platformMatrixProblems(lines []string) []string {
	var problems []string

	// 1. musl matrix: both x86_64 and ARM64, debug + release Rust workspace
	// tests, full Go test suite with GUSSET_REQUIRE_LEAK_PROFILE=1.
	musl := strings.Join(jobLines(lines, "musl"), "\n")
	if musl == "" {
		problems = append(problems, "matrix.yml has no musl job")
	} else {
		for _, want := range []string{
			"runs-on: ${{ matrix.os }}",
			"os: ubuntu-latest",
			"target: x86_64-unknown-linux-musl",
			"os: ubuntu-24.04-arm",
			"target: aarch64-unknown-linux-musl",
			"RUSTUP_INIT_SHA256_X86_64_MUSL",
			"RUSTUP_INIT_SHA256_AARCH64_MUSL",
			"cargo test --locked --workspace\n",
			"cargo test --locked --workspace --release",
			"GUSSET_REQUIRE_LEAK_PROFILE: '1'",
		} {
			if !strings.Contains(musl, want) {
				problems = append(problems, "musl job missing "+strings.TrimSpace(want))
			}
		}
		if !regexp.MustCompile(`go test\b[^\n]*\./\.\.\.`).MatchString(musl) {
			problems = append(problems, "musl job does not run the full Go test suite (`go test ... ./...`)")
		}
	}

	// 2. cross job toolchain targets include aarch64-unknown-linux-musl.
	cross := strings.Join(jobLines(lines, "cross"), "\n")
	if !strings.Contains(cross, "aarch64-unknown-linux-musl") {
		problems = append(problems, "cross job targets omit aarch64-unknown-linux-musl")
	}

	// 3. cgocheck2, memlimit, and race run on both ubuntu-latest and macos-latest
	// (with race also covering ubuntu-24.04-arm via matrix.include) and install
	// llvm-tools for Mach-O LTO stripping.
	for _, id := range []string{"cgocheck2", "memlimit", "race"} {
		body := strings.Join(jobLines(lines, id), "\n")
		if body == "" {
			problems = append(problems, "matrix.yml has no "+id+" job")
			continue
		}
		if !regexp.MustCompile(`runs-on:[^\n]*matrix\.os`).MatchString(body) {
			problems = append(problems, id+" job does not route runs-on through matrix.os")
		}
		hasListMatrix := regexp.MustCompile(`os:\s*\[[^\]]*ubuntu-latest[^\]]*macos-latest[^\]]*\]`).MatchString(body)
		hasIncludeMatrix := strings.Contains(body, "os: ubuntu-latest") && strings.Contains(body, "os: macos-latest")
		if !hasListMatrix && !hasIncludeMatrix {
			problems = append(problems, id+" job matrix does not cover both ubuntu-latest and macos-latest")
		}
		if !regexp.MustCompile(`components:[^\n]*llvm-tools`).MatchString(body) {
			problems = append(problems, id+" job does not install llvm-tools for Darwin Mach-O LTO stripping")
		}
	}

	// 4. macOS allocation gate runs make alloc-gate without latency regression
	// comparisons (benchgate regress).
	unit := strings.Join(jobLines(lines, "unit"), "\n")
	foundMacAlloc := false
	for _, st := range workflowSteps(strings.Split(unit, "\n")) {
		joined := strings.Join(st, "\n")
		if strings.Contains(joined, "runner.os == 'macOS'") && strings.Contains(joined, "make alloc-gate") {
			foundMacAlloc = true
			if strings.Contains(joined, "benchgate regress") {
				problems = append(problems, "macOS allocation gate must not run noisy latency comparisons (benchgate regress)")
			}
			if !strings.Contains(joined, "BenchmarkHandleChurn") {
				problems = append(problems, "macOS allocation gate whole-package bench run must skip BenchmarkHandleChurn")
			}
		}
	}
	if !foundMacAlloc {
		problems = append(problems, "matrix.yml has no macOS allocation-gate step running make alloc-gate")
	}

	return problems
}

func TestPlantedPlatformMatrixRegressionsAreCaught(t *testing.T) {
	realLines := workflows(t)["matrix.yml"]
	if probs := platformMatrixProblems(realLines); len(probs) != 0 {
		t.Fatalf("real matrix.yml failed platformMatrixProblems: %v", probs)
	}
	realText := strings.Join(realLines, "\n")

	replaceInJob := func(job, old, new string) string {
		orig := strings.Join(jobLines(realLines, job), "\n")
		if !strings.Contains(orig, old) {
			t.Fatalf("job %s does not contain %q", job, old)
		}
		return strings.Replace(realText, orig, strings.Replace(orig, old, new, 1), 1)
	}

	for name, mutated := range map[string]string{
		"dropped arm64 musl leg":          replaceInJob("musl", "target: aarch64-unknown-linux-musl", "target: x86_64-unknown-linux-musl"),
		"dropped musl release rust tests": replaceInJob("musl", "cargo test --locked --workspace --release", "echo skipped"),
		"dropped cross arm64 musl":        replaceInJob("cross", "            aarch64-unknown-linux-musl,\n", ""),
		"dropped macos from cgocheck2":    replaceInJob("cgocheck2", "os: [ubuntu-latest, macos-latest]", "os: [ubuntu-latest]"),
		"dropped macos from memlimit":     replaceInJob("memlimit", "os: [ubuntu-latest, macos-latest]", "os: [ubuntu-latest]"),
		"dropped llvm-tools from race":    replaceInJob("race", "components: llvm-tools", "components: clippy"),
		"dropped macos alloc-gate":        replaceInJob("unit", "make alloc-gate ALLOC_FILE=new.txt", "echo skipped"),
	} {
		if probs := platformMatrixProblems(strings.Split(mutated, "\n")); len(probs) == 0 {
			t.Errorf("%s: planted regression was not caught", name)
		}
	}
}
