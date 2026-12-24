package ci_test

import (
	"os"
	"strings"
	"testing"
)

const r2RefusalPhrase = "gusset requires panic = 'unwind'"

// The cross job must refuse a release profile override that sets panic=abort,
// asserting the declared R2 compile_error! message. A comment that merely
// contains the command or phrase is not that check: workflowSteps drops YAML
// comments between steps, and stepCode strips shell comments from run bodies.

func TestCrossJobRefusesPanicAbortProfileOverride(t *testing.T) {
	lines := workflows(t)["matrix.yml"]
	if len(lines) == 0 {
		t.Fatal("matrix.yml missing")
	}
	for _, p := range r2PanicGateProblems(workflowSteps(jobLines(lines, "cross"))) {
		t.Error(p)
	}
}

func TestACommentIsNotAnR2PanicAbortCheck(t *testing.T) {
	lines := []string{
		"  cross:",
		"    steps:",
		"      # CARGO_PROFILE_RELEASE_PANIC=abort cargo check --locked -p gusset --release",
		"      # gusset requires panic = 'unwind' (R2)",
		"      - name: looks like an R2 gate",
		"        run: |",
		"          # if CARGO_PROFILE_RELEASE_PANIC=abort cargo check --locked -p gusset --release 2>err.txt; then",
		"          # if ! grep -q \"gusset requires panic = 'unwind'\" err.txt || ! grep -q \"(R2)\" err.txt; then",
		"          # exit 1",
		"          echo still green",
	}
	problems := r2PanicGateProblems(workflowSteps(lines))
	if len(problems) == 0 {
		t.Fatal("a comment containing the R2 check was treated as an executable gate")
	}
}

func TestLibRsDeclaresR2PanicUnwindCompileError(t *testing.T) {
	b, err := os.ReadFile("../../crates/gusset/src/lib.rs")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, `#[cfg(not(panic = "unwind"))]`) {
		t.Error(`crates/gusset/src/lib.rs is missing #[cfg(not(panic = "unwind"))] R2 guard`)
	}
	if !strings.Contains(src, r2RefusalPhrase) || !strings.Contains(src, "(R2)") {
		t.Errorf("crates/gusset/src/lib.rs R2 compile_error! must contain %q and %q", r2RefusalPhrase, "(R2)")
	}
}

func r2PanicGateProblems(steps [][]string) []string {
	needle := "if CARGO_PROFILE_RELEASE_PANIC=abort cargo check --locked -p gusset --release 2>err.txt; then"
	phrase := `grep -q "` + r2RefusalPhrase + `" err.txt`
	rule := `grep -q "(R2)" err.txt`
	for _, st := range steps {
		code := stepCode(st)
		if strings.Contains(code, needle) &&
			strings.Contains(code, phrase) &&
			strings.Contains(code, rule) &&
			strings.Contains(code, "exit 1") {
			return nil
		}
	}
	return []string{
		"cross job no longer fails when CARGO_PROFILE_RELEASE_PANIC=abort succeeds or omits the declared R2 error message",
	}
}
