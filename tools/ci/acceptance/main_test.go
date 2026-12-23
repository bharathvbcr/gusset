package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func syntheticEvents(events ...testEvent) string {
	var b strings.Builder
	for _, ev := range events {
		line, err := json.Marshal(ev)
		if err != nil {
			panic(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func makeTempRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":                                 "module example.com/gusset\n\ngo 1.27\n",
		"gusset.go":                              "package gusset\n",
		"gusset_test.go":                         "package gusset\n",
		"internal/ffi/ffi.go":                    "package ffi\n",
		"internal/ffi/ffi_test.go":               "package ffi\n",
		"internal/ffi/gusset.h":                  "/* abi */\n",
		"internal/ffi/zz_archive_hash.go":        "package ffi\n// generated\n",
		"crates/gusset/src/lib.rs":               "pub fn init() {}\n",
		"crates/gusset/src/pool/worker.rs":       "pub fn run() {}\n",
		"crates/gusset/src/pool/tests/worker.rs": "#[test] fn t() {}\n",
	}
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestAcceptance_AllTiersPassJSON(t *testing.T) {
	root := makeTempRepo(t)
	stream := syntheticEvents(
		testEvent{Action: "run", Package: "tests/e2e", Test: "TestTier1_Alpha"},
		testEvent{Action: "output", Package: "tests/e2e", Test: "TestTier1_Alpha", Output: "=== RUN   TestTier1_Alpha\n"},
		// Subtest must not be double-counted in top-level tier counts.
		testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier1_Alpha/sub1"},
		testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier1_Alpha"},
		testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier2_Beta"},
		testEvent{Action: "skip", Package: "tests/e2e", Test: "TestTier2_Skipped"},
		testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier3_Gamma"},
		testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier4_Delta"},
		testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier5_Epsilon"},
		testEvent{Action: "pass", Package: "tests/e2e"},
	)

	var gotPattern string
	runner := func(_ string, pattern string, out io.Writer) (int, error) {
		gotPattern = pattern
		_, err := io.WriteString(out, stream)
		return 0, err
	}

	var stdout, stderr bytes.Buffer
	code := runWith([]string{"-tier", "all", "-v", "-json"}, root, runner, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	if gotPattern != "^TestTier[1-5]_" {
		t.Errorf("pattern = %q, want ^TestTier[1-5]_", gotPattern)
	}
	if !strings.Contains(stderr.String(), "=== RUN   TestTier1_Alpha") {
		t.Errorf("expected verbose output on stderr when -json is set, got %q", stderr.String())
	}

	var rep report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\nraw:\n%s", err, stdout.String())
	}
	if rep.Status != "PASSED" {
		t.Errorf("status = %q, want PASSED", rep.Status)
	}
	if rep.Tier != "all" {
		t.Errorf("tier = %q, want all", rep.Tier)
	}
	if len(rep.EmptyTiers) != 0 {
		t.Errorf("empty_tiers = %v, want empty", rep.EmptyTiers)
	}
	if len(rep.Fingerprint) != 16 {
		t.Errorf("fingerprint = %q, want 16 hex chars", rep.Fingerprint)
	}
	wantTiers := []tierCounts{
		{Tier: 1, TestsPassed: 1, TestsFailed: 0, TestsSkipped: 0},
		{Tier: 2, TestsPassed: 1, TestsFailed: 0, TestsSkipped: 1},
		{Tier: 3, TestsPassed: 1, TestsFailed: 0, TestsSkipped: 0},
		{Tier: 4, TestsPassed: 1, TestsFailed: 0, TestsSkipped: 0},
		{Tier: 5, TestsPassed: 1, TestsFailed: 0, TestsSkipped: 0},
	}
	if !reflect.DeepEqual(rep.Tiers, wantTiers) {
		t.Errorf("tiers = %+v, want %+v", rep.Tiers, wantTiers)
	}
	wantTotals := totalCounts{TestsPassed: 5, TestsFailed: 0, TestsSkipped: 1}
	if rep.Totals != wantTotals {
		t.Errorf("totals = %+v, want %+v", rep.Totals, wantTotals)
	}
}

func TestAcceptance_EmptyTiersFailClosed(t *testing.T) {
	root := makeTempRepo(t)
	stream := syntheticEvents(
		testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier1_Only"},
		testEvent{Action: "pass", Package: "tests/e2e"},
	)

	var gotPattern string
	runner := func(_ string, pattern string, out io.Writer) (int, error) {
		gotPattern = pattern
		_, err := io.WriteString(out, stream)
		return 0, err
	}

	var stdout, stderr bytes.Buffer
	code := runWith([]string{"-tier", "all", "-filter", "^TestTier1_", "-json"}, root, runner, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit when tiers 2..5 are empty; stdout:\n%s", stdout.String())
	}
	if gotPattern != "^TestTier1_" {
		t.Errorf("pattern = %q, want ^TestTier1_", gotPattern)
	}

	var rep report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\nraw:\n%s", err, stdout.String())
	}
	if rep.Status != "FAILED" {
		t.Errorf("status = %q, want FAILED", rep.Status)
	}
	wantEmpty := []int{2, 3, 4, 5}
	if !reflect.DeepEqual(rep.EmptyTiers, wantEmpty) {
		t.Errorf("empty_tiers = %v, want %v", rep.EmptyTiers, wantEmpty)
	}
}

func TestAcceptance_FailureDetectionModes(t *testing.T) {
	root := makeTempRepo(t)
	cases := []struct {
		name     string
		args     []string
		exitCode int
		runErr   error
		stream   string
	}{
		{
			name:     "failing test event",
			args:     []string{"-tier", "1", "-json"},
			exitCode: 1,
			stream: syntheticEvents(
				testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier1_Good"},
				testEvent{Action: "fail", Package: "tests/e2e", Test: "TestTier1_Bad"},
				testEvent{Action: "fail", Package: "tests/e2e"},
			),
		},
		{
			name:     "failing test event even with zero exit code",
			args:     []string{"-tier", "1", "-json"},
			exitCode: 0,
			stream: syntheticEvents(
				testEvent{Action: "fail", Package: "tests/e2e", Test: "TestTier1_Bad"},
			),
		},
		{
			name:     "non-zero go test exit code with passing tier",
			args:     []string{"-tier", "1", "-json"},
			exitCode: 1,
			stream: syntheticEvents(
				testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier1_Good"},
			),
		},
		{
			name:     "all tests skipped means zero passed",
			args:     []string{"-tier", "3", "-json"},
			exitCode: 0,
			stream: syntheticEvents(
				testEvent{Action: "skip", Package: "tests/e2e", Test: "TestTier3_Skipped"},
				testEvent{Action: "pass", Package: "tests/e2e"},
			),
		},
		{
			name:     "package level failure",
			args:     []string{"-tier", "2", "-json"},
			exitCode: 0,
			stream: syntheticEvents(
				testEvent{Action: "pass", Package: "tests/e2e", Test: "TestTier2_Good"},
				testEvent{Action: "fail", Package: "tests/e2e"},
			),
		},
		{
			name:     "command execution error",
			args:     []string{"-tier", "1", "-json"},
			exitCode: 0,
			runErr:   errors.New("exec failed"),
			stream:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := func(_ string, _ string, out io.Writer) (int, error) {
				_, _ = io.WriteString(out, tc.stream)
				return tc.exitCode, tc.runErr
			}
			var stdout, stderr bytes.Buffer
			code := runWith(tc.args, root, runner, &stdout, &stderr)
			if code == 0 {
				t.Fatalf("exit code = 0, want non-zero; stdout:\n%s", stdout.String())
			}
			var rep report
			if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
				t.Fatalf("stdout is not valid JSON: %v\nraw:\n%s", err, stdout.String())
			}
			if rep.Status != "FAILED" {
				t.Errorf("status = %q, want FAILED", rep.Status)
			}
		})
	}
}

func TestAcceptance_InvalidTierReturnsUsageError(t *testing.T) {
	root := makeTempRepo(t)
	runner := func(_ string, _ string, _ io.Writer) (int, error) {
		t.Fatal("runner should not be invoked for invalid tier")
		return 0, nil
	}
	for _, bad := range []string{"0", "6", "abc", ""} {
		var stdout, stderr bytes.Buffer
		code := runWith([]string{"-tier", bad}, root, runner, &stdout, &stderr)
		if code != 2 {
			t.Errorf("-tier %q: exit code = %d, want 2", bad, code)
		}
	}
}

func TestAcceptance_TextOutputOnFailureIncludesCapturedOutput(t *testing.T) {
	root := makeTempRepo(t)
	stream := syntheticEvents(
		testEvent{Action: "output", Package: "tests/e2e", Test: "TestTier4_Fail", Output: "boom diagnostic line\n"},
		testEvent{Action: "fail", Package: "tests/e2e", Test: "TestTier4_Fail"},
		testEvent{Action: "fail", Package: "tests/e2e"},
	)
	runner := func(_ string, _ string, out io.Writer) (int, error) {
		_, err := io.WriteString(out, stream)
		return 1, err
	}
	var stdout, stderr bytes.Buffer
	code := runWith([]string{"-tier", "4"}, root, runner, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stdout.String(), "FAILED") || !strings.Contains(stdout.String(), "boom diagnostic line") {
		t.Errorf("expected FAILED and captured output, got:\n%s", stdout.String())
	}
}

func TestRuntimeFingerprint_DeterministicAndScopedToRuntimeSources(t *testing.T) {
	root := makeTempRepo(t)

	fp1, err := runtimeFingerprint(root)
	if err != nil {
		t.Fatalf("runtimeFingerprint: %v", err)
	}
	if len(fp1) != 16 {
		t.Fatalf("len(fingerprint) = %d (%q), want 16 hex chars", len(fp1), fp1)
	}
	for _, c := range fp1 {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			t.Fatalf("fingerprint %q contains non-hex char %q", fp1, c)
		}
	}

	// Repeated call is deterministic.
	fp2, err := runtimeFingerprint(root)
	if err != nil || fp2 != fp1 {
		t.Fatalf("fingerprint not deterministic: %q vs %q (err=%v)", fp1, fp2, err)
	}

	// Test files and generated archive hash must NOT change the fingerprint.
	ignoredFiles := []string{
		"gusset_test.go",
		"internal/ffi/ffi_test.go",
		"internal/ffi/zz_archive_hash.go",
		"crates/gusset/src/pool/tests/worker.rs",
	}
	for _, rel := range ignoredFiles {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte("// modified test or generated file\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := runtimeFingerprint(root)
		if err != nil {
			t.Fatalf("after editing %s: %v", rel, err)
		}
		if got != fp1 {
			t.Errorf("editing ignored file %s changed fingerprint from %s to %s", rel, fp1, got)
		}
	}

	// Non-test Go, C header, and Rust runtime files MUST change the fingerprint.
	runtimeFiles := []string{
		"gusset.go",
		"internal/ffi/ffi.go",
		"internal/ffi/gusset.h",
		"crates/gusset/src/lib.rs",
		"crates/gusset/src/pool/worker.rs",
	}
	prev := fp1
	for i, rel := range runtimeFiles {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte(fmt.Sprintf("// runtime change %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := runtimeFingerprint(root)
		if err != nil {
			t.Fatalf("after editing %s: %v", rel, err)
		}
		if got == prev {
			t.Errorf("editing runtime file %s did not change fingerprint (%s)", rel, got)
		}
		prev = got
	}

	// -fingerprint-only flag prints the exact 16-hex digest.
	var stdout, stderr bytes.Buffer
	code := runWith([]string{"-fingerprint-only"}, root, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("-fingerprint-only exit code = %d, stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != prev {
		t.Errorf("-fingerprint-only printed %q, want %q", strings.TrimSpace(stdout.String()), prev)
	}
}
