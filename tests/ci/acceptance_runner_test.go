package ci_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var hex16 = regexp.MustCompile(`^[0-9a-f]{16}$`)

type acceptanceTierReport struct {
	Tier         int `json:"tier"`
	TestsPassed  int `json:"tests_passed"`
	TestsFailed  int `json:"tests_failed"`
	TestsSkipped int `json:"tests_skipped"`
}

type acceptanceReport struct {
	Status             string                 `json:"status"`
	Tier               string                 `json:"tier"`
	GoTestExitCode     int                    `json:"go_test_exit_code"`
	DurationS          int                    `json:"duration_s"`
	RuntimeFingerprint string                 `json:"runtime_fingerprint"`
	Tiers              []acceptanceTierReport `json:"tiers"`
	Totals             struct {
		TestsPassed  int `json:"tests_passed"`
		TestsFailed  int `json:"tests_failed"`
		TestsSkipped int `json:"tests_skipped"`
	} `json:"totals"`
}

// TestAcceptanceRunnerFailsClosedOnEmptyTiers runs tests/run_acceptance_tests.sh
// with an unmatching GUSSET_ACCEPTANCE_FILTER and proves that the runner exits
// non-zero and emits valid JSON reporting status FAILED rather than silently
// passing when tiers execute zero tests.
func TestAcceptanceRunnerFailsClosedOnEmptyTiers(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "tests", "run_acceptance_tests.sh")
	cmd := exec.Command(script, "--tier", "all", "--json")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GUSSET_ACCEPTANCE_FILTER=^TestNoSuchAcceptanceTierMatch$")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err == nil {
		t.Fatalf("run_acceptance_tests.sh succeeded with unmatching filter; want non-zero exit\nstdout:\n%s\nstderr:\n%s",
			stdout.String(), stderr.String())
	}

	var report acceptanceReport
	if decErr := json.Unmarshal(stdout.Bytes(), &report); decErr != nil {
		t.Fatalf("stdout is not valid JSON: %v\nstdout:\n%s\nstderr:\n%s",
			decErr, stdout.String(), stderr.String())
	}
	if report.Status != "FAILED" {
		t.Errorf("status = %q, want %q", report.Status, "FAILED")
	}
	if report.Tier != "all" {
		t.Errorf("tier = %q, want %q", report.Tier, "all")
	}
	if !hex16.MatchString(report.RuntimeFingerprint) {
		t.Errorf("runtime_fingerprint = %q, want 16 lowercase hex chars", report.RuntimeFingerprint)
	}
	if len(report.Tiers) != 5 {
		t.Fatalf("len(tiers) = %d, want 5", len(report.Tiers))
	}
	for i, tr := range report.Tiers {
		wantTier := i + 1
		if tr.Tier != wantTier {
			t.Errorf("tiers[%d].tier = %d, want %d", i, tr.Tier, wantTier)
		}
		if tr.TestsPassed != 0 || tr.TestsFailed != 0 || tr.TestsSkipped != 0 {
			t.Errorf("tier %d ran tests under unmatching filter: %+v", tr.Tier, tr)
		}
	}
	if report.Totals.TestsPassed != 0 {
		t.Errorf("totals.tests_passed = %d, want 0", report.Totals.TestsPassed)
	}
	// When the Rust archive is staged, `go test` itself exits 0 ([no tests to run]),
	// proving the runner failed closed specifically because of empty tiers.
	if _, statErr := os.Stat(filepath.Join(root, "target", "gusset", "libgusset.a")); statErr == nil {
		if report.GoTestExitCode != 0 {
			t.Errorf("go_test_exit_code = %d, want 0 when archive is staged and filter matches nothing", report.GoTestExitCode)
		}
	}
}

// TestRuntimeFingerprintScript verifies that tools/ci/runtime_fingerprint.sh
// prints a deterministic 16-hex SHA-256 digest.
func TestRuntimeFingerprintScript(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "tools", "ci", "runtime_fingerprint.sh")
	run := func() string {
		out, err := exec.Command(script).CombinedOutput()
		if err != nil {
			t.Fatalf("runtime_fingerprint.sh failed: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	first := run()
	if !hex16.MatchString(first) {
		t.Fatalf("runtime_fingerprint.sh = %q, want 16 lowercase hex chars", first)
	}
	second := run()
	if first != second {
		t.Fatalf("runtime_fingerprint.sh not deterministic: %q != %q", first, second)
	}
}
