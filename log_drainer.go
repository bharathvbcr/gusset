package gusset

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"time"
)

// logDrainerBufSize matches Rust's 64 KiB LOG_RING_CAPACITY so a single
// DrainLogs call can empty the entire ring without per-poll heap allocations.
const logDrainerBufSize = 65536

// optUint64 decodes an optional JSON uint64 without allocating a heap pointer.
type optUint64 struct {
	v   uint64
	set bool
}

func (o *optUint64) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		o.v, o.set = 0, false
		return nil
	}
	v, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil {
		return err
	}
	o.v, o.set = v, true
	return nil
}

// optUint32 decodes an optional JSON uint32 without allocating a heap pointer.
type optUint32 struct {
	v   uint32
	set bool
}

func (o *optUint32) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		o.v, o.set = 0, false
		return nil
	}
	v, err := strconv.ParseUint(string(b), 10, 32)
	if err != nil {
		return err
	}
	o.v, o.set = uint32(v), true
	return nil
}

type rustLogRecord struct {
	TsNS     int64     `json:"ts_ns"`
	Level    string    `json:"level"`
	Msg      string    `json:"msg"`
	TraceID  string    `json:"trace_id"`
	SpanID   string    `json:"span_id"`
	HandleID optUint64 `json:"handle_id"`
	Opcode   optUint32 `json:"opcode"`
	Ticket   optUint64 `json:"ticket"`
}

// LogDrainer polls Gusset's Rust log ring using a fixed reusable buffer,
// parses JSONL records emitted by the runtime, and forwards structured
// [slog.Record] entries to a caller-supplied [slog.Handler].
//
// Plain-text or truncated lines that are not valid JSON objects are forwarded
// cleanly as raw messages at [slog.LevelInfo].
type LogDrainer struct {
	handler slog.Handler
	drainFn func([]byte) int

	mu    sync.Mutex
	buf   []byte
	entry rustLogRecord

	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

// NewLogDrainer creates a [LogDrainer] that forwards drained Rust diagnostics
// to handler. If handler is nil, slog.Default().Handler() is used.
//
// When interval > 0, a background goroutine polls [DrainLogs] on that cadence
// until [LogDrainer.Close] is called. When interval <= 0, no background
// goroutine is started and callers drive draining via [LogDrainer.Flush] and
// [LogDrainer.Close].
func NewLogDrainer(handler slog.Handler, interval time.Duration) *LogDrainer {
	return newLogDrainer(handler, interval, DrainLogs)
}

func newLogDrainer(handler slog.Handler, interval time.Duration, drainFn func([]byte) int) *LogDrainer {
	if handler == nil {
		handler = slog.Default().Handler()
	}
	if drainFn == nil {
		drainFn = DrainLogs
	}
	d := &LogDrainer{
		handler: handler,
		drainFn: drainFn,
		buf:     make([]byte, logDrainerBufSize),
	}
	if interval > 0 {
		d.stopCh = make(chan struct{})
		d.doneCh = make(chan struct{})
		go d.run(interval)
	}
	return d
}

func (d *LogDrainer) run(interval time.Duration) {
	defer close(d.doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			d.Flush()
		case <-d.stopCh:
			return
		}
	}
}

// Flush drains all currently buffered lines from the Rust log ring and
// forwards them to the configured [slog.Handler]. It returns the number of
// log lines emitted.
//
// When the ring is empty, Flush performs zero heap allocations.
func (d *LogDrainer) Flush() int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.flushLocked()
}

func (d *LogDrainer) flushLocked() int {
	total := 0
	for {
		n := d.drainFn(d.buf)
		if n <= 0 {
			return total
		}
		if n > len(d.buf) {
			n = len(d.buf)
		}
		total += d.emitChunk(d.buf[:n])
	}
}

func (d *LogDrainer) emitChunk(chunk []byte) int {
	emitted := 0
	for len(chunk) > 0 {
		var line []byte
		if idx := bytes.IndexByte(chunk, '\n'); idx >= 0 {
			line = chunk[:idx]
			chunk = chunk[idx+1:]
		} else {
			line = chunk
			chunk = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			continue
		}
		d.emitLine(line)
		emitted++
	}
	return emitted
}

func (d *LogDrainer) emitLine(line []byte) {
	ctx := context.Background()
	if line[0] == '{' {
		d.entry = rustLogRecord{}
		if err := json.Unmarshal(line, &d.entry); err == nil {
			level := parseRustLogLevel(d.entry.Level)
			if !d.handler.Enabled(ctx, level) {
				return
			}
			ts := time.Now()
			if d.entry.TsNS > 0 {
				ts = time.Unix(0, d.entry.TsNS)
			}
			rec := slog.NewRecord(ts, level, d.entry.Msg, 0)
			var attrs [5]slog.Attr
			n := 0
			if d.entry.TraceID != "" {
				attrs[n] = slog.String("trace_id", d.entry.TraceID)
				n++
			}
			if d.entry.SpanID != "" {
				attrs[n] = slog.String("span_id", d.entry.SpanID)
				n++
			}
			if d.entry.HandleID.set {
				attrs[n] = slog.Uint64("handle_id", d.entry.HandleID.v)
				n++
			}
			if d.entry.Opcode.set {
				attrs[n] = slog.Uint64("opcode", uint64(d.entry.Opcode.v))
				n++
			}
			if d.entry.Ticket.set {
				attrs[n] = slog.Uint64("ticket", d.entry.Ticket.v)
				n++
			}
			if n > 0 {
				rec.AddAttrs(attrs[:n]...)
			}
			_ = d.handler.Handle(ctx, rec)
			return
		}
	}

	if !d.handler.Enabled(ctx, slog.LevelInfo) {
		return
	}
	rec := slog.NewRecord(time.Now(), slog.LevelInfo, string(line), 0)
	_ = d.handler.Handle(ctx, rec)
}

func parseRustLogLevel(s string) slog.Level {
	switch s {
	case "DEBUG":
		return slog.LevelDebug
	case "INFO":
		return slog.LevelInfo
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Close stops the background polling goroutine (if any) and flushes any
// remaining buffered log records. Calling Close more than once is safe.
func (d *LogDrainer) Close() error {
	if d == nil {
		return nil
	}
	d.closeOnce.Do(func() {
		if d.stopCh != nil {
			close(d.stopCh)
			<-d.doneCh
		}
		d.Flush()
	})
	return nil
}
