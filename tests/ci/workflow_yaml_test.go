package ci_test

import (
	"regexp"
	"strings"
	"testing"
)

// inlineRun matches a single-line `run:` value written as a plain YAML scalar.
var inlineRun = regexp.MustCompile(`^\s*(?:- )?run:\s+([^|>'"\s].*)$`)

// plainScalarColonViolations reports single-line `run:` values YAML reads as a
// nested mapping: a plain scalar with ": " in it or ":" at its end. GitHub then
// rejects the whole workflow file, so none of its jobs start and none report.
func plainScalarColonViolations(name string, lines []string) []string {
	var out []string
	for _, l := range lines {
		m := inlineRun.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		cmd, _, _ := strings.Cut(m[1], " #")
		cmd = strings.TrimSpace(cmd)
		if strings.Contains(cmd, ": ") || strings.HasSuffix(cmd, ":") {
			out = append(out, name+": unquoted `run:` value is not valid YAML, use a block scalar: "+cmd)
		}
	}
	return out
}

func TestInlineRunValuesAreValidYAML(t *testing.T) {
	inline := 0
	for name, lines := range workflows(t) {
		for _, l := range lines {
			if inlineRun.MatchString(l) {
				inline++
			}
		}
		for _, v := range plainScalarColonViolations(name, lines) {
			t.Error(v)
		}
	}
	if inline == 0 {
		t.Error("no single-line `run:` value in any workflow: the rule matched nothing, so it proves nothing")
	}
}

func TestPlantedInlineRunColonIsReported(t *testing.T) {
	for _, l := range []string{
		"        run: cargo test --lib pool::",
		"      - run: echo status: ok",
		"        run: cargo test pool:: # trailing comment",
	} {
		if len(plainScalarColonViolations("planted.yml", []string{l})) != 1 {
			t.Errorf("not reported: %q", l)
		}
	}
	for _, l := range []string{
		"        run: cargo test --lib pool::ring",
		"        run: 'cargo test --lib pool::'",
		"        run: |",
		"        run: make lint # note: fine",
	} {
		if v := plainScalarColonViolations("planted.yml", []string{l}); len(v) != 0 {
			t.Errorf("wrongly reported %q: %v", l, v)
		}
	}
}
