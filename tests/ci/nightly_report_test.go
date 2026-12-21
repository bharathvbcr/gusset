package ci_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// nightlyReportProblems checks that nightly.yml passes `needs` through env
// instead of interpolating `${{ toJSON(needs) }}` inline in JavaScript, and
// that issue lookup uses bounded pagination while filtering out pull requests.
func nightlyReportProblems(nightly string) []string {
	var out []string
	for _, c := range []struct{ want, why string }{
		{"NEEDS_JSON: ${{ toJSON(needs) }}", "pass needs via step env instead of inline JS interpolation"},
		{"JSON.parse(process.env.NEEDS_JSON)", "read needs from process.env.NEEDS_JSON"},
		{"!i.pull_request", "skip pull requests: the issues API lists them"},
		{"i.title.startsWith(prefix)", "reuse the nightly issue by title prefix"},
		{"github.paginate.iterator", "use bounded iterator pagination instead of unbounded github.paginate"},
		{"MAX_PAGES", "bound issue lookup pagination"},
	} {
		if !strings.Contains(nightly, c.want) {
			out = append(out, "nightly.yml report job lacks `"+c.want+"`: "+c.why)
		}
	}
	if strings.Contains(nightly, "github.paginate(") {
		out = append(out, "nightly.yml still calls unbounded github.paginate(...)")
	}
	for _, line := range strings.Split(nightly, "\n") {
		if strings.Contains(line, "toJSON(needs)") && !strings.Contains(line, "NEEDS_JSON:") {
			out = append(out, "nightly.yml interpolates toJSON(needs) outside NEEDS_JSON env: "+strings.TrimSpace(line))
		}
	}
	return out
}

func TestNightlyReportIsHardenedAndBounded(t *testing.T) {
	nightly := string(mustRead(t, filepath.Join(moduleRoot(t), ".github", "workflows", "nightly.yml")))
	for _, p := range nightlyReportProblems(nightly) {
		t.Error(p)
	}
}

func TestPlantedLooseNightlyReportIsCaught(t *testing.T) {
	loose := `
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3 # v9.0.0
        with:
          script: |
            for (const [name, job] of Object.entries(${{ toJSON(needs) }})) {}
            const open = await github.paginate(github.rest.issues.listForRepo, {});
            const existing = open.find((i) => i.title.startsWith(prefix));
`
	if got := nightlyReportProblems(loose); len(got) != 7 {
		t.Errorf("loose nightly report: got %d problems %v, want 7", len(got), got)
	}
}
