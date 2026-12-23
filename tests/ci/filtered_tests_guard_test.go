package ci_test

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Every filtered test step in .github/workflows/ must guard against zero
// matches (via tools/ci/cigate test-filtered, or an explicit pass-count /
// `--- PASS:` assertion in the same step). Without a guard, renaming a test
// turns the CI gate green while executing zero tests.

var (
	goTestRunFlag    = regexp.MustCompile(`\bgo\s+test\b[^\n]*\s-run(?:=|\s+)(\S+)`)
	goBinTestRunFlag = regexp.MustCompile(`\S+\.test\b[^\n]*\s-test\.run(?:=|\s+)(\S+)`)
	cargoLibFilter   = regexp.MustCompile(`\bcargo\s+(?:miri\s+)?test\b[^\n]*--lib\s+([A-Za-z0-9_:]+)`)
	cigateWrapped    = regexp.MustCompile(`\bcigate\s+test-filtered\b`)
	explicitPassChk  = regexp.MustCompile(`--- PASS:|\[ "\$\{passed:-0\}" -eq 0 \]`)
)

func unguardedFilteredTestViolations(name string, lines []string) ([]string, int) {
	var violations []string
	cigateCount := 0
	for _, b := range runBlocks(lines) {
		bodyText := strings.Join(b.body, "\n")
		stepHasExplicitGuard := explicitPassChk.MatchString(bodyText)
		for _, ll := range logicalLines(b.body) {
			text := ll.text
			if cigateWrapped.MatchString(text) {
				cigateCount++
				continue
			}
			// `go test -run '^$'` / `-run=^$` intentionally runs no unit tests
			// (benchmarks or fuzzing only).
			if m := goTestRunFlag.FindStringSubmatch(text); m != nil {
				pat := strings.Trim(m[1], `"'`)
				if pat != "^$" && !stepHasExplicitGuard {
					violations = append(violations, name+":"+strconv.Itoa(b.n)+": unguarded filtered `go test -run`: "+strings.TrimSpace(text))
				}
				continue
			}
			if goBinTestRunFlag.MatchString(text) && !stepHasExplicitGuard {
				violations = append(violations, name+":"+strconv.Itoa(b.n)+": unguarded filtered `.test -test.run`: "+strings.TrimSpace(text))
				continue
			}
			if m := cargoLibFilter.FindStringSubmatch(text); m != nil && !strings.HasPrefix(m[1], "-") && !stepHasExplicitGuard {
				violations = append(violations, name+":"+strconv.Itoa(b.n)+": unguarded filtered `cargo test --lib`: "+strings.TrimSpace(text))
				continue
			}
		}
	}
	return violations, cigateCount
}

func TestEveryFilteredWorkflowTestUsesCigate(t *testing.T) {
	totalCigate := 0
	for name, lines := range workflows(t) {
		violations, count := unguardedFilteredTestViolations(name, lines)
		totalCigate += count
		for _, v := range violations {
			t.Error(v)
		}
	}
	// All 12 previously unguarded filtered test steps across matrix.yml (6),
	// nightly.yml (5), and tip.yml (1) must be wired through cigate test-filtered.
	if totalCigate < 12 {
		t.Errorf("found %d `cigate test-filtered` invocations across workflows, want at least 12", totalCigate)
	}
}

func TestPlantedUnguardedFilteredTestIsCaught(t *testing.T) {
	cases := []struct {
		name string
		bad  []string
		good []string
	}{
		{
			name: "unguarded go test -run",
			bad:  []string{"      - name: s", "        run: go test -run Soak ./tests/pitfalls/"},
			good: []string{"      - name: s", "        run: go run ./tools/ci/cigate test-filtered -- go test -run Soak ./tests/pitfalls/"},
		},
		{
			name: "unguarded compiled .test binary",
			bad:  []string{"      - name: s", "        run: ./hammer.test -test.run Hammer -test.v"},
			good: []string{"      - name: s", "        run: go run ./tools/ci/cigate test-filtered -- ./hammer.test -test.run Hammer -test.v"},
		},
		{
			name: "unguarded cargo test --lib filter",
			bad:  []string{"      - name: s", "        run: cargo test --locked -p gusset --lib worker_stack_is_explicitly_sized_not_inherited"},
			good: []string{"      - name: s", "        run: go run ./tools/ci/cigate test-filtered -- cargo test --locked -p gusset --lib worker_stack_is_explicitly_sized_not_inherited"},
		},
		{
			name: "unguarded cargo miri test --lib filter",
			bad:  []string{"      - name: s", "        run: cargo miri test -p gusset --lib pool::ring"},
			good: []string{"      - name: s", "        run: go run ./tools/ci/cigate test-filtered -- cargo miri test -p gusset --lib pool::ring"},
		},
	}
	for _, c := range cases {
		if badV, _ := unguardedFilteredTestViolations("fixture.yml", c.bad); len(badV) == 0 {
			t.Errorf("%s: planted unguarded filtered test was not caught", c.name)
		}
		if goodV, n := unguardedFilteredTestViolations("fixture.yml", c.good); len(goodV) != 0 || n == 0 {
			t.Errorf("%s: cigate-wrapped form flagged or uncounted: violations=%v count=%d", c.name, goodV, n)
		}
	}
}

func TestMakefilePrependsGoBinAndUsesCigateInstallPC(t *testing.T) {
	b, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	mk := string(b)
	if !strings.Contains(mk, "GOBIN := $(shell go env GOBIN)") {
		t.Error("Makefile does not resolve GOBIN")
	}
	if !strings.Contains(mk, "export PATH := $(GOBIN):$(PATH)") {
		t.Error("Makefile does not prepend GOBIN to PATH")
	}
	if !strings.Contains(mk, "go run ./tools/ci/cigate install-pc") {
		t.Error("Makefile install target does not delegate gusset.pc generation to cigate install-pc")
	}
	if strings.Contains(mk, "> $(call shq,$(DESTDIR)$(PKGCONFIGDIR))/gusset.pc") {
		t.Error("Makefile still writes gusset.pc via non-atomic shell redirection")
	}
}
