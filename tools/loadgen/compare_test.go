package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func syntheticReport(scenario string, p99NS, p999NS int64, rssSlopeBytesPerMin float64, fdDelta, ringStalls int, errs uint64) Report {
	return Report{
		SchemaVersion: reportSchemaVersion,
		Provenance: Provenance{
			CPUIdleBeforePct: 85.0,
			CPUIdleAfterPct:  84.0,
			CPUIdleMeasured:  true,
		},
		Config: RunConfig{
			Scenario: scenario,
			Mode:     "open",
		},
		Summary: Summary{
			ElapsedSec:    60.0,
			TotalRequests: 10000,
			Succeeded:     10000 - errs,
			Errors:        errs,
			LatencyNS: LatencySummary{
				Count: 10000,
				P50:   p99NS / 4,
				P95:   p99NS / 2,
				P99:   p99NS,
				P999:  p999NS,
				Max:   p999NS * 2,
			},
			RSSSlopeBytesPerMin: rssSlopeBytesPerMin,
			FDStart:             10,
			FDEnd:               10 + fdDelta,
			FDDelta:             fdDelta,
			RingStalls:          ringStalls,
		},
	}
}

func TestCompare_PassingBaselineAndCandidate(t *testing.T) {
	base := syntheticReport("oversubscribed", 5_000_000, 10_000_000, 1024*1024, 0, 0, 0)
	cand := syntheticReport("oversubscribed", 5_500_000, 11_000_000, 2*1024*1024, 2, 0, 0)

	res := EvaluateReport(&base, cand, DefaultComparePolicy())
	if !res.Passed {
		t.Fatalf("expected PASS, got failures: %v", res.Failures)
	}
}

func TestCompare_DetectsRegressionsOnSyntheticFailingReports(t *testing.T) {
	base := syntheticReport("soak-mixed", 5_000_000, 10_000_000, 0, 0, 0, 0)
	policy := DefaultComparePolicy()

	cases := []struct {
		name    string
		cand    Report
		wantSub string
	}{
		{
			name:    "p99 tail latency regression",
			cand:    syntheticReport("soak-mixed", 8_000_000, 11_000_000, 0, 0, 0, 0),
			wantSub: "p99 latency regressed",
		},
		{
			name:    "p99.9 tail latency regression",
			cand:    syntheticReport("soak-mixed", 5_500_000, 20_000_000, 0, 0, 0, 0),
			wantSub: "p99.9 latency regressed",
		},
		{
			name:    "RSS drift slope violation",
			cand:    syntheticReport("soak-mixed", 5_000_000, 10_000_000, 32*1024*1024, 0, 0, 0),
			wantSub: "RSS slope",
		},
		{
			name:    "FD leak violation",
			cand:    syntheticReport("soak-mixed", 5_000_000, 10_000_000, 0, 50, 0, 0),
			wantSub: "open FD delta",
		},
		{
			name:    "ring stall violation",
			cand:    syntheticReport("soak-mixed", 5_000_000, 10_000_000, 0, 0, 2, 0),
			wantSub: "ring stalls",
		},
		{
			name:    "unexpected errors violation",
			cand:    syntheticReport("soak-mixed", 5_000_000, 10_000_000, 0, 0, 0, 3),
			wantSub: "unexpected errors",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := EvaluateReport(&base, c.cand, policy)
			if res.Passed {
				t.Fatalf("expected FAIL for %s, got PASS", c.name)
			}
			joined := strings.Join(res.Failures, "; ")
			if !strings.Contains(joined, c.wantSub) {
				t.Errorf("failures %q do not mention %q", joined, c.wantSub)
			}
		})
	}
}

func TestCompareCLI_ExitCodes(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.json")
	goodPath := filepath.Join(dir, "good.json")
	badPath := filepath.Join(dir, "bad.json")

	writeJSON := func(path string, r Report) {
		t.Helper()
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeJSON(basePath, syntheticReport("oversubscribed", 5_000_000, 10_000_000, 0, 0, 0, 0))
	writeJSON(goodPath, syntheticReport("oversubscribed", 5_200_000, 10_500_000, 0, 0, 0, 0))
	writeJSON(badPath, syntheticReport("oversubscribed", 12_000_000, 30_000_000, 40*1024*1024, 32, 1, 2))

	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"compare", basePath, goodPath}, &out, &errBuf); code != 0 {
		t.Fatalf("compare good exited %d, want 0 (out=%q err=%q)", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "[PASS]") {
		t.Errorf("compare good output missing [PASS]: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"compare", basePath, badPath}, &out, &errBuf); code != 1 {
		t.Fatalf("compare bad exited %d, want 1 (out=%q err=%q)", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "[FAIL]") {
		t.Errorf("compare bad output missing [FAIL]: %q", out.String())
	}
}

func TestComputeRSSSlopeBytesPerMin(t *testing.T) {
	// Linear growth of 1 MiB/sec = 60 MiB/min.
	const mib = 1024 * 1024
	samples := []IntervalSample{
		{ElapsedSec: 1, RSSBytes: 100 * mib}, // warmup sample skipped
		{ElapsedSec: 2, RSSBytes: 110 * mib},
		{ElapsedSec: 3, RSSBytes: 111 * mib},
		{ElapsedSec: 4, RSSBytes: 112 * mib},
		{ElapsedSec: 5, RSSBytes: 113 * mib},
	}
	slope := computeRSSSlopeBytesPerMin(samples)
	want := float64(60 * mib)
	if slope < want*0.99 || slope > want*1.01 {
		t.Fatalf("slope = %.2f bytes/min, want %.2f", slope, want)
	}
}
