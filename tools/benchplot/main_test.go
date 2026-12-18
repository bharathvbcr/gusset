package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// The structural checks moved to tools/internal/benchfile, which is where both
// benchplot and benchdoc now reach them. What remains here is what only
// benchplot can know: the physics of the two transports it charts.

func ns(name string, values ...float64) (string, []benchfile.Sample) {
	out := make([]benchfile.Sample, 0, len(values))
	for _, v := range values {
		out = append(out, benchfile.Sample{"ns/op": v})
	}
	return name, out
}

func dataset(pairs ...func() (string, []benchfile.Sample)) map[string][]benchfile.Sample {
	m := map[string][]benchfile.Sample{}
	for _, p := range pairs {
		k, v := p()
		m[k] = v
	}
	return m
}

func TestCalibratedFromName(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantIters int
		wantLo    float64
		wantHi    float64
		wantOK    bool
	}{
		// The interval, not the point: label() truncates, so "709us" means
		// the loop took somewhere in [709, 710) µs.
		{"BenchmarkCrossoverSerial/RawCgo/1000000it-709us", 1000000, 709000, 710000, true},
		{"BenchmarkCrossoverSerial/Gusset/1000it-708ns", 1000, 708, 709, true},
		{"BenchmarkCrossoverSerial/RawCgo/noop", 0, 0, 0, false},
		{"BenchmarkThreadScaling/RawCgo/conc512", 0, 0, 0, false},
	} {
		iters, c, ok := calibratedFromName(tc.name)
		if ok != tc.wantOK || iters != tc.wantIters || c.lo != tc.wantLo || c.hi != tc.wantHi {
			t.Errorf("calibratedFromName(%q) = (%d, [%v,%v), %v), want (%d, [%v,%v), %v)",
				tc.name, iters, c.lo, c.hi, ok, tc.wantIters, tc.wantLo, tc.wantHi, tc.wantOK)
		}
	}
}

// The four arms of a real certified recording labelled the identical 6.9 µs
// loop as both "6us" and "7us", because Duration.Microseconds() truncates.
// Comparing the printed numbers makes that look like a 17% disagreement and
// fails a recording that is in fact clean — which this check did, on the first
// honest dataset it ever saw.
func TestCalibrationAgreementToleratesLabelTruncation(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/10000it-7us", 7195)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/10000it-7us", 18870)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/RawCgo/10000it-7us", 426)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverParallel/Gusset/10000it-6us", 4255)
		},
	)
	if err := checkCalibrationAgreement(m); err != nil {
		t.Fatalf("rounding between 6us and 7us rejected as disagreement: %v", err)
	}
}

// The real clean pair. Two arms, recorded minutes apart in separate processes,
// calibrating the identical loop at 709 µs and 705 µs. A check that fails this
// fails every honest recording.
func TestCalibrationAgreementAcceptsArmsThatAgree(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/1000000it-709us", 715455)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/1000000it-705us", 764013)
		},
	)
	if err := checkCalibrationAgreement(m); err != nil {
		t.Fatalf("arms 0.6%% apart rejected: %v", err)
	}
}

// The signal the previous version of this file worked around instead of
// reading. A contaminated arm calibrated the same deterministic loop at 875 µs
// where a quiet machine measures 728 µs — and because calibrate() takes the
// minimum of five attempts, a 20% high minimum means all five were saturated.
func TestCalibrationAgreementRejectsContaminatedArm(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/1000000it-728us", 715455)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/1000000it-875us", 764013)
		},
	)
	err := checkCalibrationAgreement(m)
	if err == nil {
		t.Fatal("arms disagreeing by 20% about a deterministic loop were accepted")
	}
	for _, want := range []string{"disagree by 20%", "728µs", "875µs", "deterministic"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
}

// A single arm cannot disagree with itself, and the scaling files contain only
// one. A false positive there would fail `make docs-check` on honest data.
func TestCalibrationAgreementAcceptsASingleArm(t *testing.T) {
	m := dataset(func() (string, []benchfile.Sample) {
		return ns("BenchmarkCrossoverSerial/RawCgo/1000000it-709us", 715455)
	})
	if err := checkCalibrationAgreement(m); err != nil {
		t.Fatalf("single arm rejected: %v", err)
	}
}

// Serial Gusset runs the identical Rust loop plus a semaphore, a submit, a
// worker dispatch, a pipe write and a netpoller wake. It cannot come out
// faster, so when it does, the blocking-cgo arm was measured under load the
// Gusset arm did not see.
func TestTransportOrderingRejectsImpossibleResult(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/1000000it-709us", 2980000)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/1000000it-709us", 764000)
		},
	)
	works := []workPoint{{iters: 1000000, label: "709 µs"}}
	err := checkTransportOrdering(m, works)
	if err == nil {
		t.Fatal("a chart showing Gusset faster than the call it wraps was accepted")
	}
	if !strings.Contains(err.Error(), "the transport cannot do") {
		t.Errorf("unexpected error: %v", err)
	}
}

// The real clean pair again: Gusset at 1.07x blocking cgo on 709 µs of work is
// the expected ordering, not a failure.
func TestTransportOrderingAcceptsRealMeasurement(t *testing.T) {
	m := dataset(
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/RawCgo/1000000it-709us", 715455)
		},
		func() (string, []benchfile.Sample) {
			return ns("BenchmarkCrossoverSerial/Gusset/1000000it-709us", 764013)
		},
	)
	works := []workPoint{{iters: 1000000, label: "709 µs"}}
	if err := checkTransportOrdering(m, works); err != nil {
		t.Fatalf("real measurement rejected: %v", err)
	}
}

func TestRealMainExitCodes(t *testing.T) {
	// Exit 0: -h / -help / --help.
	for _, flagName := range []string{"-h", "-help", "--help"} {
		var stdout, stderr bytes.Buffer
		if code := realMain([]string{flagName}, &stdout, &stderr); code != 0 {
			t.Errorf("%s: exit %d, want 0; stderr=%q", flagName, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "usage: benchplot") {
			t.Errorf("%s: stdout missing usage: %q", flagName, stdout.String())
		}
	}

	// Exit 2: unknown flag and unexpected positional arguments.
	for _, args := range [][]string{
		{"-nope"},
		{"extra.txt"},
		{"-check", "extra.txt"},
	} {
		var stdout, stderr bytes.Buffer
		if code := realMain(args, &stdout, &stderr); code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr=%q", args, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "usage: benchplot") {
			t.Errorf("%v: stderr missing usage: %q", args, stderr.String())
		}
	}

	// Exit 1: operational error (missing bench/results/crossover).
	t.Run("operational error", func(t *testing.T) {
		t.Chdir(t.TempDir())
		var stdout, stderr bytes.Buffer
		if code := realMain([]string{"-check"}, &stdout, &stderr); code != 1 {
			t.Fatalf("missing results dir: exit %d, want 1; stderr=%q", code, stderr.String())
		}
	})

	// Exit 0 on clean -check, exit 3 on stale -check.
	t.Run("check clean and stale", func(t *testing.T) {
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		work := t.TempDir()
		if err := os.MkdirAll(filepath.Join(work, "bench"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(repoRoot, "bench", "results"), filepath.Join(work, "bench", "results")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(work, "docs", "img"), 0o755); err != nil {
			t.Fatal(err)
		}
		choosing, err := os.ReadFile(filepath.Join(repoRoot, "docs", "choosing.md"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "docs", "choosing.md"), choosing, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(work)

		// Generate fresh charts and tables into the temp workdir.
		var stdout, stderr bytes.Buffer
		if code := realMain(nil, &stdout, &stderr); code != 0 {
			t.Fatalf("generate: exit %d, want 0; stderr=%q", code, stderr.String())
		}

		// Clean -check exits 0.
		stdout.Reset()
		stderr.Reset()
		if code := realMain([]string{"-check"}, &stdout, &stderr); code != 0 {
			t.Fatalf("clean -check: exit %d, want 0; stderr=%q", code, stderr.String())
		}

		// Stale chart exits 3.
		if err := os.WriteFile(filepath.Join(work, "docs", "img", "crossover.svg"), []byte("<svg>stale</svg>"), 0o644); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		if code := realMain([]string{"-check"}, &stdout, &stderr); code != 3 {
			t.Fatalf("stale -check: exit %d, want 3; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "is stale") {
			t.Errorf("stale -check stderr missing stale message: %q", stderr.String())
		}
	})
}
