package gusset

import (
	"encoding/binary"
	"os"
	"testing"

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
		if _, _, _, _, err := pipeReaderWith(t, bareTicket(0)).next(); err == nil {
			t.Fatal("bare ticket 0 was accepted without a ring")
		}
	})
	t.Run("pipe inline record", func(t *testing.T) {
		if _, _, _, _, err := pipeReaderWith(t, inlineRecord(0, []byte("x"))).next(); err == nil {
			t.Fatal("inline ticket 0 was accepted on the pipe")
		}
	})
	t.Run("ring pipe inline record", func(t *testing.T) {
		tr, _ := ringReaderWith(t, inlineRecord(0, []byte("x")), 0, 0)
		tr.tokensOwed = 1
		if _, _, _, _, err := tr.next(); err == nil {
			t.Fatal("inline ticket 0 was accepted on the ring reader's overflow pipe")
		}
	})
	t.Run("ring slot bare", func(t *testing.T) {
		tr, slots := ringReaderWith(t, nil, 0, 0)
		slots[0] = 1
		if _, _, _, _, err := tr.next(); err == nil {
			t.Fatal("ring slot with ticket 0 was accepted")
		}
	})
	t.Run("ring slot inline", func(t *testing.T) {
		tr, _ := ringReaderWith(t, nil, ffi.InlineRecordFlag, 0)
		if _, _, _, _, err := tr.next(); err == nil {
			t.Fatal("inline ring slot with ticket 0 was accepted")
		}
	})
}

// A real inline record and a real bare ticket still pass.
func TestTicketReaderAcceptsNonzeroTickets(t *testing.T) {
	tr := pipeReaderWith(t, append(inlineRecord(7, []byte("ok")), bareTicket(9)...))
	tk, data, inline, cancelTag, err := tr.next()
	if err != nil || tk != 7 || !inline || cancelTag != 0 || string(data) != "ok" {
		t.Fatalf("inline: got (%d, %q, %v, %#x, %v)", tk, data, inline, cancelTag, err)
	}
	if tk, _, inline, cancelTag, err = tr.next(); err != nil || tk != 9 || inline || cancelTag != 0 {
		t.Fatalf("bare: got (%d, %v, %#x, %v)", tk, inline, cancelTag, err)
	}

	rtr, _ := ringReaderWith(t, nil, 5|ffi.InlineRecordFlag, 2)
	if tk, _, inline, cancelTag, err = rtr.next(); err != nil || tk != 5 || !inline || cancelTag != 0 {
		t.Fatalf("ring slot: got (%d, %v, %#x, %v)", tk, inline, cancelTag, err)
	}
}

// Ticket 0 in the wake-token position stays legal: a ring reader consumes it
// silently and returns the record behind it.
func TestRingReaderConsumesZeroWakeToken(t *testing.T) {
	stream := append(bareTicket(0), inlineRecord(4, []byte("y"))...)
	tr, _ := ringReaderWith(t, stream, 0, 0)
	tr.tokensOwed = 1
	tk, data, inline, cancelTag, err := tr.next()
	if err != nil || tk != 4 || !inline || cancelTag != 0 || string(data) != "y" {
		t.Fatalf("got (%d, %q, %v, %#x, %v), want (4, \"y\", true, 0, nil)", tk, data, inline, cancelTag, err)
	}
	if tr.tokensOwed != 0 {
		t.Fatalf("tokensOwed = %d, want the token paid off", tr.tokensOwed)
	}
}

func inlineCancelRecord(ticket, tag uint64) []byte {
	rec := binary.NativeEndian.AppendUint64(nil, ticket|ffi.InlineRecordFlag)
	return binary.NativeEndian.AppendUint64(rec, tag)
}

func TestTicketReaderDecodesInlineCancelTags(t *testing.T) {
	tags := []struct {
		name string
		tag  uint64
	}{
		{"explicit", ffi.InlineCancelExplicit},
		{"deadline", ffi.InlineCancelDeadline},
		{"shutdown", ffi.InlineCancelShutdown},
	}

	t.Run("pipe mixed stream", func(t *testing.T) {
		var stream []byte
		stream = append(stream, inlineCancelRecord(11, ffi.InlineCancelExplicit)...)
		stream = append(stream, inlineRecord(12, []byte("ok"))...)
		stream = append(stream, inlineCancelRecord(13, ffi.InlineCancelDeadline)...)
		stream = append(stream, bareTicket(14)...)
		stream = append(stream, inlineCancelRecord(15, ffi.InlineCancelShutdown)...)

		tr := pipeReaderWith(t, stream)
		tk, data, inline, tag, err := tr.next()
		if err != nil || tk != 11 || !inline || data != nil || tag != ffi.InlineCancelExplicit {
			t.Fatalf("rec 0: got (%d, %q, %v, %#x, %v)", tk, data, inline, tag, err)
		}
		tk, data, inline, tag, err = tr.next()
		if err != nil || tk != 12 || !inline || string(data) != "ok" || tag != 0 {
			t.Fatalf("rec 1: got (%d, %q, %v, %#x, %v)", tk, data, inline, tag, err)
		}
		tk, data, inline, tag, err = tr.next()
		if err != nil || tk != 13 || !inline || data != nil || tag != ffi.InlineCancelDeadline {
			t.Fatalf("rec 2: got (%d, %q, %v, %#x, %v)", tk, data, inline, tag, err)
		}
		tk, data, inline, tag, err = tr.next()
		if err != nil || tk != 14 || inline || data != nil || tag != 0 {
			t.Fatalf("rec 3: got (%d, %q, %v, %#x, %v)", tk, data, inline, tag, err)
		}
		tk, data, inline, tag, err = tr.next()
		if err != nil || tk != 15 || !inline || data != nil || tag != ffi.InlineCancelShutdown {
			t.Fatalf("rec 4: got (%d, %q, %v, %#x, %v)", tk, data, inline, tag, err)
		}
	})

	for _, tc := range tags {
		t.Run("ring slot "+tc.name, func(t *testing.T) {
			tr, _ := ringReaderWith(t, nil, 42|ffi.InlineRecordFlag, tc.tag)
			tk, data, inline, tag, err := tr.next()
			if err != nil || tk != 42 || !inline || data != nil || tag != tc.tag {
				t.Fatalf("got (%d, %q, %v, %#x, %v), want (42, nil, true, %#x, nil)", tk, data, inline, tag, err, tc.tag)
			}
		})
		t.Run("pipe zero ticket "+tc.name, func(t *testing.T) {
			if _, _, _, _, err := pipeReaderWith(t, inlineCancelRecord(0, tc.tag)).next(); err == nil {
				t.Fatalf("pipe accepted cancel tag %#x with ticket 0", tc.tag)
			}
		})
		t.Run("ring zero ticket "+tc.name, func(t *testing.T) {
			tr, _ := ringReaderWith(t, nil, ffi.InlineRecordFlag, tc.tag)
			if _, _, _, _, err := tr.next(); err == nil {
				t.Fatalf("ring accepted cancel tag %#x with ticket 0", tc.tag)
			}
		})
	}

	// Any other word 1 above InlineResultMax must still be rejected as corrupt.
	for _, bad := range []uint64{uint64(ffi.InlineResultMax) + 1, 1 << 63, (1 << 63) | 4, ^uint64(0)} {
		if _, _, _, _, err := pipeReaderWith(t, inlineCancelRecord(9, bad)).next(); err == nil {
			t.Fatalf("pipe accepted unknown word1 %#x", bad)
		}
		tr, _ := ringReaderWith(t, nil, 9|ffi.InlineRecordFlag, bad)
		if _, _, _, _, err := tr.next(); err == nil {
			t.Fatalf("ring accepted unknown word1 %#x", bad)
		}
	}
}
