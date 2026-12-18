package gusset_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

type fixedTraceCarrier struct {
	tid [16]byte
	sid [8]byte
}

func (f fixedTraceCarrier) TraceID() [16]byte { return f.tid }
func (f fixedTraceCarrier) SpanID() [8]byte   { return f.sid }

func buildTestFrame(ts uint64, level gusset.LogLevel, flags uint8, opcode uint32, handleID, ticket uint64, tid [16]byte, sid [8]byte, msg []byte) []byte {
	frameLen := 58 + len(msg)
	buf := make([]byte, frameLen)
	buf[0] = 0x47
	buf[1] = 0x01
	binary.LittleEndian.PutUint16(buf[2:4], uint16(frameLen))
	binary.LittleEndian.PutUint64(buf[4:12], ts)
	buf[12] = byte(level)
	buf[13] = flags
	binary.LittleEndian.PutUint32(buf[14:18], opcode)
	binary.LittleEndian.PutUint64(buf[18:26], handleID)
	binary.LittleEndian.PutUint64(buf[26:34], ticket)
	copy(buf[34:50], tid[:])
	copy(buf[50:58], sid[:])
	copy(buf[58:], msg)
	return buf
}

func drainAllRecords(buf []byte) []gusset.LogRecord {
	var out []gusset.LogRecord
	for {
		n := gusset.DrainLogRecords(buf, func(rec gusset.LogRecord) {
			cp := rec
			cp.Message = append([]byte(nil), rec.Message...)
			out = append(out, cp)
		})
		if n == 0 {
			return out
		}
	}
}

func TestWithTraceExtractor_PropagatesToRustLogs(t *testing.T) {
	type ctxKey struct{}
	wantTID := [16]byte{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f}
	wantSID := [8]byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28}

	h, err := gusset.Open(
		gusset.WithPoolSize(1),
		gusset.WithDiagnosticEngine(),
		gusset.WithTraceExtractor(func(ctx context.Context) ([16]byte, [8]byte, bool) {
			v, ok := ctx.Value(ctxKey{}).(fixedTraceCarrier)
			if !ok {
				return [16]byte{}, [8]byte{}, false
			}
			return v.tid, v.sid, true
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	// Empty any pre-existing logs.
	scratch := make([]byte, 64<<10)
	_ = drainAllRecords(scratch)

	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), ctxKey{}, fixedTraceCarrier{tid: wantTID, sid: wantSID}), 3*time.Second)
	defer cancel()

	// Mode 14 emits N structured log records carrying trace_id, span_id, handle_id, ticket, opcode.
	const count = 4
	res, err := h.Call(ctx, []byte{14, count})
	if err != nil {
		t.Fatalf("Call mode 14: %v", err)
	}
	if len(res) < 2 || res[1] != count {
		t.Fatalf("unexpected mode 14 response: %v", res)
	}

	records := drainAllRecords(scratch)
	matched := 0
	for _, rec := range records {
		if !strings.Contains(string(rec.Message), "worker log event") {
			continue
		}
		matched++
		if !rec.HasTrace() {
			t.Errorf("record %q: HasTrace() = false, want true", rec.Message)
		}
		if rec.TraceID != wantTID {
			t.Errorf("record %q: TraceID = %x, want %x", rec.Message, rec.TraceID, wantTID)
		}
		if rec.SpanID != wantSID {
			t.Errorf("record %q: SpanID = %x, want %x", rec.Message, rec.SpanID, wantSID)
		}
		if rec.HandleID == 0 {
			t.Errorf("record %q: HandleID = 0, want non-zero", rec.Message)
		}
		if rec.Ticket == 0 {
			t.Errorf("record %q: Ticket = 0, want non-zero", rec.Message)
		}
		if rec.Level != gusset.LogLevelInfo {
			t.Errorf("record %q: Level = %v, want info", rec.Message, rec.Level)
		}
		if rec.TimestampNS == 0 {
			t.Errorf("record %q: TimestampNS = 0, want non-zero", rec.Message)
		}
	}
	if matched != count {
		t.Fatalf("matched %d worker log events, want %d (total drained: %d)", matched, count, len(records))
	}
}

func TestWithTraceExtractor_SpanContextKeyPrecedence(t *testing.T) {
	explicitTID := [16]byte{0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa, 0xaa}
	explicitSID := [8]byte{0xbb, 0xbb, 0xbb, 0xbb, 0xbb, 0xbb, 0xbb, 0xbb}
	fallbackTID := [16]byte{0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x11}
	fallbackSID := [8]byte{0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x22}

	extractorCalled := false
	h, err := gusset.Open(
		gusset.WithPoolSize(1),
		gusset.WithDiagnosticEngine(),
		gusset.WithTraceExtractor(func(context.Context) ([16]byte, [8]byte, bool) {
			extractorCalled = true
			return fallbackTID, fallbackSID, true
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	scratch := make([]byte, 64<<10)
	_ = drainAllRecords(scratch)

	ctx := context.WithValue(context.Background(), gusset.SpanContextKey, fixedTraceCarrier{tid: explicitTID, sid: explicitSID})
	if _, err := h.Call(ctx, []byte{14, 1}); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if extractorCalled {
		t.Errorf("trace extractor was called even though SpanContextKey was set")
	}

	records := drainAllRecords(scratch)
	found := false
	for _, rec := range records {
		if strings.Contains(string(rec.Message), "worker log event") {
			found = true
			if rec.TraceID != explicitTID || rec.SpanID != explicitSID {
				t.Errorf("got trace=%x span=%x, want %x %x", rec.TraceID, rec.SpanID, explicitTID, explicitSID)
			}
		}
	}
	if !found {
		t.Fatalf("no worker log event found")
	}
}

func TestWithTraceExtractor_PanicRecoveryDoesNotLeakPermit(t *testing.T) {
	shouldPanic := true
	h, err := gusset.Open(
		gusset.WithPoolSize(1),
		gusset.WithDiagnosticEngine(),
		gusset.WithTraceExtractor(func(context.Context) ([16]byte, [8]byte, bool) {
			if shouldPanic {
				panic("boom in trace extractor")
			}
			return [16]byte{1}, [8]byte{2}, true
		}),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// First call panics inside the extractor; must return an error without leaking the 1 permit.
	_, err = h.Call(ctx, []byte{0, 1, 2})
	if err == nil || !strings.Contains(err.Error(), "trace extractor panicked") {
		t.Fatalf("expected trace extractor panic error, got %v", err)
	}

	// Second call with the single permit must succeed immediately.
	shouldPanic = false
	out, err := h.Call(ctx, []byte{0, 1, 2})
	if err != nil {
		t.Fatalf("second Call after recovered extractor panic failed: %v", err)
	}
	if !bytes.Equal(out, []byte{0, 1, 2}) {
		t.Fatalf("unexpected echo output: %v", out)
	}
}

func TestDecodeLogFrames_TruncatedAndMalformed(t *testing.T) {
	tid := [16]byte{1, 2, 3, 4}
	sid := [8]byte{5, 6, 7, 8}
	valid := buildTestFrame(12345, gusset.LogLevelWarn, gusset.LogFlagHasTrace, 7, 42, 99, tid, sid, []byte("hello"))

	// Valid frame followed by truncated trailing frame.
	withTail := append(append([]byte(nil), valid...), valid[:20]...)
	var seen []gusset.LogRecord
	n := gusset.DecodeLogFrames(withTail, func(rec gusset.LogRecord) {
		seen = append(seen, rec)
	})
	if n != 1 || len(seen) != 1 {
		t.Fatalf("got %d records, want 1", n)
	}
	if seen[0].TimestampNS != 12345 || seen[0].Level != gusset.LogLevelWarn || seen[0].Opcode != 7 || seen[0].HandleID != 42 || seen[0].Ticket != 99 || string(seen[0].Message) != "hello" {
		t.Fatalf("decoded record mismatch: %+v", seen[0])
	}

	// Wrong magic / version / too-short length / oversized length.
	badMagic := append([]byte(nil), valid...)
	badMagic[0] = 0x00
	if got := gusset.DecodeLogFrames(badMagic, nil); got != 0 {
		t.Errorf("bad magic decoded %d records, want 0", got)
	}

	badLen := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint16(badLen[2:4], 10) // < 58
	if got := gusset.DecodeLogFrames(badLen, nil); got != 0 {
		t.Errorf("undersized frameLen decoded %d records, want 0", got)
	}

	overLen := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint16(overLen[2:4], uint16(len(overLen)+1))
	if got := gusset.DecodeLogFrames(overLen, nil); got != 0 {
		t.Errorf("oversized frameLen decoded %d records, want 0", got)
	}
}

func TestFormatLogRecord(t *testing.T) {
	rec := gusset.LogRecord{
		TimestampNS: 42,
		Level:       gusset.LogLevelError,
		Flags:       gusset.LogFlagHasTrace,
		Opcode:      3,
		HandleID:    9,
		Ticket:      77,
		TraceID:     [16]byte{0xab},
		SpanID:      [8]byte{0xcd},
		Message:     []byte("disk full"),
	}
	line := string(gusset.FormatLogRecord(nil, rec))
	for _, want := range []string{"level=error", "ts=42", "handle=9", "ticket=77", "opcode=3", "trace_id=ab", "span_id=cd", "msg=disk full"} {
		if !strings.Contains(line, want) {
			t.Errorf("FormatLogRecord output %q missing %q", line, want)
		}
	}
}

func TestDrainLogRecords_ZeroAlloc(t *testing.T) {
	scratch := make([]byte, 64<<10)
	_ = drainAllRecords(scratch)

	// Empty ring: 0 allocs.
	emptyAllocs := testing.AllocsPerRun(100, func() {
		gusset.DrainLogRecords(scratch, func(gusset.LogRecord) {})
	})
	if emptyAllocs != 0 {
		t.Errorf("DrainLogRecords on empty ring allocated %.2f times/op, want 0", emptyAllocs)
	}

	// Decoding 10 binary frames: 0 allocs.
	var batch []byte
	for i := 0; i < 10; i++ {
		batch = append(batch, buildTestFrame(uint64(i), gusset.LogLevelInfo, gusset.LogFlagHasTrace, 1, 2, uint64(i+1), [16]byte{1}, [8]byte{2}, []byte("worker log event"))...)
	}
	var sum uint64
	decodeAllocs := testing.AllocsPerRun(100, func() {
		gusset.DecodeLogFrames(batch, func(rec gusset.LogRecord) {
			sum += rec.Ticket + uint64(len(rec.Message))
		})
	})
	if decodeAllocs != 0 {
		t.Errorf("DecodeLogFrames allocated %.2f times/op, want 0", decodeAllocs)
	}
	if sum == 0 {
		t.Fatal("unexpected zero sum")
	}
}

// TestBinaryLogRingDensityOverJSONL verifies that binary log framing fits at
// least 2x as many correlated diagnostic records inside the 64 KiB LOG_BUFFER
// as JSONL framing with the same metadata fields.
func TestBinaryLogRingDensityOverJSONL(t *testing.T) {
	const ringCapacity = 65536
	type jsonlRecord struct {
		TsNS     uint64 `json:"ts_ns"`
		Level    string `json:"level"`
		Opcode   uint32 `json:"opcode"`
		HandleID uint64 `json:"handle_id"`
		Ticket   uint64 `json:"ticket"`
		TraceID  string `json:"trace_id"`
		SpanID   string `json:"span_id"`
		Msg      string `json:"msg"`
	}

	tid := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	sid := [8]byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}
	msg := "gusset: worker log event 100"

	binFrame := buildTestFrame(1700000000000000000, gusset.LogLevelInfo, gusset.LogFlagHasTrace, 42, 7, 1001, tid, sid, []byte(msg))
	jl, err := json.Marshal(jsonlRecord{
		TsNS:     1700000000000000000,
		Level:    "info",
		Opcode:   42,
		HandleID: 7,
		Ticket:   1001,
		TraceID:  hex.EncodeToString(tid[:]),
		SpanID:   hex.EncodeToString(sid[:]),
		Msg:      msg,
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	jsonlSize := len(jl) + 1 // trailing '\n'
	binCount := ringCapacity / len(binFrame)
	jsonlCount := ringCapacity / jsonlSize
	ratio := float64(binCount) / float64(jsonlCount)
	t.Logf("binary=%d B (%d records/64KiB), jsonl=%d B (%d records/64KiB), ratio=%.2fx",
		len(binFrame), binCount, jsonlSize, jsonlCount, ratio)
	if ratio < 2.0 {
		t.Fatalf("binary framing density ratio = %.2fx, want >= 2.0x", ratio)
	}
}

func FuzzDecodeLogFrames(f *testing.F) {
	valid := buildTestFrame(999, gusset.LogLevelInfo, gusset.LogFlagHasTrace, 1, 2, 3, [16]byte{1}, [8]byte{2}, []byte("fuzz"))
	f.Add([]byte{})
	f.Add(valid)
	f.Add(valid[:10])
	f.Add(append(append([]byte(nil), valid...), valid[:30]...))
	f.Add([]byte{0x47, 0x01, 0xff, 0xff, 0x00, 0x00})

	f.Fuzz(func(t *testing.T, data []byte) {
		visited := 0
		n := gusset.DecodeLogFrames(data, func(rec gusset.LogRecord) {
			visited++
			if len(rec.Message) > len(data) {
				t.Fatalf("decoded message length %d exceeds input length %d", len(rec.Message), len(data))
			}
		})
		if n != visited {
			t.Fatalf("DecodeLogFrames returned %d but visited %d", n, visited)
		}
	})
}

func BenchmarkDrainLogsEmpty(b *testing.B) {
	scratch := make([]byte, 64<<10)
	_ = drainAllRecords(scratch)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gusset.DrainLogRecords(scratch, func(gusset.LogRecord) {})
	}
}

var perPollBufSink []byte

func BenchmarkDrainLogsBurst(b *testing.B) {
	const burst = 100
	tid := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	sid := [8]byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}
	msg := "gusset: worker log event"

	// Pre-build 100 binary frames and 100 equivalent JSONL lines.
	var binBurst []byte
	var jsonlBurst []byte
	type jsonlRecord struct {
		TsNS     uint64 `json:"ts_ns"`
		Level    string `json:"level"`
		Opcode   uint32 `json:"opcode"`
		HandleID uint64 `json:"handle_id"`
		Ticket   uint64 `json:"ticket"`
		TraceID  string `json:"trace_id"`
		SpanID   string `json:"span_id"`
		Msg      string `json:"msg"`
	}
	for i := 0; i < burst; i++ {
		binBurst = append(binBurst, buildTestFrame(uint64(1700000000+i), gusset.LogLevelInfo, gusset.LogFlagHasTrace, 42, 7, uint64(i+1), tid, sid, []byte(msg))...)
		jl, _ := json.Marshal(jsonlRecord{
			TsNS:     uint64(1700000000 + i),
			Level:    "info",
			Opcode:   42,
			HandleID: 7,
			Ticket:   uint64(i + 1),
			TraceID:  hex.EncodeToString(tid[:]),
			SpanID:   hex.EncodeToString(sid[:]),
			Msg:      msg,
		})
		jsonlBurst = append(jsonlBurst, jl...)
		jsonlBurst = append(jsonlBurst, '\n')
	}

	b.Run("Binary_DecodeLogFrames", func(b *testing.B) {
		b.ReportAllocs()
		var sink uint64
		for i := 0; i < b.N; i++ {
			n := gusset.DecodeLogFrames(binBurst, func(rec gusset.LogRecord) {
				sink += rec.Ticket + uint64(len(rec.Message))
			})
			if n != burst {
				b.Fatalf("decoded %d, want %d", n, burst)
			}
		}
		_ = sink
	})

	b.Run("JSONL_Parse", func(b *testing.B) {
		b.ReportAllocs()
		var sink uint64
		for i := 0; i < b.N; i++ {
			lines := bytes.Split(bytes.TrimRight(jsonlBurst, "\n"), []byte("\n"))
			for _, line := range lines {
				var rec jsonlRecord
				if err := json.Unmarshal(line, &rec); err != nil {
					b.Fatal(err)
				}
				sink += rec.Ticket + uint64(len(rec.Msg))
			}
		}
		_ = sink
	})

	b.Run("PerPoll64KiBCopy", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			buf := make([]byte, 64<<10)
			copy(buf, binBurst)
			perPollBufSink = buf
		}
	})
}
