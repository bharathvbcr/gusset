package gusset

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type capturedRecord struct {
	Time  time.Time
	Level slog.Level
	Msg   string
	Attrs map[string]slog.Value
}

type captureHandler struct {
	mu       sync.Mutex
	minLevel slog.Level
	records  []capturedRecord
}

func newCaptureHandler(minLevel slog.Level) *captureHandler {
	return &captureHandler{minLevel: minLevel}
}

func (h *captureHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= h.minLevel
}

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]slog.Value, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedRecord{
		Time:  r.Time,
		Level: r.Level,
		Msg:   r.Message,
		Attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) snapshot() []capturedRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedRecord, len(h.records))
	copy(out, h.records)
	return out
}

func drainRingClean() {
	buf := make([]byte, logDrainerBufSize)
	for DrainLogs(buf) > 0 {
	}
}

func TestWithTraceExtractor_EndToEndAndFallback(t *testing.T) {
	drainRingClean()

	type customKey struct{}
	wantTID := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	wantSID := [8]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x44}

	h, err := Open(
		WithPoolSize(2),
		WithDiagnosticEngine(),
		WithTraceExtractor(func(ctx context.Context) ([16]byte, [8]byte, bool) {
			v, ok := ctx.Value(customKey{}).(struct {
				tid [16]byte
				sid [8]byte
			})
			return v.tid, v.sid, ok
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	capH := newCaptureHandler(slog.LevelDebug)
	drainer := NewLogDrainer(capH, 0)
	defer drainer.Close()

	// 1. Extractor populates TraceID and SpanID without SpanContextKey.
	ctx := context.WithValue(context.Background(), customKey{}, struct {
		tid [16]byte
		sid [8]byte
	}{tid: wantTID, sid: wantSID})
	if _, err := h.Call(ctx, []byte{14, 1}); err != nil {
		t.Fatalf("Call mode 14: %v", err)
	}
	if n := drainer.Flush(); n == 0 {
		t.Fatalf("expected at least 1 drained log record")
	}

	recs := capH.snapshot()
	found := false
	wantTIDHex := hex.EncodeToString(wantTID[:])
	wantSIDHex := hex.EncodeToString(wantSID[:])
	for _, r := range recs {
		if r.Msg != "worker log event 0" {
			continue
		}
		found = true
		if r.Level != slog.LevelInfo {
			t.Errorf("level = %v, want INFO", r.Level)
		}
		if r.Time.IsZero() {
			t.Errorf("expected non-zero timestamp")
		}
		if got := r.Attrs["trace_id"].String(); got != wantTIDHex {
			t.Errorf("trace_id = %q, want %q", got, wantTIDHex)
		}
		if got := r.Attrs["span_id"].String(); got != wantSIDHex {
			t.Errorf("span_id = %q, want %q", got, wantSIDHex)
		}
		if hid, ok := r.Attrs["handle_id"]; !ok || hid.Uint64() == 0 {
			t.Errorf("expected non-zero handle_id, got %v (present=%v)", hid, ok)
		}
		if op, ok := r.Attrs["opcode"]; !ok || op.Uint64() != 0 {
			t.Errorf("expected opcode=0, got %v (present=%v)", op, ok)
		}
		if tkt, ok := r.Attrs["ticket"]; !ok || tkt.Uint64() == 0 {
			t.Errorf("expected non-zero ticket, got %v (present=%v)", tkt, ok)
		}
	}
	if !found {
		t.Fatalf("did not observe structured worker log event 0 in %+v", recs)
	}

	// 2. When extractor returns false, fall back to SpanContextKey.
	fallbackTID := [16]byte{0xfe, 0xed, 0xfa, 0xce}
	fallbackCtx := context.WithValue(context.Background(), SpanContextKey, testSpanCarrier{trace: fallbackTID})
	hdr, err := callHeaderIDs(fallbackCtx, 0, 0, nil, h.state.traceExtractor)
	if err != nil {
		t.Fatalf("callHeaderIDs fallback: %v", err)
	}
	if hdr.TraceID != fallbackTID || hdr.SpanID != ([8]byte{0xfe}) {
		t.Fatalf("fallback header = (%x, %x), want (%x, %x)", hdr.TraceID, hdr.SpanID, fallbackTID, [8]byte{0xfe})
	}
}

func TestWithTraceExtractor_PanicDoesNotLeakPermit(t *testing.T) {
	shouldPanic := true
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithTraceExtractor(func(context.Context) ([16]byte, [8]byte, bool) {
			if shouldPanic {
				panic("extractor exploded")
			}
			return [16]byte{1}, [8]byte{2}, true
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	_, err = h.Call(context.Background(), []byte{0, 7})
	if err == nil || !strings.Contains(err.Error(), "trace extractor panicked: extractor exploded") {
		t.Fatalf("expected extractor panic error, got: %v", err)
	}

	// Pool size is 1; if the panicking extractor leaked a permit, this call
	// will time out instead of completing immediately.
	shouldPanic = false
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := h.Call(ctx, []byte{0, 7})
	if err != nil || len(out) != 2 || out[1] != 7 {
		t.Fatalf("Call after panicking extractor: out=%v err=%v (permit leaked?)", out, err)
	}
}

func TestLogDrainer_LiveTickerAndCloseFlush(t *testing.T) {
	drainRingClean()

	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	capH := newCaptureHandler(slog.LevelDebug)
	drainer := NewLogDrainer(capH, 10*time.Millisecond)

	if _, err := h.Call(context.Background(), []byte{14, 3}); err != nil {
		t.Fatalf("Call mode 14: %v", err)
	}

	// Wait for background ticker to deliver live records.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(capH.snapshot()) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(capH.snapshot()); got < 3 {
		t.Fatalf("expected live ticker to deliver >= 3 records, got %d", got)
	}

	// Emit one more event and rely on Close() to flush remaining buffered records.
	if _, err := h.Call(context.Background(), []byte{14, 2}); err != nil {
		t.Fatalf("Call mode 14 second burst: %v", err)
	}
	if err := drainer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Second Close is idempotent.
	if err := drainer.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if got := len(capH.snapshot()); got < 5 {
		t.Fatalf("expected Close to flush remaining records (>= 5 total), got %d", got)
	}
}

func TestLogDrainer_PlainTextAndLevelFallback(t *testing.T) {
	chunks := []string{
		strings.Join([]string{
			`{"ts_ns":1700000000000000000,"level":"DEBUG","msg":"dbg"}`,
			`{"ts_ns":1700000000000000001,"level":"INFO","msg":"inf","opcode":0}`,
			`{"ts_ns":1700000000000000002,"level":"WARN","msg":"wrn","handle_id":4,"ticket":9}`,
			`{"ts_ns":1700000000000000003,"level":"ERROR","msg":"err","trace_id":"0102","span_id":"0304"}`,
			`plain text diagnostic line`,
			`{truncated json line without closing brace`,
			``,
		}, "\n") + "\n",
	}
	idx := 0
	fakeDrain := func(buf []byte) int {
		if idx >= len(chunks) {
			return 0
		}
		n := copy(buf, chunks[idx])
		idx++
		return n
	}

	capH := newCaptureHandler(slog.LevelDebug)
	drainer := newLogDrainer(capH, 0, fakeDrain)
	defer drainer.Close()

	if n := drainer.Flush(); n != 6 {
		t.Fatalf("Flush() = %d, want 6", n)
	}
	recs := capH.snapshot()
	if len(recs) != 6 {
		t.Fatalf("captured %d records, want 6", len(recs))
	}

	wantLevels := []slog.Level{
		slog.LevelDebug,
		slog.LevelInfo,
		slog.LevelWarn,
		slog.LevelError,
		slog.LevelInfo,
		slog.LevelInfo,
	}
	wantMsgs := []string{
		"dbg",
		"inf",
		"wrn",
		"err",
		"plain text diagnostic line",
		"{truncated json line without closing brace",
	}
	for i := range recs {
		if recs[i].Level != wantLevels[i] {
			t.Errorf("rec[%d].Level = %v, want %v", i, recs[i].Level, wantLevels[i])
		}
		if recs[i].Msg != wantMsgs[i] {
			t.Errorf("rec[%d].Msg = %q, want %q", i, recs[i].Msg, wantMsgs[i])
		}
	}
	if op, ok := recs[1].Attrs["opcode"]; !ok || op.Uint64() != 0 {
		t.Errorf("rec[1] opcode = %v (ok=%v), want 0", op, ok)
	}
	if recs[2].Attrs["handle_id"].Uint64() != 4 || recs[2].Attrs["ticket"].Uint64() != 9 {
		t.Errorf("rec[2] attrs = %+v, want handle_id=4 ticket=9", recs[2].Attrs)
	}
	if recs[3].Attrs["trace_id"].String() != "0102" || recs[3].Attrs["span_id"].String() != "0304" {
		t.Errorf("rec[3] attrs = %+v, want trace_id=0102 span_id=0304", recs[3].Attrs)
	}
}

var drainBenchSink int

// BenchmarkDrainLogsEmpty verifies that polling an empty Rust log ring with
// LogDrainer.Flush allocates 0 B/op and 0 allocs/op.
func BenchmarkDrainLogsEmpty(b *testing.B) {
	drainRingClean()
	d := NewLogDrainer(slog.DiscardHandler, 0)
	defer d.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		drainBenchSink = d.Flush()
	}
}

// BenchmarkDrainLogsBurst compares LogDrainer.Flush (reusing its fixed 64 KiB
// buffer) against the 64 KiB per-poll slice allocation pattern from GoSree on
// bursts of 100 structured Rust log events.
func BenchmarkDrainLogsBurst(b *testing.B) {
	drainRingClean()
	h, err := Open(
		WithPoolSize(1),
		WithDiagnosticEngine(),
		WithTraceExtractor(func(context.Context) ([16]byte, [8]byte, bool) {
			return [16]byte{1, 2, 3, 4}, [8]byte{5, 6, 7, 8}, true
		}),
	)
	if err != nil {
		b.Fatal(err)
	}
	defer h.Close()

	ctx := context.Background()
	burstPayload := []byte{14, 100}

	b.Run("LogDrainer", func(b *testing.B) {
		d := NewLogDrainer(slog.DiscardHandler, 0)
		defer d.Close()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			if _, err := h.Call(ctx, burstPayload); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			drainBenchSink = d.Flush()
		}
	})

	b.Run("PerPoll64KiBSlice", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			if _, err := h.Call(ctx, burstPayload); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			total := 0
			for {
				buf := make([]byte, 65536)
				n := DrainLogs(buf)
				if n == 0 {
					break
				}
				_, _ = io.Discard.Write(buf[:n])
				total += n
			}
			drainBenchSink = total
		}
	})
}
