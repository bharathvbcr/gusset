//go:build gusset_uniffi_engine

package uniffi_bindgen_go_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/gusset"
	uniffi "github.com/bharathvbcr/gusset/examples/uniffi_bindgen_go"
)

var benchRegisterOnce sync.Once

func registerForBench(b *testing.B) {
	b.Helper()
	var regErr error
	benchRegisterOnce.Do(func() {
		if compiledEngineRegistered.CompareAndSwap(false, true) {
			regErr = uniffi.RegisterCompiledEngine(compiledEngineOpcode)
		}
	})
	if regErr != nil {
		b.Fatalf("RegisterCompiledEngine: %v", regErr)
	}
}

func benchRawCall(b *testing.B, size int) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer h.Close()

	payload := make([]byte, size)
	payload[0] = 0 // diagnostic echo
	ctx := context.Background()

	b.ReportAllocs()
	b.SetBytes(int64(size))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := h.Call(ctx, payload)
		if err != nil {
			b.Fatalf("Call(%dB): %v", size, err)
		}
		if len(res) != size {
			b.Fatalf("len=%d, want %d", len(res), size)
		}
	}
}

func benchManualCallBuffer(b *testing.B, size int) {
	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer h.Close()

	inBuf, err := h.NewBuffer(size)
	if err != nil {
		b.Fatalf("NewBuffer(%dB): %v", size, err)
	}
	defer inBuf.Free()
	data := inBuf.Bytes()
	data[0] = 0 // diagnostic echo
	ctx := context.Background()

	b.ReportAllocs()
	b.SetBytes(int64(size))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		outBuf, err := h.CallBuffer(ctx, inBuf)
		if err != nil {
			b.Fatalf("CallBuffer(%dB): %v", size, err)
		}
		if len(outBuf.Bytes()) != size {
			_ = outBuf.Free()
			b.Fatalf("len=%d, want %d", len(outBuf.Bytes()), size)
		}
		if err := outBuf.Free(); err != nil {
			b.Fatalf("Free: %v", err)
		}
	}
}

func benchUniFFITyped(b *testing.B, wireSize int) {
	registerForBench(b)

	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithOpcode(compiledEngineOpcode))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer h.Close()

	client := uniffi.NewClient(uniffi.NewGussetTransport(h))
	textLen := wireSize - 7
	req := uniffi.TextTransformRequest{
		Text:        strings.Repeat("a", textLen),
		ToUppercase: false,
		Reverse:     false,
	}
	ctx := context.Background()

	b.ReportAllocs()
	b.SetBytes(int64(wireSize))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := client.TransformText(ctx, req)
		if err != nil {
			b.Fatalf("TransformText(%dB): %v", wireSize, err)
		}
		if int(resp.Length) != textLen {
			b.Fatalf("len=%d, want %d", resp.Length, textLen)
		}
	}
}

func BenchmarkRawCall_64B(b *testing.B)            { benchRawCall(b, 64) }
func BenchmarkUniFFIGusset_64B(b *testing.B)       { benchUniFFITyped(b, 64) }
func BenchmarkRawCall_4KiB(b *testing.B)           { benchRawCall(b, 4096) }
func BenchmarkUniFFIGusset_4KiB(b *testing.B)      { benchUniFFITyped(b, 4096) }
func BenchmarkManualCallBuffer_64KiB(b *testing.B) { benchManualCallBuffer(b, 64*1024) }
func BenchmarkUniFFIGusset_64KiB(b *testing.B)     { benchUniFFITyped(b, 64*1024) }
func BenchmarkManualCallBuffer_1MiB(b *testing.B)  { benchManualCallBuffer(b, 1024*1024) }
func BenchmarkUniFFIGusset_1MiB(b *testing.B)      { benchUniFFITyped(b, 1024*1024) }
