package otel_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	gussetotel "github.com/bharathvbcr/gusset/contrib/otel"
	"github.com/bharathvbcr/gusset/internal/isolate"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"
	"go.opentelemetry.io/otel/trace"
)

type capturedLog struct {
	spanCtx trace.SpanContext
	record  log.Record
	attrs   map[string]attribute.Value
}

type memoryLoggerProvider struct {
	embedded.LoggerProvider
	mu      sync.Mutex
	records []capturedLog
}

func (p *memoryLoggerProvider) Logger(string, ...log.LoggerOption) log.Logger {
	return &memoryLogger{provider: p}
}

func (p *memoryLoggerProvider) snapshot() []capturedLog {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]capturedLog, len(p.records))
	copy(out, p.records)
	return out
}

type memoryLogger struct {
	embedded.Logger
	provider *memoryLoggerProvider
}

func (l *memoryLogger) Emit(ctx context.Context, record log.Record) {
	attrs := make(map[string]attribute.Value)
	record.WalkAttributes(func(kv attribute.KeyValue) bool {
		attrs[string(kv.Key)] = kv.Value
		return true
	})
	l.provider.mu.Lock()
	l.provider.records = append(l.provider.records, capturedLog{
		spanCtx: trace.SpanContextFromContext(ctx),
		record:  record,
		attrs:   attrs,
	})
	l.provider.mu.Unlock()
}

func (l *memoryLogger) Enabled(context.Context, log.EnabledParameters) bool { return true }

func TestWithTracing_HandleCallAndSubmitAndLogBridge(t *testing.T) {
	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithDiagnosticEngine(),
		gussetotel.WithTracing(),
	)
	if err != nil {
		t.Fatalf("gusset.Open: %v", err)
	}
	defer h.Close()

	// Drain any pre-existing records from the global Rust log ring.
	provider := &memoryLoggerProvider{}
	bridge := gussetotel.NewLogBridge(provider)
	_ = bridge.DrainOnce(context.Background())
	provider.mu.Lock()
	provider.records = nil
	provider.mu.Unlock()

	callTID := trace.TraceID{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f}
	callSID := trace.SpanID{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28}
	callSC := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    callTID,
		SpanID:     callSID,
		TraceFlags: trace.FlagsSampled,
	})
	callCtx, cancel := context.WithTimeout(trace.ContextWithSpanContext(context.Background(), callSC), 3*time.Second)
	defer cancel()

	// 1. Synchronous Handle.Call with diagnostic mode 14 (2 structured log events).
	res, err := h.Call(callCtx, []byte{14, 2})
	if err != nil {
		t.Fatalf("Handle.Call mode 14: %v", err)
	}
	if len(res) < 2 || res[1] != 2 {
		t.Fatalf("unexpected mode 14 response: %v", res)
	}

	// 2. Asynchronous Handle.Submit + Handle.Wait with a distinct OTel SpanContext.
	subTID := trace.TraceID{0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f}
	subSID := trace.SpanID{0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48}
	subSC := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    subTID,
		SpanID:     subSID,
		TraceFlags: trace.FlagsSampled,
	})
	subCtx, subCancel := context.WithTimeout(trace.ContextWithSpanContext(context.Background(), subSC), 3*time.Second)
	defer subCancel()

	ticket, err := h.Submit(subCtx, []byte{14, 2})
	if err != nil {
		t.Fatalf("Handle.Submit mode 14: %v", err)
	}
	if _, err := h.Wait(subCtx, ticket); err != nil {
		t.Fatalf("Handle.Wait mode 14: %v", err)
	}

	drained := bridge.DrainOnce(context.Background())
	if drained < 4 {
		t.Fatalf("DrainOnce returned %d records, want >= 4", drained)
	}

	var callMatches, subMatches int
	for _, entry := range provider.snapshot() {
		body := entry.record.Body().AsString()
		if !strings.Contains(body, "worker log event") {
			continue
		}
		if entry.record.Severity() != log.SeverityInfo {
			t.Errorf("record %q: severity=%v, want INFO", body, entry.record.Severity())
		}
		if entry.attrs["gusset.handle_id"].AsInt64() == 0 {
			t.Errorf("record %q: missing non-zero gusset.handle_id", body)
		}
		if entry.attrs["gusset.ticket"].AsInt64() == 0 {
			t.Errorf("record %q: missing non-zero gusset.ticket", body)
		}
		if !entry.spanCtx.IsValid() {
			t.Errorf("record %q: expected valid OTel SpanContext on emit ctx", body)
			continue
		}
		switch {
		case entry.spanCtx.TraceID() == callTID && entry.spanCtx.SpanID() == callSID:
			callMatches++
		case entry.spanCtx.TraceID() == subTID && entry.spanCtx.SpanID() == subSID:
			if entry.attrs["gusset.ticket"].AsInt64() != int64(ticket) {
				t.Errorf("submit log record ticket=%d, want %d", entry.attrs["gusset.ticket"].AsInt64(), ticket)
			}
			subMatches++
		}
	}
	if callMatches != 2 {
		t.Errorf("matched %d Call records with OTel trace correlation, want 2", callMatches)
	}
	if subMatches != 2 {
		t.Errorf("matched %d Submit records with OTel trace correlation, want 2", subMatches)
	}
}

func TestLogBridge_StartStopPolling(t *testing.T) {
	h, err := gusset.Open(
		gusset.WithPoolSize(1),
		gusset.WithDiagnosticEngine(),
		gussetotel.WithTracing(),
	)
	if err != nil {
		t.Fatalf("gusset.Open: %v", err)
	}
	defer h.Close()

	provider := &memoryLoggerProvider{}
	bridge := gussetotel.NewLogBridge(provider, gussetotel.WithPollInterval(10*time.Millisecond))
	_ = bridge.DrainOnce(context.Background())
	provider.mu.Lock()
	provider.records = nil
	provider.mu.Unlock()

	bridge.Start(context.Background())
	// Idempotent Start.
	bridge.Start(context.Background())

	tid := trace.TraceID{0xaa, 0xbb, 0xcc, 0xdd, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c}
	sid := trace.SpanID{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	if _, err := h.Call(ctx, []byte{14, 3}); err != nil {
		t.Fatalf("Call mode 14: %v", err)
	}

	// Stop performs a final drain and waits for the poller goroutine to exit.
	bridge.Stop()
	// Idempotent Stop.
	bridge.Stop()

	matched := 0
	for _, entry := range provider.snapshot() {
		if entry.spanCtx.TraceID() == tid && entry.spanCtx.SpanID() == sid {
			matched++
		}
	}
	if matched != 3 {
		t.Fatalf("polled %d correlated records, want 3", matched)
	}
}

// TestIsolateWorkerHelper is the subprocess entrypoint for
// TestWithTracing_IsolateSubprocess.
func TestIsolateWorkerHelper(t *testing.T) {
	if os.Getenv("GUSSET_OTEL_ISOLATE_HELPER") != "1" {
		return
	}
	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		os.Exit(2)
	}
	defer h.Close()

	out, err := isolate.ProtocolOut()
	if err != nil {
		os.Exit(3)
	}
	if err := isolate.Serve(os.Stdin, out, h, 1); err != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func TestWithTracing_IsolateSubprocess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestIsolateWorkerHelper$")
	cmd.Env = append(os.Environ(), "GUSSET_OTEL_ISOLATE_HELPER=1")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	proc, err := isolate.Start(ctx, cmd, isolate.WithTraceExtractor(gussetotel.ExtractTrace))
	if err != nil {
		t.Fatalf("isolate.Start: %v", err)
	}
	defer proc.Close()

	tid := trace.TraceID{0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x5b, 0x5c, 0x5d, 0x5e, 0x5f}
	sid := trace.SpanID{0x61, 0x62, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
	})
	callCtx := trace.ContextWithSpanContext(ctx, sc)

	// Mode 14 runs in the subprocess with the extracted trace_id and span_id.
	out, err := proc.Call(callCtx, []byte{14, 1})
	if err != nil {
		t.Fatalf("isolate proc.Call: %v", err)
	}
	if len(out) < 2 || out[1] != 1 {
		t.Fatalf("unexpected isolate mode 14 response: %v", out)
	}
}
