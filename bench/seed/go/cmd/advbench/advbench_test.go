package main

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHDRHistogramAccuracyAndZeroAlloc(t *testing.T) {
	h := NewHDRHistogram()
	// Record 10,000 values from 1 us to 10,000 us (10 ms).
	for i := int64(1); i <= 10_000; i++ {
		h.Record(i * 1000)
	}
	s := h.Summary()
	if s.Count != 10_000 {
		t.Fatalf("Count = %d, want 10000", s.Count)
	}
	checkRel := func(name string, got, want int64) {
		t.Helper()
		rel := math.Abs(float64(got-want)) / float64(want)
		if rel > 0.005 {
			t.Errorf("%s = %d, want %d (rel err %.4f > 0.005)", name, got, want, rel)
		}
	}
	checkRel("p50", s.P50NS, 5_000_000)
	checkRel("p95", s.P95NS, 9_500_000)
	checkRel("p99", s.P99NS, 9_900_000)
	checkRel("p999", s.P999NS, 9_990_000)
	if s.MinNS != 1000 {
		t.Errorf("MinNS = %d, want 1000", s.MinNS)
	}
	if s.MaxNS != 10_000_000 {
		t.Errorf("MaxNS = %d, want 10000000", s.MaxNS)
	}

	// Verify Record allocates 0 times.
	allocs := testing.AllocsPerRun(100, func() {
		h.Record(123_456)
	})
	if allocs != 0 {
		t.Errorf("Record allocs = %.1f, want 0", allocs)
	}

	h.Reset()
	if h.Summary().Count != 0 {
		t.Fatalf("after Reset, Count = %d, want 0", h.Summary().Count)
	}
}

func TestSubcommandsSmoke(t *testing.T) {
	tmp := t.TempDir()

	verifyOutputs := func(t *testing.T, name, jsonlPath, benchPath string) {
		t.Helper()
		jf, err := os.Open(jsonlPath)
		if err != nil {
			t.Fatalf("%s: open jsonl: %v", name, err)
		}
		defer jf.Close()
		sc := bufio.NewScanner(jf)
		lines := 0
		for sc.Scan() {
			var obj map[string]any
			if err := json.Unmarshal(sc.Bytes(), &obj); err != nil {
				t.Fatalf("%s: invalid jsonl line %d: %v", name, lines+1, err)
			}
			lines++
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("%s: scan jsonl: %v", name, err)
		}
		if lines == 0 {
			t.Fatalf("%s: jsonl is empty", name)
		}

		raw, err := os.ReadFile(benchPath)
		if err != nil {
			t.Fatalf("%s: read benchstat: %v", name, err)
		}
		if !strings.Contains(string(raw), "BenchmarkAdv") {
			t.Fatalf("%s: benchstat output missing BenchmarkAdv row:\n%s", name, string(raw))
		}
	}

	t.Run("storm-gusset", func(t *testing.T) {
		jl := filepath.Join(tmp, "storm.jsonl")
		bs := filepath.Join(tmp, "storm.txt")
		if err := runStorm([]string{
			"--transport=gusset", "--rate=100", "--duration=400ms",
			"--deadline=20ms", "--slow-rate=0.2", "--slow-ms=80",
			"--pool-size=4", "--jsonl=" + jl, "--benchstat=" + bs,
		}); err != nil {
			t.Fatalf("runStorm: %v", err)
		}
		verifyOutputs(t, "storm", jl, bs)
	})

	t.Run("stream-all-modes", func(t *testing.T) {
		for _, tr := range []string{"gusset-waitbuffer", "gusset-wait", "rawcgo"} {
			jl := filepath.Join(tmp, "stream-"+tr+".jsonl")
			bs := filepath.Join(tmp, "stream-"+tr+".txt")
			if err := runStream([]string{
				"--transport=" + tr, "--mode=both",
				"--size=131072", "--chunk-size=32768", "--iters=2",
				"--pool-size=4", "--jsonl=" + jl, "--benchstat=" + bs,
			}); err != nil {
				t.Fatalf("runStream(%s): %v", tr, err)
			}
			verifyOutputs(t, "stream-"+tr, jl, bs)
		}
	})

	t.Run("panic-gusset-and-rawcgo", func(t *testing.T) {
		for _, tr := range []string{"gusset", "rawcgo"} {
			jl := filepath.Join(tmp, "panic-"+tr+".jsonl")
			bs := filepath.Join(tmp, "panic-"+tr+".txt")
			if err := runPanic([]string{
				"--transport=" + tr, "--panic-rate=0.2", "--ops=20",
				"--pool-size=2", "--jsonl=" + jl, "--benchstat=" + bs,
			}); err != nil {
				t.Fatalf("runPanic(%s): %v", tr, err)
			}
			verifyOutputs(t, "panic-"+tr, jl, bs)
		}
	})

	t.Run("gc-gusset", func(t *testing.T) {
		jl := filepath.Join(tmp, "gc.jsonl")
		bs := filepath.Join(tmp, "gc.txt")
		if err := runGC([]string{
			"--transport=gusset", "--duration=300ms", "--workers=4",
			"--alloc-kb=32", "--work-iters=1000", "--pool-size=4",
			"--jsonl=" + jl, "--benchstat=" + bs,
		}); err != nil {
			t.Fatalf("runGC: %v", err)
		}
		verifyOutputs(t, "gc", jl, bs)
	})

	t.Run("soak-short", func(t *testing.T) {
		jl := filepath.Join(tmp, "soak.jsonl")
		bs := filepath.Join(tmp, "soak.txt")
		if err := runSoak([]string{
			"--duration=600ms", "--interval=200ms", "--workers=4", "--pool-size=2",
			"--jsonl=" + jl, "--benchstat=" + bs,
		}); err != nil {
			t.Fatalf("runSoak: %v", err)
		}
		verifyOutputs(t, "soak", jl, bs)
	})
}
