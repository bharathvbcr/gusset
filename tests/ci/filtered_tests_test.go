package ci_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Every filtered test command in .github/workflows/*.{yml,yaml} must carry a
// zero-match guard (tools/ci/run_filtered_test.sh, or an inline pass-count
// check in the same step). Both `go test -run <pat>` and `cargo test <pat>`
// exit 0 when zero tests match, turning a renamed test into a silent green job.

var (
	// Matches `go test ... -run <pat>` or `-run=<pat>`, or `<bin> -test.run <pat>` / `-test.run=<pat>`.
	goRunFlag      = regexp.MustCompile(`(?:^|\s)-(?:test\.)?run(?:\s+|=)(\S+)`)
	cargoTestCmd   = regexp.MustCompile(`\bcargo(?:\s+\+\S+)?(?:\s+miri)?\s+test\b`)
	filteredWrap   = regexp.MustCompile(`(?:^|\s)(?:\./)?tools/ci/run_filtered_test\.sh\b`)
	inlineGoGuard  = regexp.MustCompile(`\^--- PASS:`)
	inlineCargoGrd = regexp.MustCompile(`\[0-9\]\+ passed`)
)

// cargoTestValueOpts are cargo test flags that take a following argument, so
// their value is not mistaken for a positional test-name filter.
var cargoTestValueOpts = map[string]bool{
	"-p": true, "--package": true,
	"--bin": true, "--example": true, "--test": true, "--bench": true,
	"--features": true, "--target": true, "--target-dir": true,
	"--manifest-path": true, "--profile": true, "--message-format": true,
	"--color": true, "-j": true, "--jobs": true, "-F": true, "-Z": true,
	"--config": true, "--timings": true,
}

// isZeroPattern reports whether a -run / -test.run argument intentionally
// suppresses all tests (e.g. `go test -run '^$' -bench .`).
func isZeroPattern(pat string) bool {
	pat = strings.Trim(pat, `"'`)
	return pat == "^$"
}

// cargoTestHasFilter reports whether a `cargo [miri] test` command segment
// passes a positional test-name filter (ignoring `-- --list`).
func cargoTestHasFilter(seg string) bool {
	fields := strings.Fields(seg)
	// Find `cargo ... test`.
	idx := -1
	for i := 0; i < len(fields); i++ {
		w := strings.Trim(fields[i], `"'`)
		if w == "cargo" || strings.HasSuffix(w, "/cargo") {
			j := i + 1
			if j < len(fields) && strings.HasPrefix(fields[j], "+") {
				j++
			}
			if j < len(fields) && fields[j] == "miri" {
				j++
			}
			if j < len(fields) && fields[j] == "test" {
				idx = j + 1
				break
			}
		}
	}
	if idx < 0 {
		return false
	}
	// If `-- --list` is present, this is listing tests, not running a filtered test.
	for i := idx; i < len(fields); i++ {
		if fields[i] == "--list" {
			return false
		}
	}
	for i := idx; i < len(fields); i++ {
		w := fields[i]
		if w == "--" {
			break
		}
		if strings.HasPrefix(w, "-") {
			if cargoTestValueOpts[w] {
				i++
			}
			continue
		}
		// Any non-option positional argument before `--` is a test-name filter.
		return true
	}
	return false
}

// filteredTestViolations scans a workflow file for filtered `go test -run`,
// `-test.run`, `cargo test`, or `cargo miri test` invocations that lack a
// zero-match guard. Returns violations and the count of filtered test commands
// inspected.
func filteredTestViolations(name string, lines []string) ([]string, int) {
	var out []string
	checked := 0
	for _, b := range runBlocks(lines) {
		bodyText := strings.Join(b.body, "\n")
		hasInlineGoGuard := inlineGoGuard.MatchString(bodyText)
		hasInlineCargoGuard := inlineCargoGrd.MatchString(bodyText)
		for _, ll := range logicalLines(b.body) {
			for _, seg := range commandSegments(ll.text) {
				trimmed := strings.TrimSpace(seg)
				if trimmed == "" {
					continue
				}
				// Ignore shell variable definitions like `local common=(-test.run '^$' ...)`
				// and check Go -run / -test.run filters.
				if m := goRunFlag.FindStringSubmatch(trimmed); m != nil {
					if isZeroPattern(m[1]) {
						continue
					}
					checked++
					if !filteredWrap.MatchString(trimmed) && !hasInlineGoGuard {
						out = append(out, name+":"+strconv.Itoa(b.n)+": filtered Go test lacks zero-match guard (use tools/ci/run_filtered_test.sh): "+trimmed)
					}
					continue
				}
				if cargoTestCmd.MatchString(trimmed) && cargoTestHasFilter(trimmed) {
					checked++
					if !filteredWrap.MatchString(trimmed) && !hasInlineCargoGuard {
						out = append(out, name+":"+strconv.Itoa(b.n)+": filtered Cargo test lacks zero-match guard (use tools/ci/run_filtered_test.sh): "+trimmed)
					}
				}
			}
		}
	}
	return out, checked
}

func TestEveryFilteredWorkflowTestHasZeroMatchGuard(t *testing.T) {
	total := 0
	for name, lines := range workflows(t) {
		viols, count := filteredTestViolations(name, lines)
		total += count
		for _, v := range viols {
			t.Error(v)
		}
	}
	if total < 12 {
		t.Errorf("expected at least 12 filtered test steps across workflows, found %d: scanner may have missed steps", total)
	}
}

func TestPlantedFilteredTestViolationsAreCaught(t *testing.T) {
	step := func(body ...string) []string {
		l := []string{"      - name: s", "        run: |"}
		for _, b := range body {
			l = append(l, "          "+b)
		}
		return l
	}
	cases := []struct {
		name string
		bad  []string
		good []string
	}{
		{
			name: "go test -run",
			bad:  step("go test -v -run TestFoo ./..."),
			good: step("tools/ci/run_filtered_test.sh go test -v -run TestFoo ./..."),
		},
		{
			name: "go test -run=pat",
			bad:  step("go test -v -run=TestFoo ./tests/pitfalls/"),
			good: step("tools/ci/run_filtered_test.sh go test -v -run=TestFoo ./tests/pitfalls/"),
		},
		{
			name: "compiled binary -test.run",
			bad:  step("./hammer.test -test.run Hammer -test.v"),
			good: step("tools/ci/run_filtered_test.sh ./hammer.test -test.run Hammer -test.v"),
		},
		{
			name: "cargo test filtered",
			bad:  step("cargo test --locked -p gusset --lib worker_stack -- --nocapture"),
			good: step("tools/ci/run_filtered_test.sh cargo test --locked -p gusset --lib worker_stack -- --nocapture"),
		},
		{
			name: "cargo miri test filtered",
			bad:  step("cargo miri test -p gusset --lib pool::ring"),
			good: step("tools/ci/run_filtered_test.sh cargo miri test -p gusset --lib pool::ring"),
		},
		{
			name: "multiline go test -run",
			bad:  step("GOMEMLIMIT=256MiB go test -v \\", "  -run 'TestA|TestB' \\", "  ./tests/pitfalls/"),
			good: step("GOMEMLIMIT=256MiB tools/ci/run_filtered_test.sh go test -v \\", "  -run 'TestA|TestB' \\", "  ./tests/pitfalls/"),
		},
	}
	for _, c := range cases {
		if v, n := filteredTestViolations("planted.yml", c.bad); len(v) == 0 || n == 0 {
			t.Errorf("%s: unguarded filtered test was not caught (violations=%v, checked=%d)", c.name, v, n)
		}
		if v, n := filteredTestViolations("planted.yml", c.good); len(v) != 0 || n == 0 {
			t.Errorf("%s: guarded filtered test was flagged (violations=%v, checked=%d)", c.name, v, n)
		}
	}

	// Non-filtered commands and benchmark-only -run '^$' must not be flagged.
	benign := step(
		"go test -run '^$' -bench . ./bench/...",
		`./new.test -test.run '^$' -test.bench .`,
		"cargo test --locked --workspace",
		"cargo test --locked -p gusset --test rust_allocator_api",
		"cargo test --locked -p gusset --lib -- --list",
	)
	if v, _ := filteredTestViolations("benign.yml", benign); len(v) != 0 {
		t.Errorf("benign non-filtered commands were flagged: %v", v)
	}
}
