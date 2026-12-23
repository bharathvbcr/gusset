// Command soak runs a sustained mixed-workload stress test against Gusset,
// sampling RSS, open file descriptors, Rust allocator live bytes, ring stall
// progress, and rolling p99 latency. It exits non-zero if any drift threshold
// is breached.
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset"
)

type config struct {
	Duration              time.Duration
	Interval              time.Duration
	PoolSize              int
	Concurrency           int
	MaxRSSGrowthMiB       float64
	MaxFDGrowth           int
	MaxLiveBytesGrowthMiB float64
	MaxP99DriftRatio      float64
	P99Floor              time.Duration
	StallTimeout          time.Duration
	InjectLeak            string
}

type sample struct {
	Elapsed       time.Duration
	Ops           int64
	Errors        int64
	PanicCycles   int64
	RSSMiB        float64
	OpenFDs       int
	Threads       int64
	LiveBytes     uint64
	PeakBytes     uint64
	AllocCount    uint64
	P50NS         int64
	P95NS         int64
	P99NS         int64
	SinceLastComp time.Duration
}

type latencyWindow struct {
	mu      sync.Mutex
	samples []int64
}

const maxWindowSamples = 50_000

func (w *latencyWindow) record(ns int64) {
	w.mu.Lock()
	if len(w.samples) < maxWindowSamples {
		w.samples = append(w.samples, ns)
	}
	w.mu.Unlock()
}

func (w *latencyWindow) snapshotAndReset() (p50, p95, p99 int64) {
	w.mu.Lock()
	buf := w.samples
	w.samples = make([]int64, 0, min(cap(buf), 4096))
	w.mu.Unlock()

	if len(buf) == 0 {
		return 0, 0, 0
	}
	slices.Sort(buf)
	return percentileAt(buf, 0.50), percentileAt(buf, 0.95), percentileAt(buf, 0.99)
}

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

func readRSSMiB() float64 {
	if runtime.GOOS == "darwin" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
		if err != nil {
			return -1
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return -1
		}
		return float64(v) / 1024.0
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
	return float64(pages*int64(os.Getpagesize())) / (1024.0 * 1024.0)
}

func countOpenFDs() int {
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		ents, err := os.ReadDir(dir)
		if err == nil {
			return len(ents)
		}
	}
	return -1
}

func evaluateThresholds(base, cur sample, cfg config) []string {
	var violations []string

	if base.RSSMiB > 0 && cur.RSSMiB > 0 {
		rssGrowth := cur.RSSMiB - base.RSSMiB
		if rssGrowth > cfg.MaxRSSGrowthMiB {
			violations = append(violations, fmt.Sprintf(
				"RSS grew by %.2f MiB (baseline %.2f -> current %.2f, max %.2f MiB)",
				rssGrowth, base.RSSMiB, cur.RSSMiB, cfg.MaxRSSGrowthMiB,
			))
		}
	}

	if base.OpenFDs >= 0 && cur.OpenFDs >= 0 {
		fdGrowth := cur.OpenFDs - base.OpenFDs
		if fdGrowth > cfg.MaxFDGrowth {
			violations = append(violations, fmt.Sprintf(
				"open FDs grew by %d (baseline %d -> current %d, max %d)",
				fdGrowth, base.OpenFDs, cur.OpenFDs, cfg.MaxFDGrowth,
			))
		}
	}

	if cur.LiveBytes > base.LiveBytes {
		liveGrowthMiB := float64(cur.LiveBytes-base.LiveBytes) / (1024.0 * 1024.0)
		if liveGrowthMiB > cfg.MaxLiveBytesGrowthMiB {
			violations = append(violations, fmt.Sprintf(
				"Rust LiveBytes grew by %.2f MiB (baseline %d -> current %d, max %.2f MiB)",
				liveGrowthMiB, base.LiveBytes, cur.LiveBytes, cfg.MaxLiveBytesGrowthMiB,
			))
		}
	}

	if cfg.StallTimeout > 0 && cur.SinceLastComp > cfg.StallTimeout {
		violations = append(violations, fmt.Sprintf(
			"ring stall detected: no completion for %s (max %s)",
			cur.SinceLastComp.Round(time.Millisecond), cfg.StallTimeout,
		))
	}

	if cfg.MaxP99DriftRatio > 0 && cur.P99NS > 0 {
		limitNS := int64(float64(base.P99NS) * cfg.MaxP99DriftRatio)
		if floorNS := cfg.P99Floor.Nanoseconds(); limitNS < floorNS {
			limitNS = floorNS
		}
		if cur.P99NS > limitNS {
			violations = append(violations, fmt.Sprintf(
				"rolling p99 latency drifted to %s (baseline %s, limit %s)",
				time.Duration(cur.P99NS), time.Duration(base.P99NS), time.Duration(limitNS),
			))
		}
	}

	return violations
}

func spinPayload(iters uint32) []byte {
	p := make([]byte, 5)
	p[0] = 11
	binary.LittleEndian.PutUint32(p[1:], iters)
	return p
}

func defaultPoolSize() int {
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		n = 1
	}
	if n > 8 {
		n = 8
	}
	if n > gusset.MaxPoolSize {
		n = gusset.MaxPoolSize
	}
	return n
}

func runSoak(parent context.Context, cfg config, out io.Writer) error {
	if cfg.Duration <= 0 {
		return errors.New("soak: duration must be positive")
	}
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = defaultPoolSize()
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = cfg.PoolSize * 4
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.Interval > cfg.Duration/2 {
		cfg.Interval = max(cfg.Duration/3, 250*time.Millisecond)
	}

	switch cfg.InjectLeak {
	case "", "fd", "live-bytes", "p99", "stall":
	default:
		return fmt.Errorf("soak: unknown -inject-leak mode %q (want fd, live-bytes, p99, or stall)", cfg.InjectLeak)
	}

	prevLimit := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(prevLimit)

	h, err := gusset.Open(gusset.WithPoolSize(cfg.PoolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		return fmt.Errorf("soak: Open failed: %w", err)
	}
	defer h.Close()

	// Fault injection resources cleaned up on exit so tests remain hygienic.
	var leakedFiles []*os.File
	defer func() {
		for _, f := range leakedFiles {
			_ = f.Close()
		}
	}()
	var leakedBufs []*gusset.Buffer
	defer func() {
		for _, b := range leakedBufs {
			_ = b.Free()
		}
	}()
	var injectActive atomic.Bool

	ctx, cancel := context.WithTimeout(parent, cfg.Duration)
	defer cancel()

	var (
		totalOps       atomic.Int64
		totalErrs      atomic.Int64
		panicCycles    atomic.Int64
		lastCompUnixNS atomic.Int64
		win            latencyWindow
	)
	lastCompUnixNS.Store(time.Now().UnixNano())

	// countErr records an unexpected error, unless the run is over. The clock
	// decides, not ctx.Err alone: on a loaded host Rust can report the deadline
	// before Go's timer has fired and set ctx.Err.
	var firstErr atomic.Pointer[error]
	runEnd, _ := ctx.Deadline()
	countErr := func(err error) {
		if ctx.Err() != nil || !time.Now().Before(runEnd) {
			return
		}
		totalErrs.Add(1)
		firstErr.CompareAndSwap(nil, &err)
	}

	recordCompletion := func(dur time.Duration, recordLatency bool) {
		if cfg.InjectLeak == "stall" && injectActive.Load() {
			return
		}
		totalOps.Add(1)
		lastCompUnixNS.Store(time.Now().UnixNano())
		if recordLatency {
			win.record(dur.Nanoseconds())
		}
	}

	echoReq := make([]byte, 64)
	echoReq[0] = 0
	spinReq := spinPayload(20_000)
	coopReq := []byte{5, 10}
	nonCoopReq := []byte{9, 2}

	var workers sync.WaitGroup
	workers.Add(cfg.Concurrency)
	for id := 0; id < cfg.Concurrency; id++ {
		go func(workerID int) {
			defer workers.Done()
			const largeSize = 256 << 10 // 256 KiB
			for iter := uint64(workerID); ctx.Err() == nil; iter++ {
				if cfg.InjectLeak == "p99" && injectActive.Load() {
					select {
					case <-ctx.Done():
						return
					case <-time.After(cfg.P99Floor * 2):
					}
				}
				slot := iter % 20
				switch {
				case slot < 9: // 45%: small echo
					start := time.Now()
					res, err := h.Call(ctx, echoReq)
					if err != nil {
						countErr(err)
						continue
					}
					if len(res) != len(echoReq) {
						totalErrs.Add(1)
						continue
					}
					recordCompletion(time.Since(start), true)

				case slot < 14: // 25%: mode 11 CPU spin
					start := time.Now()
					if _, err := h.Call(ctx, spinReq); err != nil {
						countErr(err)
						continue
					}
					recordCompletion(time.Since(start), true)

				case slot < 17: // 15%: 256 KiB NewBuffer/WaitBuffer round trip
					start := time.Now()
					inBuf, err := h.NewBuffer(largeSize)
					if err != nil {
						countErr(err)
						continue
					}
					err = inBuf.Write(func(data []byte) error {
						data[0] = 0
						data[len(data)-1] = byte(iter)
						return nil
					})
					if err != nil {
						_ = inBuf.Free()
						countErr(err)
						continue
					}
					ticket, err := h.Submit(ctx, inBuf)
					if err != nil {
						_ = inBuf.Free()
						countErr(err)
						continue
					}
					outBuf, err := h.WaitBuffer(ctx, ticket)
					if err != nil {
						_ = inBuf.Free()
						countErr(err)
						continue
					}
					got := 0
					err = outBuf.Read(func(p []byte) error {
						got = len(p)
						return nil
					})
					if err != nil || got != largeSize {
						totalErrs.Add(1)
					} else {
						recordCompletion(time.Since(start), true)
					}
					_ = outBuf.Free()
					_ = inBuf.Free()

				case slot < 19: // 10%: cooperative mode 5 deadline
					dctx, dcancel := context.WithTimeout(ctx, 15*time.Millisecond)
					_, err := h.Call(dctx, coopReq)
					dcancel()
					if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
						countErr(err)
						continue
					}
					recordCompletion(0, false)

				default: // 5%: non-cooperative mode 9 deadline
					dctx, dcancel := context.WithTimeout(ctx, 10*time.Millisecond)
					_, err := h.Call(dctx, nonCoopReq)
					dcancel()
					if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
						countErr(err)
						continue
					}
					recordCompletion(0, false)
				}
			}
		}(id)
	}

	// Periodic maintenance: AdviseMemoryLimit + isolated panic/recovery cycle.
	var maintWG sync.WaitGroup
	maintWG.Add(1)
	go func() {
		defer maintWG.Done()
		cadence := max(cfg.Interval/2, 500*time.Millisecond)
		ticker := time.NewTicker(cadence)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				gusset.AdviseMemoryLimit(256 << 20)
				ph, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
				if err != nil {
					countErr(err)
					continue
				}
				_, perr := ph.Call(ctx, []byte{1})
				if !errors.Is(perr, gusset.ErrPanic) {
					countErr(fmt.Errorf("panic call returned %v, want ErrPanic", perr))
				}
				_, poisonErr := ph.Call(ctx, []byte{0})
				if !errors.Is(poisonErr, gusset.ErrPoisoned) {
					countErr(fmt.Errorf("call on a poisoned handle returned %v, want ErrPoisoned", poisonErr))
				}
				_ = ph.Close()
				panicCycles.Add(1)
			}
		}
	}()

	startTime := time.Now()
	fmt.Fprintf(out, "soak: starting duration=%s interval=%s pool=%d concurrency=%d\n",
		cfg.Duration, cfg.Interval, cfg.PoolSize, cfg.Concurrency)

	takeSample := func() sample {
		st := gusset.Stats()
		p50, p95, p99 := win.snapshotAndReset()
		last := time.Unix(0, lastCompUnixNS.Load())
		since := time.Since(last)
		if since < 0 {
			since = 0
		}
		return sample{
			Elapsed:       time.Since(startTime),
			Ops:           totalOps.Load(),
			Errors:        totalErrs.Load(),
			PanicCycles:   panicCycles.Load(),
			RSSMiB:        readRSSMiB(),
			OpenFDs:       countOpenFDs(),
			Threads:       gusset.Threads(),
			LiveBytes:     st.LiveBytes,
			PeakBytes:     st.PeakBytes,
			AllocCount:    st.AllocCount,
			P50NS:         p50,
			P95NS:         p95,
			P99NS:         p99,
			SinceLastComp: since,
		}
	}

	printSample := func(tag string, s sample) {
		fmt.Fprintf(out,
			"soak [%s] elapsed=%s ops=%d errs=%d panics=%d rss=%.2fMiB fds=%d threads=%d live=%dB peak=%dB allocs=%d p50=%s p95=%s p99=%s stall=%s\n",
			tag,
			s.Elapsed.Round(time.Millisecond),
			s.Ops,
			s.Errors,
			s.PanicCycles,
			s.RSSMiB,
			s.OpenFDs,
			s.Threads,
			s.LiveBytes,
			s.PeakBytes,
			s.AllocCount,
			time.Duration(s.P50NS),
			time.Duration(s.P95NS),
			time.Duration(s.P99NS),
			s.SinceLastComp.Round(time.Millisecond),
		)
	}

	var (
		hasBaseline bool
		baseline    sample
		violations  []string
	)

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-ticker.C:
			if !hasBaseline {
				runtime.GC()
				baseline = takeSample()
				hasBaseline = true
				printSample("baseline", baseline)

				// Activate fault injection after warm baseline is captured.
				if cfg.InjectLeak != "" {
					injectActive.Store(true)
					switch cfg.InjectLeak {
					case "fd":
						needed := cfg.MaxFDGrowth + 8
						for i := 0; i < needed; i++ {
							r, w, perr := os.Pipe()
							if perr != nil {
								break
							}
							leakedFiles = append(leakedFiles, r, w)
						}
					case "live-bytes":
						targetBytes := int64((cfg.MaxLiveBytesGrowthMiB + 8.0) * 1024 * 1024)
						const chunk = 4 << 20
						for allocated := int64(0); allocated < targetBytes; allocated += chunk {
							b, berr := h.NewBuffer(chunk)
							if berr != nil {
								break
							}
							leakedBufs = append(leakedBufs, b)
						}
					}
				}
				continue
			}

			cur := takeSample()
			printSample("sample", cur)
			if v := evaluateThresholds(baseline, cur, cfg); len(v) > 0 {
				violations = append(violations, v...)
				cancel()
				break loop
			}
		}
	}

	cancel()
	workers.Wait()
	maintWG.Wait()

	final := takeSample()
	printSample("final", final)
	if hasBaseline && len(violations) == 0 {
		if v := evaluateThresholds(baseline, final, cfg); len(v) > 0 {
			violations = append(violations, v...)
		}
	}

	if final.Errors > 0 {
		msg := fmt.Sprintf("unexpected runtime errors: %d", final.Errors)
		if first := firstErr.Load(); first != nil {
			msg += fmt.Sprintf(" (first: %v)", *first)
		}
		violations = append(violations, msg)
	}
	if final.Ops == 0 {
		violations = append(violations, "zero operations completed during soak")
	}

	if len(violations) > 0 {
		fmt.Fprintf(out, "soak: FAIL — %d violation(s):\n", len(violations))
		for _, v := range violations {
			fmt.Fprintf(out, "  - %s\n", v)
		}
		return errors.New(strings.Join(violations, "; "))
	}

	fmt.Fprintf(out, "soak: PASS — completed %d ops in %s with all bounds respected\n",
		final.Ops, final.Elapsed.Round(time.Millisecond))
	return nil
}

func main() {
	var cfg config
	flag.DurationVar(&cfg.Duration, "duration", 30*time.Second, "total soak duration")
	flag.DurationVar(&cfg.Interval, "interval", 5*time.Second, "telemetry sampling interval")
	flag.IntVar(&cfg.PoolSize, "pool-size", 0, "worker pool size (0 = min(GOMAXPROCS, 8))")
	flag.IntVar(&cfg.Concurrency, "concurrency", 0, "concurrent caller goroutines (0 = pool-size * 4)")
	flag.Float64Var(&cfg.MaxRSSGrowthMiB, "max-rss-growth-mib", 128.0, "maximum allowed RSS growth above baseline in MiB")
	flag.IntVar(&cfg.MaxFDGrowth, "max-fd-growth", 16, "maximum allowed open FD growth above baseline")
	flag.Float64Var(&cfg.MaxLiveBytesGrowthMiB, "max-live-bytes-growth-mib", 32.0, "maximum allowed Rust LiveBytes growth above baseline in MiB")
	flag.Float64Var(&cfg.MaxP99DriftRatio, "max-p99-drift-ratio", 5.0, "maximum allowed rolling p99 latency multiplier above baseline")
	flag.DurationVar(&cfg.P99Floor, "p99-floor", 50*time.Millisecond, "minimum p99 latency threshold before drift ratio triggers")
	flag.DurationVar(&cfg.StallTimeout, "stall-timeout", 5*time.Second, "maximum duration without a completion before flagging a ring stall")
	flag.StringVar(&cfg.InjectLeak, "inject-leak", "", "optional fault injection for verification: fd, live-bytes, p99, or stall")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := runSoak(ctx, cfg, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "soak: %v\n", err)
		os.Exit(1)
	}
}
