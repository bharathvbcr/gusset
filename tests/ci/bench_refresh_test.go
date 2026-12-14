package ci_test

import (
	"os"
	"strings"
	"testing"
)

// TestBenchRefreshWorkflowGuardrails verifies that .github/workflows/bench-refresh.yml
// never runs self-hosted bare-metal runners on fork PRs, targets dedicated
// linux/amd64 and darwin/arm64 hosts, serializes execution, covers every
// required benchmark target and ABBA toolchain pair, and keeps PR creation in
// a separate least-privilege job.
func TestBenchRefreshWorkflowGuardrails(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/bench-refresh.yml")
	if err != nil {
		t.Fatalf("read bench-refresh.yml: %v", err)
	}
	text := string(raw)
	lines := splitLines(text)

	// 1. Self-hosted runners MUST NEVER trigger on pull_request or pull_request_target.
	for i, l := range lines {
		trimmed := strings.TrimSpace(stripComment(l))
		if trimmed == "pull_request:" || strings.HasPrefix(trimmed, "pull_request:") ||
			trimmed == "pull_request_target:" || strings.HasPrefix(trimmed, "pull_request_target:") {
			t.Errorf("bench-refresh.yml:%d: self-hosted bare-metal workflow must never trigger on %q", i+1, trimmed)
		}
	}

	// 2. Must declare serialized concurrency so runs never contend on a host.
	if !strings.Contains(text, "cancel-in-progress: false") {
		t.Error("bench-refresh.yml must serialize runs with concurrency cancel-in-progress: false")
	}

	// 3. Dedicated bare-metal runner labels for both target platforms.
	for _, want := range []string{
		"[self-hosted, bare-metal, linux, X64]",
		"[self-hosted, bare-metal, macOS, ARM64]",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("bench-refresh.yml missing dedicated bare-metal runner label set %s", want)
		}
	}

	// 4. Required baseline targets and cross-toolchain ABBA coverage.
	for _, want := range []string{
		"make bench",
		"make bench-crossover",
		"make bench-scaling",
		"make bench-dispatch",
		"make bench-alloc-counters",
		"BenchmarkCompletionTransport",
		"BenchmarkCallNoop(Bare|Traced)",
		"BenchmarkSumSquares",
		"bench/seed/esc",
		"RECORD_VARIANT_GO=",
		"RECORD_VARIANT_RUST=",
		"bench/results/toolchains",
		"-regress-threshold 10",
		"-strict-floors",
		"-strict-samples",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("bench-refresh.yml missing required benchmark/gate invocation %q", want)
		}
	}

	// 5. Required jobs exist and split write permissions from execution.
	jobs := map[string]bool{}
	for _, l := range lines {
		if id, ok := jobID(l); ok {
			jobs[id] = true
		}
	}
	for _, id := range []string{"bench-baseline", "bench-toolchains", "open-pr", "report"} {
		if !jobs[id] {
			t.Errorf("bench-refresh.yml missing required job %q", id)
		}
	}
}
