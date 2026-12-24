//lint:file-ignore SA1019 Buffer.Bytes is deprecated in favor of Read/Write; kept for backward-compatibility tests.

package pitfalls_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

// isGoBefore127_6 reports whether a runtime.Version() string describes a Go
// toolchain before Go 1.27.6 (affected by Go issue #83389).
func isGoBefore127_6(ver string) bool {
	if isGo128OrNewer {
		return false
	}
	s := strings.TrimSpace(ver)
	if rest, ok := strings.CutPrefix(s, "devel "); ok {
		s = rest
		if tok, _, found := strings.Cut(s, " "); found {
			s = tok
		}
	}
	s, ok := strings.CutPrefix(s, "go")
	if !ok {
		return true
	}
	major, rest, ok := parseLeadingInt(s)
	if !ok || !strings.HasPrefix(rest, ".") {
		return true
	}
	minor, rest, ok := parseLeadingInt(rest[1:])
	if !ok {
		return true
	}
	if major > 1 || (major == 1 && minor >= 28) {
		return false
	}
	if major < 1 || minor < 27 {
		return true
	}
	if !strings.HasPrefix(rest, ".") {
		return true
	}
	patch, _, ok := parseLeadingInt(rest[1:])
	if !ok {
		return true
	}
	return patch < 6
}

func parseLeadingInt(s string) (int, string, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, s, false
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil {
		return 0, s, false
	}
	return n, s[i:], true
}

// cleanupCountingHandler counts Gusset's Handle and Buffer AddCleanup warnings
// while discarding log output so tests stay quiet.
type cleanupCountingHandler struct {
	slog.Handler
	handleCleanups *atomic.Int32
	bufferCleanups *atomic.Int32
}

func (h *cleanupCountingHandler) Handle(ctx context.Context, r slog.Record) error {
	switch {
	case strings.Contains(r.Message, "handle was garbage collected without explicit Close"):
		h.handleCleanups.Add(1)
	case strings.Contains(r.Message, "Buffer was garbage collected without explicit Free"):
		h.bufferCleanups.Add(1)
	}
	return h.Handler.Handle(ctx, r)
}

func (h *cleanupCountingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &cleanupCountingHandler{
		Handler:        h.Handler.WithAttrs(attrs),
		handleCleanups: h.handleCleanups,
		bufferCleanups: h.bufferCleanups,
	}
}

func (h *cleanupCountingHandler) WithGroup(name string) slog.Handler {
	return &cleanupCountingHandler{
		Handler:        h.Handler.WithGroup(name),
		handleCleanups: h.handleCleanups,
		bufferCleanups: h.bufferCleanups,
	}
}

// TestPitfall_AddCleanupProgressUnderLoweredGOMAXPROCS probes Go issue #83389:
// on Go 1.25 through 1.27.5, lowering runtime.GOMAXPROCS during GC sweeps
// (as happens under dynamic container CPU quotas, cf. drain.go's
// gomaxprocsRefresh) can stall runtime.AddCleanup backstops.
//
// Gusset attaches runtime.AddCleanup to both *Handle (handle.go) and buffers
// (buffer.go) as leak backstops. Strict failure is gated on Go 1.27.6+,
// Go 1.28+, or GUSSET_REQUIRE_ADDCLEANUP_GOMAXPROCS=1; affected Go 1.27.0-1.27.5
// toolchains skip cleanly unless enforcement is explicitly requested.
func TestPitfall_AddCleanupProgressUnderLoweredGOMAXPROCS(t *testing.T) {
	if isGoBefore127_6(runtime.Version()) && os.Getenv("GUSSET_REQUIRE_ADDCLEANUP_GOMAXPROCS") != "1" {
		t.Skipf("runtime.AddCleanup under lowered GOMAXPROCS can stall before Go 1.27.6 (Go issue #83389); %s skips unless GUSSET_REQUIRE_ADDCLEANUP_GOMAXPROCS=1", runtime.Version())
	}

	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	var handleCleanups, bufferCleanups atomic.Int32
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(&cleanupCountingHandler{
		Handler:        slog.NewTextHandler(io.Discard, nil),
		handleCleanups: &handleCleanups,
		bufferCleanups: &bufferCleanups,
	}))
	defer slog.SetDefault(prevLogger)

	highProcs := max(origProcs, 4)

	// Phase 1: Drop unreachable *StagingBuffer instances while lowering GOMAXPROCS
	// during GC sweeps.
	const (
		bufCount = 8
		bufSize  = 64 * 1024 // 64 KiB each
		budget   = int64(bufCount * bufSize)
	)
	baseLive := livebytes.Quiesce(t)

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithBufferBudget(budget))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	runtime.GOMAXPROCS(highProcs)
	func() {
		for i := 0; i < bufCount; i++ {
			b, err := h.NewStagingBuffer(bufSize)
			if err != nil {
				t.Fatalf("NewStagingBuffer #%d failed: %v", i, err)
			}
			if err := b.Write(func(p []byte) error {
				p[0] = byte(i)
				return nil
			}); err != nil {
				t.Fatalf("Write #%d failed: %v", i, err)
			}
			// Deliberately drop b without calling Free().
		}
	}()

	// Lower GOMAXPROCS across GC sweeps to mirror container CPU quota drops.
	runtime.GOMAXPROCS(1)
	runtime.GC()
	runtime.GOMAXPROCS(2)
	runtime.GC()
	runtime.GOMAXPROCS(1)
	runtime.GC()

	if live, ok := livebytes.SettleGC(baseLive); !ok {
		t.Fatalf("dropped *Buffer cleanups did not reclaim Rust memory under lowered GOMAXPROCS (base=%d, live=%d, bufferCleanups=%d/%d)",
			baseLive, live, bufferCleanups.Load(), bufCount)
	}
	deadline := time.Now().Add(10 * time.Second)
	for bufferCleanups.Load() < bufCount {
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d *Buffer AddCleanup callbacks ran under lowered GOMAXPROCS", bufferCleanups.Load(), bufCount)
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	// Verify the buffer budget was also returned by the cleanup backstop.
	checkBuf, err := h.NewStagingBuffer(int(budget))
	if err != nil {
		t.Fatalf("buffer budget was not reclaimed by *StagingBuffer AddCleanup backstop: %v", err)
	}
	_ = checkBuf.Free()
	if err := h.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Phase 2: Drop unreachable *Handle instances while lowering GOMAXPROCS
	// during GC sweeps.
	const handleCount = 4
	beforeHandles := livebytes.Quiesce(t)

	runtime.GOMAXPROCS(highProcs)
	func() {
		for i := 0; i < handleCount; i++ {
			lh, err := gusset.Open(gusset.WithPoolSize(1))
			if err != nil {
				t.Fatalf("Open #%d failed: %v", i, err)
			}
			// Deliberately drop lh without calling Close().
			_ = lh
		}
	}()

	runtime.GOMAXPROCS(1)
	runtime.GC()
	runtime.GOMAXPROCS(2)
	runtime.GC()
	runtime.GOMAXPROCS(1)
	runtime.GC()

	deadline = time.Now().Add(15 * time.Second)
	for handleCleanups.Load() < handleCount {
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d *Handle AddCleanup callbacks ran under lowered GOMAXPROCS", handleCleanups.Load(), handleCount)
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	// Wait for backstopClose goroutines to finish releasing Rust state.
	if live, ok := livebytes.SettleGC(beforeHandles); !ok {
		t.Fatalf("dropped *Handle backstops did not settle LiveBytes (base=%d, live=%d)", beforeHandles, live)
	}
	t.Logf("AddCleanup progressed under lowered GOMAXPROCS (%d->1): %d buffers, %d handles reclaimed",
		highProcs, bufferCleanups.Load(), handleCleanups.Load())
}

// TestPitfall_ProcmemProfileCorrelatesRustMemory probes Go 1.28's
// /debug/pprof/procmem profile (Go issues #79179 and #83336).
//
// When available (or required via GUSSET_REQUIRE_PROCMEM_PROFILE=1 on Go tip),
// it verifies that allocating a Rust Buffer increases Stats().LiveBytes and
// that pprof.Lookup("procmem") reports "Non-Go Memory" alongside Go heap
// memory. On Go 1.27 (where procmem does not exist), it skips cleanly unless
// GUSSET_REQUIRE_PROCMEM_PROFILE=1 is set.
func TestPitfall_ProcmemProfileCorrelatesRustMemory(t *testing.T) {
	prof := pprof.Lookup("procmem")
	if prof == nil {
		if os.Getenv("GUSSET_REQUIRE_PROCMEM_PROFILE") == "1" {
			t.Fatalf("the procmem profile is unavailable on %s; Go 1.28+ /debug/pprof/procmem probe (Go issues #79179/#83336) cannot run and must not be reported as passing", runtime.Version())
		}
		t.Skipf("the procmem profile needs Go 1.28+; %s cannot run this probe (set GUSSET_REQUIRE_PROCMEM_PROFILE=1 to make that a failure)", runtime.Version())
	}

	h, err := gusset.Open(gusset.WithPoolSize(2))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	beforeLive := livebytes.Quiesce(t)

	const rustAlloc = 8 * 1024 * 1024 // 8 MiB
	buf, err := h.NewStagingBuffer(rustAlloc)
	if err != nil {
		t.Fatalf("NewStagingBuffer(%d) failed: %v", rustAlloc, err)
	}
	defer func() { _ = buf.Free() }()

	// Fault every page so the OS accounts for the Rust buffer in process RSS.
	if err := buf.Write(func(data []byte) error {
		for i := 0; i < len(data); i += 4096 {
			data[i] = byte(i >> 12)
		}
		return nil
	}); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	// Keep a Go heap slice live alongside the Rust buffer.
	goHeap := make([]byte, 2*1024*1024)
	for i := 0; i < len(goHeap); i += 4096 {
		goHeap[i] = 1
	}

	during := gusset.Stats()
	if during.LiveBytes < beforeLive+rustAlloc {
		t.Fatalf("Stats().LiveBytes did not reflect %d-byte Rust Buffer (before=%d, during=%d)",
			rustAlloc, beforeLive, during.LiveBytes)
	}

	var out bytes.Buffer
	if err := prof.WriteTo(&out, 1); err != nil {
		t.Fatalf("procmem WriteTo failed: %v", err)
	}
	runtime.KeepAlive(buf)
	runtime.KeepAlive(goHeap)

	text := out.String()
	if !strings.Contains(text, "Non-Go Memory") {
		t.Fatalf("procmem profile did not report \"Non-Go Memory\" alongside %d MiB Rust allocation:\n%s",
			rustAlloc>>20, text)
	}
	if !strings.Contains(strings.ToLower(text), "heap") {
		t.Fatalf("procmem profile did not report Go heap memory alongside Non-Go Memory:\n%s", text)
	}
	t.Logf("procmem profile reported Non-Go Memory alongside Go heap memory (Rust LiveBytes delta=%d)",
		during.LiveBytes-beforeLive)
}
