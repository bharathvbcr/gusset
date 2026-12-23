package ci_test

import (
	"strings"
	"testing"
)

// The cross job must refuse targets outside linux/macOS, and a Go build with
// cgo off or GOOS=windows, by the named errors. A comment that merely contains
// the phrase is not that check: workflowSteps drops YAML comments between
// steps, and the run body is read with shell comments stripped.

func TestCrossJobRefusesUnsupportedTargetsByNamedError(t *testing.T) {
	lines := workflows(t)["matrix.yml"]
	if len(lines) == 0 {
		t.Fatal("matrix.yml missing")
	}
	for _, p := range unsupportedPlatformProblems(workflowSteps(jobLines(lines, "cross"))) {
		t.Error(p)
	}
}

func TestACommentIsNotAnUnsupportedPlatformCheck(t *testing.T) {
	lines := []string{
		"  cross:",
		"    steps:",
		"      # cargo check --locked -p gusset --target x86_64-unknown-freebsd",
		"      # gusset supports Linux and macOS only pthread_getattr_np E0425",
		"      # CGO_ENABLED=0 go build ./... gusset requires CGO_ENABLED=1 on Linux or macOS docs/platforms.md",
		"      - name: looks like a gate",
		"        run: |",
		"          # if cargo check --locked -p gusset --target x86_64-unknown-freebsd 2>err.txt; then",
		"          # if ! grep -q \"gusset supports Linux and macOS only\" err.txt; then",
		"          # if grep -q \"pthread_getattr_np\" err.txt || grep -q \"E0425\" err.txt; then",
		"          # if cargo check --locked -p gusset --target x86_64-unknown-illumos 2>err.txt; then",
		"          # if cargo check --locked -p gusset --target wasm32-unknown-unknown 2>err.txt; then",
		"          # if cargo check --locked -p gusset --target wasm32-wasip1 2>err.txt; then",
		"          # if CGO_ENABLED=0 go build ./... >err.txt 2>&1; then",
		"          # if GOOS=windows go build ./... >err.txt 2>&1; then",
		"          # if GOOS=wasip1 GOARCH=wasm go build ./... >err.txt 2>&1; then",
		"          # if GOOS=freebsd CGO_ENABLED=1 go build ./... >err.txt 2>&1; then",
		"          # grep -q \"gusset requires CGO_ENABLED=1 on Linux or macOS\"",
		"          # grep -q \"docs/platforms.md\"",
		"          # make cross",
		"          # x86_64-pc-windows-msvc",
		"          echo still green",
	}
	problems := unsupportedPlatformProblems(workflowSteps(lines))
	if len(problems) == 0 {
		t.Fatal("a comment containing the phrase was treated as the check")
	}
	for _, want := range []string{"FreeBSD", "illumos", "wasm32-unknown-unknown", "wasm32-wasip1", "CGO_ENABLED=0", "GOOS=wasip1", "make cross", "Windows"} {
		found := false
		for _, p := range problems {
			if strings.Contains(p, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("comment-only workflow did not report %q missing: %v", want, problems)
		}
	}
}

func jobLines(lines []string, name string) []string {
	var out []string
	in := false
	for _, l := range lines {
		if jobHeader.MatchString(l) {
			id, _ := jobID(l)
			in = id == name
		}
		if in {
			out = append(out, l)
		}
	}
	return out
}

func unsupportedPlatformProblems(steps [][]string) []string {
	var problems []string
	if !hasMakeCross(steps) {
		problems = append(problems, "supported-target step `make cross` is gone")
	}
	if !hasRustNamedRefusal(steps, "x86_64-pc-windows-msvc", false) {
		problems = append(problems, "Windows cargo check no longer fails the job unless the named error is present")
	}
	if !hasRustNamedRefusal(steps, "x86_64-unknown-freebsd", true) {
		problems = append(problems, "FreeBSD cargo check no longer fails the job on success, a missing named error, or E0425/pthread_getattr_np")
	}
	if !hasRustNamedRefusal(steps, "x86_64-unknown-openbsd", true) && !hasRustNamedRefusal(steps, "x86_64-unknown-illumos", true) {
		problems = append(problems, "neither OpenBSD nor illumos cargo check fails the job on success, a missing named error, or E0425/pthread_getattr_np")
	}
	if !hasRustNamedRefusal(steps, "wasm32-unknown-unknown", false) {
		problems = append(problems, "wasm32-unknown-unknown cargo check no longer fails the job unless the named error is present")
	}
	if !hasRustNamedRefusal(steps, "wasm32-wasip1", false) {
		problems = append(problems, "wasm32-wasip1 cargo check no longer fails the job unless the named error is present")
	}
	if !hasGoNamedRefusal(steps) {
		problems = append(problems, "CGO_ENABLED=0, GOOS=windows, GOOS=wasip1 GOARCH=wasm, or GOOS=freebsd CGO_ENABLED=1 go build no longer fails the job unless it prints the named cgo error and docs/platforms.md")
	}
	return problems
}

func hasMakeCross(steps [][]string) bool {
	for _, st := range steps {
		for line := range strings.SplitSeq(stepCode(st), "\n") {
			if strings.TrimSpace(line) == "make cross" {
				return true
			}
		}
	}
	return false
}

func hasRustNamedRefusal(steps [][]string, target string, cascade bool) bool {
	needle := "if cargo check --locked -p gusset --target " + target + " 2>err.txt; then"
	named := `if ! grep -q "` + platformRefusalPhrase + `" err.txt; then`
	cascadeLine := `if grep -q "pthread_getattr_np" err.txt || grep -q "E0425" err.txt; then`
	for _, st := range steps {
		code := stepCode(st)
		if !strings.Contains(code, needle) || !strings.Contains(code, named) || !strings.Contains(code, "exit 1") {
			continue
		}
		if cascade && !strings.Contains(code, cascadeLine) {
			continue
		}
		return true
	}
	return false
}

func hasGoNamedRefusal(steps [][]string) bool {
	cgo := "if CGO_ENABLED=0 go build ./... >err.txt 2>&1; then"
	win := "if GOOS=windows go build ./... >err.txt 2>&1; then"
	wasi := "if GOOS=wasip1 GOARCH=wasm go build ./... >err.txt 2>&1; then"
	freebsd := "if GOOS=freebsd CGO_ENABLED=1 go build ./... >err.txt 2>&1; then"
	phrase := `grep -q "gusset requires CGO_ENABLED=1 on Linux or macOS"`
	doc := `grep -q "docs/platforms.md"`
	for _, st := range steps {
		code := stepCode(st)
		if strings.Contains(code, cgo) && strings.Contains(code, win) && strings.Contains(code, wasi) && strings.Contains(code, freebsd) && strings.Contains(code, phrase) && strings.Contains(code, doc) && strings.Contains(code, "exit 1") {
			return true
		}
	}
	return false
}

func stepCode(step []string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(stepRunBody(step), "\n") {
		b.WriteString(stripComment(line))
		b.WriteByte('\n')
	}
	return b.String()
}
