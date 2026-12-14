package shutdown_test

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// TestShutdown_CancelsAndDropsActiveStreams verifies that gusset.Shutdown
// cancels in-flight stream pulls, drops all live streams cleanly within the
// drain budget, and refuses new streams afterwards.
func TestShutdown_CancelsAndDropsActiveStreams(t *testing.T) {
	if alreadyShutDown(t) {
		runInFreshProcess(t, "TestShutdown_CancelsAndDropsActiveStreams")
		return
	}

	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithMaxInFlight(16),
		gusset.WithDiagnosticEngine(),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Open 2 slow streams (mode 2, 5s per chunk) and 1 idle stream.
	slowReq := make([]byte, 9)
	slowReq[0] = 2
	binary.LittleEndian.PutUint16(slowReq[1:3], 50)
	binary.LittleEndian.PutUint32(slowReq[3:7], 16)
	binary.LittleEndian.PutUint16(slowReq[7:9], 5000)

	idleReq := make([]byte, 7)
	idleReq[0] = 0
	binary.LittleEndian.PutUint16(idleReq[1:3], 5)
	binary.LittleEndian.PutUint32(idleReq[3:7], 64)

	idleStream, err := h.Stream(ctx, idleReq)
	if err != nil {
		t.Fatalf("open idle stream: %v", err)
	}
	defer idleStream.Close()

	activeStreams := make([]*gusset.Stream, 0, 2)
	for i := 0; i < 2; i++ {
		st, err := h.Stream(ctx, slowReq)
		if err != nil {
			t.Fatalf("open slow stream %d: %v", i, err)
		}
		defer st.Close()
		activeStreams = append(activeStreams, st)
	}

	var wg sync.WaitGroup
	pullErrs := make(chan error, len(activeStreams))
	for _, st := range activeStreams {
		wg.Add(1)
		go func(s *gusset.Stream) {
			defer wg.Done()
			_, err := s.Next(ctx)
			pullErrs <- err
		}(st)
	}

	time.Sleep(30 * time.Millisecond)

	start := time.Now()
	if err := gusset.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("Shutdown with active streams failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Shutdown with active streams took %v (expected prompt cancel)", elapsed)
	}

	wg.Wait()
	close(pullErrs)
	for err := range pullErrs {
		if err == nil {
			t.Fatal("expected error from active stream pull during Shutdown, got nil")
		}
		if !errors.Is(err, gusset.ErrShutdown) {
			t.Fatalf("expected ErrShutdown from active stream pull, got %v", err)
		}
	}

	// New streams must be refused after Shutdown.
	if _, err := h.Stream(ctx, idleReq); !errors.Is(err, gusset.ErrShutdown) {
		t.Fatalf("expected ErrShutdown opening stream after Shutdown, got %v", err)
	}
}
