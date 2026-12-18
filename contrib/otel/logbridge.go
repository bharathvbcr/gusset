package otel

import (
	"context"
	"sync"
	"time"

	"github.com/bharathvbcr/gusset"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/noop"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultPollInterval = 100 * time.Millisecond
	defaultBufferSize   = 64 << 10 // 64 KiB, matching Rust LOG_RING_CAPACITY
	defaultLoggerName   = "github.com/bharathvbcr/gusset"
)

// LogBridgeOption configures a [LogBridge].
type LogBridgeOption func(*logBridgeConfig)

type logBridgeConfig struct {
	pollInterval time.Duration
	bufferSize   int
	loggerName   string
}

// WithPollInterval sets how frequently [LogBridge.Start] polls the Rust log
// ring for new binary-framed records. Non-positive values are ignored.
func WithPollInterval(d time.Duration) LogBridgeOption {
	return func(c *logBridgeConfig) {
		if d > 0 {
			c.pollInterval = d
		}
	}
}

// WithBufferSize sets the size in bytes of the reusable scratch buffer used by
// [LogBridge] to drain binary log frames. Defaults to 64 KiB (the full Rust log
// ring capacity). Values smaller than 256 bytes are clamped to 256 bytes.
func WithBufferSize(n int) LogBridgeOption {
	return func(c *logBridgeConfig) {
		if n > 0 {
			if n < 256 {
				n = 256
			}
			c.bufferSize = n
		}
	}
}

// WithLoggerName sets the OpenTelemetry instrumentation scope name used when
// obtaining a [log.Logger] from the [log.LoggerProvider].
func WithLoggerName(name string) LogBridgeOption {
	return func(c *logBridgeConfig) {
		if name != "" {
			c.loggerName = name
		}
	}
}

// LogBridge drains binary-framed diagnostic log records from Gusset's Rust log
// ring using a single reusable buffer and emits them as OpenTelemetry log
// records with trace/span correlation and structured attributes.
type LogBridge struct {
	logger       log.Logger
	pollInterval time.Duration

	drainMu sync.Mutex
	buf     []byte

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	done        chan struct{}
	running     bool
}

// NewLogBridge creates a [LogBridge] that emits decoded [gusset.LogRecord]
// entries to provider. If provider is nil, a no-op logger provider is used.
func NewLogBridge(provider log.LoggerProvider, opts ...LogBridgeOption) *LogBridge {
	cfg := logBridgeConfig{
		pollInterval: defaultPollInterval,
		bufferSize:   defaultBufferSize,
		loggerName:   defaultLoggerName,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if provider == nil {
		provider = noop.NewLoggerProvider()
	}
	return &LogBridge{
		logger:       provider.Logger(cfg.loggerName),
		pollInterval: cfg.pollInterval,
		buf:          make([]byte, cfg.bufferSize),
	}
}

// DrainOnce drains all currently queued binary log records from the Rust log
// ring and emits each as an OpenTelemetry log record. It returns the total
// number of records emitted.
func (b *LogBridge) DrainOnce(ctx context.Context) int {
	if ctx == nil {
		ctx = context.Background()
	}
	b.drainMu.Lock()
	defer b.drainMu.Unlock()

	total := 0
	for {
		n := gusset.DrainLogRecords(b.buf, func(rec gusset.LogRecord) {
			b.emitRecord(ctx, rec)
		})
		if n == 0 {
			break
		}
		total += n
	}
	return total
}

func (b *LogBridge) emitRecord(baseCtx context.Context, rec gusset.LogRecord) {
	var orec log.Record
	if rec.TimestampNS != 0 {
		orec.SetTimestamp(time.Unix(0, int64(rec.TimestampNS)))
	}
	orec.SetObservedTimestamp(time.Now())
	sev, sevText := mapLogLevel(rec.Level)
	orec.SetSeverity(sev)
	orec.SetSeverityText(sevText)
	orec.SetBody(attribute.StringValue(string(rec.Message)))

	var attrs [4]attribute.KeyValue
	nAttrs := 0
	if rec.HandleID != 0 {
		attrs[nAttrs] = attribute.Int64("gusset.handle_id", int64(rec.HandleID))
		nAttrs++
	}
	if rec.Ticket != 0 {
		attrs[nAttrs] = attribute.Int64("gusset.ticket", int64(rec.Ticket))
		nAttrs++
	}
	if rec.Opcode != 0 {
		attrs[nAttrs] = attribute.Int64("gusset.opcode", int64(rec.Opcode))
		nAttrs++
	}
	if rec.Truncated() {
		attrs[nAttrs] = attribute.Bool("gusset.truncated", true)
		nAttrs++
	}
	if nAttrs > 0 {
		orec.AddAttributes(attrs[:nAttrs]...)
	}

	emitCtx := baseCtx
	if rec.HasTrace() {
		sc := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    trace.TraceID(rec.TraceID),
			SpanID:     trace.SpanID(rec.SpanID),
			TraceFlags: trace.FlagsSampled,
			Remote:     true,
		})
		if sc.IsValid() {
			emitCtx = trace.ContextWithSpanContext(baseCtx, sc)
		}
	}
	b.logger.Emit(emitCtx, orec)
}

func mapLogLevel(lvl gusset.LogLevel) (log.Severity, string) {
	switch lvl {
	case gusset.LogLevelDebug:
		return log.SeverityDebug, "DEBUG"
	case gusset.LogLevelInfo:
		return log.SeverityInfo, "INFO"
	case gusset.LogLevelWarn:
		return log.SeverityWarn, "WARN"
	case gusset.LogLevelError:
		return log.SeverityError, "ERROR"
	default:
		return log.SeverityUndefined, "UNKNOWN"
	}
}

// Start begins background polling of the Rust log ring at the configured poll
// interval until ctx is cancelled or [LogBridge.Stop] is called. Calling Start
// on an already-running bridge is a no-op.
func (b *LogBridge) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	b.lifecycleMu.Lock()
	if b.running {
		b.lifecycleMu.Unlock()
		return
	}
	pollCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	b.cancel = cancel
	b.done = done
	b.running = true
	b.lifecycleMu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(b.pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pollCtx.Done():
				// Final drain using a live background context so queued records
				// are not dropped on shutdown.
				b.DrainOnce(context.Background())
				return
			case <-ticker.C:
				b.DrainOnce(pollCtx)
			}
		}
	}()
}

// Stop halts background polling started by [LogBridge.Start], performs a final
// drain, and waits for the polling goroutine to exit. Calling Stop on a bridge
// that is not running is a no-op.
func (b *LogBridge) Stop() {
	b.lifecycleMu.Lock()
	if !b.running {
		b.lifecycleMu.Unlock()
		return
	}
	cancel := b.cancel
	done := b.done
	b.running = false
	b.cancel = nil
	b.done = nil
	b.lifecycleMu.Unlock()

	cancel()
	<-done
}
