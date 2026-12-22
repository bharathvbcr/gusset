package ci_test

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// `make ci-local` is what a contributor runs before pushing, and AGENTS.md says
// what it runs. test-uniffi-link is in matrix.yml's unit job, so it must be here
// too: without it the typed Go client is never linked against the compiled
// engine locally (card ft-e20c9192, criterion 4).

var ciLocalRule = regexp.MustCompile(`(?m)^ci-local:[ \t]*(.*)$`)

// ciLocalPrereqs returns the prerequisites of the ci-local target, backslash
// continuations joined; nil when the target is not defined.
func ciLocalPrereqs(mk []string) []string {
	for i := 0; i < len(mk); i++ {
		m := ciLocalRule.FindStringSubmatch(mk[i])
		if m == nil {
			continue
		}
		text := m[1]
		for strings.HasSuffix(text, `\`) && i+1 < len(mk) {
			i++
			text = strings.TrimSuffix(text, `\`) + " " + strings.TrimSpace(mk[i])
		}
		return strings.Fields(text)
	}
	return nil
}

func ciLocalMissing(mk []string, want ...string) []string {
	have := map[string]bool{}
	for _, p := range ciLocalPrereqs(mk) {
		have[p] = true
	}
	var out []string
	for _, w := range want {
		if !have[w] {
			out = append(out, w)
		}
	}
	return out
}

func TestCILocalRunsTheUniffiLink(t *testing.T) {
	mk := readLines(t, "../../Makefile")
	if len(ciLocalPrereqs(mk)) == 0 {
		t.Fatal("Makefile defines no ci-local prerequisites; the check examined nothing")
	}
	if miss := ciLocalMissing(mk, "build", "test", "test-uniffi-link", "lint", "docs-check", "check-specs"); len(miss) != 0 {
		t.Errorf("make ci-local no longer depends on %v; matrix.yml and AGENTS.md's hand-off checklist run them", miss)
	}
}

func TestPlantedCILocalWithoutTheUniffiLinkIsCaught(t *testing.T) {
	cases := []struct {
		name string
		mk   []string
		miss int
	}{
		{"complete", []string{"ci-local: build test test-uniffi-link lint docs-check check-specs", "\ttrue"}, 0},
		{"link removed", []string{"ci-local: build test lint docs-check check-specs", "\ttrue"}, 1},
		{"check-specs removed", []string{"ci-local: build test test-uniffi-link lint docs-check", "\ttrue"}, 1},
		{"link removed, continued", []string{"ci-local: build test \\", "\tlint docs-check check-specs", "\ttrue"}, 1},
		{"link on a continuation", []string{"ci-local: build test \\", "\ttest-uniffi-link lint docs-check check-specs"}, 0},
		{"link only in a recipe line", []string{"ci-local: build test lint docs-check check-specs", "\tmake test-uniffi-link"}, 1},
		{"a different target holds it", []string{"other: test-uniffi-link", "ci-local: build test lint docs-check check-specs"}, 1},
		{"no ci-local at all", []string{"other: build"}, 6},
	}
	for _, c := range cases {
		got := ciLocalMissing(c.mk, "build", "test", "test-uniffi-link", "lint", "docs-check", "check-specs")
		if len(got) != c.miss {
			t.Errorf("%s: missing %v, want %d missing", c.name, got, c.miss)
		}
	}
}

var hardcodedUserPath = regexp.MustCompile(`(/Users/|/home/)`)

// specLocalPathViolations reports hardcoded local user home paths (/Users/ or
// /home/) in a spec file so commands stay portable across machines and CI.
func specLocalPathViolations(name string, lines []string) []string {
	var out []string
	for i, l := range lines {
		if hardcodedUserPath.MatchString(l) {
			out = append(out, name+":"+strconv.Itoa(i+1)+": hardcoded local path: "+strings.TrimSpace(l))
		}
	}
	return out
}

func TestSpecsHaveNoHardcodedLocalPaths(t *testing.T) {
	const root = "../../specs"
	scanned := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		scanned++
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		for _, v := range specLocalPathViolations(filepath.ToSlash(rel), readLines(t, p)) {
			t.Error(v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("scanned no files under specs/; the check examined nothing")
	}
}

func TestPlantedSpecLocalPathIsCaught(t *testing.T) {
	cases := []struct {
		name string
		got  []string
		good []string
	}{
		{
			name: "macOS home path",
			got:  specLocalPathViolations("quickstart.md", []string{"devcouncil spec validate 001 --project-root /Users/alice/code/gusset"}),
			good: specLocalPathViolations("quickstart.md", []string{`devcouncil spec validate 001 --project-root "$PWD"`}),
		},
		{
			name: "Linux home path",
			got:  specLocalPathViolations("verification.md", []string{"go -C /home/bob/gusset test ./tests/ci/ -count=1"}),
			good: specLocalPathViolations("verification.md", []string{"go test ./tests/ci/ -count=1"}),
		},
	}
	for _, c := range cases {
		if len(c.got) == 0 {
			t.Errorf("%s: the planted violation was not caught", c.name)
		}
		if len(c.good) != 0 {
			t.Errorf("%s: the compliant form was flagged: %v", c.name, c.good)
		}
	}
}

func TestDevCouncilSpecGateIsPinnedAndWired(t *testing.T) {
	vars := map[string]string{}
	for _, l := range readLines(t, "../../tools/ci/versions.env") {
		if m := versionsVar.FindStringSubmatch(l); m != nil {
			vars[m[1]] = m[2]
		}
	}
	if v := vars["DEVCOUNCIL_COMMIT"]; !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(v) {
		t.Errorf("tools/ci/versions.env DEVCOUNCIL_COMMIT=%q, want a 40-char lowercase hex commit SHA", v)
	}
	if v := vars["DEVCOUNCIL_GUSSET_COMMIT"]; !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(v) {
		t.Errorf("tools/ci/versions.env DEVCOUNCIL_GUSSET_COMMIT=%q, want a 40-char lowercase hex commit SHA", v)
	}

	found := false
	for _, job := range splitJobs(workflows(t)["matrix.yml"]) {
		if !strings.HasPrefix(strings.TrimSpace(job), "lint:") {
			continue
		}
		for _, st := range workflowSteps(strings.Split(job, "\n")) {
			body := stepRunBody(st)
			if !strings.Contains(body, "make check-specs") {
				continue
			}
			found = true
			if !strings.Contains(body, "DEVCOUNCIL_COMMIT") {
				t.Error("matrix.yml check-specs step does not reference pinned DEVCOUNCIL_COMMIT from tools/ci/versions.env")
			}
			if !strings.Contains(body, "DEVCOUNCIL_GUSSET_COMMIT") {
				t.Error("matrix.yml check-specs step does not reference pinned DEVCOUNCIL_GUSSET_COMMIT from tools/ci/versions.env")
			}
			if guard, ok := stepIfGuard(st); !ok || guard != "success() || failure()" {
				t.Errorf("matrix.yml check-specs step lacks `if: success() || failure()` (got %q, present=%v)", guard, ok)
			}
		}
	}
	if !found {
		t.Error("matrix.yml lint job has no step running `make check-specs`")
	}
}
