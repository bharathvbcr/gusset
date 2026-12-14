package gusset

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

func pipeReaderWith(t *testing.T, stream []byte) *ticketReader {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if _, err := w.Write(stream); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	return newTicketReader(r)
}

func ringReaderWith(t *testing.T, stream []byte, word, n uint64) (*ticketReader, []uint64) {
	t.Helper()
	tr := pipeReaderWith(t, stream)
	ring, _, slots := fakeRing(2)
	rec := uint64(ffi.RingSlotOffRecord) / 8
	slots[rec] = word
	slots[rec+1] = n
	if word != 0 || n != 0 {
		slots[0] = 1 // published for position 0
	}
	tr.attachRing(ring)
	return tr, slots
}

func bareTicket(w uint64) []byte {
	return binary.NativeEndian.AppendUint64(nil, w)
}

// Tickets start at 1, so a ticket id of 0 outside the wake-token position is a
// corrupt stream: next returns an error, as it does for a corrupt length. (An
// id at or above 1<<63 cannot reach the reader: bit 63 is the inline flag and
// is stripped.)
func TestTicketReaderRejectsImpossibleZeroTicket(t *testing.T) {
	t.Run("pipe bare record", func(t *testing.T) {
		if _, _, _, err := pipeReaderWith(t, bareTicket(0)).next(); err == nil {
			t.Fatal("bare ticket 0 was accepted without a ring")
		}
	})
	t.Run("pipe inline record", func(t *testing.T) {
		if _, _, _, err := pipeReaderWith(t, inlineRecord(0, []byte("x"))).next(); err == nil {
			t.Fatal("inline ticket 0 was accepted on the pipe")
		}
	})
	t.Run("ring pipe inline record", func(t *testing.T) {
		tr, _ := ringReaderWith(t, inlineRecord(0, []byte("x")), 0, 0)
		tr.tokensOwed = 1
		if _, _, _, err := tr.next(); err == nil {
			t.Fatal("inline ticket 0 was accepted on the ring reader's overflow pipe")
		}
	})
	t.Run("ring slot bare", func(t *testing.T) {
		tr, slots := ringReaderWith(t, nil, 0, 0)
		slots[0] = 1
		if _, _, _, err := tr.next(); err == nil {
			t.Fatal("ring slot with ticket 0 was accepted")
		}
	})
	t.Run("ring slot inline", func(t *testing.T) {
		tr, _ := ringReaderWith(t, nil, ffi.InlineRecordFlag, 0)
		if _, _, _, err := tr.next(); err == nil {
			t.Fatal("inline ring slot with ticket 0 was accepted")
		}
	})
}

// A real inline record and a real bare ticket still pass.
func TestTicketReaderAcceptsNonzeroTickets(t *testing.T) {
	tr := pipeReaderWith(t, append(inlineRecord(7, []byte("ok")), bareTicket(9)...))
	tk, data, inline, err := tr.next()
	if err != nil || tk != 7 || !inline || string(data) != "ok" {
		t.Fatalf("inline: got (%d, %q, %v, %v)", tk, data, inline, err)
	}
	if tk, _, inline, err = tr.next(); err != nil || tk != 9 || inline {
		t.Fatalf("bare: got (%d, %v, %v)", tk, inline, err)
	}

	rtr, _ := ringReaderWith(t, nil, 5|ffi.InlineRecordFlag, 2)
	if tk, _, inline, err = rtr.next(); err != nil || tk != 5 || !inline {
		t.Fatalf("ring slot: got (%d, %v, %v)", tk, inline, err)
	}
}

// Ticket 0 in the wake-token position stays legal: a ring reader consumes it
// silently and returns the record behind it.
func TestRingReaderConsumesZeroWakeToken(t *testing.T) {
	stream := append(bareTicket(0), inlineRecord(4, []byte("y"))...)
	tr, _ := ringReaderWith(t, stream, 0, 0)
	tr.tokensOwed = 1
	tk, data, inline, err := tr.next()
	if err != nil || tk != 4 || !inline || string(data) != "y" {
		t.Fatalf("got (%d, %q, %v, %v), want (4, \"y\", true, nil)", tk, data, inline, err)
	}
	if tr.tokensOwed != 0 {
		t.Fatalf("tokensOwed = %d, want the token paid off", tr.tokensOwed)
	}
}

func TestIsBeforeGo127_6(t *testing.T) {
	cases := []struct {
		ver  string
		want bool
	}{
		{"go1.25.0", true},
		{"go1.26.11", true},
		{"go1.27", true},
		{"go1.27rc1", true},
		{"go1.27.0", true},
		{"go1.27.5", true},
		{"devel go1.27-abcdef1234 Mon Jan 1 00:00:00 2026 +0000", true},
		{"go1.27.6", false},
		{"go1.27.10", false},
		{"go1.28", false},
		{"go1.28.0", false},
		{"go1.28rc1", false},
		{"devel go1.28-abcdef1234 Mon Jan 1 00:00:00 2026 +0000", false},
		{"go2.0.0", false},
		{"unknown-toolchain", true},
	}
	for _, tc := range cases {
		if got := isBeforeGo127_6(tc.ver); got != tc.want {
			t.Errorf("isBeforeGo127_6(%q) = %v, want %v", tc.ver, got, tc.want)
		}
	}
}

// TestBlockingPipeGuard_RefusesMissingRawConnAndPreservesRawConn verifies that
// on Go versions before Go 1.27.6 (Go issues #81759/#83882):
//   - Open fails closed when SyscallConn is unavailable on the completion pipe;
//   - ticketReader.fill refuses blocking io.ReadAtLeast when RawConn is nil;
//   - netpoller-backed RawConn reads (both ring and pipe-only modes) remain unaffected.
func TestBlockingPipeGuard_RefusesMissingRawConnAndPreservesRawConn(t *testing.T) {
	errNoRawConn := errors.New("synthetic syscallconn unsupported")

	t.Run("Open fails closed when SyscallConn fails on affected versions", func(t *testing.T) {
		origConn := pipeSyscallConn
		origUnsafe := blockingPipeFallbackUnsafe
		t.Cleanup(func() {
			pipeSyscallConn = origConn
			blockingPipeFallbackUnsafe = origUnsafe
		})
		pipeSyscallConn = func(*os.File) (syscall.RawConn, error) {
			return nil, errNoRawConn
		}
		blockingPipeFallbackUnsafe = func() bool { return true }

		for _, opts := range [][]Option{
			{WithPoolSize(1)},
			{WithPoolSize(1), withPipeOnly()},
		} {
			h, err := Open(opts...)
			if err == nil {
				_ = h.Close()
				t.Fatal("Open succeeded without RawConn while blocking pipe fallback is guarded")
			}
			if !errors.Is(err, errNoRawConn) {
				t.Fatalf("Open error %v does not wrap SyscallConn cause %v", err, errNoRawConn)
			}
			if !strings.Contains(err.Error(), "#81759") {
				t.Fatalf("Open error %q does not reference Go issue #81759", err)
			}
		}
	})

	t.Run("ticketReader.fill refuses blocking ReadAtLeast without RawConn", func(t *testing.T) {
		origConn := pipeSyscallConn
		origUnsafe := blockingPipeFallbackUnsafe
		t.Cleanup(func() {
			pipeSyscallConn = origConn
			blockingPipeFallbackUnsafe = origUnsafe
		})
		pipeSyscallConn = func(*os.File) (syscall.RawConn, error) {
			return nil, errNoRawConn
		}
		blockingPipeFallbackUnsafe = func() bool { return true }

		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()

		// Leave write end open with zero bytes written: blocking io.ReadAtLeast
		// would block forever here; the guard must fail immediately.
		tr := newTicketReader(r)
		if tr.rc != nil {
			t.Fatal("expected nil RawConn when SyscallConn fails")
		}
		var buf [64]byte
		n, err := tr.fill(buf[:])
		if err == nil || n != 0 {
			t.Fatalf("fill() = (%d, %v), want (0, error refusing blocking fallback)", n, err)
		}
		if !errors.Is(err, errNoRawConn) {
			t.Fatalf("fill error %v does not wrap SyscallConn cause %v", err, errNoRawConn)
		}
	})

	t.Run("netpoller-backed RawConn reads remain unaffected", func(t *testing.T) {
		origUnsafe := blockingPipeFallbackUnsafe
		t.Cleanup(func() { blockingPipeFallbackUnsafe = origUnsafe })
		blockingPipeFallbackUnsafe = func() bool { return true }

		// Direct ticketReader with a real RawConn-backed os.Pipe.
		tr := pipeReaderWith(t, inlineRecord(42, []byte("ok")))
		if tr.rc == nil {
			t.Fatal("expected real os.Pipe to provide RawConn")
		}
		tk, data, inline, err := tr.next()
		if err != nil || tk != 42 || !inline || string(data) != "ok" {
			t.Fatalf("next() = (%d, %q, %v, %v), want (42, \"ok\", true, nil)", tk, data, inline, err)
		}

		// End-to-end Handle in pipe-only mode still uses RawConn and works.
		h, err := Open(WithPoolSize(1), WithDiagnosticEngine(), withPipeOnly())
		if err != nil {
			t.Fatalf("Open(withPipeOnly) failed with RawConn available: %v", err)
		}
		defer h.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := h.Call(ctx, []byte{0, 99})
		if err != nil || len(out) != 2 || out[1] != 99 {
			t.Fatalf("Call on pipe-only RawConn handle: got (%v, %v)", out, err)
		}
	})
}
