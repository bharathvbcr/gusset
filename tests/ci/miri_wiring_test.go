package ci_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Pull requests must run Miri with a concrete passed-test floor so undefined
// behavior in unsafe blocks is caught before merge and cannot pass vacuously if
// tests are accidentally ignored or dropped. Each rule is a pure function over
// workflow lines so the same code judges the real workflows and planted
// regressions.

const minMiriPassedFloor = 40

var (
	miriLibTestCmd   = regexp.MustCompile(`\bcargo\s+miri\s+test\s+-p\s+gusset\s+--lib\b`)
	miriRingCmd      = regexp.MustCompile(`\bcargo\s+miri\s+test\s+-p\s+gusset\s+--lib\s+pool::ring\b`)
	miriFloorCmp     = regexp.MustCompile(`(?:\$\{?passed(?::-\d+)?\}?|"[^"]*\$\{?passed(?::-\d+)?\}?[^"]*")\s+(-lt|-le)\s+(\d+)`)
	miriCigateMinPas = regexp.MustCompile(`\bcigate\s+test-filtered\b[^\n]*\s-min-passed(?:=|\s+)(\d+)\b[^\n]*--\s+cargo\s+miri\s+test\s+-p\s+gusset\s+--lib\b`)
)

// miriWorkflowViolations reports gaps in a workflow's `miri` job: missing job,
// missing or over-wide timeout-minutes, missing `cargo miri test -p gusset --lib`,
// missing or too-low passed-test floor (< minMiriPassedFloor), or missing
// `pool::ring` seed sweep matching wantSeedRange.
func miriWorkflowViolations(name string, lines []string, wantMaxTimeout int, wantSeedRange string) []string {
	var miriJob []string
	for _, job := range splitJobs(lines) {
		jl := strings.Split(job, "\n")
		if jobName(jl) == "miri" {
			miriJob = jl
			break
		}
	}
	if miriJob == nil {
		return []string{name + ": no miri job"}
	}

	var out []string
	v, ok := jobKey(miriJob, "timeout-minutes")
	if n, err := strconv.Atoi(v); !ok || err != nil || n <= 0 || n > wantMaxTimeout {
		out = append(out, name+" miri: timeout-minutes is "+strconv.Quote(v)+"; want 1.."+strconv.Itoa(wantMaxTimeout))
	}

	hasLibRun := false
	hasRingRun := false
	hasSeedRange := false
	maxFloor := -1

	for _, st := range workflowSteps(miriJob) {
		stepText := strings.Join(st, "\n")
		body := stepRunBody(st)
		for _, ll := range logicalLines(strings.Split(body, "\n")) {
			if miriLibTestCmd.MatchString(ll.text) && !miriRingCmd.MatchString(ll.text) {
				hasLibRun = true
				if m := miriCigateMinPas.FindStringSubmatch(ll.text); m != nil {
					if n, err := strconv.Atoi(m[1]); err == nil && n > maxFloor {
						maxFloor = n
					}
				}
			}
			if miriRingCmd.MatchString(ll.text) {
				hasRingRun = true
				if strings.Contains(stepText, "-Zmiri-many-seeds="+wantSeedRange) {
					hasSeedRange = true
				}
			}
			for _, m := range miriFloorCmp.FindAllStringSubmatch(ll.text, -1) {
				n, err := strconv.Atoi(m[2])
				if err != nil {
					continue
				}
				// `-le N` rejects N and below, so its minimum passing count is N+1.
				if m[1] == "-le" {
					n++
				}
				if n > maxFloor {
					maxFloor = n
				}
			}
		}
	}

	if !hasLibRun {
		out = append(out, name+" miri: does not run `cargo miri test -p gusset --lib`")
	}
	if maxFloor < minMiriPassedFloor {
		if maxFloor < 0 {
			out = append(out, name+" miri: does not enforce a minimum passed-test floor of at least "+strconv.Itoa(minMiriPassedFloor))
		} else {
			out = append(out, name+" miri: passed-test floor is "+strconv.Itoa(maxFloor)+"; want at least "+strconv.Itoa(minMiriPassedFloor))
		}
	}
	if !hasRingRun || !hasSeedRange {
		out = append(out, name+" miri: does not run `cargo miri test -p gusset --lib pool::ring` with `-Zmiri-many-seeds="+wantSeedRange+"`")
	}
	return out
}

func TestMatrixAndNightlyMiriJobsEnforceTestFloor(t *testing.T) {
	wfs := workflows(t)
	for _, v := range miriWorkflowViolations("matrix.yml", wfs["matrix.yml"], 30, "0..4") {
		t.Error(v)
	}
	for _, v := range miriWorkflowViolations("nightly.yml", wfs["nightly.yml"], 240, "0..32") {
		t.Error(v)
	}
}

func TestPlantedMiriWorkflowViolationsAreCaught(t *testing.T) {
	const goodMatrix = `jobs:
  unit:
    runs-on: ubuntu-latest
    timeout-minutes: 30
    steps:
      - run: true
  miri:
    name: Miri Undefined Behavior Check
    runs-on: ubuntu-latest
    timeout-minutes: 30
    steps:
      - name: Run Miri on pure modules
        env:
          MIRIFLAGS: -Zmiri-disable-isolation
        run: go run ./tools/ci/cigate test-filtered -min-passed 40 -- cargo miri test -p gusset --lib
      - name: Miri seed sweep over the ring handshake (smoke)
        env:
          MIRIFLAGS: -Zmiri-disable-isolation -Zmiri-many-seeds=0..4
        run: go run ./tools/ci/cigate test-filtered -- cargo miri test -p gusset --lib pool::ring
`

	if got := miriWorkflowViolations("planted.yml", strings.Split(goodMatrix, "\n"), 30, "0..4"); len(got) != 0 {
		t.Fatalf("compliant matrix miri job was flagged: %v", got)
	}

	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "omits miri job",
			yaml: "jobs:\n  unit:\n    runs-on: ubuntu-latest\n    timeout-minutes: 30\n    steps:\n      - run: true\n",
			want: "no miri job",
		},
		{
			name: "omits -min-passed floor",
			yaml: strings.Replace(goodMatrix, `-min-passed 40 `, ``, 1),
			want: "does not enforce a minimum passed-test floor",
		},
		{
			name: "lowers floor to zero (-min-passed 0)",
			yaml: strings.Replace(goodMatrix, `-min-passed 40`, `-min-passed 0`, 1),
			want: "passed-test floor is 0",
		},
		{
			name: "lowers floor below 40 (-min-passed 10)",
			yaml: strings.Replace(goodMatrix, `-min-passed 40`, `-min-passed 10`, 1),
			want: "passed-test floor is 10",
		},
		{
			name: "drops lib miri run",
			yaml: strings.Replace(goodMatrix, "go run ./tools/ci/cigate test-filtered -min-passed 40 -- cargo miri test -p gusset --lib", "true", 1),
			want: "does not run `cargo miri test -p gusset --lib`",
		},
		{
			name: "drops ring seed sweep",
			yaml: strings.Replace(goodMatrix, "MIRIFLAGS: -Zmiri-disable-isolation -Zmiri-many-seeds=0..4", "MIRIFLAGS: -Zmiri-disable-isolation", 1),
			want: "-Zmiri-many-seeds=0..4",
		},
		{
			name: "timeout exceeds 30 minutes",
			yaml: strings.Replace(goodMatrix, "  miri:\n    name: Miri Undefined Behavior Check\n    runs-on: ubuntu-latest\n    timeout-minutes: 30", "  miri:\n    name: Miri Undefined Behavior Check\n    runs-on: ubuntu-latest\n    timeout-minutes: 60", 1),
			want: `timeout-minutes is "60"`,
		},
	}

	for _, c := range cases {
		got := strings.Join(miriWorkflowViolations("planted.yml", strings.Split(c.yaml, "\n"), 30, "0..4"), "\n")
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: expected violation containing %q, got:\n%s", c.name, c.want, got)
		}
	}
}
