package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
)

const reportSchemaVersion = 1

// Report is the top-level JSON document written by `tools/loadgen run`.
type Report struct {
	SchemaVersion int              `json:"schema_version"`
	Provenance    Provenance       `json:"provenance"`
	Config        RunConfig        `json:"config"`
	Summary       Summary          `json:"summary"`
	Samples       []IntervalSample `json:"samples"`
}

// Provenance records host and build metadata matching bench/record.sh rigor so
// noisy-host runs can be distinguished from real regressions.
type Provenance struct {
	TimestampUTC     string  `json:"timestamp_utc"`
	GoVersion        string  `json:"go_version"`
	GOOS             string  `json:"goos"`
	GOARCH           string  `json:"goarch"`
	NumCPU           int     `json:"num_cpu"`
	GOMAXPROCS       int     `json:"gomaxprocs"`
	Hostname         string  `json:"hostname"`
	GitCommit        string  `json:"git_commit"`
	CPUIdleBeforePct float64 `json:"cpu_idle_before_pct"`
	CPUIdleAfterPct  float64 `json:"cpu_idle_after_pct"`
	CPUIdleMeasured  bool    `json:"cpu_idle_measured"`
}

// RunConfig records the exact CLI configuration and seed for reproducibility.
type RunConfig struct {
	Scenario      string  `json:"scenario"`
	Mode          string  `json:"mode"`
	Schedule      string  `json:"schedule"`
	RateRPS       float64 `json:"rate_rps"`
	BurstSize     int     `json:"burst_size"`
	Duration      string  `json:"duration"`
	Interval      string  `json:"interval"`
	PoolSize      int     `json:"pool_size"`
	Concurrency   int     `json:"concurrency"`
	MaxInflight   int     `json:"max_inflight"`
	Seed          uint64  `json:"seed"`
	SpinIters     uint32  `json:"spin_iters,omitempty"`
	MaxPayloadMiB int     `json:"max_payload_mib,omitempty"`
	MemBudgetMiB  int     `json:"mem_budget_mib,omitempty"`
}

// LatencySummary summarizes a fixed-memory histogram in nanoseconds.
type LatencySummary struct {
	Count uint64  `json:"count"`
	Min   int64   `json:"min"`
	Mean  float64 `json:"mean"`
	P50   int64   `json:"p50"`
	P95   int64   `json:"p95"`
	P99   int64   `json:"p99"`
	P999  int64   `json:"p999"`
	Max   int64   `json:"max"`
}

// RustStatsSample mirrors gusset.AllocStats.
type RustStatsSample struct {
	LiveBytes  uint64 `json:"live_bytes"`
	PeakBytes  uint64 `json:"peak_bytes"`
	AllocCount uint64 `json:"alloc_count"`
}

// GoMemSample captures Go runtime memory and GC pause statistics.
type GoMemSample struct {
	HeapAllocBytes       uint64 `json:"heap_alloc_bytes"`
	HeapInuseBytes       uint64 `json:"heap_inuse_bytes"`
	SysBytes             uint64 `json:"sys_bytes"`
	NumGC                uint32 `json:"num_gc"`
	GCPauseTotalNS       uint64 `json:"gc_pause_total_ns"`
	GCPauseIntervalMaxNS uint64 `json:"gc_pause_interval_max_ns"`
}

// IntervalSample is one periodic telemetry bucket.
type IntervalSample struct {
	ElapsedSec       float64         `json:"elapsed_sec"`
	TimestampUTC     string          `json:"timestamp_utc"`
	Requests         uint64          `json:"requests"`
	Succeeded        uint64          `json:"succeeded"`
	Errors           uint64          `json:"errors"`
	Canceled         uint64          `json:"canceled"`
	DeadlineExceeded uint64          `json:"deadline_exceeded"`
	Panics           uint64          `json:"panics"`
	Poisoned         uint64          `json:"poisoned"`
	Recoveries       uint64          `json:"recoveries"`
	Dropped          uint64          `json:"dropped"`
	ThroughputRPS    float64         `json:"throughput_rps"`
	BytesTransferred int64           `json:"bytes_transferred"`
	Inflight         int64           `json:"inflight"`
	Threads          int64           `json:"threads"`
	Goroutines       int             `json:"goroutines"`
	LatencyNS        LatencySummary  `json:"latency_ns"`
	RustStats        RustStatsSample `json:"rust_stats"`
	GoMem            GoMemSample     `json:"go_mem"`
	RSSBytes         uint64          `json:"rss_bytes"`
	OpenFDs          int             `json:"open_fds"`
}

// Summary aggregates the entire run for fast comparison and regression gating.
type Summary struct {
	ElapsedSec          float64        `json:"elapsed_sec"`
	TotalRequests       uint64         `json:"total_requests"`
	Succeeded           uint64         `json:"succeeded"`
	Errors              uint64         `json:"errors"`
	Canceled            uint64         `json:"canceled"`
	DeadlineExceeded    uint64         `json:"deadline_exceeded"`
	Panics              uint64         `json:"panics"`
	Poisoned            uint64         `json:"poisoned"`
	Recoveries          uint64         `json:"recoveries"`
	Dropped             uint64         `json:"dropped"`
	ThroughputRPS       float64        `json:"throughput_rps"`
	BytesTransferred    int64          `json:"bytes_transferred"`
	LatencyNS           LatencySummary `json:"latency_ns"`
	PeakThreads         int64          `json:"peak_threads"`
	PeakInflight        int64          `json:"peak_inflight"`
	PeakRSSBytes        uint64         `json:"peak_rss_bytes"`
	RSSSlopeBytesPerMin float64        `json:"rss_slope_bytes_per_min"`
	FDStart             int            `json:"fd_start"`
	FDEnd               int            `json:"fd_end"`
	FDDelta             int            `json:"fd_delta"`
	MaxFD               int            `json:"max_fd"`
	RustLiveBytesEnd    uint64         `json:"rust_live_bytes_end"`
	RustPeakBytes       uint64         `json:"rust_peak_bytes"`
	RingStalls          int            `json:"ring_stalls"`
}

// Telemetry collects interval and cumulative metrics with fixed memory.
type Telemetry struct {
	mu           sync.Mutex
	intervalHist *Histogram
	totalHist    *Histogram

	intReqs      uint64
	intOK        uint64
	intErr       uint64
	intCancel    uint64
	intDeadline  uint64
	intPanic     uint64
	intPoisoned  uint64
	intRecovered uint64
	intDropped   uint64
	intBytes     int64

	totReqs      uint64
	totOK        uint64
	totErr       uint64
	totCancel    uint64
	totDeadline  uint64
	totPanic     uint64
	totPoisoned  uint64
	totRecovered uint64
	totDropped   uint64
	totBytes     int64

	startTime   time.Time
	lastSample  time.Time
	lastNumGC   uint32
	peakThreads int64
	peakRSS     uint64
	fdStart     int
	maxFD       int
	ringStalls  int
	samples     []IntervalSample
}

// NewTelemetry initializes a new Telemetry collector.
func NewTelemetry() *Telemetry {
	now := time.Now()
	fdStart := readOpenFDs()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return &Telemetry{
		intervalHist: NewHistogram(),
		totalHist:    NewHistogram(),
		startTime:    now,
		lastSample:   now,
		lastNumGC:    ms.NumGC,
		fdStart:      fdStart,
		maxFD:        fdStart,
	}
}

// RecordOutcome records one completed request into the interval and total histograms.
func (t *Telemetry) RecordOutcome(out RequestOutcome) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.intervalHist.Record(out.LatencyNS)
	t.totalHist.Record(out.LatencyNS)
	t.intReqs++
	t.totReqs++
	if out.Succeeded {
		t.intOK++
		t.totOK++
	}
	if out.UnexpectedError {
		t.intErr++
		t.totErr++
	}
	if out.Canceled {
		t.intCancel++
		t.totCancel++
	}
	if out.DeadlineExceeded {
		t.intDeadline++
		t.totDeadline++
	}
	if out.Panic {
		t.intPanic++
		t.totPanic++
	}
	if out.Poisoned {
		t.intPoisoned++
		t.totPoisoned++
	}
	if out.Recovered {
		t.intRecovered++
		t.totRecovered++
	}
	t.intBytes += out.BytesTransferred
	t.totBytes += out.BytesTransferred
}

// RecordDrop records an arrival shed because max-inflight was saturated.
func (t *Telemetry) RecordDrop() {
	t.mu.Lock()
	t.intDropped++
	t.totDropped++
	t.mu.Unlock()
}

// Sample captures one periodic telemetry record and resets the interval counters.
func (t *Telemetry) Sample(inflight int64) IntervalSample {
	now := time.Now()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	rustSt := gusset.Stats()
	threads := gusset.Threads()
	rss := readRSSBytes()
	fds := readOpenFDs()

	t.mu.Lock()
	defer t.mu.Unlock()

	dt := now.Sub(t.lastSample).Seconds()
	if dt <= 0 {
		dt = 1e-6
	}
	t.lastSample = now

	var intervalMaxPause uint64
	if ms.NumGC > t.lastNumGC {
		delta := min(ms.NumGC-t.lastNumGC, 256)
		for i := range delta {
			idx := (ms.NumGC - 1 - i) % 256
			if ms.PauseNs[idx] > intervalMaxPause {
				intervalMaxPause = ms.PauseNs[idx]
			}
		}
	}
	t.lastNumGC = ms.NumGC

	if threads > t.peakThreads {
		t.peakThreads = threads
	}
	if rss > t.peakRSS {
		t.peakRSS = rss
	}
	if fds > t.maxFD {
		t.maxFD = fds
	}
	if inflight > 0 && t.intReqs == 0 && dt >= 0.5 {
		t.ringStalls++
	}

	s := IntervalSample{
		ElapsedSec:       math.Round(now.Sub(t.startTime).Seconds()*1000) / 1000,
		TimestampUTC:     now.UTC().Format(time.RFC3339Nano),
		Requests:         t.intReqs,
		Succeeded:        t.intOK,
		Errors:           t.intErr,
		Canceled:         t.intCancel,
		DeadlineExceeded: t.intDeadline,
		Panics:           t.intPanic,
		Poisoned:         t.intPoisoned,
		Recoveries:       t.intRecovered,
		Dropped:          t.intDropped,
		ThroughputRPS:    math.Round((float64(t.intReqs)/dt)*100) / 100,
		BytesTransferred: t.intBytes,
		Inflight:         inflight,
		Threads:          threads,
		Goroutines:       runtime.NumGoroutine(),
		LatencyNS:        t.intervalHist.Snapshot(),
		RustStats: RustStatsSample{
			LiveBytes:  rustSt.LiveBytes,
			PeakBytes:  rustSt.PeakBytes,
			AllocCount: rustSt.AllocCount,
		},
		GoMem: GoMemSample{
			HeapAllocBytes:       ms.HeapAlloc,
			HeapInuseBytes:       ms.HeapInuse,
			SysBytes:             ms.Sys,
			NumGC:                ms.NumGC,
			GCPauseTotalNS:       ms.PauseTotalNs,
			GCPauseIntervalMaxNS: intervalMaxPause,
		},
		RSSBytes: rss,
		OpenFDs:  fds,
	}

	t.intervalHist.Reset()
	t.intReqs = 0
	t.intOK = 0
	t.intErr = 0
	t.intCancel = 0
	t.intDeadline = 0
	t.intPanic = 0
	t.intPoisoned = 0
	t.intRecovered = 0
	t.intDropped = 0
	t.intBytes = 0

	t.samples = append(t.samples, s)
	return s
}

// Finalize constructs the run Summary and returns all recorded IntervalSamples.
func (t *Telemetry) Finalize(peakInflight int64) (Summary, []IntervalSample) {
	t.mu.Lock()
	defer t.mu.Unlock()

	elapsed := time.Since(t.startTime).Seconds()
	if elapsed <= 0 {
		elapsed = 1e-6
	}
	rustSt := gusset.Stats()
	fdEnd := readOpenFDs()
	if fdEnd > t.maxFD {
		t.maxFD = fdEnd
	}
	rssNow := readRSSBytes()
	if rssNow > t.peakRSS {
		t.peakRSS = rssNow
	}
	threadsNow := gusset.Threads()
	if threadsNow > t.peakThreads {
		t.peakThreads = threadsNow
	}

	samplesCopy := make([]IntervalSample, len(t.samples))
	copy(samplesCopy, t.samples)

	fdDelta := 0
	if t.fdStart >= 0 && fdEnd >= 0 {
		fdDelta = fdEnd - t.fdStart
	}

	sum := Summary{
		ElapsedSec:          math.Round(elapsed*1000) / 1000,
		TotalRequests:       t.totReqs,
		Succeeded:           t.totOK,
		Errors:              t.totErr,
		Canceled:            t.totCancel,
		DeadlineExceeded:    t.totDeadline,
		Panics:              t.totPanic,
		Poisoned:            t.totPoisoned,
		Recoveries:          t.totRecovered,
		Dropped:             t.totDropped,
		ThroughputRPS:       math.Round((float64(t.totReqs)/elapsed)*100) / 100,
		BytesTransferred:    t.totBytes,
		LatencyNS:           t.totalHist.Snapshot(),
		PeakThreads:         t.peakThreads,
		PeakInflight:        peakInflight,
		PeakRSSBytes:        t.peakRSS,
		RSSSlopeBytesPerMin: computeRSSSlopeBytesPerMin(samplesCopy),
		FDStart:             t.fdStart,
		FDEnd:               fdEnd,
		FDDelta:             fdDelta,
		MaxFD:               t.maxFD,
		RustLiveBytesEnd:    rustSt.LiveBytes,
		RustPeakBytes:       rustSt.PeakBytes,
		RingStalls:          t.ringStalls,
	}
	return sum, samplesCopy
}

// computeRSSSlopeBytesPerMin fits an ordinary least-squares line to
// (elapsed_sec, rss_bytes) across samples and returns the slope in bytes/min.
// When at least 3 samples exist, the first sample is skipped so initial pool
// startup does not masquerade as steady-state memory drift.
func computeRSSSlopeBytesPerMin(samples []IntervalSample) float64 {
	if len(samples) < 2 {
		return 0
	}
	s := samples
	if len(s) >= 3 {
		s = s[1:]
	}
	var sumX, sumY, sumXX, sumXY float64
	n := float64(len(s))
	for _, sample := range s {
		x := sample.ElapsedSec
		y := float64(sample.RSSBytes)
		sumX += x
		sumY += y
		sumXX += x * x
		sumXY += x * y
	}
	denom := n*sumXX - sumX*sumX
	if denom <= 0 {
		return 0
	}
	slopePerSec := (n*sumXY - sumX*sumY) / denom
	return math.Round(slopePerSec*60*100) / 100
}

// CollectProvenanceBefore captures host provenance and pre-run CPU idle %.
func CollectProvenanceBefore() Provenance {
	host, _ := os.Hostname()
	idle, ok := sampleCPUIdle(250 * time.Millisecond)
	return Provenance{
		TimestampUTC:     time.Now().UTC().Format(time.RFC3339),
		GoVersion:        runtime.Version(),
		GOOS:             runtime.GOOS,
		GOARCH:           runtime.GOARCH,
		NumCPU:           runtime.NumCPU(),
		GOMAXPROCS:       runtime.GOMAXPROCS(0),
		Hostname:         host,
		GitCommit:        readGitCommit(),
		CPUIdleBeforePct: math.Round(idle*100) / 100,
		CPUIdleMeasured:  ok,
	}
}

// CompleteProvenanceAfter samples post-run CPU idle % and updates p.
func CompleteProvenanceAfter(p *Provenance) {
	idle, ok := sampleCPUIdle(250 * time.Millisecond)
	if ok {
		p.CPUIdleAfterPct = math.Round(idle*100) / 100
	} else {
		p.CPUIdleMeasured = false
	}
}

// hostToolTimeout bounds each helper command. On a loaded host top can take a
// minute, and a missing reading is reported as unmeasured.
const hostToolTimeout = 10 * time.Second

func hostTool(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), hostToolTimeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

func readGitCommit() string {
	out, err := hostTool("git", "rev-parse", "--short=12", "HEAD")
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// sampleCPUIdle measures host CPU idle percentage over window.
// Returns (0, false) if it cannot be measured reliably.
func sampleCPUIdle(window time.Duration) (float64, bool) {
	if runtime.GOOS == "linux" {
		idle1, total1, ok := readProcStatCPU()
		if !ok {
			return 0, false
		}
		time.Sleep(window)
		idle2, total2, ok := readProcStatCPU()
		if !ok || total2 <= total1 {
			return 0, false
		}
		return 100.0 * float64(idle2-idle1) / float64(total2-total1), true
	}
	if runtime.GOOS == "darwin" {
		out, err := hostTool("top", "-l", "2", "-n", "0", "-s", "1")
		if err != nil {
			return 0, false
		}
		v, err := parseTopIdle(bytes.NewReader(out))
		if err != nil {
			reportReadError("top", err)
			return 0, false
		}
		return v, true
	}
	return 0, false
}

// parseTopIdle returns the idle percentage of the last "CPU usage:" line. top's
// first sample covers the time since boot, so a scan that stops early is an
// error and not that sample.
func parseTopIdle(r io.Reader) (float64, error) {
	var lastIdle string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "CPU usage:") {
			fields := strings.Fields(line)
			for i, f := range fields {
				if f == "idle" && i > 0 {
					lastIdle = strings.TrimSuffix(fields[i-1], "%")
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	if lastIdle == "" {
		return 0, errors.New("no idle figure in a CPU usage line")
	}
	return strconv.ParseFloat(lastIdle, 64)
}

func readProcStatCPU() (idle, total uint64, ok bool) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	idle, total, err = parseProcStatCPU(f)
	if err != nil {
		reportReadError("/proc/stat", err)
		return 0, 0, false
	}
	return idle, total, true
}

// parseProcStatCPU returns the idle and total jiffies of the aggregate cpu line.
func parseProcStatCPU(r io.Reader) (idle, total uint64, err error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "cpu ") {
			fields := strings.Fields(line)
			if len(fields) < 5 {
				return 0, 0, fmt.Errorf("short cpu line %q", line)
			}
			for i := 1; i < len(fields); i++ {
				v, err := strconv.ParseUint(fields[i], 10, 64)
				if err != nil {
					return 0, 0, err
				}
				total += v
				if i == 4 { // idle jiffies
					idle = v
				}
			}
			return idle, total, nil
		}
	}
	if err := sc.Err(); err != nil {
		return 0, 0, err
	}
	return 0, 0, errors.New("no cpu line")
}

// reportedReads holds the sources reportReadError has already named.
var reportedReads sync.Map

// reportReadError names a host reading that failed on stderr, once per source:
// the report only shows it as unmeasured, or as the peak-RSS fallback.
func reportReadError(source string, err error) {
	if _, seen := reportedReads.LoadOrStore(source, true); !seen {
		fmt.Fprintf(os.Stderr, "loadgen: reading %s: %v\n", source, err)
	}
}

// readRSSBytes returns current resident set size in bytes (live VmRSS on Linux,
// RUSAGE_SELF Maxrss fallback on other Unix platforms).
func readRSSBytes() uint64 {
	if runtime.GOOS == "linux" {
		if v, ok := readLinuxVmRSS(); ok {
			return v
		}
	}
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil && ru.Maxrss > 0 {
		if runtime.GOOS == "darwin" {
			return uint64(ru.Maxrss)
		}
		return uint64(ru.Maxrss) * 1024
	}
	return 0
}

func readLinuxVmRSS() (uint64, bool) {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0, false
	}
	defer f.Close()
	rss, err := parseVmRSS(f)
	if err != nil {
		reportReadError("/proc/self/status", err)
		return 0, false
	}
	return rss, true
}

// parseVmRSS returns the VmRSS line of a /proc/<pid>/status file in bytes.
func parseVmRSS(r io.Reader) (uint64, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				return 0, fmt.Errorf("short VmRSS line %q", line)
			}
			kb, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return kb * 1024, nil
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("no VmRSS line")
}

// readOpenFDs counts open file descriptors for the current process, or -1 if
// unavailable.
func readOpenFDs() int {
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		entries, err := os.ReadDir(dir)
		if err == nil {
			return len(entries)
		}
	}
	return -1
}
