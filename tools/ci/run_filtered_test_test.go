package ci

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runFilteredWrapper(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	script, err := filepath.Abs("run-filtered-test.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{script}, args...)...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestRunFilteredTestModes(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantPass bool
		wantText string
	}{
		{
			name:     "go-test passing output",
			args:     []string{"--mode", "go-test", "--", "sh", "-c", "echo '=== RUN   TestAlpha'; echo '--- PASS: TestAlpha (0.00s)'; echo 'PASS'"},
			wantPass: true,
			wantText: "--- PASS: TestAlpha",
		},
		{
			name:     "go-test no tests to run fails closed",
			args:     []string{"--mode", "go-test", "--", "sh", "-c", "echo 'testing: warning: no tests to run'; echo 'PASS'; echo 'ok  example/pkg 0.001s [no tests to run]'"},
			wantPass: false,
			wantText: "::error::",
		},
		{
			name:     "go-test zero pass lines fails closed",
			args:     []string{"--mode", "go-test", "--", "sh", "-c", "echo 'ok  example/pkg 0.001s'"},
			wantPass: false,
			wantText: "zero '--- PASS:'",
		},
		{
			name:     "go-test require-pass satisfied",
			args:     []string{"--mode", "go-test", "--require-pass", "TestAlpha", "--require-pass", "TestBeta.*", "--", "sh", "-c", "echo '--- PASS: TestAlpha (0.00s)'; echo '--- PASS: TestBetaOne (0.01s)'"},
			wantPass: true,
		},
		{
			name:     "go-test require-pass missing fails closed",
			args:     []string{"--mode", "go-test", "--require-pass", "TestAlpha", "--require-pass", "TestMissing", "--", "sh", "-c", "echo '--- PASS: TestAlpha (0.00s)'"},
			wantPass: false,
			wantText: "TestMissing",
		},
		{
			name:     "go-test nonzero exit fails closed even with PASS output",
			args:     []string{"--mode", "go-test", "--", "sh", "-c", "echo '--- PASS: TestAlpha (0.00s)'; exit 7"},
			wantPass: false,
		},
		{
			name:     "go-bin passing output",
			args:     []string{"--mode", "go-bin", "--", "sh", "-c", "echo '=== RUN   TestHammer'; echo '--- PASS: TestHammer (0.01s)'; echo 'PASS'"},
			wantPass: true,
		},
		{
			name:     "go-bin warning no tests to run fails closed",
			args:     []string{"--mode", "go-bin", "--", "sh", "-c", "echo 'testing: warning: no tests to run'; echo 'PASS'"},
			wantPass: false,
			wantText: "::error::",
		},
		{
			name:     "cargo-test passing output",
			args:     []string{"--mode", "cargo-test", "--", "sh", "-c", "echo 'test pool::tests::worker_stack ... ok'; echo 'test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 42 filtered out; finished in 0.01s'"},
			wantPass: true,
		},
		{
			name:     "cargo-test zero passed fails closed",
			args:     []string{"--mode", "cargo-test", "--", "sh", "-c", "echo 'test result: ok. 0 passed; 0 failed; 0 ignored; 0 measured; 42 filtered out; finished in 0.00s'"},
			wantPass: false,
			wantText: "zero tests passed",
		},
		{
			name:     "cargo-test missing summary fails closed",
			args:     []string{"--mode", "cargo-test", "--", "sh", "-c", "echo 'running 0 tests'"},
			wantPass: false,
			wantText: "no 'test result:'",
		},
		{
			name:     "cargo-test require-pass satisfied",
			args:     []string{"--mode", "cargo-test", "--require-pass", ".*worker_stack", "--", "sh", "-c", "echo 'test pool::tests::worker_stack ... ok'; echo 'test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.00s'"},
			wantPass: true,
		},
		{
			name:     "cargo-test require-pass missing fails closed",
			args:     []string{"--mode", "cargo-test", "--require-pass", ".*missing_test", "--", "sh", "-c", "echo 'test pool::tests::other ... ok'; echo 'test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.00s'"},
			wantPass: false,
			wantText: "missing_test",
		},
		{
			name:     "cargo-miri passing output across multiple summaries",
			args:     []string{"--mode", "cargo-miri", "--", "sh", "-c", "echo 'test result: ok. 0 passed; 0 failed; 1 ignored; 0 measured; 0 filtered out; finished in 0.00s'; echo 'test result: ok. 3 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s'"},
			wantPass: true,
		},
		{
			name:     "cargo-miri zero passed fails closed",
			args:     []string{"--mode", "cargo-miri", "--", "sh", "-c", "echo 'test result: ok. 0 passed; 0 failed; 5 ignored; 0 measured; 0 filtered out; finished in 0.00s'"},
			wantPass: false,
			wantText: "zero tests passed",
		},
		{
			name:     "cargo-miri nonzero exit fails closed",
			args:     []string{"--mode", "cargo-miri", "--", "sh", "-c", "echo 'test result: FAILED. 1 passed; 1 failed;'; exit 101"},
			wantPass: false,
		},
		{
			name:     "missing mode fails closed",
			args:     []string{"--", "true"},
			wantPass: false,
			wantText: "--mode is required",
		},
		{
			name:     "unknown mode fails closed",
			args:     []string{"--mode", "bogus", "--", "true"},
			wantPass: false,
			wantText: "unsupported --mode",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := runFilteredWrapper(t, "", c.args...)
			if c.wantPass && err != nil {
				t.Fatalf("expected pass, got error %v:\n%s", err, out)
			}
			if !c.wantPass && err == nil {
				t.Fatalf("expected failure, got exit 0:\n%s", out)
			}
			if c.wantText != "" && !strings.Contains(out, c.wantText) {
				t.Errorf("output missing %q:\n%s", c.wantText, out)
			}
		})
	}
}

// Exercises real `go test` and a real compiled `go test -c` binary through the
// wrapper so the Go output parsing is proven against the actual Go toolchain.
func TestRunFilteredTestRealGoAndBinary(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.invalid/wraptest\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample_test.go"), []byte("package wraptest\n\nimport \"testing\"\n\nfunc TestSampleMatch(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Real go test: matching filter passes, non-matching filter fails closed.
	out, err := runFilteredWrapper(t, dir, "--mode", "go-test", "--require-pass", "TestSampleMatch", "--", "go", "test", "-v", "-count=1", "-run", "TestSampleMatch", ".")
	if err != nil {
		t.Fatalf("real go test matching filter failed: %v\n%s", err, out)
	}
	out, err = runFilteredWrapper(t, dir, "--mode", "go-test", "--", "go", "test", "-v", "-count=1", "-run", "TestDoesNotExist", ".")
	if err == nil {
		t.Fatalf("real go test non-matching filter passed:\n%s", out)
	}
	if !strings.Contains(out, "::error::") {
		t.Errorf("expected ::error:: annotation on zero-test failure:\n%s", out)
	}

	// Real compiled *.test binary: matching -test.run passes, non-matching fails closed.
	bin := filepath.Join(dir, "sample.test")
	compile := exec.Command("go", "test", "-c", "-o", bin, ".")
	compile.Dir = dir
	if cout, err := compile.CombinedOutput(); err != nil {
		t.Fatalf("go test -c: %v\n%s", err, cout)
	}

	out, err = runFilteredWrapper(t, dir, "--mode", "go-bin", "--require-pass", "TestSampleMatch", "--", bin, "-test.v", "-test.count=1", "-test.run", "TestSampleMatch")
	if err != nil {
		t.Fatalf("real go-bin matching filter failed: %v\n%s", err, out)
	}
	out, err = runFilteredWrapper(t, dir, "--mode", "go-bin", "--", bin, "-test.v", "-test.count=1", "-test.run", "TestDoesNotExist")
	if err == nil {
		t.Fatalf("real go-bin non-matching filter passed:\n%s", out)
	}
	if !strings.Contains(out, "::error::") {
		t.Errorf("expected ::error:: annotation on go-bin zero-test failure:\n%s", out)
	}
}
