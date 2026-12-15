package benchfile_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/tools/internal/benchfile"
)

// Certified Linux VM and multi-transport recordings produced by bench/record.sh.
var certifiedFiles = []string{
	"bench/results/linux-amd64-vm/main-before.txt",
	"bench/results/linux-amd64-vm/main-after.txt",
	"bench/results/linux-amd64-vm/scaling-rawcgo.txt",
	"bench/results/linux-amd64-vm/scaling-gusset-before.txt",
	"bench/results/linux-amd64-vm/scaling-gusset-after.txt",
	"bench/results/linux-amd64-vm/threads-rawcgo.txt",
	"bench/results/linux-amd64-vm/threads-gusset-before.txt",
	"bench/results/linux-amd64-vm/threads-gusset-after.txt",
	"bench/results/linux-amd64-vm/transport-after.txt",
	"bench/results/linux-amd64-vm/simd-ring-multiversion.txt",
}

// Historical hand-run VM files that must NOT carry synthetic provenance headers.
var uncertifiedHistoricalFiles = []string{
	"bench/results/linux-amd64-vm/inline-after.txt",
	"bench/results/linux-amd64-vm/inline-before-a4e8f0b.txt",
	"bench/results/linux-amd64-vm/ring-crossover-after.txt",
	"bench/results/linux-amd64-vm/ring-crossover-before-907ecb1.txt",
	"bench/results/linux-amd64-vm/ring-main-after.txt",
	"bench/results/linux-amd64-vm/ring-main-before-907ecb1.txt",
	"bench/results/linux-amd64-vm/seed-micro.txt",
	"bench/results/linux-amd64-vm/simd.txt",
	"bench/results/linux-amd64-vm/waitchan-after.txt",
	"bench/results/linux-amd64-vm/waitchan-before-2b3b32c.txt",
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

func TestCertifiedLinuxVMAndTransportFilesPassParseAndProvenance(t *testing.T) {
	root := repoRoot(t)
	all := append([]string{}, certifiedFiles...)
	transportGlobs, err := filepath.Glob(filepath.Join(root, "bench/results/transports/*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(transportGlobs) < 2 {
		t.Fatalf("expected committed multi-transport recordings in bench/results/transports/, found %d", len(transportGlobs))
	}
	for _, abs := range transportGlobs {
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, rel)
	}

	for _, rel := range all {
		t.Run(filepath.Base(rel), func(t *testing.T) {
			path := filepath.Join(root, rel)
			f, err := benchfile.Parse(path)
			if err != nil {
				t.Fatalf("Parse(%s) failed: %v", rel, err)
			}
			if err := f.RequireProvenance(); err != nil {
				t.Fatalf("RequireProvenance(%s) failed: %v", rel, err)
			}
			if !f.Env.Exclusive {
				t.Fatalf("expected exclusive: yes for %s", rel)
			}
			if f.Env.MinIdle < 60 {
				t.Fatalf("expected min-idle >= 60 for %s, got %v", rel, f.Env.MinIdle)
			}
		})
	}
}

func TestHistoricalUncertifiedVMFilesHaveNoSyntheticProvenance(t *testing.T) {
	root := repoRoot(t)
	for _, rel := range uncertifiedHistoricalFiles {
		t.Run(filepath.Base(rel), func(t *testing.T) {
			path := filepath.Join(root, rel)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", rel, err)
			}
			if strings.Contains(string(raw), "# gusset-bench") {
				t.Fatalf("%s retains a retroactive # gusset-bench header; historical hand-run files must not carry synthetic provenance", rel)
			}
		})
	}
}

func TestCertifiedFilesRejectCorruptedProvenance(t *testing.T) {
	root := repoRoot(t)
	sample := filepath.Join(root, "bench/results/linux-amd64-vm/simd-ring-multiversion.txt")
	raw, err := os.ReadFile(sample)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)

	cases := []struct {
		name    string
		mutate  func(string) string
		wantErr string
	}{
		{
			name: "missing_provenance",
			mutate: func(s string) string {
				var out []string
				for _, l := range strings.Split(s, "\n") {
					if !strings.HasPrefix(l, "# gusset-bench") {
						out = append(out, l)
					}
				}
				return strings.Join(out, "\n")
			},
			wantErr: "no provenance header",
		},
		{
			name: "exclusive_no",
			mutate: func(s string) string {
				return strings.Replace(s, "# gusset-bench-exclusive: yes", "# gusset-bench-exclusive: no", 1)
			},
			wantErr: "without exclusive use",
		},
		{
			name: "idle_below_floor",
			mutate: func(s string) string {
				var out []string
				for _, l := range strings.Split(s, "\n") {
					if strings.HasPrefix(l, "# gusset-bench-cpu-idle-after:") {
						out = append(out, "# gusset-bench-cpu-idle-after: 5.0")
					} else {
						out = append(out, l)
					}
				}
				return strings.Join(out, "\n")
			},
			wantErr: "below the",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "corrupt.txt")
			if err := os.WriteFile(tmp, []byte(tc.mutate(content)), 0o644); err != nil {
				t.Fatal(err)
			}
			f, err := benchfile.Parse(tmp)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			err = f.RequireProvenance()
			if err == nil {
				t.Fatalf("RequireProvenance accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
