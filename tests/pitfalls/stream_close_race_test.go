package pitfalls_test

import (
	"context"
	"encoding/binary"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// TestPitfall_StreamCloseRaceNoLeaks races active Stream.Next / NextBuffer
// pulls against concurrent Stream.Close and Handle.Close under -race and GOGC=1,
// verifying zero hangs, zero goroutine leaks, and zero Rust buffer leaks.
func TestPitfall_StreamCloseRaceNoLeaks(t *testing.T) {
	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()
	baseLive := gusset.Stats().LiveBytes

	const iterations = 16
	for iter := 0; iter < iterations; iter++ {
		h, err := gusset.Open(
			gusset.WithPoolSize(4),
			gusset.WithMaxInFlight(32),
			gusset.WithDiagnosticEngine(),
		)
		if err != nil {
			t.Fatalf("iter %d Open: %v", iter, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)

		// Open 4 streams: 2 fast large-chunk (16 KiB BufferAlloc) and 2 slow (mode 2).
		streams := make([]*gusset.Stream, 0, 4)
		largeReq := make([]byte, 7)
		largeReq[0] = 0
		binary.LittleEndian.PutUint16(largeReq[1:3], 50)
		binary.LittleEndian.PutUint32(largeReq[3:7], 16*1024)

		slowReq := make([]byte, 9)
		slowReq[0] = 2
		binary.LittleEndian.PutUint16(slowReq[1:3], 50)
		binary.LittleEndian.PutUint32(slowReq[3:7], 16)
		binary.LittleEndian.PutUint16(slowReq[7:9], 500) // 500ms per chunk

		for i := 0; i < 2; i++ {
			st, err := h.Stream(ctx, largeReq)
			if err != nil {
				cancel()
				_ = h.Close()
				t.Fatalf("iter %d Stream(large %d): %v", iter, i, err)
			}
			streams = append(streams, st)
		}
		for i := 0; i < 2; i++ {
			st, err := h.Stream(ctx, slowReq)
			if err != nil {
				cancel()
				_ = h.Close()
				t.Fatalf("iter %d Stream(slow %d): %v", iter, i, err)
			}
			streams = append(streams, st)
		}

		var wg sync.WaitGroup
		for idx, st := range streams {
			wg.Add(1)
			go func(i int, s *gusset.Stream) {
				defer wg.Done()
				for step := 0; step < 8; step++ {
					if i%2 == 0 {
						buf, err := s.NextBuffer(ctx)
						if buf != nil {
							_ = buf.Free()
						}
						if err != nil {
							return
						}
					} else {
						if _, err := s.Next(ctx); err != nil {
							return
						}
					}
				}
			}(idx, st)
		}

		// Race Stream.Close on half the streams and Handle.Close on all of them.
		time.Sleep(5 * time.Millisecond)
		_ = streams[0].Close()
		_ = streams[2].Close()
		if err := h.Close(); err != nil {
			cancel()
			wg.Wait()
			t.Fatalf("iter %d Handle.Close: %v", iter, err)
		}
		cancel()
		wg.Wait()

		for _, st := range streams {
			_ = st.Close()
		}
	}

	// Let GC cleanups and goroutines settle.
	for i := 0; i < 5; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}

	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+8 {
		t.Fatalf("goroutine leak after stream close races: base=%d after=%d", baseGoroutines, afterGoroutines)
	}

	afterLive := gusset.Stats().LiveBytes
	// Allow small constant overhead from the lazily-started diagnostic async runtime,
	// but no unbounded leak proportional to 16 iterations * 16 KiB buffers.
	if afterLive > baseLive+64*1024 {
		t.Fatalf("Rust LiveBytes leak after stream close races: base=%d after=%d", baseLive, afterLive)
	}
}
