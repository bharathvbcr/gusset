package ci_test

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Toolchain pin parity and freshness rules.
//
// AGENTS.md requires Rust nightly to be "pinned by date, bumped monthly", and
// both nightly.yml and matrix.yml declare RUST_NIGHTLY (which bench/r14/run.sh
// also extracts from matrix.yml with sed). Similarly, the musl jobs pin
// golang:1.27-alpine by digest with a trailing date comment. Like the rules in
// workflow_images_test.go and workflow_supplychain_test.go, these are pure
// functions over lines with an injected clock so the exact same code runs over
// the real workflows and over planted violations.

const (
	// rustNightlyFloorDate is the Rust 1.100.0 release date (DECISIONS.md):
	// nightly pins must not predate the supported Rust floor.
	rustNightlyFloorDate = "2026-11-12"
	// maxPinAgeDays enforces the AGENTS.md monthly bump policy with a 15-day
	// grace window.
	maxPinAgeDays = 45
)

var (
	rustNightlyValueRe = regexp.MustCompile(`^nightly-(\d{4}-\d{2}-\d{2})$`)
	trailingDateRe     = regexp.MustCompile(`(?:^|[\s,])(\d{4}-\d{2}-\d{2})$`)
	rustNightlyFloor   = mustParseDate(rustNightlyFloorDate)
)

func mustParseDate(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic("invalid constant date " + s + ": " + err.Error())
	}
	return t
}

func utcDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

type nightlyPin struct {
	file  string
	line  int
	value string
}

// rustNightlyPins returns every top-level `env:` `RUST_NIGHTLY:` entry in lines
// (with exact two-space indentation, matching bench/r14/run.sh's sed pattern).
func rustNightlyPins(file string, lines []string) []nightlyPin {
	var out []nightlyPin
	topEnv := false
	for i, l := range lines {
		if l != "" && l[0] != ' ' && l[0] != '#' {
			topEnv = strings.TrimRight(l, " \t") == "env:"
			continue
		}
		if !topEnv {
			continue
		}
		if strings.HasPrefix(l, "  RUST_NIGHTLY:") {
			val := strings.TrimSpace(strings.TrimPrefix(l, "  RUST_NIGHTLY:"))
			out = append(out, nightlyPin{file: file, line: i + 1, value: val})
		}
	}
	return out
}

// rustNightlyPinViolations checks that nightly.yml and matrix.yml both pin
// RUST_NIGHTLY to the same valid `nightly-YYYY-MM-DD` date, on or after the
// Rust 1.100 floor (2026-11-12), and at most maxPinAgeDays old relative to now.
func rustNightlyPinViolations(all map[string][]string, now time.Time) []string {
	var out []string
	nowDay := utcDay(now)

	var names []string
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)

	foundByFile := map[string][]nightlyPin{}
	var allPins []nightlyPin
	for _, name := range names {
		pins := rustNightlyPins(name, all[name])
		if len(pins) > 0 {
			foundByFile[name] = pins
			allPins = append(allPins, pins...)
		}
	}

	for _, req := range []string{"matrix.yml", "nightly.yml"} {
		pins := foundByFile[req]
		if len(pins) == 0 {
			out = append(out, req+": missing top-level env entry `  RUST_NIGHTLY: nightly-YYYY-MM-DD`")
		} else if len(pins) > 1 {
			out = append(out, fmt.Sprintf("%s:%d: duplicate top-level RUST_NIGHTLY entry", req, pins[1].line))
		}
	}

	distinct := map[string]string{} // value -> first file:line
	for _, p := range allPins {
		loc := p.file + ":" + strconv.Itoa(p.line)
		if _, ok := distinct[p.value]; !ok {
			distinct[p.value] = loc
		}
		m := rustNightlyValueRe.FindStringSubmatch(p.value)
		if m == nil {
			out = append(out, fmt.Sprintf("%s: RUST_NIGHTLY=%q must match nightly-YYYY-MM-DD", loc, p.value))
			continue
		}
		pinDate, err := time.Parse("2006-01-02", m[1])
		if err != nil {
			out = append(out, fmt.Sprintf("%s: RUST_NIGHTLY=%q has invalid date: %v", loc, p.value, err))
			continue
		}
		if pinDate.Before(rustNightlyFloor) {
			out = append(out, fmt.Sprintf("%s: RUST_NIGHTLY=%q predates the Rust 1.100.0 floor (%s)", loc, p.value, rustNightlyFloorDate))
		}
		ageDays := int(nowDay.Sub(pinDate).Hours() / 24)
		if ageDays > maxPinAgeDays {
			out = append(out, fmt.Sprintf("%s: RUST_NIGHTLY=%q is %d days old (max %d days per AGENTS.md monthly bump policy)", loc, p.value, ageDays, maxPinAgeDays))
		}
	}

	if len(distinct) > 1 {
		var parts []string
		for val, loc := range distinct {
			parts = append(parts, loc+"="+val)
		}
		sort.Strings(parts)
		out = append(out, "RUST_NIGHTLY pins drifted across workflows: "+strings.Join(parts, "; "))
	}

	return out
}

// containerPinDateViolations checks that every `golang:1.27-alpine` container
// pin carries a valid trailing YYYY-MM-DD date in its comment and is at most
// maxPinAgeDays old relative to now.
func containerPinDateViolations(all map[string][]string, now time.Time) ([]string, int) {
	var out []string
	checked := 0
	nowDay := utcDay(now)

	var names []string
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		for _, u := range containerImages(all[name]) {
			if !strings.HasPrefix(u.ref, "golang:1.27-alpine@") {
				continue
			}
			checked++
			loc := name + ":" + strconv.Itoa(u.n)
			m := trailingDateRe.FindStringSubmatch(strings.TrimSpace(u.comment))
			if m == nil {
				out = append(out, fmt.Sprintf("%s: golang:1.27-alpine pin comment %q must end with a YYYY-MM-DD date", loc, u.comment))
				continue
			}
			pinDate, err := time.Parse("2006-01-02", m[1])
			if err != nil {
				out = append(out, fmt.Sprintf("%s: golang:1.27-alpine pin comment %q has invalid date %q", loc, u.comment, m[1]))
				continue
			}
			ageDays := int(nowDay.Sub(pinDate).Hours() / 24)
			if ageDays > maxPinAgeDays {
				out = append(out, fmt.Sprintf("%s: golang:1.27-alpine pin date %s is %d days old (max %d days)", loc, m[1], ageDays, maxPinAgeDays))
			}
		}
	}

	return out, checked
}

func TestToolchainPinsAreConsistentAndFresh(t *testing.T) {
	wfs := workflows(t)
	now := time.Now().UTC()

	for _, v := range rustNightlyPinViolations(wfs, now) {
		t.Error(v)
	}

	violations, checked := containerPinDateViolations(wfs, now)
	for _, v := range violations {
		t.Error(v)
	}
	// Both musl jobs (r14-musl and musl) pin golang:1.27-alpine. Failing when
	// fewer than 2 are seen prevents a broken matcher from passing vacuously.
	if checked < 2 {
		t.Errorf("checked %d golang:1.27-alpine container pins, want at least 2 (r14-musl and musl)", checked)
	}
}

func TestPlantedToolchainPinViolationsAreCaught(t *testing.T) {
	const digest = "sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1"
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	nightlyWF := func(pin string) []string {
		return []string{
			"name: Nightly",
			"env:",
			"  RUST_NIGHTLY: " + pin,
			"jobs:",
		}
	}
	matrixWF := func(pin, containerComment string) []string {
		return []string{
			"name: Matrix",
			"env:",
			"  RUST_NIGHTLY: " + pin,
			"jobs:",
			"  r14-musl:",
			"    container: golang:1.27-alpine@" + digest + containerComment,
			"  musl:",
			"    container: golang:1.27-alpine@" + digest + containerComment,
		}
	}

	// Compliant baseline: today's pins and exact 45-day boundary (2026-10-30
	// is 45 days before 2026-12-14 for container; for RUST_NIGHTLY test with
	// now=2026-12-27 and pin=2026-11-12 which is both >= floor and 45 days old).
	compliant := map[string][]string{
		"nightly.yml": nightlyWF("nightly-2026-12-14"),
		"matrix.yml":  matrixWF("nightly-2026-12-14", " # golang:1.27-alpine, Go 1.27.5, Alpine 3.25.0, 2026-12-14"),
	}
	if v := rustNightlyPinViolations(compliant, now); len(v) != 0 {
		t.Errorf("compliant RUST_NIGHTLY flagged: %v", v)
	}
	if v, n := containerPinDateViolations(compliant, now); len(v) != 0 || n != 2 {
		t.Errorf("compliant container pins flagged: violations=%v checked=%d", v, n)
	}

	boundaryNow := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC) // 45 days after 2026-11-12
	boundary := map[string][]string{
		"nightly.yml": nightlyWF("nightly-2026-11-12"),
		"matrix.yml":  matrixWF("nightly-2026-11-12", " # golang:1.27-alpine, Go 1.27.5, Alpine 3.25.0, 2026-11-12"),
	}
	if v := rustNightlyPinViolations(boundary, boundaryNow); len(v) != 0 {
		t.Errorf("45-day boundary RUST_NIGHTLY flagged: %v", v)
	}
	if v, _ := containerPinDateViolations(boundary, boundaryNow); len(v) != 0 {
		t.Errorf("45-day boundary container pin flagged: %v", v)
	}

	nightlyCases := []struct {
		name string
		wfs  map[string][]string
		at   time.Time
		want string
	}{
		{
			name: "drifted pins across workflows",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-12-14"),
				"matrix.yml":  matrixWF("nightly-2026-12-01", " # c, 2026-12-14"),
			},
			at:   now,
			want: "drifted",
		},
		{
			name: "missing RUST_NIGHTLY in matrix.yml",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-12-14"),
				"matrix.yml":  {"name: Matrix", "jobs:"},
			},
			at:   now,
			want: "missing top-level env entry",
		},
		{
			name: "bad format unpinned nightly",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly"),
				"matrix.yml":  matrixWF("nightly", " # c, 2026-12-14"),
			},
			at:   now,
			want: "must match nightly-YYYY-MM-DD",
		},
		{
			name: "invalid calendar date",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-13-01"),
				"matrix.yml":  matrixWF("nightly-2026-13-01", " # c, 2026-12-14"),
			},
			at:   now,
			want: "invalid date",
		},
		{
			name: "pre-floor pin within 45 days",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-11-11"),
				"matrix.yml":  matrixWF("nightly-2026-11-11", " # c, 2026-11-11"),
			},
			at:   time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
			want: "predates the Rust 1.100.0 floor",
		},
		{
			name: "stale pin older than 45 days",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-11-12"),
				"matrix.yml":  matrixWF("nightly-2026-11-12", " # c, 2026-11-12"),
			},
			at:   time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), // 46 days after 2026-11-12
			want: "46 days old",
		},
	}
	for _, tc := range nightlyCases {
		got := rustNightlyPinViolations(tc.wfs, tc.at)
		if len(got) == 0 {
			t.Errorf("%s: planted violation was not caught", tc.name)
			continue
		}
		if !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: violations %v did not mention %q", tc.name, got, tc.want)
		}
	}

	containerCases := []struct {
		name    string
		comment string
		at      time.Time
		want    string
	}{
		{
			name:    "missing trailing date",
			comment: " # golang:1.27-alpine, Go 1.27.5, Alpine 3.25.0",
			at:      now,
			want:    "must end with a YYYY-MM-DD date",
		},
		{
			name:    "invalid trailing date",
			comment: " # golang:1.27-alpine, Go 1.27.5, 2026-02-30",
			at:      now,
			want:    "invalid date",
		},
		{
			name:    "stale container pin older than 45 days",
			comment: " # golang:1.27-alpine, Go 1.27.3, Alpine 3.24.3, 2026-10-24",
			at:      now, // 51 days after 2026-10-24
			want:    "51 days old",
		},
	}
	for _, tc := range containerCases {
		wfs := map[string][]string{
			"matrix.yml": matrixWF("nightly-2026-12-14", tc.comment),
		}
		got, _ := containerPinDateViolations(wfs, tc.at)
		if len(got) == 0 {
			t.Errorf("%s: planted violation was not caught", tc.name)
			continue
		}
		if !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: violations %v did not mention %q", tc.name, got, tc.want)
		}
	}
}
