package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadBaselinesReturnsFalseWhenAbsent(t *testing.T) {
	b, ok := loadBaselinesFrom(t.TempDir())
	if ok || b != nil {
		t.Fatalf("loadBaselinesFrom(empty) = (%v, %v), want (nil, false)", b, ok)
	}
}

func writeProvenanceHeader(b *strings.Builder, arms string, count int) {
	b.WriteString("# gusset-bench: v1\n")
	b.WriteString("# gusset-bench-recorded: 2026-12-18T00:00:00Z\n")
	b.WriteString("# gusset-bench-host: test-host\n")
	b.WriteString("# gusset-bench-uname: Linux 6.0 x86_64\n")
	b.WriteString("# gusset-bench-package: bench/baselines .\n")
	b.WriteString("# gusset-bench-commit: 0123456789abcdef0123456789abcdef01234567\n")
	b.WriteString("# gusset-bench-arms: " + arms + "\n")
	b.WriteString("# gusset-bench-benchtime: 250ms\n")
	fmt.Fprintf(b, "# gusset-bench-count: %d\n", count)
	b.WriteString("# gusset-bench-cpu: default\n")
	b.WriteString("# gusset-bench-cpu-idle-before: 95.00\n")
	b.WriteString("# gusset-bench-cpu-idle-after: 96.00\n")
	b.WriteString("# gusset-bench-min-idle: 60\n")
	b.WriteString("# gusset-bench-exclusive: yes\n")
	b.WriteString("goos: linux\ngoarch: amd64\npkg: github.com/bharathvbcr/gusset/bench/baselines\n")
}

func TestBaselinesRenderAndChart(t *testing.T) {
	dir := t.TempDir()

	var tb strings.Builder
	writeProvenanceHeader(&tb, "BaselinesSerial BaselinesParallel", 2)
	for i, tr := range baselineTransports {
		baseNS := float64((i + 1) * 100)
		for rep := 0; rep < 2; rep++ {
			fmt.Fprintf(&tb, "BenchmarkBaselinesSerial/%s/noop-4\t1000\t%.1f ns/op\t0 B/op\t%d allocs/op\n", tr.key, baseNS, i)
		}
		for rep := 0; rep < 2; rep++ {
			fmt.Fprintf(&tb, "BenchmarkBaselinesSerial/%s/10000it-12us-4\t1000\t%.1f ns/op\t0 B/op\t%d allocs/op\n", tr.key, 12000+baseNS, i)
		}
	}
	for i, tr := range baselineTransports {
		baseNS := float64((i + 1) * 100)
		for rep := 0; rep < 2; rep++ {
			fmt.Fprintf(&tb, "BenchmarkBaselinesParallel/%s/noop-4\t1000\t%.1f ns/op\t0 Δthreads\t0 B/op\t%d allocs/op\n", tr.key, baseNS/2, i)
		}
		for rep := 0; rep < 2; rep++ {
			fmt.Fprintf(&tb, "BenchmarkBaselinesParallel/%s/10000it-12us-4\t1000\t%.1f ns/op\t0 Δthreads\t0 B/op\t%d allocs/op\n", tr.key, 3000+baseNS, i)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "transport-linux-amd64-go1.27.0-rust1.100.1.txt"), []byte(tb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	for i, tr := range baselineTransports {
		var th strings.Builder
		writeProvenanceHeader(&th, "BaselinesThreadPressure/"+tr.key, 1)
		fmt.Fprintf(&th, "BenchmarkBaselinesThreadPressure/%s/conc512-4\t3\t%d ns/op\t1 peakDthreads\t%.2f peakRSSmib\t%d peakThreads\t1024 B/op\t%d allocs/op\n",
			tr.key, 1500000000+i*10000000, 20.5+float64(i), 8+i*5, 1000+i*500)
		p := filepath.Join(dir, fmt.Sprintf("threads-%s-linux-amd64-go1.27.0-rust1.100.1.txt", tr.slug))
		if err := os.WriteFile(p, []byte(th.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	b, ok := loadBaselinesFrom(dir)
	if !ok || b == nil {
		t.Fatal("loadBaselinesFrom failed to load valid fixture")
	}

	md := renderBaselinesTables(b)
	for _, tr := range baselineTransports {
		if !strings.Contains(md, "| "+tr.label+" |") {
			t.Errorf("rendered markdown missing transport %q:\n%s", tr.label, md)
		}
	}
	if !strings.Contains(md, "4 goroutines") {
		t.Errorf("rendered markdown missing parallel goroutine label:\n%s", md)
	}

	svg := baselinesChart(b)
	if !strings.HasPrefix(svg, "<svg ") || !strings.HasSuffix(svg, "</svg>") {
		t.Fatalf("baselinesChart did not produce valid SVG wrapper")
	}
	for _, tr := range baselineTransports {
		if !strings.Contains(svg, tr.label) {
			t.Errorf("SVG legend missing transport %q", tr.label)
		}
	}
}
