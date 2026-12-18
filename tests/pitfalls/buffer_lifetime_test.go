package pitfalls

import (
	"bytes"
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// TestPitfall_BufferOutlivesHandleClose verifies that Handle.Close does not
// deallocate a live Rust-backed *Buffer while Go still holds it. Both a slice
// obtained before Close and subsequent calls to Bytes() remain valid and intact
// until Buffer.Free() releases the handle-independent Arc<RawBuffer>.
func TestPitfall_BufferOutlivesHandleClose(t *testing.T) {
	const size = 16 << 10
	baseline := gusset.Stats().LiveBytes

	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	b, err := h.NewBuffer(size)
	if err != nil {
		_ = h.Close()
		t.Fatalf("NewBuffer(%d): %v", size, err)
	}

	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i*31 + 7)
	}
	prior := b.Bytes()
	if len(prior) != size {
		_ = b.Free()
		_ = h.Close()
		t.Fatalf("Bytes() len = %d, want %d", len(prior), size)
	}
	copy(prior, want)

	if live := gusset.Stats().LiveBytes; live < baseline+size {
		_ = b.Free()
		_ = h.Close()
		t.Fatalf("LiveBytes after NewBuffer = %d, want >= %d", live, baseline+size)
	}

	if err := h.Close(); err != nil {
		_ = b.Free()
		t.Fatalf("Handle.Close: %v", err)
	}

	// Backing Rust memory must remain allocated until b.Free().
	if live := gusset.Stats().LiveBytes; live < baseline+size {
		_ = b.Free()
		t.Fatalf("LiveBytes dropped across Handle.Close before Buffer.Free: got %d, want >= %d", live, baseline+size)
	}
	afterClose := b.Bytes()
	if afterClose == nil {
		_ = b.Free()
		t.Fatal("b.Bytes() returned nil after Handle.Close before Buffer.Free")
	}
	if !bytes.Equal(afterClose, want) {
		_ = b.Free()
		t.Fatal("b.Bytes() data corrupted after Handle.Close")
	}
	if !bytes.Equal(prior, want) {
		_ = b.Free()
		t.Fatal("previously obtained slice corrupted after Handle.Close")
	}

	if err := b.Free(); err != nil {
		t.Fatalf("Buffer.Free after Handle.Close: %v", err)
	}
	if got := b.Bytes(); got != nil {
		t.Fatalf("b.Bytes() after Buffer.Free = %d bytes, want nil", len(got))
	}
	if live := gusset.Stats().LiveBytes; live > baseline {
		t.Fatalf("LiveBytes after Buffer.Free = %d, want <= baseline %d", live, baseline)
	}
}

// TestPitfall_WaitBufferOutlivesHandleClose verifies that a Rust-backed result
// *Buffer returned by CallBuffer/WaitBuffer stays alive and readable across
// Handle.Close until explicitly freed.
func TestPitfall_WaitBufferOutlivesHandleClose(t *testing.T) {
	const size = 16 << 10
	baseline := gusset.Stats().LiveBytes

	h, err := gusset.Open(gusset.WithPoolSize(1), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	in, err := h.NewBuffer(size)
	if err != nil {
		_ = h.Close()
		t.Fatalf("NewBuffer: %v", err)
	}
	want := make([]byte, size)
	want[0] = 0 // diagnostic echo
	for i := 1; i < size; i++ {
		want[i] = byte(i*17 + 3)
	}
	copy(in.Bytes(), want)

	out, err := h.CallBuffer(context.Background(), in)
	_ = in.Free()
	if err != nil {
		_ = h.Close()
		t.Fatalf("CallBuffer: %v", err)
	}
	if out.ID() == 0 {
		_ = out.Free()
		_ = h.Close()
		t.Fatalf("expected Rust-backed output buffer (ID != 0) for %d-byte result", size)
	}

	prior := out.Bytes()
	if !bytes.Equal(prior, want) {
		_ = out.Free()
		_ = h.Close()
		t.Fatal("CallBuffer output mismatch before Close")
	}

	if err := h.Close(); err != nil {
		_ = out.Free()
		t.Fatalf("Handle.Close: %v", err)
	}

	if live := gusset.Stats().LiveBytes; live < baseline+size {
		_ = out.Free()
		t.Fatalf("LiveBytes dropped across Handle.Close before out.Free: got %d, want >= %d", live, baseline+size)
	}
	afterClose := out.Bytes()
	if afterClose == nil || !bytes.Equal(afterClose, want) {
		_ = out.Free()
		t.Fatal("out.Bytes() missing or corrupted after Handle.Close")
	}
	if !bytes.Equal(prior, want) {
		_ = out.Free()
		t.Fatal("previously obtained out slice corrupted after Handle.Close")
	}

	if err := out.Free(); err != nil {
		t.Fatalf("out.Free: %v", err)
	}
	if got := out.Bytes(); got != nil {
		t.Fatalf("out.Bytes() after Free = %d bytes, want nil", len(got))
	}
	if live := gusset.Stats().LiveBytes; live > baseline {
		t.Fatalf("LiveBytes after out.Free = %d, want <= baseline %d", live, baseline)
	}
}

// TestPitfall_ForgottenBufferCleanedUpAfterHandleClose verifies that when a
// caller drops a *Buffer without calling Free() after Handle.Close(), the
// runtime.AddCleanup backstop releases the handle-independent Arc<RawBuffer>
// and returns Stats().LiveBytes to baseline.
func TestPitfall_ForgottenBufferCleanedUpAfterHandleClose(t *testing.T) {
	const size = 64 << 10
	baseline := gusset.Stats().LiveBytes

	func() {
		h, err := gusset.Open(
			gusset.WithPoolSize(1),
			gusset.WithDiagnosticEngine(),
			gusset.WithBufferBudget(size*2),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		b, err := h.NewBuffer(size)
		if err != nil {
			_ = h.Close()
			t.Fatalf("NewBuffer: %v", err)
		}
		if err := h.Close(); err != nil {
			_ = b.Free()
			t.Fatalf("Close: %v", err)
		}
		if live := gusset.Stats().LiveBytes; live < baseline+size {
			_ = b.Free()
			t.Fatalf("LiveBytes dropped on Handle.Close while *Buffer still live: got %d, want >= %d", live, baseline+size)
		}
		runtime.KeepAlive(b)
		// Drop b without calling Free().
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if gusset.Stats().LiveBytes <= baseline {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("forgotten buffer after Handle.Close was not reclaimed by GC cleanup: LiveBytes=%d, baseline=%d",
		gusset.Stats().LiveBytes, baseline)
}
