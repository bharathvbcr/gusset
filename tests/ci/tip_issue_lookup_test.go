package ci_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// tipIssueLookupProblems names what is wrong with the toolchain-issue script in
// tip.yml. The first version took existing.data[0] from one unpaged
// listForRepo({labels:'toolchain'}) call: the issues API returns pull requests
// too, so a labelled PR or any other toolchain issue received the comment, and
// a tracking issue past page one was never found.
func tipIssueLookupProblems(tip string) []string {
	var out []string
	for _, c := range []struct{ want, why string }{
		{"!i.pull_request", "skip pull requests: the issues API lists them"},
		{"i.title === title", "match the tracking issue by exact title, not the first labelled result"},
		{"github.paginate.iterator", "page through the listing instead of reading page one only"},
		{"MAX_PAGES", "bound the listing"},
	} {
		if !strings.Contains(tip, c.want) {
			out = append(out, "tip.yml issue lookup lacks `"+c.want+"`: "+c.why)
		}
	}
	if strings.Contains(tip, "existing.data[0]") {
		out = append(out, "tip.yml still comments on existing.data[0], whatever it is")
	}
	if strings.Contains(tip, "`/sched/threads:threads`") {
		out = append(out, "tip.yml issue body names /sched/threads:threads; the code reads /sched/threads/total:threads (handle_internal_test.go, gusset.go)")
	}
	if !strings.Contains(tip, "`/sched/threads/total:threads`") {
		out = append(out, "tip.yml issue body does not name /sched/threads/total:threads")
	}
	return out
}

func TestTipIssueLookupIsExactAndBounded(t *testing.T) {
	tip := string(mustRead(t, filepath.Join(moduleRoot(t), ".github", "workflows", "tip.yml")))
	for _, p := range tipIssueLookupProblems(tip) {
		t.Error(p)
	}
}

func TestPlantedLooseTipIssueLookupIsCaught(t *testing.T) {
	loose := "const existing = await github.rest.issues.listForRepo({labels: 'toolchain'});\n" +
		"issue_number: existing.data[0].number,\n" +
		"'the `/sched/threads:threads` metric'\n"
	if got := tipIssueLookupProblems(loose); len(got) != 7 {
		t.Errorf("loose lookup: got %d problems %v, want 7", len(got), got)
	}
}

// tipReportViolations verifies that tip.yml's report job depends on every
// leading-edge job in the workflow and iterates over toJSON(needs) to report
// every non-success result (including cancelled/timed-out jobs).
func tipReportViolations(lines []string) []string {
	var out []string
	var report []string
	var others []string
	for _, job := range splitJobs(lines) {
		jl := strings.Split(job, "\n")
		name := jobName(jl)
		if name == "report" {
			report = jl
		} else {
			others = append(others, name)
		}
	}
	if len(others) < 5 {
		out = append(out, "tip.yml has fewer than 5 leading-edge jobs")
	}
	if report == nil {
		return append(out, "tip.yml has no report job")
	}
	needs, _ := jobKey(report, "needs")
	listed := map[string]bool{}
	for _, n := range strings.Split(strings.Trim(needs, "[]"), ",") {
		listed[strings.TrimSpace(n)] = true
	}
	for _, o := range others {
		if !listed[o] {
			out = append(out, "report: needs does not list "+o+", so its failure files nothing")
		}
	}
	script := strings.Join(report, "\n")
	if !strings.Contains(script, "toJSON(needs)") {
		out = append(out, "report: script does not iterate over toJSON(needs)")
	}
	if strings.Contains(script, "=== 'failure'") || !strings.Contains(script, "!== 'success'") {
		out = append(out, "report: script does not collect every non-success job result")
	}
	if !strings.Contains(script, "cancelled:") {
		out = append(out, "report: script does not label cancelled jobs")
	}
	return out
}

func TestTipReportCoversEveryLeadingEdgeJob(t *testing.T) {
	for _, v := range tipReportViolations(workflows(t)["tip.yml"]) {
		t.Error(v)
	}
}

func TestPlantedTipReportGapsAreCaught(t *testing.T) {
	const planted = `jobs:
  gotip:
    runs-on: ubuntu-latest
    steps:
      - run: true
  go-rc:
    runs-on: ubuntu-latest
    steps:
      - run: true
  rust-beta:
    runs-on: ubuntu-latest
    steps:
      - run: true
  rust-nightly-floating:
    runs-on: ubuntu-latest
    steps:
      - run: true
  rust-nightly-musl:
    runs-on: ubuntu-latest
    steps:
      - run: true
  report:
    needs: [gotip]
    runs-on: ubuntu-latest
    steps:
      - uses: actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3 # v9.0.0
        with:
          script: |
            const body = 'The weekly Go tip job failed or timed out.';
`
	got := strings.Join(tipReportViolations(strings.Split(planted, "\n")), "\n")
	for _, want := range []string{
		"does not list go-rc",
		"does not list rust-beta",
		"does not list rust-nightly-floating",
		"does not list rust-nightly-musl",
		"does not iterate over toJSON(needs)",
		"does not collect every non-success job result",
		"does not label cancelled jobs",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("planted tip report: %q not reported; got:\n%s", want, got)
		}
	}
}
