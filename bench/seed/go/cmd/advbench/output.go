package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// jsonlWriter streams JSON lines to disk with a fixed-size buffer flushed on
// every write so long-horizon soak runs never accumulate telemetry in memory.
type jsonlWriter struct {
	mu  sync.Mutex
	f   *os.File
	bw  *bufio.Writer
	enc *json.Encoder
}

const jsonlBufSize = 16 * 1024 // fixed 16 KiB buffer

func newJSONLWriter(path string) (*jsonlWriter, error) {
	if path == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create jsonl dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open jsonl file: %w", err)
	}
	bw := bufio.NewWriterSize(f, jsonlBufSize)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	return &jsonlWriter{f: f, bw: bw, enc: enc}, nil
}

func (w *jsonlWriter) Write(v any) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.enc.Encode(v); err != nil {
		return err
	}
	return w.bw.Flush()
}

func (w *jsonlWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	ferr := w.bw.Flush()
	cerr := w.f.Close()
	if ferr != nil {
		return ferr
	}
	return cerr
}

// benchMetric is a single (value, unit) pair on a Go benchmark line.
type benchMetric struct {
	Value float64
	Unit  string
}

// benchWriter emits Go-testing / benchstat-compatible output lines.
type benchWriter struct {
	w         io.Writer
	closer    io.Closer
	headerSet bool
}

func newBenchWriter(path string) (*benchWriter, error) {
	if path == "" {
		return &benchWriter{w: os.Stdout}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create benchstat dir: %w", err)
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create benchstat file: %w", err)
	}
	return &benchWriter{w: f, closer: f}, nil
}

func (b *benchWriter) WriteHeader() error {
	if b.headerSet {
		return nil
	}
	b.headerSet = true
	_, err := fmt.Fprintf(b.w, "goos: %s\ngoarch: %s\npkg: ffibench/cmd/advbench\n", runtime.GOOS, runtime.GOARCH)
	return err
}

func (b *benchWriter) WriteRow(name string, iters int64, metrics ...benchMetric) error {
	if err := b.WriteHeader(); err != nil {
		return err
	}
	if iters < 1 {
		iters = 1
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s-%d\t%d", name, runtime.GOMAXPROCS(0), iters)
	for _, m := range metrics {
		fmt.Fprintf(&sb, "\t%.4g %s", m.Value, m.Unit)
	}
	sb.WriteByte('\n')
	_, err := io.WriteString(b.w, sb.String())
	return err
}

func (b *benchWriter) Close() error {
	if b.closer != nil {
		return b.closer.Close()
	}
	return nil
}

func defaultPoolSize(requested int) int {
	if requested > 0 {
		return requested
	}
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		return 1
	}
	return n
}
