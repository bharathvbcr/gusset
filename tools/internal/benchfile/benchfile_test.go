package benchfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A clean recording: two arms, each written by its own process, each cycling
// through its sub-benchmarks once per -count repetition. Sub-benchmark names
// repeat non-contiguously inside an arm and that is normal, which is why the
// single-writer check groups by arm rather than by full name.
//
// Every sub-benchmark appears the same number of times, because `-count=N`
// gives every sub-benchmark N repetitions — verified against a real run, where
// all five work sizes recorded exactly 10 rows.
const cleanTransport = `goos: darwin
goarch: arm64
BenchmarkCrossoverSerial/RawCgo/noop-18   	10000000	       118.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/RawCgo/1000it-18 	 1000000	      1180 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/RawCgo/noop-18   	10000000	       119.0 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/RawCgo/1000it-18 	 1000000	      1190 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/Gusset/noop-18   	  100000	     15600 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/Gusset/1000it-18 	  100000	     15700 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/Gusset/noop-18   	  100000	     15800 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/Gusset/1000it-18 	  100000	     15900 ns/op	       0 B/op	       0 allocs/op
PASS
`

const goodHeader = `# gusset-bench: v1
# gusset-bench-recorded: 2026-09-20T21:10:03Z
# gusset-bench-host: testhost
# gusset-bench-cpu-idle-before: 80.1
# gusset-bench-cpu-idle-after: 79.4
# gusset-bench-min-idle: 60
# gusset-bench-count: 2
# gusset-bench-exclusive: yes
`

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "results.txt")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustReject(t *testing.T, body string, want ...string) error {
	t.Helper()
	_, err := Parse(writeTemp(t, body))
	if err == nil {
		t.Fatal("contaminated recording accepted; it would have been charted")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error does not mention %q: %v", w, err)
		}
	}
	return err
}

func TestParseAcceptsCleanRecording(t *testing.T) {
	f, err := Parse(writeTemp(t, cleanTransport))
	if err != nil {
		t.Fatalf("clean recording rejected: %v", err)
	}
	// Repetitions must still accumulate, otherwise a median has nothing to
	// filter an outlier out of.
	if n := len(f.ByName["BenchmarkCrossoverSerial/RawCgo/noop"]); n != 2 {
		t.Errorf("noop repetitions = %d, want 2", n)
	}
	if got := f.ByName["BenchmarkCrossoverSerial/Gusset/noop"][0]["ns/op"]; got != 15600 {
		t.Errorf("first Gusset noop sample = %v, want 15600", got)
	}
}

// The file that actually happened: two `make bench-crossover` runs teeing into
// one results file while a third ran beside them. The previous parser read it
// without complaint — it skipped every line it could not understand and charted
// what was left.
func TestParseRejectsTheRealSplicedRecording(t *testing.T) {
	_, err := Parse(filepath.Join("testdata", "spliced-real.txt"))
	if err == nil {
		t.Fatal("the real spliced recording was accepted; this is the file that " +
			"produced the committed charts")
	}
	t.Logf("rejected with: %v", err)
}

// Two `make bench-crossover` runs teeing into one file, trimmed to the arms
// that reveal it.
func TestParseRejectsInterleavedArms(t *testing.T) {
	_, err := Parse(filepath.Join("testdata", "interleaved.txt"))
	if err == nil {
		t.Fatal("interleaved recording accepted; concurrent writers went undetected")
	}
	for _, want := range []string{
		"BenchmarkCrossoverSerial/Gusset",
		"BenchmarkCrossoverParallel/RawCgo",
		"two benchmark",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
}

// A single arm can never trip the single-writer check, however its
// sub-benchmarks are ordered: the scaling and thread-pressure targets record one
// transport per file, and a false positive there would fail `make docs-check` on
// honest data.
func TestParseAcceptsSingleArmInAnyOrder(t *testing.T) {
	body := `BenchmarkThreadScaling/RawCgo/2048-18 	       3	 989000000 ns/op	     310 peakThreads
BenchmarkThreadScaling/RawCgo/32-18   	       3	  33000000 ns/op	      33 peakThreads
BenchmarkThreadScaling/RawCgo/2048-18 	       3	 952000000 ns/op	     309 peakThreads
BenchmarkThreadScaling/RawCgo/32-18   	       3	  34000000 ns/op	      33 peakThreads
`
	if _, err := Parse(writeTemp(t, body)); err != nil {
		t.Fatalf("single-arm recording rejected: %v", err)
	}
}

// The splice no structural check can see: one arm throughout, well-formed
// lines, correct field count — and a row whose numbers came from a different
// benchmark. Only the metric shape gives it away, because the serial arm never
// calls ReportMetric and so can never emit Δthreads.
//
// 38 of the 163 rows in the observed file were this exact shape.
func TestParseRejectsMetricShapeSplice(t *testing.T) {
	body := `BenchmarkCrossoverSerial/RawCgo/noop-18 	10000000	      16.22 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/RawCgo/noop-18 	10000000	      16.13 ns/op	       0 B/op	       0 allocs/op
BenchmarkCrossoverSerial/RawCgo/noop-18 	  250299	      4573 ns/op	       0 Δthreads	     165 B/op	       2 allocs/op
`
	mustReject(t, body, "Δthreads", "different benchmarks", "spliced")
}

// The other half of the same splice: `go test` had printed the name and not yet
// the numbers when the second process wrote a whole line of its own. The
// previous parser dropped this line silently, which is why a file full of them
// still produced a chart.
func TestParseRejectsLineCutMidWrite(t *testing.T) {
	body := `BenchmarkCrossoverSerial/RawCgo/noop-18         	goos: darwin
BenchmarkCrossoverSerial/RawCgo/noop-18 	10000000	      16.13 ns/op
`
	mustReject(t, body, "at least 4")
}

func TestParseRejectsTwoNamesOnOneLine(t *testing.T) {
	body := `BenchmarkCrossoverSerial/RawCgo/noop-18 	BenchmarkCrossoverParallel/Gusset/noop-18 	  261812	      4594 ns/op
`
	mustReject(t, body, "2 benchmark names on one line", "two processes")
}

func TestParseRejectsNonNumericIterationCount(t *testing.T) {
	body := `BenchmarkCrossoverSerial/RawCgo/noop-18 	notanumber	      16.13 ns/op	       0 B/op
`
	mustReject(t, body, "is not a number", "cut mid-write")
}

// An arm cut short partway through its repetitions, which is what an
// interrupted recording leaves behind. The survivors' median is quietly built
// on fewer samples than the arm it is compared against.
func TestParseRejectsUnevenArm(t *testing.T) {
	body := `BenchmarkCrossoverSerial/RawCgo/noop-18   	10000000	       118.0 ns/op
BenchmarkCrossoverSerial/RawCgo/1000it-18 	 1000000	      1180 ns/op
BenchmarkCrossoverSerial/RawCgo/noop-18   	10000000	       119.0 ns/op
`
	mustReject(t, body, "uneven", "cut short")
}

func TestParseRejectsEmptyFile(t *testing.T) {
	mustReject(t, "goos: darwin\nPASS\n", "no benchmark lines")
}

// RequireProvenance is the check the structural ones cannot replace: a single
// benchmark process running beside an unrelated build produces a perfectly
// consistent file in which every sample is uniformly wrong.
func TestRequireProvenance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		want   string
	}{
		{
			name:   "absent",
			header: "",
			want:   "no provenance header",
		},
		{
			name: "not exclusive",
			header: `# gusset-bench-cpu-idle-before: 80.1
# gusset-bench-cpu-idle-after: 79.4
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: no
`,
			want: "without exclusive use",
		},
		{
			name: "idle below the floor it claims to enforce",
			header: `# gusset-bench-cpu-idle-before: 80.1
# gusset-bench-cpu-idle-after: 0.9
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
`,
			want: "0.9% idle after the run",
		},
		{
			name: "no floor recorded",
			header: `# gusset-bench-cpu-idle-before: 80.1
# gusset-bench-cpu-idle-after: 79.4
# gusset-bench-exclusive: yes
`,
			want: "does not say what idle floor",
		},
		{
			name: "no idle reading",
			header: `# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
`,
			want: "no CPU idle reading",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := Parse(writeTemp(t, tc.header+cleanTransport))
			if err != nil {
				t.Fatalf("structural parse failed: %v", err)
			}
			err = f.RequireProvenance()
			if err == nil {
				t.Fatal("accepted a recording with no proof the machine was quiet")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error does not mention %q: %v", tc.want, err)
			}
		})
	}
}

func TestRequireProvenanceAcceptsACertifiedRecording(t *testing.T) {
	f, err := Parse(writeTemp(t, goodHeader+cleanTransport))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if err := f.RequireProvenance(); err != nil {
		t.Fatalf("certified recording rejected: %v", err)
	}
	if f.Env.Host != "testhost" {
		t.Errorf("host = %q, want testhost", f.Env.Host)
	}
	if f.Env.Raw["recorded"] != "2026-09-20T21:10:03Z" {
		t.Errorf("raw recorded = %q, want 2026-09-20T21:10:03Z", f.Env.Raw["recorded"])
	}
	if f.Env.IdleBefore != 80.1 || f.Env.IdleAfter != 79.4 {
		t.Errorf("idle = %v/%v, want 80.1/79.4", f.Env.IdleBefore, f.Env.IdleAfter)
	}
}

// benchstat reads these same files. A `key: value` line would be parsed as
// configuration and would split one measurement into separate columns, so the
// header has to be something benchstat ignores — which is why it is a comment.
// This pins the shape so nobody "tidies" it into a config line.
func TestProvenanceIsACommentBenchstatIgnores(t *testing.T) {
	for line := range strings.SplitSeq(strings.TrimSpace(goodHeader), "\n") {
		if !strings.HasPrefix(line, "#") {
			t.Errorf("provenance line is not a comment, benchstat will group by it: %q", line)
		}
	}
}

func TestArm(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"BenchmarkCrossoverSerial/Gusset/1000it-709ns", "BenchmarkCrossoverSerial/Gusset"},
		{"BenchmarkCrossoverParallel/RawCgo/noop", "BenchmarkCrossoverParallel/RawCgo"},
		{"BenchmarkThreadScaling/Gusset/512", "BenchmarkThreadScaling/Gusset"},
		{"BenchmarkThreadPressure/10000000it/Gusset", "BenchmarkThreadPressure/10000000it"},
		{"BenchmarkSomethingFlat", "BenchmarkSomethingFlat"},
	} {
		if got := Arm(tc.name); got != tc.want {
			t.Errorf("Arm(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// rowsOf repeats a benchmark line n times.
func rowsOf(name string, n int) string {
	return strings.Repeat("BenchmarkRecount/"+name+"\t1000\t100.0 ns/op\n", n)
}

// The recorder certifies `gusset-bench-count: 10`. A file whose sub-benchmarks
// each have 3 rows agrees with itself, so every structural check passes it, and
// only the comparison with the header shows it lost 7 of 10 rounds.
func TestRequireProvenanceComparesRowsToRecordedCount(t *testing.T) {
	header := strings.Replace(goodHeader, "count: 2", "count: 10", 1)
	short := header + rowsOf("a", 3) + rowsOf("b", 3)
	f, err := Parse(writeTemp(t, short))
	if err != nil {
		t.Fatalf("structural parse should accept an internally consistent file: %v", err)
	}
	err = f.RequireProvenance()
	if err == nil {
		t.Fatal("count 10 with 3 rows per sub-benchmark was accepted")
	}
	for _, want := range []string{"BenchmarkRecount/a", "3 row(s)", "gusset-bench-count 10"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}

	full := header + rowsOf("a", 10) + rowsOf("b", 10)
	f, err = Parse(writeTemp(t, full))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RequireProvenance(); err != nil {
		t.Fatalf("a file with exactly count rows per sub-benchmark was rejected: %v", err)
	}
}

// One arm missing a sub-benchmark in some rounds, and one missing it entirely
// while the others keep count, both have a name with the wrong row count.
func TestRequireProvenanceRejectsASubBenchmarkMissingFromARound(t *testing.T) {
	header := strings.Replace(goodHeader, "count: 2", "count: 4", 1)
	f, err := Parse(writeTemp(t, header+rowsOf("a", 4)+rowsOf("b", 3)))
	if err == nil {
		// Parse's arm check does not see this: each name is its own arm here.
		err = f.RequireProvenance()
	}
	if err == nil || !strings.Contains(err.Error(), "BenchmarkRecount/b") {
		t.Fatalf("a sub-benchmark with 3 of 4 rounds was accepted: %v", err)
	}
}

func TestIsolatedRepsAggregatesVaryingCalibratedThreadPressureNames(t *testing.T) {
	header := strings.Replace(goodHeader, "count: 2", "count: 6\n# gusset-bench-isolated-reps: yes", 1)
	rows := strings.Join([]string{
		"BenchmarkThreadPressure/10000000it-7105us/RawCgo/conc512-18\t5\t246000000 ns/op\t6.0 peakDthreads\t120.0 peakThreads",
		"BenchmarkThreadPressure/10000000it-7112us/RawCgo/conc512-18\t5\t247000000 ns/op\t7.0 peakDthreads\t123.0 peakThreads",
		"BenchmarkThreadPressure/10000000it-7105us/RawCgo/conc512-18\t5\t245000000 ns/op\t5.0 peakDthreads\t122.0 peakThreads",
		"BenchmarkThreadPressure/10000000it-7098us/RawCgo/conc512-18\t5\t248000000 ns/op\t8.0 peakDthreads\t125.0 peakThreads",
		"BenchmarkThreadPressure/10000000it-7110us/RawCgo/conc512-18\t5\t246500000 ns/op\t6.0 peakDthreads\t121.0 peakThreads",
		"BenchmarkThreadPressure/10000000it-7101us/RawCgo/conc512-18\t5\t247500000 ns/op\t6.0 peakDthreads\t124.0 peakThreads",
	}, "\n") + "\n"

	f, err := Parse(writeTemp(t, header+rows))
	if err != nil {
		t.Fatalf("isolated-reps ThreadPressure file failed Parse: %v", err)
	}
	if err := f.RequireProvenance(); err != nil {
		t.Fatalf("isolated-reps ThreadPressure file failed RequireProvenance: %v", err)
	}

	// Dropping one repetition must still fail RequireProvenance.
	shortRows := strings.Join(strings.Split(strings.TrimSpace(rows), "\n")[:5], "\n") + "\n"
	fShort, err := Parse(writeTemp(t, header+shortRows))
	if err != nil {
		t.Fatalf("short isolated-reps file failed Parse: %v", err)
	}
	if err := fShort.RequireProvenance(); err == nil || !strings.Contains(err.Error(), "5 row(s)") {
		t.Fatalf("short isolated-reps file was accepted or wrong error: %v", err)
	}
}

// Variant mode runs every sub-benchmark COUNT times in each variant, so the
// expected rows are COUNT times the number of variant header lines.
func TestRequireProvenanceCountsVariants(t *testing.T) {
	header := strings.Replace(goodHeader, "count: 2", "count: 3", 1) +
		"# gusset-bench-variant-head: abc1234, 0 tracked path(s) modified, /x\n" +
		"# gusset-bench-variant-fixed: def5678, 0 tracked path(s) modified, /y\n"
	ok, err := Parse(writeTemp(t, header+rowsOf("a", 6)))
	if err != nil {
		t.Fatal(err)
	}
	if err := ok.RequireProvenance(); err != nil {
		t.Fatalf("3 rounds x 2 variants = 6 rows was rejected: %v", err)
	}
	bad, err := Parse(writeTemp(t, header+rowsOf("a", 3)))
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.RequireProvenance(); err == nil {
		t.Fatal("3 rows with 2 variants was accepted")
	}
}

// A header with no count cannot be compared, which is not the same as a match.
func TestRequireProvenanceRefusesAMissingOrBadCount(t *testing.T) {
	for _, header := range []string{
		strings.Replace(goodHeader, "# gusset-bench-count: 2\n", "", 1),
		strings.Replace(goodHeader, "count: 2", "count: x", 1),
		strings.Replace(goodHeader, "count: 2", "count: 0", 1),
	} {
		f, err := Parse(writeTemp(t, header+cleanTransport))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.RequireProvenance(); err == nil || !strings.Contains(err.Error(), "gusset-bench-count") {
			t.Errorf("header %q: want a gusset-bench-count error, got %v", header, err)
		}
	}
}

// `for i := 2; i+1 < len(fields)` stopped before a dangling token, so a row
// whose last metric lost its unit parsed as if it were whole.
func TestParseRejectsAnOddTrailingToken(t *testing.T) {
	for _, line := range []string{
		"BenchmarkOdd-8\t1000\t100.0 ns/op\t0 B/op\t7",
		"BenchmarkOdd-8\t1000\t100.0 ns/op\t7",
		"BenchmarkOdd-8\t1000\t100.0 ns/op\t0 B/op\t0 allocs/op\tstray",
	} {
		_, err := parseRow(line, 1)
		if err == nil || !strings.Contains(err.Error(), "odd trailing token") {
			t.Errorf("%q: want an odd trailing token error, got %v", line, err)
		}
	}
	if _, err := parseRow("BenchmarkOdd-8\t1000\t100.0 ns/op\t0 B/op", 1); err != nil {
		t.Errorf("a whole row was rejected: %v", err)
	}
}

func TestRequireProvenancePerCellIsolation(t *testing.T) {
	header := goodHeader + "# gusset-bench-isolation: per-cell\n"
	body := `BenchmarkThreadScaling/RawCgoBounded/conc32-18 	       3	  15000000 ns/op	        32.00 concurrency	         2.000 peakDthreads	        10.00 peakRSSmib	        12.00 peakThreads	    480000 peakVSZmib
BenchmarkThreadScaling/RawCgoBounded/conc32-18 	       3	  15100000 ns/op	        32.00 concurrency	         2.000 peakDthreads	        10.10 peakRSSmib	        12.00 peakThreads	    480000 peakVSZmib
BenchmarkThreadScaling/RawCgoBounded/conc128-18	       3	  58000000 ns/op	       128.0 concurrency	         2.000 peakDthreads	        11.00 peakRSSmib	        12.00 peakThreads	    480100 peakVSZmib
BenchmarkThreadScaling/RawCgoBounded/conc128-18	       3	  58200000 ns/op	       128.0 concurrency	         2.000 peakDthreads	        11.20 peakRSSmib	        12.00 peakThreads	    480100 peakVSZmib
`
	f, err := Parse(writeTemp(t, header+body))
	if err != nil {
		t.Fatalf("valid per-cell recording rejected by Parse: %v", err)
	}
	if err := f.RequireProvenance(); err != nil {
		t.Fatalf("valid per-cell recording rejected by RequireProvenance: %v", err)
	}
	if f.Env.Isolation != "per-cell" {
		t.Errorf("Env.Isolation = %q, want %q", f.Env.Isolation, "per-cell")
	}

	for _, bad := range []string{"", "per-process", "shared"} {
		badHeader := goodHeader + "# gusset-bench-isolation: " + bad + "\n"
		f, err := Parse(writeTemp(t, badHeader+body))
		if err != nil {
			t.Fatalf("Parse failed unexpectedly for isolation=%q: %v", bad, err)
		}
		err = f.RequireProvenance()
		if err == nil || !strings.Contains(err.Error(), "gusset-bench-isolation") {
			t.Errorf("isolation=%q: want gusset-bench-isolation error, got %v", bad, err)
		}
	}
}

func TestPerCellRejectsMixedInterleavedArms(t *testing.T) {
	header := goodHeader + "# gusset-bench-isolation: per-cell\n"
	mixed := `BenchmarkThreadScaling/RawCgo/conc32-18        	       3	  15000000 ns/op	        26.00 peakThreads
BenchmarkThreadScaling/RawCgoBounded/conc32-18 	       3	  15100000 ns/op	        12.00 peakThreads
BenchmarkThreadScaling/RawCgo/conc32-18        	       3	  15200000 ns/op	        26.00 peakThreads
BenchmarkThreadScaling/RawCgoBounded/conc32-18 	       3	  15300000 ns/op	        12.00 peakThreads
`
	mustReject(t, header+mixed, "BenchmarkThreadScaling/RawCgo", "BenchmarkThreadScaling/RawCgoBounded", "two benchmark")
}
