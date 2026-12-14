package ci_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Contract tests for .github/workflows/leading-edge.yml.
//
// Like tip_issue_lookup_test.go and workflow_failure_evidence_test.go, each
// rule is a pure function over workflow lines so the same code runs over the
// real workflow and over planted violations.

var (
	datePinnedNightly = regexp.MustCompile(`nightly-\d{4}-\d{2}-\d{2}`)
	blockingTrigger   = regexp.MustCompile(`^  (?:push|pull_request)\s*:`)
)

// leadingEdgeReportProblems verifies that leading-edge.yml's report job
// depends on all four leading-edge test jobs, inspects toJSON(needs) for every
// unsuccessful result (including cancelled), and performs exact bounded issue
// lookup on the `toolchain` label.
func leadingEdgeReportProblems(lines []string) []string {
	var out []string
	var report []string
	seenJobs := map[string]bool{}
	for _, job := range splitJobs(lines) {
		jl := strings.Split(job, "\n")
		name := jobName(jl)
		seenJobs[name] = true
		if name == "report" {
			report = jl
		}
	}
	if report == nil {
		return []string{"leading-edge.yml has no report job"}
	}

	requiredNeeds := []string{"go-rc", "rust-beta", "rust-nightly-floating", "rust-nightly-musl"}
	needs, _ := jobKey(report, "needs")
	listed := map[string]bool{}
	for _, n := range strings.Split(strings.Trim(needs, "[]"), ",") {
		listed[strings.TrimSpace(n)] = true
	}
	for _, req := range requiredNeeds {
		if !listed[req] {
			out = append(out, "leading-edge.yml report: needs does not list "+req)
		}
	}

	script := strings.Join(report, "\n")
	for _, c := range []struct{ want, why string }{
		{"toJSON(needs)", "inspect every needed job's result"},
		{"!== 'success'", "report every unsuccessful result, not only failure"},
		{"cancelled:", "name cancelled or timed-out jobs in the issue body"},
		{"!i.pull_request", "skip pull requests: the issues API lists them"},
		{"i.title === title", "match the tracking issue by exact title"},
		{"github.paginate.iterator", "page through open issues instead of reading page one only"},
		{"MAX_PAGES", "bound issue pagination"},
		{"labels: 'toolchain'", "filter issue listing to the toolchain label"},
		{"labels: ['toolchain']", "label newly created tracking issues with toolchain"},
	} {
		if !strings.Contains(script, c.want) {
			out = append(out, "leading-edge.yml report lacks `"+c.want+"`: "+c.why)
		}
	}
	if strings.Contains(script, "existing.data[0]") {
		out = append(out, "leading-edge.yml report still comments on existing.data[0]")
	}
	return out
}

// leadingEdgeChannelProblems verifies that leading-edge.yml stays non-blocking
// and covers Go RC, multi-platform Rust beta (with R14), floating Rust nightly
// on glibc, and floating Rust nightly on Alpine musl.
func leadingEdgeChannelProblems(lines []string) []string {
	var out []string

	// Non-blocking: no push or pull_request triggers before `jobs:`.
	for i, l := range lines {
		if jobsKey.MatchString(l) {
			break
		}
		if blockingTrigger.MatchString(l) {
			out = append(out, "leading-edge.yml:"+strings.TrimSpace(l)+" must not trigger on push or pull_request (line "+strconv.Itoa(i+1)+")")
		}
	}

	jobs := map[string]string{}
	for _, job := range splitJobs(lines) {
		jl := strings.Split(job, "\n")
		jobs[jobName(jl)] = job
	}

	if body, ok := jobs["go-rc"]; !ok {
		out = append(out, "leading-edge.yml missing go-rc job")
	} else {
		for _, want := range []string{
			"cargo build --locked --release",
			"go generate ./internal/ffi",
			"GOEXPERIMENT=cgocheck2",
			"GUSSET_REQUIRE_LEAK_PROFILE",
		} {
			if !strings.Contains(body, want) {
				out = append(out, "leading-edge.yml go-rc lacks `"+want+"`")
			}
		}
	}

	if body, ok := jobs["rust-beta"]; !ok {
		out = append(out, "leading-edge.yml missing rust-beta job")
	} else {
		for _, want := range []string{
			"ubuntu-latest",
			"ubuntu-24.04-arm",
			"macos-latest",
			"fail-fast: false",
			"toolchain: beta",
			"clippy",
			"llvm-tools",
			"cargo clippy --locked --workspace --all-targets -- -D warnings",
			"cargo test --locked --workspace --release",
			"go generate ./internal/ffi",
			"bench/r14/run.sh",
		} {
			if !strings.Contains(body, want) {
				out = append(out, "leading-edge.yml rust-beta lacks `"+want+"`")
			}
		}
	}

	if body, ok := jobs["rust-nightly-floating"]; !ok {
		out = append(out, "leading-edge.yml missing rust-nightly-floating job")
	} else {
		if !strings.Contains(body, "toolchain: nightly") {
			out = append(out, "leading-edge.yml rust-nightly-floating must install floating `toolchain: nightly`")
		}
		if datePinnedNightly.MatchString(body) {
			out = append(out, "leading-edge.yml rust-nightly-floating must use floating nightly, not a date-pinned nightly")
		}
		for _, want := range []string{
			"cargo test --locked --workspace",
			"cargo build --locked --release",
			"go generate ./internal/ffi",
		} {
			if !strings.Contains(body, want) {
				out = append(out, "leading-edge.yml rust-nightly-floating lacks `"+want+"`")
			}
		}
	}

	if body, ok := jobs["rust-nightly-musl"]; !ok {
		out = append(out, "leading-edge.yml missing rust-nightly-musl job")
	} else {
		if !strings.Contains(body, "--default-toolchain nightly") {
			out = append(out, "leading-edge.yml rust-nightly-musl must install floating `--default-toolchain nightly`")
		}
		if datePinnedNightly.MatchString(body) {
			out = append(out, "leading-edge.yml rust-nightly-musl must use floating nightly, not a date-pinned nightly")
		}
		for _, want := range []string{
			"golang:1.27-alpine@sha256:",
			"TestPitfall_DeepRecursionOnWorkerStack",
			"worker_stack_is_explicitly_sized_not_inherited",
		} {
			if !strings.Contains(body, want) {
				out = append(out, "leading-edge.yml rust-nightly-musl lacks `"+want+"`")
			}
		}
	}

	return out
}

func TestLeadingEdgeIssueLookupIsExactAndBounded(t *testing.T) {
	lines, ok := workflows(t)["leading-edge.yml"]
	if !ok {
		t.Fatal(".github/workflows/leading-edge.yml is missing")
	}
	for _, p := range leadingEdgeReportProblems(lines) {
		t.Error(p)
	}
}

func TestLeadingEdgeCoversFloatingChannelsAndStaysNonBlocking(t *testing.T) {
	lines, ok := workflows(t)["leading-edge.yml"]
	if !ok {
		t.Fatal(".github/workflows/leading-edge.yml is missing")
	}
	for _, p := range leadingEdgeChannelProblems(lines) {
		t.Error(p)
	}
}

func TestPlantedLeadingEdgeViolationsAreCaught(t *testing.T) {
	lines, ok := workflows(t)["leading-edge.yml"]
	if !ok {
		t.Fatal(".github/workflows/leading-edge.yml is missing")
	}
	orig := strings.Join(lines, "\n")

	reportCases := []struct {
		name string
		edit func(string) string
	}{
		{"drop rust-nightly-musl from needs", func(s string) string {
			return strings.Replace(s, "needs: [go-rc, rust-beta, rust-nightly-floating, rust-nightly-musl]", "needs: [go-rc, rust-beta, rust-nightly-floating]", 1)
		}},
		{"drop pull_request filter", func(s string) string {
			return strings.Replace(s, "!i.pull_request && ", "", 1)
		}},
		{"drop exact title match", func(s string) string {
			return strings.Replace(s, "i.title === title", "i.title.startsWith(title)", 1)
		}},
		{"drop bounded pagination", func(s string) string {
			return strings.ReplaceAll(s, "MAX_PAGES", "LIMIT")
		}},
	}
	for _, tc := range reportCases {
		mutated := tc.edit(orig)
		if mutated == orig {
			t.Fatalf("%s: edit did not apply", tc.name)
		}
		if probs := leadingEdgeReportProblems(strings.Split(mutated, "\n")); len(probs) == 0 {
			t.Errorf("%s: planted violation was not caught", tc.name)
		}
	}

	channelCases := []struct {
		name string
		edit func(string) string
	}{
		{"add pull_request trigger", func(s string) string {
			return strings.Replace(s, "on:\n", "on:\n  pull_request:\n    branches: [main]\n", 1)
		}},
		{"pin floating nightly to date", func(s string) string {
			return strings.Replace(s, "toolchain: nightly", "toolchain: nightly-2026-10-05", 1)
		}},
		{"pin musl nightly to date", func(s string) string {
			return strings.Replace(s, "--default-toolchain nightly", "--default-toolchain nightly-2026-10-05", 1)
		}},
		{"drop arm64 from rust-beta", func(s string) string {
			return strings.Replace(s, "ubuntu-24.04-arm, ", "", 1)
		}},
	}
	for _, tc := range channelCases {
		mutated := tc.edit(orig)
		if mutated == orig {
			t.Fatalf("%s: edit did not apply", tc.name)
		}
		if probs := leadingEdgeChannelProblems(strings.Split(mutated, "\n")); len(probs) == 0 {
			t.Errorf("%s: planted violation was not caught", tc.name)
		}
	}
}
