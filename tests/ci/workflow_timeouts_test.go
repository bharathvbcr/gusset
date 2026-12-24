package ci_test

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// A job with no timeout-minutes runs to GitHub's 360 minute default. A Rust
// test that deadlocks then holds a required check pending for six hours, and
// strict branch protection blocks every merge behind it. go test -timeout
// bounds only Go; cargo test, bench/r14/run.sh and the bench job's interleaved
// runs have no bound of their own. As in workflow_supplychain_test.go, the rule
// is a pure function over lines, run over the real workflows and over a planted
// violation, and it reuses splitJobs and jobKey rather than parsing YAML again.

// defaultJobTimeoutMinutes is GitHub's limit when timeout-minutes is absent. A
// declared value above it bounds nothing.
const defaultJobTimeoutMinutes = 360

var (
	timeoutInputRef     = regexp.MustCompile(`^\$\{\{\s*inputs\.([A-Za-z_][A-Za-z0-9_-]*)\s*\}\}$`)
	workflowCallTrigger = regexp.MustCompile(`^  workflow_call\s*:`)
)

// jobWithKey returns the value of key inside a job's 4-space `with:` block,
// with trailing comments and surrounding quotes stripped.
func jobWithKey(job []string, key string) (string, bool) {
	inWith := false
	keyLine := regexp.MustCompile(`^      (?:` + regexp.QuoteMeta(key) + `|"` + regexp.QuoteMeta(key) + `"|'` + regexp.QuoteMeta(key) + `')\s*:(.*)$`)
	for _, raw := range job {
		l := strings.TrimSuffix(raw, "\r")
		if strings.TrimSpace(l) == "" || isComment(l) {
			continue
		}
		if !inWith {
			if strings.TrimRight(l, " ") == "    with:" {
				inWith = true
			}
			continue
		}
		if indentOf(l) <= 4 {
			break
		}
		if m := keyLine.FindStringSubmatch(l); m != nil {
			v := strings.TrimSpace(stripComment(m[1]))
			return strings.Trim(v, `"'`), true
		}
	}
	return "", false
}

// isReusableWorkflow reports whether a workflow declares a `workflow_call:`
// trigger before `jobs:`.
func isReusableWorkflow(lines []string) bool {
	for _, raw := range lines {
		l := strings.TrimSuffix(raw, "\r")
		if jobsKey.MatchString(l) {
			break
		}
		if workflowCallTrigger.MatchString(l) {
			return true
		}
	}
	return false
}

// timeoutViolations reports every job without a positive integer
// timeout-minutes of at most the default. A job that calls a reusable workflow
// (`uses:` at job level) is skipped: GitHub rejects timeout-minutes beside it,
// and the called workflow's own jobs carry the bound.
func timeoutViolations(name string, lines []string) []string {
	return workflowTimeoutViolations(map[string][]string{name: lines})
}

// workflowTimeoutViolations checks timeout-minutes across a set of workflows.
// In addition to literal 1..360 integers, a job inside a `workflow_call`
// workflow may bind `timeout-minutes: ${{ inputs.<name> }}`, provided at least
// one caller invokes it via `uses: ./.github/workflows/<file>` and every caller
// passes `with.<name>` as an integer from 1 to 360.
func workflowTimeoutViolations(all map[string][]string) []string {
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)

	var out []string
	for _, name := range names {
		lines := all[name]
		reusableCallee := isReusableWorkflow(lines)
		for _, job := range splitJobs(lines) {
			jl := strings.Split(job, "\n")
			if _, reusable := jobKey(jl, "uses"); reusable {
				continue
			}
			v, ok := jobKey(jl, "timeout-minutes")
			if !ok {
				out = append(out, name+": job "+jobName(jl)+" has no timeout-minutes, so it runs to the 360 minute default")
				continue
			}
			if m := timeoutInputRef.FindStringSubmatch(v); m != nil && reusableCallee {
				inputName := m[1]
				target := "./.github/workflows/" + name
				callers := 0
				for _, callerName := range names {
					for _, cj := range splitJobs(all[callerName]) {
						cjl := strings.Split(cj, "\n")
						uses, ok := jobKey(cjl, "uses")
						if !ok || strings.Trim(uses, `"'`) != target {
							continue
						}
						callers++
						cv, has := jobWithKey(cjl, inputName)
						n, err := strconv.Atoi(cv)
						if !has || err != nil || n <= 0 || n > defaultJobTimeoutMinutes {
							out = append(out, callerName+": job "+jobName(cjl)+" calls "+target+" with "+inputName+"="+strconv.Quote(cv)+"; want an integer from 1 to 360")
						}
					}
				}
				if callers == 0 {
					out = append(out, name+": job "+jobName(jl)+" parameterizes timeout-minutes via inputs."+inputName+" but has no caller bounding it")
				}
				continue
			}
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 || n > defaultJobTimeoutMinutes {
				out = append(out, name+": job "+jobName(jl)+" has timeout-minutes "+strconv.Quote(v)+"; want an integer from 1 to 360")
			}
		}
	}
	return out
}

func TestEveryJobHasATimeout(t *testing.T) {
	all := workflows(t)
	jobs := 0
	for _, lines := range all {
		jobs += len(splitJobs(lines))
	}
	for _, v := range workflowTimeoutViolations(all) {
		t.Error(v)
	}
	if jobs == 0 {
		t.Fatal("no jobs found in any workflow; the walker matched nothing")
	}
}

func TestPlantedJobTimeoutGapsAreCaught(t *testing.T) {
	const bounded = `jobs:
  ok:
    runs-on: ubuntu-latest
    timeout-minutes: 30
    steps:
      - run: true
`
	cases := []struct {
		name string
		yaml string
		want int
	}{
		{"bounded job passes", bounded, 0},
		{"missing timeout", bounded + "  bad:\n    runs-on: ubuntu-latest\n    steps:\n      - run: true\n", 1},
		{"timeout only in a step does not count", bounded + "  bad:\n    runs-on: ubuntu-latest\n    steps:\n      - run: true\n        timeout-minutes: 5\n", 1},
		{"zero is no bound", strings.Replace(bounded, "timeout-minutes: 30", "timeout-minutes: 0", 1), 1},
		{"above the default is no bound", strings.Replace(bounded, "timeout-minutes: 30", "timeout-minutes: 720", 1), 1},
		{"non-numeric", strings.Replace(bounded, "timeout-minutes: 30", "timeout-minutes: soon", 1), 1},
		{"reusable-workflow call job is exempt", bounded + "  call:\n    uses: ./.github/workflows/other.yml\n", 0},
		{"inputs expression in non-reusable workflow is rejected", strings.Replace(bounded, "timeout-minutes: 30", "timeout-minutes: ${{ inputs.timeout_minutes }}", 1), 1},
		{"non-inputs expression is rejected", strings.Replace(bounded, "timeout-minutes: 30", "timeout-minutes: ${{ github.run_number }}", 1), 1},
	}
	for _, c := range cases {
		got := timeoutViolations("planted.yml", strings.Split(c.yaml, "\n"))
		if len(got) != c.want {
			t.Errorf("%s: got %d violations %v, want %d", c.name, len(got), got, c.want)
		}
	}

	const reusable = `on:
  workflow_call:
    inputs:
      timeout_minutes:
        required: true
        type: number
jobs:
  miri:
    runs-on: ubuntu-latest
    timeout-minutes: ${{ inputs.timeout_minutes }}
    steps:
      - run: true
`
	const callerOK = `jobs:
  miri:
    uses: ./.github/workflows/reusable.yml
    with:
      timeout_minutes: 30
`
	reusableCases := []struct {
		name string
		all  map[string][]string
		want int
	}{
		{
			"reusable callee bounded by caller passes",
			map[string][]string{
				"reusable.yml": strings.Split(reusable, "\n"),
				"caller.yml":   strings.Split(callerOK, "\n"),
			},
			0,
		},
		{
			"reusable callee with no callers is rejected",
			map[string][]string{
				"reusable.yml": strings.Split(reusable, "\n"),
			},
			1,
		},
		{
			"caller omitting timeout_minutes is rejected",
			map[string][]string{
				"reusable.yml": strings.Split(reusable, "\n"),
				"caller.yml":   strings.Split("jobs:\n  miri:\n    uses: ./.github/workflows/reusable.yml\n", "\n"),
			},
			1,
		},
		{
			"caller passing out-of-range timeout_minutes is rejected",
			map[string][]string{
				"reusable.yml": strings.Split(reusable, "\n"),
				"caller.yml":   strings.Split(strings.Replace(callerOK, "timeout_minutes: 30", "timeout_minutes: 720", 1), "\n"),
			},
			1,
		},
		{
			"caller passing non-numeric timeout_minutes is rejected",
			map[string][]string{
				"reusable.yml": strings.Split(reusable, "\n"),
				"caller.yml":   strings.Split(strings.Replace(callerOK, "timeout_minutes: 30", "timeout_minutes: soon", 1), "\n"),
			},
			1,
		},
	}
	for _, c := range reusableCases {
		got := workflowTimeoutViolations(c.all)
		if len(got) != c.want {
			t.Errorf("%s: got %d violations %v, want %d", c.name, len(got), got, c.want)
		}
	}
}
