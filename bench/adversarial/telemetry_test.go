package adversarial_test

import (
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// latencySummary holds standard-library-computed latency percentiles in nanoseconds.
type latencySummary struct {
	p50  float64
	p95  float64
	p99  float64
	p999 float64
}

// computePercentiles sorts a copy of samples (in nanoseconds) and returns
// p50, p95, p99, and p99.9 using nearest-rank indexing.
func computePercentiles(samples []int64) latencySummary {
	if len(samples) == 0 {
		return latencySummary{}
	}
	sorted := make([]int64, len(samples))
	copy(sorted, samples)
	slices.Sort(sorted)
	return latencySummary{
		p50:  float64(percentileAt(sorted, 0.50)),
		p95:  float64(percentileAt(sorted, 0.95)),
		p99:  float64(percentileAt(sorted, 0.99)),
		p999: float64(percentileAt(sorted, 0.999)),
	}
}

// percentileAt returns the nearest-rank element for p in (0, 1] from a non-empty sorted slice.
func percentileAt(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// reportLatencyPercentiles publishes p50-ns, p95-ns, p99-ns, and p99.9-ns via b.ReportMetric.
func reportLatencyPercentiles(b *testing.B, samples []int64) {
	b.Helper()
	s := computePercentiles(samples)
	b.ReportMetric(s.p50, "p50-ns")
	b.ReportMetric(s.p95, "p95-ns")
	b.ReportMetric(s.p99, "p99-ns")
	b.ReportMetric(s.p999, "p99.9-ns")
}

// poolSize returns GOMAXPROCS clamped to [1, gusset.MaxPoolSize].
func poolSize() int {
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		n = 1
	}
	if n > gusset.MaxPoolSize {
		n = gusset.MaxPoolSize
	}
	return n
}

// spinPayload builds a diagnostic mode 11 payload for the given iteration count.
func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

// sampleThreads polls gusset.Threads() until stop is closed, updating peak.
func sampleThreads(stop <-chan struct{}, peak *atomic.Int64) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if n := gusset.Threads(); n > peak.Load() {
				peak.Store(n)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return &wg
}

// readRSSKiB returns the current process resident set size in KiB, or -1 if unavailable.
// Uses /proc/self/statm on Linux and ps(1) on Darwin.
func readRSSKiB() int64 {
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
		if err != nil {
			return -1
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return -1
		}
		return v
	}
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return -1
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return -1
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return -1
	}
	return pages * int64(os.Getpagesize()) / 1024
}

// sampleRSS polls readRSSKiB until stop is closed, recording the peak RSS in KiB.
func sampleRSS(stop <-chan struct{}, peakKiB *atomic.Int64) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if rss := readRSSKiB(); rss > peakKiB.Load() {
				peakKiB.Store(rss)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return &wg
}

func TestComputePercentiles(t *testing.T) {
	samples := make([]int64, 1000)
	for i := range samples {
		// Unsorted reverse order to ensure sorting is performed on a copy.
		samples[i] = int64(1000 - i)
	}
	got := computePercentiles(samples)
	if got.p50 != 500 {
		t.Errorf("p50 = %v, want 500", got.p50)
	}
	if got.p95 != 950 {
		t.Errorf("p95 = %v, want 950", got.p95)
	}
	if got.p99 != 990 {
		t.Errorf("p99 = %v, want 990", got.p99)
	}
	if got.p999 != 999 {
		t.Errorf("p99.9 = %v, want 999", got.p999)
	}
	// Verify caller slice was not mutated.
	if samples[0] != 1000 || samples[999] != 1 {
		t.Errorf("input slice was mutated: first=%d last=%d", samples[0], samples[999])
	}
}

func TestReadRSSKiB(t *testing.T) {
	rss := readRSSKiB()
	if rss <= 0 {
		t.Fatalf("readRSSKiB() = %d, want > 0", rss)
	}
}
