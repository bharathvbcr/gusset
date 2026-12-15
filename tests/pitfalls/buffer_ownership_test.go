package pitfalls_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/tests/internal/livebytes"
)

// TestPitfall_BufferOwnership_StagingBufferRejectedAtCompileTimeAndSubmit pins
// that a writable *StagingBuffer cannot be submitted to Rust:
//   - Handle.CallBuffer rejects *StagingBuffer at compile time (signature takes *SealedBuffer).
//   - Handle.Submit rejects *StagingBuffer at runtime with ErrBadArg.
func TestPitfall_BufferOwnership_StagingBufferRejectedAtCompileTimeAndSubmit(t *testing.T) {
	// 1. Compile-time check: a Go file passing *gusset.StagingBuffer to CallBuffer
	// must fail type checking.
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	tmpDir := t.TempDir()
	goMod := "module example.com/stagingcheck\n\ngo 1.24\n\nrequire github.com/bharathvbcr/gusset v0.0.0\n\nreplace github.com/bharathvbcr/gusset => " + repoRoot + "\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	badSrc := `package main

import (
	"context"
	"github.com/bharathvbcr/gusset"
)

func main() {
	var h *gusset.Handle
	var s *gusset.StagingBuffer
	_, _ = h.CallBuffer(context.Background(), s)
}
`
	if err := os.WriteFile(filepath.Join(tmpDir, "main.go"), []byte(badSrc), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	cmd := exec.Command("go", "build", "-mod=mod", ".")
	cmd.Dir = tmpDir
	out, buildErr := cmd.CombinedOutput()
	if buildErr == nil {
		t.Fatalf("expected compile failure when passing *StagingBuffer to CallBuffer, but build succeeded")
	}
	if !strings.Contains(string(out), "StagingBuffer") || !strings.Contains(string(out), "SealedBuffer") {
		t.Fatalf("expected type mismatch mentioning StagingBuffer and SealedBuffer, got:\n%s", string(out))
	}

	// 2. Runtime check: Handle.Submit refuses *StagingBuffer.
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	staging, err := h.NewStagingBuffer(128)
	if err != nil {
		t.Fatalf("NewStagingBuffer failed: %v", err)
	}
	defer staging.Free()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.Submit(ctx, staging); err == nil || !strings.Contains(err.Error(), "SealedBuffer") {
		t.Fatalf("Submit(*StagingBuffer): got %v, want error mentioning *SealedBuffer", err)
	}
}

// TestPitfall_BufferOwnership_SealInvalidatesStagingBuffer pins that Seal()
// transfers ownership to *SealedBuffer, invalidates *StagingBuffer for further
// Write/Seal, and makes StagingBuffer.Free() a harmless no-op that does not
// disturb the sealed buffer or its budget charge.
func TestPitfall_BufferOwnership_SealInvalidatesStagingBuffer(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	const bufSize = 8192
	h, err := gusset.Open(
		gusset.WithPoolSize(2),
		gusset.WithDiagnosticEngine(),
		gusset.WithBufferBudget(bufSize),
	)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	staging, err := h.NewStagingBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewStagingBuffer failed: %v", err)
	}
	wantID := staging.ID()
	if wantID == 0 {
		t.Fatal("expected non-zero Rust buffer ID")
	}
	if err := staging.Write(func(b []byte) error {
		for i := range b {
			b[i] = byte(i ^ 0xA5)
		}
		return nil
	}); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	sealed, err := staging.Seal()
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if sealed.ID() != wantID {
		t.Fatalf("sealed ID = %d, want %d", sealed.ID(), wantID)
	}
	if staging.ID() != 0 {
		t.Fatalf("staging ID after Seal = %d, want 0", staging.ID())
	}

	// Post-Seal Write and Seal must return ErrBufferSealed.
	if err := staging.Write(func(b []byte) error {
		t.Fatal("Write callback must not run after Seal")
		return nil
	}); !errors.Is(err, gusset.ErrBufferSealed) {
		t.Fatalf("Write after Seal: got %v, want ErrBufferSealed", err)
	}
	if _, err := staging.Seal(); !errors.Is(err, gusset.ErrBufferSealed) {
		t.Fatalf("second Seal: got %v, want ErrBufferSealed", err)
	}

	// StagingBuffer.Free() after Seal is a no-op and must not release budget or memory.
	if err := staging.Free(); err != nil {
		t.Fatalf("StagingBuffer.Free after Seal returned error: %v", err)
	}
	if _, err := h.NewStagingBuffer(1); !errors.Is(err, gusset.ErrBufferBudget) {
		t.Fatalf("budget must still be charged to sealed buffer, got: %v", err)
	}

	// SealedBuffer still holds the intact bytes.
	if err := sealed.Read(func(b []byte) error {
		if len(b) != bufSize {
			t.Fatalf("sealed len = %d, want %d", len(b), bufSize)
		}
		for i, v := range b {
			if v != byte(i^0xA5) {
				t.Fatalf("byte %d = %#x, want %#x", i, v, byte(i^0xA5))
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("sealed.Read failed: %v", err)
	}

	if err := sealed.Free(); err != nil {
		t.Fatalf("sealed.Free failed: %v", err)
	}
	if live, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("LiveBytes leaked: base=%d, live=%d", baseLive, live)
	}
}

// TestPitfall_BufferOwnership_ReadKeepAliveAndBorrowGuard pins:
//  1. SealedBuffer.Read keeps the buffer reachable across aggressive GC (GOGC=1).
//  2. Concurrent/re-entrant Free() and Unseal() during Read return ErrBufferBorrowed.
//  3. Multiple goroutines may Read a SealedBuffer concurrently.
//  4. Concurrent/re-entrant Write(), Seal(), and Free() during StagingBuffer.Write
//     return ErrBufferBorrowed.
func TestPitfall_BufferOwnership_ReadKeepAliveAndBorrowGuard(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	// Part 1: StagingBuffer.Write borrow guard.
	staging, err := h.NewStagingBuffer(4096)
	if err != nil {
		t.Fatalf("NewStagingBuffer failed: %v", err)
	}
	if err := staging.Write(func(b []byte) error {
		if err := staging.Write(func([]byte) error { return nil }); !errors.Is(err, gusset.ErrBufferBorrowed) {
			t.Fatalf("re-entrant Write: got %v, want ErrBufferBorrowed", err)
		}
		if _, err := staging.Seal(); !errors.Is(err, gusset.ErrBufferBorrowed) {
			t.Fatalf("Seal during Write: got %v, want ErrBufferBorrowed", err)
		}
		if err := staging.Free(); !errors.Is(err, gusset.ErrBufferBorrowed) {
			t.Fatalf("Free during Write: got %v, want ErrBufferBorrowed", err)
		}
		for i := range b {
			b[i] = byte(i)
		}
		return nil
	}); err != nil {
		t.Fatalf("staging.Write failed: %v", err)
	}

	sealed, err := staging.Seal()
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}

	// Part 2: SealedBuffer.Read borrow guard + concurrent shared readers.
	entered := make(chan struct{})
	release := make(chan struct{})
	var readerWg sync.WaitGroup
	readerWg.Add(1)
	go func() {
		defer readerWg.Done()
		if err := sealed.Read(func(b []byte) error {
			close(entered)
			<-release
			if len(b) != 4096 || b[123] != 123 {
				t.Errorf("unexpected sealed bytes")
			}
			return nil
		}); err != nil {
			t.Errorf("sealed.Read failed: %v", err)
		}
	}()

	<-entered
	// Re-entrant/concurrent Free and Unseal must fail with ErrBufferBorrowed.
	if err := sealed.Free(); !errors.Is(err, gusset.ErrBufferBorrowed) {
		t.Fatalf("Free during Read: got %v, want ErrBufferBorrowed", err)
	}
	if _, err := sealed.Unseal(); !errors.Is(err, gusset.ErrBufferBorrowed) {
		t.Fatalf("Unseal during Read: got %v, want ErrBufferBorrowed", err)
	}
	// Concurrent shared Read must succeed while another Read is active.
	if err := sealed.Read(func(b []byte) error {
		if len(b) != 4096 || b[200] != 200 {
			t.Fatalf("concurrent Read saw wrong data")
		}
		return nil
	}); err != nil {
		t.Fatalf("concurrent Read failed: %v", err)
	}
	close(release)
	readerWg.Wait()

	// After all Reads return, Free succeeds.
	if err := sealed.Free(); err != nil {
		t.Fatalf("Free after Read returned error: %v", err)
	}

	// Part 3: Read keeps buffer reachable even if the caller holds no other
	// reference and forces GC inside the callback.
	makeAndRead := func() error {
		st, err := h.NewStagingBuffer(8192)
		if err != nil {
			return err
		}
		if err := st.Write(func(b []byte) error {
			for i := range b {
				b[i] = 0x5C
			}
			return nil
		}); err != nil {
			_ = st.Free()
			return err
		}
		sb, err := st.Seal()
		if err != nil {
			_ = st.Free()
			return err
		}
		// Drop st and call Read directly; sb is only kept alive by Read's KeepAlive.
		st = nil
		err = sb.Read(func(b []byte) error {
			for i := 0; i < 5; i++ {
				runtime.GC()
				runtime.Gosched()
			}
			for i, v := range b {
				if v != 0x5C {
					t.Errorf("byte %d corrupted during GC: got %#x", i, v)
					break
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		return sb.Free()
	}
	if err := makeAndRead(); err != nil {
		t.Fatalf("makeAndRead failed: %v", err)
	}

	if live, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("LiveBytes leaked: base=%d, live=%d", baseLive, live)
	}
}

// TestPitfall_BufferOwnership_InFlightAndAbandonedJobBlocksUnsealAndFree pins
// that while a Rust job (including one whose Wait timed out / was abandoned)
// still borrows a *SealedBuffer, both Unseal() and Free() return ErrBufferInFlight
// and leave the buffer intact. Once drainPipe delivers the completion, Unseal()
// succeeds and returns a reusable writable *StagingBuffer.
func TestPitfall_BufferOwnership_InFlightAndAbandonedJobBlocksUnsealAndFree(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	const bufSize = 8192
	staging, err := h.NewStagingBuffer(bufSize)
	if err != nil {
		t.Fatalf("NewStagingBuffer failed: %v", err)
	}
	origID := staging.ID()

	// Diagnostic mode 9: non-cooperative sleep for 150ms (15 * 10ms), then echo tail.
	if err := staging.Write(func(b []byte) error {
		b[0] = 9
		b[1] = 15 // 150ms
		b[2] = 0  // echo
		for i := 3; i < len(b); i++ {
			b[i] = 0x11
		}
		return nil
	}); err != nil {
		_ = staging.Free()
		t.Fatalf("Write failed: %v", err)
	}

	sealed, err := staging.Seal()
	if err != nil {
		_ = staging.Free()
		t.Fatalf("Seal failed: %v", err)
	}

	submitCtx, submitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer submitCancel()
	ticket, err := h.Submit(submitCtx, sealed)
	if err != nil {
		_ = sealed.Free()
		t.Fatalf("Submit failed: %v", err)
	}

	// Abandon the ticket by timing out Wait well before the 150ms Rust job completes.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, waitErr := h.Wait(shortCtx, ticket)
	shortCancel()
	if !errors.Is(waitErr, context.DeadlineExceeded) {
		_ = sealed.Free()
		t.Fatalf("expected DeadlineExceeded on abandoned Wait, got %v", waitErr)
	}

	// The Rust worker is still running the abandoned job; Unseal and Free must refuse.
	if _, err := sealed.Unseal(); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("Unseal while abandoned job in flight: got %v, want ErrBufferInFlight", err)
	}
	if err := sealed.Free(); !errors.Is(err, gusset.ErrBufferInFlight) {
		t.Fatalf("Free while abandoned job in flight: got %v, want ErrBufferInFlight", err)
	}

	// SealedBuffer must remain intact and readable after refused Unseal/Free.
	if err := sealed.Read(func(b []byte) error {
		if b[3] != 0x11 {
			t.Fatalf("sealed buffer corrupted after refused Unseal/Free: b[3]=%#x", b[3])
		}
		return nil
	}); err != nil {
		t.Fatalf("Read after refused Unseal/Free failed: %v", err)
	}

	// Poll Unseal until the abandoned 150ms job completes and drainPipe delivers it.
	var reused *gusset.StagingBuffer
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := sealed.Unseal()
		if err == nil {
			reused = st
			break
		}
		if !errors.Is(err, gusset.ErrBufferInFlight) {
			t.Fatalf("unexpected Unseal error: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if reused == nil {
		t.Fatal("Unseal did not succeed after abandoned job completed")
	}
	if reused.ID() != origID {
		t.Fatalf("reused StagingBuffer ID = %d, want %d (same allocation)", reused.ID(), origID)
	}

	// Write a new payload into the unsealed buffer, re-seal, and run CallBuffer.
	wantTail := bytes.Repeat([]byte{0x42}, bufSize-1)
	if err := reused.Write(func(b []byte) error {
		b[0] = 0 // echo
		copy(b[1:], wantTail)
		return nil
	}); err != nil {
		_ = reused.Free()
		t.Fatalf("Write on reused StagingBuffer failed: %v", err)
	}
	resealed, err := reused.Seal()
	if err != nil {
		_ = reused.Free()
		t.Fatalf("re-Seal failed: %v", err)
	}
	outBuf, err := h.CallBuffer(submitCtx, resealed)
	if err != nil {
		_ = resealed.Free()
		t.Fatalf("CallBuffer on re-sealed buffer failed: %v", err)
	}
	if err := outBuf.Read(func(b []byte) error {
		if len(b) != bufSize || b[0] != 0 || !bytes.Equal(b[1:], wantTail) {
			t.Fatalf("CallBuffer echoed wrong bytes (len=%d)", len(b))
		}
		return nil
	}); err != nil {
		t.Fatalf("outBuf.Read failed: %v", err)
	}
	if err := outBuf.Free(); err != nil {
		t.Fatalf("outBuf.Free failed: %v", err)
	}
	if err := resealed.Free(); err != nil {
		t.Fatalf("resealed.Free failed: %v", err)
	}

	if live, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("LiveBytes leaked: base=%d, live=%d", baseLive, live)
	}
}

// TestPitfall_BufferOwnership_ConcurrentSubmitUnsealFreeRace exercises
// concurrent CallBuffer, Read, Unseal, and Free against shared *SealedBuffers
// under the race detector.
func TestPitfall_BufferOwnership_ConcurrentSubmitUnsealFreeRace(t *testing.T) {
	baseLive := livebytes.Quiesce(t)

	h, err := gusset.Open(gusset.WithPoolSize(4), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer h.Close()

	const rounds = 40
	for round := 0; round < rounds; round++ {
		st, err := h.NewStagingBuffer(4096)
		if err != nil {
			t.Fatalf("round %d: NewStagingBuffer: %v", round, err)
		}
		if err := st.Write(func(b []byte) error {
			b[0] = 0 // echo
			b[1] = byte(round)
			return nil
		}); err != nil {
			_ = st.Free()
			t.Fatalf("round %d: Write: %v", round, err)
		}
		sealed, err := st.Seal()
		if err != nil {
			_ = st.Free()
			t.Fatalf("round %d: Seal: %v", round, err)
		}

		var (
			wg        sync.WaitGroup
			unsealed  *gusset.StagingBuffer
			unsealMu  sync.Mutex
			startGate = make(chan struct{})
		)

		// 4 submitters
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				out, err := h.CallBuffer(ctx, sealed)
				if err == nil && out != nil {
					_ = out.Free()
				}
			}()
		}

		// 4 readers
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				_ = sealed.Read(func(b []byte) error {
					_ = b[1]
					return nil
				})
			}()
		}

		// 2 unsealers
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				if s, err := sealed.Unseal(); err == nil {
					unsealMu.Lock()
					unsealed = s
					unsealMu.Unlock()
				}
			}()
		}

		// 2 freers
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				_ = sealed.Free()
			}()
		}

		close(startGate)
		wg.Wait()

		if unsealed != nil {
			if err := unsealed.Free(); err != nil {
				t.Fatalf("round %d: unsealed.Free: %v", round, err)
			}
		} else {
			if err := sealed.Free(); err != nil {
				t.Fatalf("round %d: final sealed.Free: %v", round, err)
			}
		}
	}

	if live, ok := livebytes.Settle(baseLive); !ok {
		t.Fatalf("LiveBytes leaked after race test: base=%d, live=%d", baseLive, live)
	}
}
