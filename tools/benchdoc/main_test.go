package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// header is the per-section preamble benchstat prints above each unit's rows.
func header(unit string) string {
	return "                 │ bench/results/x.txt │\n" +
		"                 │       " + unit + "        │\n"
}

const meta = "goos: darwin\ngoarch: arm64\npkg: github.com/bharathvbcr/gusset/bench\ncpu: Apple M5 Pro\n"

func TestParseBenchstat(t *testing.T) {
	for _, tc := range []struct {
		name     string
		out      string
		wantRows []row
		wantMeta []string
		wantErr  string
	}{
		{
			name: "three sections merge into one row per benchmark",
			out: meta + header("sec/op") +
				"GussetCallNoop-18      12.98µ ± 3%\n" +
				"ChannelHop-18          16.56n ± 2%\n" +
				"geomean                3.848µ\n\n" +
				header("B/op") +
				"GussetCallNoop-18      161.0 ± 0%\n" +
				"ChannelHop-18          0.000 ± 0%\n" +
				"geomean                          ¹\n" +
				"¹ summaries must be >0 to compute geomean\n\n" +
				header("allocs/op") +
				"GussetCallNoop-18      3.000 ± 33%\n" +
				"ChannelHop-18          0.000 ±  0%\n",
			wantRows: []row{
				{name: "GussetCallNoop", secOp: "12.98µ ± 3%", bytesOp: "161.0 ± 0%", allocs: "3.000 ± 33%"},
				{name: "ChannelHop", secOp: "16.56n ± 2%", bytesOp: "0.000 ± 0%", allocs: "0.000 ± 0%"},
			},
			wantMeta: strings.Split(strings.TrimSpace(meta), "\n"),
		},
		{
			// The old prefix filter dropped this row entirely, contradicting the
			// promise that an unmapped benchmark shows up as an ugly row.
			name: "a benchmark outside the Gusset and Channel prefixes is kept",
			out: header("sec/op") +
				"GussetCallNoop-18      12.98µ ± 3%\n" +
				"RawCgoNoop-18          1.200µ ± 1%\n",
			wantRows: []row{
				{name: "GussetCallNoop", secOp: "12.98µ ± 3%"},
				{name: "RawCgoNoop", secOp: "1.200µ ± 1%"},
			},
		},
		{
			// LastIndex("-") alone truncated this to "GussetBuffer/size".
			name: "only a numeric -N suffix is stripped",
			out: header("sec/op") +
				"GussetBuffer/size-large-18    19.87µ ± 1%\n" +
				"GussetBuffer/size-small       1.000µ ± 1%\n" +
				"GussetCallNoop                12.98µ ± 3%\n",
			wantRows: []row{
				{name: "GussetBuffer/size-large", secOp: "19.87µ ± 1%"},
				{name: "GussetBuffer/size-small", secOp: "1.000µ ± 1%"},
				{name: "GussetCallNoop", secOp: "12.98µ ± 3%"},
			},
		},
		{
			// benchstat repeats the header lines for each package. Once the prefix
			// filter is gone they must not become rows named "pkg" or "cpu".
			name: "metadata repeated inside a section is metadata, not a row",
			out: header("sec/op") +
				"GussetCallNoop-18      12.98µ ± 3%\n" +
				"pkg: github.com/bharathvbcr/gusset/other\n" +
				"cpu: Apple M5 Pro\n" +
				"GussetOther-18         2.000µ ± 1%\n",
			wantRows: []row{
				{name: "GussetCallNoop", secOp: "12.98µ ± 3%"},
				{name: "GussetOther", secOp: "2.000µ ± 1%"},
			},
			wantMeta: []string{"pkg: github.com/bharathvbcr/gusset/other", "cpu: Apple M5 Pro"},
		},
		{
			// A custom metric's section used to inherit the previous unit, so its
			// values overwrote the allocs/op column.
			name: "a section for an unknown unit does not overwrite a known column",
			out: header("sec/op") +
				"GussetCallNoop-18      12.98µ ± 3%\n\n" +
				header("allocs/op") +
				"GussetCallNoop-18      3.000 ± 33%\n\n" +
				header("peak-threads") +
				"GussetCallNoop-18      9.000 ± 0%\n",
			wantRows: []row{
				{name: "GussetCallNoop", secOp: "12.98µ ± 3%", allocs: "3.000 ± 33%"},
			},
		},
		{
			name: "small-sample footnote markers are trimmed from the value",
			out: header("sec/op") +
				"GussetCallNoop-18      21.55µ ± ∞ ¹\n" +
				"¹ need >= 6 samples for confidence interval at level 0.95\n",
			wantRows: []row{{name: "GussetCallNoop", secOp: "21.55µ ± ∞"}},
		},
		{
			name: "a benchmark with no sec/op summary fails rather than rendering a blank cell",
			out: header("B/op") +
				"GussetCallNoop-18      161.0 ± 0%\n",
			wantErr: "no sec/op summary",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, gotMeta, err := parseBenchstat(tc.out)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q (rows %+v)", err, tc.wantErr, rows)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rows, tc.wantRows) {
				t.Errorf("rows:\n got  %+v\n want %+v", rows, tc.wantRows)
			}
			if !reflect.DeepEqual(gotMeta, tc.wantMeta) {
				t.Errorf("meta:\n got  %q\n want %q", gotMeta, tc.wantMeta)
			}
		})
	}
}

func TestResultsFile(t *testing.T) {
	dir := t.TempDir()
	touch := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	if _, err := resultsFile(dir, nil); err == nil || !strings.Contains(err.Error(), "make bench") {
		t.Errorf("empty dir: err = %v, want a pointer to `make bench`", err)
	}

	only := touch("darwin-arm64.txt")
	if got, err := resultsFile(dir, nil); err != nil || got != only {
		t.Errorf("one file: got %q, %v; want %q", got, err, only)
	}

	linux := touch("linux-amd64.txt")
	if _, err := resultsFile(dir, nil); err == nil || !strings.Contains(err.Error(), "benchdoc [-check] <results-file>") {
		t.Errorf("two files, none named: err = %v, want it to say how to name one", err)
	}

	// The case the old error message asked for and the tool had no way to take.
	if got, err := resultsFile(dir, []string{linux}); err != nil || got != linux {
		t.Errorf("explicit file among several: got %q, %v; want %q", got, err, linux)
	}

	if _, err := resultsFile(dir, []string{only, linux}); err == nil {
		t.Error("two explicit files accepted; the README can describe only one")
	}
	if _, err := resultsFile(dir, []string{filepath.Join(dir, "missing.txt")}); err == nil {
		t.Error("a results file that does not exist was accepted")
	}
}

func TestRealMainExitCodes(t *testing.T) {
	// Exit 0: -h / -help / --help.
	for _, flagName := range []string{"-h", "-help", "--help"} {
		var stdout, stderr bytes.Buffer
		if code := realMain([]string{flagName}, &stdout, &stderr); code != 0 {
			t.Errorf("%s: exit %d, want 0; stderr=%q", flagName, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "usage: benchdoc") {
			t.Errorf("%s: stdout missing usage: %q", flagName, stdout.String())
		}
	}

	// Exit 2: unknown flag and extra positional arguments.
	for _, args := range [][]string{
		{"-nope"},
		{"a.txt", "b.txt"},
		{"-check", "a.txt", "b.txt"},
	} {
		var stdout, stderr bytes.Buffer
		if code := realMain(args, &stdout, &stderr); code != 2 {
			t.Errorf("%v: exit %d, want 2; stderr=%q", args, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "usage: benchdoc") {
			t.Errorf("%v: stderr missing usage: %q", args, stderr.String())
		}
	}

	// Exit 1: operational error (missing file).
	t.Run("operational error", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		missing := filepath.Join(t.TempDir(), "missing.txt")
		if code := realMain([]string{missing}, &stdout, &stderr); code != 1 {
			t.Fatalf("missing file: exit %d, want 1; stderr=%q", code, stderr.String())
		}
	})

	// Exit 0 on clean -check, exit 3 on stale -check.
	t.Run("check clean and drift", func(t *testing.T) {
		work := t.TempDir()
		binDir := filepath.Join(work, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeBenchstat := filepath.Join(binDir, "benchstat")
		script := "#!/bin/sh\ncat <<'EOF'\n" + meta + header("sec/op") +
			"GussetCallNoop-18      12.98µ ± 3%\n" +
			header("B/op") +
			"GussetCallNoop-18      1.000 ± 0%\n" +
			header("allocs/op") +
			"GussetCallNoop-18      1.000 ± 0%\n" +
			"EOF\n"
		if err := os.WriteFile(fakeBenchstat, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		resPath := filepath.Join(work, "results.txt")
		resBody := `# gusset-bench: v1
# gusset-bench-recorded: 2026-10-10T17:10:17Z
# gusset-bench-host: test-host
# gusset-bench-uname: Linux 6.0 x86_64
# gusset-bench-package: .
# gusset-bench-arms: .
# gusset-bench-benchtime: 1s
# gusset-bench-count: 10
# gusset-bench-cpu: default
# gusset-bench-cpu-idle-before: 80.0
# gusset-bench-cpu-idle-after: 80.0
# gusset-bench-min-idle: 60
# gusset-bench-exclusive: yes
goos: darwin
goarch: arm64
pkg: github.com/bharathvbcr/gusset/bench
cpu: Apple M5 Pro
` + strings.Repeat("BenchmarkGussetCallNoop-18\t  1000\t      12980 ns/op\t       1 B/op\t       1 allocs/op\n", 10)
		if err := os.WriteFile(resPath, []byte(resBody), 0o644); err != nil {
			t.Fatal(err)
		}
		readme := "Header\n<!-- BENCHDOC:BEGIN -->\nstale\n<!-- BENCHDOC:END -->\nFooter\n"
		if err := os.WriteFile(filepath.Join(work, "README.md"), []byte(readme), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(work)

		// Stale README exits 3 under -check.
		var stdout, stderr bytes.Buffer
		if code := realMain([]string{"-check", resPath}, &stdout, &stderr); code != 3 {
			t.Fatalf("stale -check: exit %d, want 3; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "out of date") {
			t.Errorf("stale -check stderr missing message: %q", stderr.String())
		}

		// Regenerate exits 0, then clean -check exits 0.
		stdout.Reset()
		stderr.Reset()
		if code := realMain([]string{resPath}, &stdout, &stderr); code != 0 {
			t.Fatalf("regenerate: exit %d, want 0; stderr=%q", code, stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := realMain([]string{"-check", resPath}, &stdout, &stderr); code != 0 {
			t.Fatalf("clean -check: exit %d, want 0; stderr=%q", code, stderr.String())
		}
	})
}

func TestRunBenchstatEnforcesTimeout(t *testing.T) {
	binDir := t.TempDir()
	fakeBenchstat := filepath.Join(binDir, "benchstat")
	if err := os.WriteFile(fakeBenchstat, []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	prev := benchstatTimeout
	benchstatTimeout = 100 * time.Millisecond
	t.Cleanup(func() { benchstatTimeout = prev })

	start := time.Now()
	_, err := runBenchstat("unused.txt")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from runBenchstat, got nil")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("runBenchstat did not enforce benchstatTimeout (took %s)", elapsed)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want timeout error", err)
	}
}
