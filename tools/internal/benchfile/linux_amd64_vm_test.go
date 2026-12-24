package benchfile_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// Active certified Linux x86-64 VM benchmark files. Historical pre-ring /
// hand-run snapshots live under bench/results/linux-amd64-vm/archive/ and are
// intentionally excluded from certified provenance claims.
var activeLinuxVmFiles = []string{
	"bench/results/linux-amd64-vm/completion-transport.txt",
	"bench/results/linux-amd64-vm/main-after.txt",
	"bench/results/linux-amd64-vm/main-before.txt",
	"bench/results/linux-amd64-vm/scaling-gusset-after.txt",
	"bench/results/linux-amd64-vm/scaling-gusset-before.txt",
	"bench/results/linux-amd64-vm/scaling-rawcgo.txt",
	"bench/results/linux-amd64-vm/seed-micro.txt",
	"bench/results/linux-amd64-vm/simd-native.txt",
	"bench/results/linux-amd64-vm/simd-ring-multiversion.txt",
	"bench/results/linux-amd64-vm/simd-sse2.txt",
	"bench/results/linux-amd64-vm/threads-gusset-after.txt",
	"bench/results/linux-amd64-vm/threads-rawcgo.txt",
	"bench/results/linux-amd64-vm/transport-after.txt",
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root with go.mod")
		}
		dir = parent
	}
}

func parseProvenanceHeadersOnly(content string) (*benchfile.File, error) {
	var headerLines []string
	count, variants := 0, 0
	for line := range strings.SplitSeq(content, "\n") {
		if strings.HasPrefix(line, "# gusset-bench") {
			headerLines = append(headerLines, line)
		}
		if v, ok := strings.CutPrefix(line, "# gusset-bench-count:"); ok {
			count, _ = strconv.Atoi(strings.TrimSpace(v))
		}
		if strings.HasPrefix(line, "# gusset-bench-variant-") {
			variants++
		}
	}
	cleanRows := strings.Repeat("BenchmarkDummy/Arm1/noop-4 1000 100 ns/op\n", max(count, 1)*max(variants, 1))
	full := strings.Join(headerLines, "\n") + "\n" + cleanRows
	tmp, err := os.CreateTemp("", "prov_test_*.txt")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(full); err != nil {
		tmp.Close()
		return nil, err
	}
	tmp.Close()
	return benchfile.Parse(tmp.Name())
}

// 1. Every active Linux VM dataset passes full Parse + RequireProvenance.
func TestActiveLinuxVmFilesPassFullParseAndProvenance(t *testing.T) {
	root := repoRoot(t)
	for _, rel := range activeLinuxVmFiles {
		t.Run(filepath.Base(rel), func(t *testing.T) {
			path := filepath.Join(root, rel)
			f, err := benchfile.Parse(path)
			if err != nil {
				t.Fatalf("Parse(%s) failed: %v", rel, err)
			}
			if err := f.RequireProvenance(); err != nil {
				t.Fatalf("RequireProvenance(%s) failed: %v", rel, err)
			}
			if f.Env == nil || !f.Env.Exclusive || f.Env.MinIdle <= 0 || f.Env.IdleBefore <= 0 || f.Env.IdleAfter <= 0 {
				t.Fatalf("invalid provenance metadata for %s: %+v", rel, f.Env)
			}
		})
	}
}

// 2. Certified Linux VM crossover dataset passes strict 10% calibration agreement.
func TestLinuxVmTransportPassesCalibrationAgreement(t *testing.T) {
	root := repoRoot(t)
	f, err := benchfile.Parse(filepath.Join(root, "bench/results/linux-amd64-vm/transport-after.txt"))
	if err != nil {
		t.Fatalf("Parse(transport-after.txt): %v", err)
	}
	if err := f.RequireProvenance(); err != nil {
		t.Fatalf("RequireProvenance(transport-after.txt): %v", err)
	}
	if err := benchfile.CheckCalibrationAgreement(f.ByName); err != nil {
		t.Fatalf("CheckCalibrationAgreement(transport-after.txt): %v", err)
	}
}

// 3. Linux VM ThreadPressure files have count >= 6 (fresh-process per sample).
func TestLinuxVmThreadPressureHasAtLeastSixSamples(t *testing.T) {
	root := repoRoot(t)
	for _, rel := range []string{
		"bench/results/linux-amd64-vm/threads-rawcgo.txt",
		"bench/results/linux-amd64-vm/threads-gusset-after.txt",
	} {
		f, err := benchfile.Parse(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("Parse(%s): %v", rel, err)
		}
		if err := f.RequireProvenance(); err != nil {
			t.Fatalf("RequireProvenance(%s): %v", rel, err)
		}
		for name, samples := range f.ByName {
			if len(samples) < 6 {
				t.Fatalf("%s (%s) has %d samples, want >= 6", rel, name, len(samples))
			}
		}
	}
}

// 4. Adversarial corruption of provenance headers is strictly caught across all active files.
func TestAdversarial_LinuxVmFilesRejectCorruptedProvenance(t *testing.T) {
	root := repoRoot(t)

	for _, rel := range activeLinuxVmFiles {
		t.Run(filepath.Base(rel), func(t *testing.T) {
			path := filepath.Join(root, rel)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", rel, err)
			}
			content := string(data)

			t.Run("missing_provenance", func(t *testing.T) {
				var strippedLines []string
				for line := range strings.SplitSeq(content, "\n") {
					if !strings.HasPrefix(line, "# gusset-bench") {
						strippedLines = append(strippedLines, line)
					}
				}
				f, err := parseProvenanceHeadersOnly(strings.Join(strippedLines, "\n"))
				if err != nil {
					t.Fatalf("Parse failed: %v", err)
				}
				if err := f.RequireProvenance(); err == nil || !strings.Contains(err.Error(), "no provenance header") {
					t.Fatalf("expected 'no provenance header' error, got %v", err)
				}
			})

			t.Run("corrupt_exclusive_no", func(t *testing.T) {
				corrupt := strings.Replace(content, "# gusset-bench-exclusive: yes", "# gusset-bench-exclusive: no", 1)
				f, err := parseProvenanceHeadersOnly(corrupt)
				if err != nil {
					t.Fatalf("Parse failed: %v", err)
				}
				if err := f.RequireProvenance(); err == nil || !strings.Contains(err.Error(), "without exclusive use") {
					t.Fatalf("expected 'without exclusive use' error, got %v", err)
				}
			})

			t.Run("corrupt_idle_below_floor", func(t *testing.T) {
				corrupt := content
				for line := range strings.SplitSeq(content, "\n") {
					if strings.HasPrefix(line, "# gusset-bench-cpu-idle-after:") {
						corrupt = strings.Replace(content, line, "# gusset-bench-cpu-idle-after: 5.0", 1)
						break
					}
				}
				f, err := parseProvenanceHeadersOnly(corrupt)
				if err != nil {
					t.Fatalf("Parse failed: %v", err)
				}
				if err := f.RequireProvenance(); err == nil {
					t.Fatalf("RequireProvenance should have rejected idle below floor in %s", rel)
				} else if !strings.Contains(err.Error(), "below the") {
					t.Fatalf("Expected 'below the' floor error, got %v", err)
				}
			})

			// Attack 4: Remove min-idle floor line
			t.Run("missing_min_idle_floor", func(t *testing.T) {
				var strippedLines []string
				for line := range strings.SplitSeq(content, "\n") {
					if !strings.HasPrefix(line, "# gusset-bench-min-idle:") {
						strippedLines = append(strippedLines, line)
					}
				}
				f, err := parseProvenanceHeadersOnly(strings.Join(strippedLines, "\n"))
				if err != nil {
					t.Fatalf("Parse failed: %v", err)
				}
				if err := f.RequireProvenance(); err == nil {
					t.Fatalf("RequireProvenance should have rejected missing min-idle floor in %s", rel)
				} else if !strings.Contains(err.Error(), "does not say what idle floor") {
					t.Fatalf("Expected 'does not say what idle floor' error, got %v", err)
				}
			})

			// Attack 5: Remove cpu-idle-before line
			t.Run("missing_cpu_idle_before", func(t *testing.T) {
				var strippedLines []string
				for line := range strings.SplitSeq(content, "\n") {
					if !strings.HasPrefix(line, "# gusset-bench-cpu-idle-before:") {
						strippedLines = append(strippedLines, line)
					}
				}
				f, err := parseProvenanceHeadersOnly(strings.Join(strippedLines, "\n"))
				if err != nil {
					t.Fatalf("Parse failed: %v", err)
				}
				if err := f.RequireProvenance(); err == nil {
					t.Fatalf("RequireProvenance should have rejected missing cpu-idle-before in %s", rel)
				} else if !strings.Contains(err.Error(), "no CPU idle reading") {
					t.Fatalf("Expected 'no CPU idle reading' error, got %v", err)
				}
			})

			// Attack 6: Corrupt cpu-idle-before with non-numeric value
			t.Run("corrupt_non_numeric_idle", func(t *testing.T) {
				for line := range strings.SplitSeq(content, "\n") {
					if strings.HasPrefix(line, "# gusset-bench-cpu-idle-before:") {
						corrupt := strings.Replace(content, line, "# gusset-bench-cpu-idle-before: notanumber", 1)
						f, err := parseProvenanceHeadersOnly(corrupt)
						if err != nil {
							t.Fatalf("Parse failed: %v", err)
						}
						if err := f.RequireProvenance(); err == nil {
							t.Fatalf("RequireProvenance should have rejected non-numeric idle in %s", rel)
						} else if !strings.Contains(err.Error(), "no CPU idle reading") {
							t.Fatalf("Expected 'no CPU idle reading' error, got %v", err)
						}
						break
					}
				}
			})
		})
	}
}
