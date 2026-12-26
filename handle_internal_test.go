package gusset

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
	"github.com/bharathvbcr/gusset/internal/hostprobe"
	"github.com/bharathvbcr/gusset/internal/procstat"
)

func inlineRecord(ticket uint64, data []byte) []byte {
	rec := binary.NativeEndian.AppendUint64(nil, ticket|ffi.InlineRecordFlag)
	rec = binary.NativeEndian.AppendUint64(rec, uint64(len(data)))
	rec = append(rec, data...)
	for len(rec)%8 != 0 {
		rec = append(rec, 0)
	}
	return rec
}

// The reader must reassemble records a read cut anywhere, including inside
// the header words and inside the padded payload, and keep bare tickets and
// inline records apart.
func TestTicketReaderParsesMixedRecordsAcrossShortReads(t *testing.T) {
	type want struct {
		ticket uint64
		data   []byte
		inline bool
	}
	var stream []byte
	var wants []want
	for i := range 200 {
		ticket := uint64(i + 1)
		if i%3 == 0 {
			stream = binary.NativeEndian.AppendUint64(stream, ticket)
			wants = append(wants, want{ticket: ticket})
			continue
		}
		data := bytes.Repeat([]byte{byte(i)}, i%(ffi.InlineResultMax+1))
		stream = append(stream, inlineRecord(ticket, data)...)
		wants = append(wants, want{ticket, data, true})
	}

	for _, chunk := range []int{1, 3, 7, 13, 64, 509, len(stream)} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		go func(stream []byte) {
			for len(stream) > 0 {
				n := min(chunk, len(stream))
				if _, err := w.Write(stream[:n]); err != nil {
					break
				}
				stream = stream[n:]
			}
			_ = w.Close()
		}(stream)
		tr := newTicketReader(r)
		for i, wt := range wants {
			rec, err := tr.next()
			if err != nil {
				t.Fatalf("chunk %d record %d: %v", chunk, i, err)
			}
			if rec.Ticket != wt.ticket || rec.Inline != wt.inline || rec.CancelTag != 0 || !bytes.Equal(rec.Data, wt.data) {
				t.Fatalf("chunk %d record %d: got (%+v), want (%d, %q, %v)",
					chunk, i, rec, wt.ticket, wt.data, wt.inline)
			}
		}
		if _, err := tr.next(); err == nil {
			t.Fatalf("chunk %d: expected EOF after the last record", chunk)
		}
		_ = r.Close()
	}
}

// A length above the inline maximum is not a record Rust can write; the
// reader refuses it instead of reading past it.
func TestTicketReaderRejectsOversizedInlineLength(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	rec := binary.NativeEndian.AppendUint64(nil, 1|ffi.InlineRecordFlag)
	rec = binary.NativeEndian.AppendUint64(rec, uint64(ffi.InlineResultMax+1))
	if _, err := w.Write(rec); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if _, err := newTicketReader(r).next(); err == nil {
		t.Fatal("oversized inline length was accepted")
	}
}

func goThreadCount(t *testing.T) int64 {
	t.Helper()
	sample := []metrics.Sample{{Name: "/sched/threads/total:threads"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		t.Skip("/sched/threads/total:threads is not available in this Go")
	}
	return int64(sample[0].Value.Uint64())
}

// A burst of handles dropped to the GC backstop must not leave a thread per
// handle behind. Each close below blocks in cgo for ~300 ms joining a worker
// that runs a non-cooperative job, and Go never returns the Ms such calls
// used; closing them all at once grew the process by one thread per handle
// (46 of 48 measured). Meaningful once per process: Ms retained by an earlier
// run are already in a later run's baseline, which is the leak itself.
func TestBackstop_ABurstOfDroppedHandlesRetainsBoundedThreads(t *testing.T) {
	if testing.Short() {
		t.Skip("backstop burst skipped in -short mode")
	}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(prev)

	const burst = 48
	// Warm up the Ms an ordinary open/call/close uses, so the baseline holds
	// them already.
	for range 8 {
		h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Call(context.Background(), []byte{0, 1}); err != nil {
			t.Fatal(err)
		}
		_ = h.Close()
	}
	runtime.GC()
	before := goThreadCount(t)

	states := make([]*handleState, 0, burst)
	func() {
		for range burst {
			h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatal(err)
			}
			// Mode 9: sleep 300 ms without checking for cancellation, so the
			// close has a worker to wait for.
			if _, err := h.Submit(context.Background(), []byte{9, 30}); err != nil {
				t.Fatal(err)
			}
			states = append(states, h.state)
		}
	}()
	runtime.GC()
	runtime.GC()
	for _, s := range states {
		select {
		case <-s.closeDone:
		case <-time.After(60 * time.Second):
			t.Fatal("a dropped handle was not closed by its backstop within 60 s")
		}
	}
	grown := goThreadCount(t) - before
	t.Logf("%d dropped handles grew Go's threads by %d", burst, grown)
	// cap(backstopClosers) closes in cgo at once, plus slack for the
	// runtime's own Ms (GC workers, sysmon, the cleanup goroutine).
	if limit := int64(cap(backstopClosers)) + 12; grown > limit {
		t.Fatalf("%d dropped handles grew Go's threads by %d, over %d", burst, grown, limit)
	}
}

// discardTestWait polls cond under s.mu until it holds or 10s pass.
func discardTestWait(t *testing.T, s *handleState, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.mu.Lock()
		ok := cond()
		s.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// Discard of a stored result empties the bookkeeping that holds it: the
// completed entry and, for a result over 4 KiB, the take buffer id whose Rust
// memory the GC cannot see.
func TestDiscard_StoredResultLeavesNothingBehind(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := h.state
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	buf, err := h.NewBuffer(64 << 10)
	if err != nil {
		t.Fatal(err)
	}
	buf.Bytes()[0] = 0 // echo
	ticket, err := h.Submit(ctx, buf)
	if err != nil {
		t.Fatal(err)
	}
	_ = buf.Free()

	discardTestWait(t, s, "the result to be stored", func() bool {
		_, done := s.completed[ticket]
		return done
	})
	s.mu.Lock()
	if s.takeIDs[ticket] == 0 {
		s.mu.Unlock()
		t.Fatal("a 64 KiB result should be held as a take buffer; the test measures nothing")
	}
	s.mu.Unlock()

	if err := h.Discard(ticket); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.completed[ticket]; ok {
		t.Error("Discard left the result in completed")
	}
	if _, ok := s.takeIDs[ticket]; ok {
		t.Error("Discard left the take buffer id behind")
	}
	if _, ok := s.semTickets[ticket]; ok {
		t.Error("Discard left the ticket holding a permit")
	}
	if len(s.sem) != 0 {
		t.Errorf("%d permits still held after the only ticket was discarded", len(s.sem))
	}
}

// Discard on a closing handle answers ErrClosed, even for a result stored in
// completed. drainPipe keeps storing completions while Close joins the
// workers, so claiming one there made a ticket answer ErrClosed and then nil
// once its completion landed (found by the hammer's discard op).
func TestDiscard_ClosingHandleIsErrClosedEvenWithAStoredResult(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	s := h.state
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ticket, err := h.Submit(ctx, []byte{0, 1})
	if err != nil {
		t.Fatal(err)
	}
	discardTestWait(t, s, "the result to be stored", func() bool {
		_, done := s.completed[ticket]
		return done
	})

	// The window inside Close: closed is set, the stored result not yet freed.
	s.closed.Store(true)
	err = h.Discard(ticket)
	s.closed.Store(false)
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("Discard while closing: got %v, want ErrClosed", err)
	}
	s.mu.Lock()
	_, kept := s.completed[ticket]
	s.mu.Unlock()
	if !kept {
		t.Fatal("Discard while closing claimed the result instead of leaving it to Close")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

// Discard of a running ticket leaves its permit with the work (I4): the
// worker is still busy, and returning the permit would let another job run
// beside it. deliver frees the result and returns the permit when the work
// stops, as it does for a ticket abandoned at its deadline.
func TestDiscard_RunningTicketKeepsItsPermitUntilTheWorkStops(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := h.state
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Mode 9: 1.5 s without checking for cancellation. It was 300 ms against a
	// 50 ms probe, so a host that stalled this goroutine for 250 ms let the job
	// finish and the probe succeed, which reads as an I4 breach and is not one.
	const jobRuns = 1500 * time.Millisecond
	submitted := time.Now()
	ticket, err := h.Submit(ctx, []byte{9, byte(jobRuns / (10 * time.Millisecond))})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Discard(ticket); err != nil {
		t.Fatalf("Discard of a running ticket: %v", err)
	}
	s.mu.Lock()
	_, held := s.semTickets[ticket]
	_, abandoned := s.abandoned[ticket]
	s.mu.Unlock()
	if !held || !abandoned {
		t.Fatalf("running ticket after Discard: permit held %v, abandoned %v; want both", held, abandoned)
	}

	short, shortCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	probeTicket, err := h.Submit(short, []byte{0})
	shortCancel()
	if err == nil {
		// Admitted. Before the job could have ended that is a breach whatever
		// the load; after, the host stalled the probe past the job and it
		// proves nothing.
		if since := time.Since(submitted); since < jobRuns {
			t.Fatalf("a second Submit was admitted %v after a %v job was submitted, while its worker was still busy (I4)", since, jobRuns)
		}
		_ = h.Discard(probeTicket)
		hostprobe.Skip(t, "the probe ran past the job's end: it proves nothing on this host")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second Submit on a 1-worker pool whose worker is still busy: got %v, want DeadlineExceeded (I4)", err)
	}

	discardTestWait(t, s, "the discarded job to finish and return its permit", func() bool {
		_, held := s.semTickets[ticket]
		_, abandoned := s.abandoned[ticket]
		_, stored := s.completed[ticket]
		return !held && !abandoned && !stored
	})
	if _, err := h.Call(ctx, []byte{0}); err != nil {
		t.Fatalf("Call once the discarded job finished: %v", err)
	}
}

// A ticket with a waiter belongs to that waiter: Discard refuses it rather
// than pulling the result out from under a parked Wait.
func TestDiscard_RefusesATicketWithAWaiter(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := h.state
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ticket, err := h.Submit(ctx, []byte{9, 20}) // 200 ms, non-cooperative
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() {
		_, err := h.Wait(ctx, ticket)
		waited <- err
	}()
	discardTestWait(t, s, "the waiter to register", func() bool {
		_, ok := s.pending[ticket]
		return ok
	})

	if err := h.Discard(ticket); !errors.Is(err, ErrTicketBusy) {
		t.Fatalf("Discard of a ticket with a waiter: got %v, want ErrTicketBusy", err)
	}
	if err := <-waited; err != nil {
		t.Fatalf("the waiter lost its result to a refused Discard: %v", err)
	}
}

// A closed handle's errors were distinct errors.New values with two different
// texts ("gusset: handle is closed" at the entry points, "gusset: handle
// closed" for a waiter released by the completion reader), so the only way to
// recognise one was to match strings. Every closed-handle error must now
// satisfy errors.Is(err, ErrClosed), and keep the text it always had, so the
// substring matchers adopters already wrote keep working.

// wantClosed fails unless err is ErrClosed and still carries legacyText.
func wantClosed(t *testing.T, what string, err error, legacyText string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: nil error, want ErrClosed", what)
		return
	}
	if !errors.Is(err, ErrClosed) {
		t.Errorf("%s: %q (%T) does not match errors.Is(err, ErrClosed)", what, err, err)
	}
	if !strings.Contains(err.Error(), legacyText) {
		t.Errorf("%s: %q lost the historical text %q", what, err, legacyText)
	}
}

// Every entry point that returns an error, called after Close.
func TestErrClosed_EveryEntryPointAfterClose(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// A ticket still outstanding at Close, never waited on before it.
	outstanding, err := h.Submit(ctx, []byte{0, 1, 2})
	if err != nil {
		t.Fatal(err)
	}
	buf, err := h.NewBuffer(8 << 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	const is = "gusset: handle is closed"
	_, err = h.Submit(ctx, []byte{0})
	wantClosed(t, "Submit([]byte)", err, is)
	_, err = h.Submit(ctx, buf)
	wantClosed(t, "Submit(*Buffer)", err, is)
	_, err = h.Submit(ctx, nil)
	wantClosed(t, "Submit(nil)", err, is)
	_, err = h.Call(ctx, []byte{0})
	wantClosed(t, "Call", err, is)
	_, err = h.CallBuffer(ctx, buf)
	wantClosed(t, "CallBuffer", err, is)
	_, err = h.Wait(ctx, outstanding)
	wantClosed(t, "Wait(outstanding ticket)", err, is)
	_, err = h.WaitBuffer(ctx, outstanding)
	wantClosed(t, "WaitBuffer(outstanding ticket)", err, is)
	_, err = h.Wait(ctx, 1<<62)
	wantClosed(t, "Wait(unknown ticket)", err, is)
	_, err = h.NewBuffer(64)
	wantClosed(t, "NewBuffer", err, is)
	wantClosed(t, "Discard(outstanding ticket)", h.Discard(outstanding), is)
	wantClosed(t, "Discard(unknown ticket)", h.Discard(1<<62), is)
	wantClosed(t, "Cancel(outstanding ticket)", h.Cancel(outstanding), is)
	wantClosed(t, "Cancel(unknown ticket)", h.Cancel(1<<62), is)

	// Buffer operations after Close are contract, not errors.
	if b := buf.Bytes(); b != nil {
		t.Errorf("Bytes after Close returned %d bytes, want nil", len(b))
	}
	if err := buf.Free(); err != nil {
		t.Errorf("Free after Close: %v, want nil", err)
	}
	// A second Close reports the first Close's outcome, not ErrClosed.
	if err := h.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// A waiter parked when the completion reader gives up is released with
// "gusset: handle closed" (drainPipe's exit), and a submitter parked on the
// full pool at that moment is refused. Both are ErrClosed.
func TestErrClosed_WaiterAndSubmitterReleasedByDrainExit(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := h.state
	ctx := context.Background()

	busy, err := h.Submit(ctx, []byte{9, 30}) // holds the only permit for 300 ms
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { _, err := h.Wait(ctx, busy); waited <- err }()
	eventually(t, "the waiter to register", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.pending[busy] != nil
	})
	parked := make(chan error, 1)
	go func() { _, err := h.Submit(ctx, []byte{0}); parked <- err }()
	time.Sleep(20 * time.Millisecond) // let it park on the full pool

	killDrain(t, s)

	select {
	case err := <-waited:
		wantClosed(t, "Wait released by drainPipe exit", err, "gusset: handle closed")
	case <-time.After(5 * time.Second):
		t.Fatal("waiter not released by drainPipe exit")
	}
	select {
	case err := <-parked:
		wantClosed(t, "Submit parked across drainPipe exit", err, "gusset: handle is closed")
	case <-time.After(5 * time.Second):
		t.Fatal("parked submitter not released by drainPipe exit")
	}
	// And every later call, with the handle not yet closed.
	_, err = h.Call(ctx, []byte{0})
	wantClosed(t, "Call after drainPipe exit", err, "gusset: handle is closed")
	_, err = h.Wait(ctx, busy)
	wantClosed(t, "Wait after drainPipe exit", err, "gusset: handle is closed")
}

// bigInput is an echo (mode 0) input too long for an inline completion
// record, so its completion is a bare ticket collected with gusset_take.
func bigInput(n int) []byte {
	in := bytes.Repeat([]byte{7}, n)
	in[0] = 0
	return in
}

// A bare-ticket completion read while the handle is closing is answered
// "handle closed" by drainPipe itself (it cannot enter cgo to take it).
//
// White-box: closed is set by hand, the state close holds while it joins the
// workers, so the completion is read in exactly that window.
func TestErrClosed_CompletionReadDuringClose(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	s := h.state
	ctx := context.Background()

	in := append([]byte{9, 5, 9}, bytes.Repeat([]byte{1}, 200)...) // 50 ms, then echo 203 bytes
	tk, err := h.Submit(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { _, err := h.Wait(ctx, tk); waited <- err }()
	eventually(t, "the waiter to register", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.pending[tk] != nil
	})
	s.closed.Store(true)
	select {
	case err = <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter not released")
	}
	s.closed.Store(false) // let the real Close run
	wantClosed(t, "Wait whose completion was read during close", err, "gusset: handle closed")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

// A large result already completed, collected after close has begun: Wait
// cannot copy it out and WaitBuffer cannot wrap it.
func TestErrClosed_CompletedTakeResultAfterCloseBegins(t *testing.T) {
	for _, viaBuffer := range []bool{false, true} {
		name := "Wait"
		if viaBuffer {
			name = "WaitBuffer"
		}
		t.Run(name, func(t *testing.T) {
			h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatal(err)
			}
			s := h.state
			ctx := context.Background()
			in, err := h.NewBuffer(16 << 10)
			if err != nil {
				t.Fatal(err)
			}
			copy(in.Bytes(), bigInput(16<<10))
			tk, err := h.Submit(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, "the result to complete", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				_, ok := s.completed[tk]
				return ok && s.takeIDs[tk] != 0
			})
			s.closed.Store(true)
			if viaBuffer {
				_, err = h.WaitBuffer(ctx, tk)
			} else {
				_, err = h.Wait(ctx, tk)
			}
			s.closed.Store(false)
			wantClosed(t, name+" of a take result after close began", err, "gusset: handle is closed")
			_ = in.Free()
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Submit's buffer refusal is ErrClosed only when the handle being called is
// the one closing (a race with Close past the handle check, which the hammer
// drives). A freed buffer, or one belonging to another handle that is closed,
// leaves the called handle open: that must not read as ErrClosed.
func TestErrClosed_BufferRefusalsOfAnOpenHandleAreNot(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx := context.Background()

	freed, err := h.NewBuffer(64)
	if err != nil {
		t.Fatal(err)
	}
	_ = freed.Free()
	_, err = h.Submit(ctx, freed)
	if err == nil || errors.Is(err, ErrClosed) {
		t.Errorf("Submit of a freed buffer on an open handle: %v, want a non-ErrClosed refusal", err)
	}

	other, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := other.NewBuffer(64)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = h.Submit(ctx, foreign)
	if err == nil || errors.Is(err, ErrClosed) {
		t.Errorf("Submit of another closed handle's buffer on an open handle: %v, want a non-ErrClosed refusal", err)
	}
	if errBufferClosed.Error() != "gusset: buffer is freed or closed" || !errors.Is(errBufferClosed, ErrClosed) {
		t.Errorf("errBufferClosed = %q, want the historical text and ErrClosed", errBufferClosed)
	}
}

// R10 is enforced in two layers: Rust refuses a poisoned handle at the export,
// and Go latches handleState.poisoned and refuses before it enters Rust. The
// Rust layer answers ErrPoisoned (matched by code) for everything, so a test
// that only checks errors.Is(err, ErrPoisoned) passes with the Go layer gone.
// These read the Go latch directly, and tell the layers apart by their text:
// Go's is errHandlePoisoned ("...a job panicked; Close it and open a new
// handle"), Rust's is the bare "handle is poisoned".

const goPoisonText = "a job panicked; Close it and open a new handle"

// The Go latch is set by the reader goroutine off the take error of a panicked
// job, before the caller sees ErrPanic. Nothing else sets it on this path (the
// submit path latches only when Rust itself refused a submit).
func TestPoison_GoLatchIsSetByThePanickedJobsCompletion(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if h.state.poisoned.Load() {
		t.Fatal("a fresh handle is poisoned")
	}
	if _, err := h.Call(ctx, []byte{1}); !errors.Is(err, ErrPanic) {
		t.Fatalf("mode 1: want ErrPanic, got %v", err)
	}
	if !h.state.poisoned.Load() {
		t.Fatal("ErrPanic was delivered but the Go poison latch is clear (R10/I2)")
	}

	// The next submit is answered by Go itself, never reaching Rust.
	_, err = h.Submit(ctx, []byte{0})
	if !errors.Is(err, ErrPoisoned) {
		t.Fatalf("want ErrPoisoned, got %v", err)
	}
	if !strings.Contains(err.Error(), goPoisonText) {
		t.Fatalf("the refusal came from Rust, not the Go layer: %v", err)
	}
}

// With the latch set and Rust's own state untouched (the handle is healthy
// there), Go must still refuse on its own: this is the Go layer with the Rust
// check out of the picture.
func TestPoison_GoLayerRefusesWithoutEnteringRust(t *testing.T) {
	h, err := Open(WithPoolSize(2), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	h.state.poisoned.Store(true)
	for name, call := range map[string]func() error{
		"Submit": func() error { _, err := h.Submit(ctx, []byte{0}); return err },
		"Call":   func() error { _, err := h.Call(ctx, []byte{0}); return err },
	} {
		err := call()
		if !errors.Is(err, ErrPoisoned) || !strings.Contains(err.Error(), goPoisonText) {
			t.Fatalf("%s on a Go-latched handle: want the Go ErrPoisoned text, got %v", name, err)
		}
	}
	if n := len(h.state.sem); n != 0 {
		t.Fatalf("a refused submit leaked %d pool permit(s)", n)
	}

	// Rust never saw the refused jobs, so a healthy handle with the latch
	// cleared works again.
	h.state.poisoned.Store(false)
	out, err := h.Call(ctx, []byte{0, 7})
	if err != nil || len(out) != 2 || out[1] != 7 {
		t.Fatalf("echo after clearing the latch: %v %v", out, err)
	}
}

// TestPitfall_SubmitWithoutWaitDoesNotWedgeThePool is the regression for a
// Submit whose result the reader has already stored and that nobody has
// Waited on. The permit used to stay in semTickets until Wait or Close, so
// pool_size of those Submits filled the semaphore and the next Submit blocked
// until its context died, with every worker idle.
func TestPitfall_SubmitWithoutWaitDoesNotWedgeThePool(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	first, err := h.Submit(ctx, []byte{0})
	if err != nil {
		t.Fatalf("first Submit: %v", err)
	}

	started := time.Now()
	second, err := h.Submit(ctx, []byte{0, 1})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("Submit after an un-waited Submit failed in %s: %v (permit still held after the reader stored the result?)", elapsed, err)
	}
	if elapsed > time.Second {
		t.Fatalf("second Submit took %s; the idle worker's permit was not returned", elapsed)
	}

	if _, err := h.Wait(ctx, first); err != nil {
		t.Fatalf("Wait of the fire-and-forget ticket: %v", err)
	}
	if _, err := h.Wait(ctx, second); err != nil {
		t.Fatalf("Wait of the second ticket: %v", err)
	}
}

// goexitSpan is a trace carrier that ends its goroutine with runtime.Goexit,
// which is what t.Fatal and t.FailNow do inside an adopter's test carrier.
type goexitSpan struct{}

func (goexitSpan) TraceID() [16]byte {
	runtime.Goexit()
	return [16]byte{}
}
func (goexitSpan) SpanID() [8]byte { return [8]byte{} }

// A carrier that calls runtime.Goexit must not take a pool permit with it.
//
// readTraceCarrier recovers panics, but recover returns nil during Goexit: the
// goroutine keeps unwinding through submitInput, which read the carrier after
// taking a permit, so the `<-s.sem` on its error path never ran. Every such
// call removed one permit from the pool for the life of the handle; pool-size
// of them and every later Submit parked forever (I4).
func TestTraceCarrier_GoexitDoesNotLeakAPermit(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx := context.WithValue(context.Background(), SpanContextKey, goexitSpan{})
		_, _ = h.Submit(ctx, []byte{0, 1})
		t.Error("Submit returned; the carrier's Goexit should have ended the goroutine")
	}()
	<-done

	if n := len(h.state.sem); n != 0 {
		t.Errorf("%d pool permit(s) held after the submitting goroutine exited (I4)", n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := h.Call(ctx, []byte{0, 7})
	if err != nil || len(out) != 2 || out[1] != 7 {
		t.Fatalf("Call after a Goexiting carrier on a pool of 1: %v %v (the permit leaked)", out, err)
	}
}

type testSpanCarrier struct{ trace [16]byte }

func (s testSpanCarrier) TraceID() [16]byte { return s.trace }
func (s testSpanCarrier) SpanID() [8]byte   { return [8]byte{s.trace[0]} }

type testTraceFlagsCarrier struct {
	trace [16]byte
	span  [8]byte
	flags byte
}

func (c testTraceFlagsCarrier) TraceID() [16]byte { return c.trace }
func (c testTraceFlagsCarrier) SpanID() [8]byte   { return c.span }
func (c testTraceFlagsCarrier) TraceFlags() byte  { return c.flags }

type testSampledCarrier struct {
	trace   [16]byte
	span    [8]byte
	sampled bool
}

func (c testSampledCarrier) TraceID() [16]byte { return c.trace }
func (c testSampledCarrier) SpanID() [8]byte   { return c.span }
func (c testSampledCarrier) IsSampled() bool   { return c.sampled }

type testBothFlagsAndSampledCarrier struct {
	testTraceFlagsCarrier
	sampled bool
}

func (c testBothFlagsAndSampledCarrier) IsSampled() bool { return c.sampled }

type panicTraceFlagsCarrier struct{}

func (panicTraceFlagsCarrier) TraceID() [16]byte { return [16]byte{1} }
func (panicTraceFlagsCarrier) SpanID() [8]byte   { return [8]byte{2} }
func (panicTraceFlagsCarrier) TraceFlags() byte  { panic("boom in TraceFlags") }

type panicIsSampledCarrier struct{}

func (panicIsSampledCarrier) TraceID() [16]byte { return [16]byte{1} }
func (panicIsSampledCarrier) SpanID() [8]byte   { return [8]byte{2} }
func (panicIsSampledCarrier) IsSampled() bool   { panic("boom in IsSampled") }

func TestTraceFlags_PackingAndFallbacks(t *testing.T) {
	baseFlags := ffi.FlagDiagnosticEngine | ffi.FlagInlineCompletion
	tid := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	sid := [8]byte{21, 22, 23, 24, 25, 26, 27, 28}

	t.Run("plain TraceCarrier leaves trace flags zero", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), SpanContextKey, testSpanCarrier{trace: tid})
		hdr, err := callHeaderIDs(ctx, baseFlags, 0, nil, nil)
		if err != nil {
			t.Fatalf("callHeaderIDs: %v", err)
		}
		if hdr.Flags != baseFlags {
			t.Fatalf("Flags = %#08x, want %#08x", hdr.Flags, baseFlags)
		}
	})

	t.Run("TraceFlagsCarrier packs all 8 bits without clobbering lower flags", func(t *testing.T) {
		for _, want := range []byte{0x00, 0x01, 0x02, 0x03, 0xfe, 0xff} {
			ctx := context.WithValue(context.Background(), SpanContextKey, testTraceFlagsCarrier{
				trace: tid,
				span:  sid,
				flags: want,
			})
			hdr, err := callHeaderIDs(ctx, baseFlags, 0, nil, nil)
			if err != nil {
				t.Fatalf("flags %#02x: callHeaderIDs: %v", want, err)
			}
			wantFlags := baseFlags | (uint32(want) << ffi.FlagTraceFlagsShift)
			if hdr.Flags != wantFlags {
				t.Fatalf("flags %#02x: Flags = %#08x, want %#08x", want, hdr.Flags, wantFlags)
			}
			gotByte := byte((hdr.Flags & ffi.FlagTraceFlagsMask) >> ffi.FlagTraceFlagsShift)
			if gotByte != want {
				t.Fatalf("extracted trace flags = %#02x, want %#02x", gotByte, want)
			}
		}
	})

	t.Run("IsSampled fallback sets 0x01 when true and 0x00 when false", func(t *testing.T) {
		for _, sampled := range []bool{false, true} {
			ctx := context.WithValue(context.Background(), SpanContextKey, testSampledCarrier{
				trace:   tid,
				span:    sid,
				sampled: sampled,
			})
			hdr, err := callHeaderIDs(ctx, baseFlags, 0, nil, nil)
			if err != nil {
				t.Fatalf("sampled=%v: callHeaderIDs: %v", sampled, err)
			}
			var want byte
			if sampled {
				want = 0x01
			}
			wantFlags := baseFlags | (uint32(want) << ffi.FlagTraceFlagsShift)
			if hdr.Flags != wantFlags {
				t.Fatalf("sampled=%v: Flags = %#08x, want %#08x", sampled, hdr.Flags, wantFlags)
			}
		}
	})

	t.Run("TraceFlagsCarrier takes precedence over IsSampled", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), SpanContextKey, testBothFlagsAndSampledCarrier{
			testTraceFlagsCarrier: testTraceFlagsCarrier{trace: tid, span: sid, flags: 0x02},
			sampled:               true,
		})
		hdr, err := callHeaderIDs(ctx, baseFlags, 0, nil, nil)
		if err != nil {
			t.Fatalf("callHeaderIDs: %v", err)
		}
		wantFlags := baseFlags | (uint32(0x02) << ffi.FlagTraceFlagsShift)
		if hdr.Flags != wantFlags {
			t.Fatalf("Flags = %#08x, want %#08x", hdr.Flags, wantFlags)
		}
	})
}

func TestTraceFlags_PanickingCarrierRecoveredWithoutLeakingPermit(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	for name, carrier := range map[string]TraceCarrier{
		"TraceFlags": panicTraceFlagsCarrier{},
		"IsSampled":  panicIsSampledCarrier{},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), SpanContextKey, carrier)
			if _, err := h.Call(ctx, []byte{0, 1}); err == nil || !strings.Contains(err.Error(), "panicked") {
				t.Fatalf("Call with panicking %s: got %v, want panic error", name, err)
			}
			if n := len(h.state.sem); n != 0 {
				t.Fatalf("%d pool permit(s) held after panicking %s (I4)", n, name)
			}
		})
	}

	// Handle must remain usable and accept sampled trace flags end-to-end.
	ctx := context.WithValue(context.Background(), SpanContextKey, testTraceFlagsCarrier{
		trace: [16]byte{1},
		span:  [8]byte{2},
		flags: 0x01,
	})
	out, err := h.Call(ctx, []byte{0, 9})
	if err != nil || len(out) != 2 || out[1] != 9 {
		t.Fatalf("Call after panicking carriers: out=%v err=%v", out, err)
	}
}

var benchSink []byte

type benchExtractorKey struct{}

func benchmarkCallNoop(b *testing.B, ctx context.Context, opts ...Option) {
	allOpts := append([]Option{WithDiagnosticEngine()}, opts...)
	h, err := Open(allOpts...)
	if err != nil {
		b.Fatal(err)
	}
	defer h.Close()
	in := []byte{0, 1}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := h.Call(ctx, in)
		if err != nil {
			b.Fatal(err)
		}
		benchSink = out
	}
}

func BenchmarkCallNoopBare(b *testing.B) { benchmarkCallNoop(b, context.Background()) }

func BenchmarkCallNoopTraced(b *testing.B) {
	benchmarkCallNoop(b, context.WithValue(context.Background(), SpanContextKey, testSpanCarrier{trace: [16]byte{1}}))
}

func BenchmarkCallNoopExtractor(b *testing.B) {
	ctx := context.WithValue(context.Background(), benchExtractorKey{}, testSpanCarrier{trace: [16]byte{1}})
	extractor := func(c context.Context) ([16]byte, [8]byte, bool) {
		sc, ok := c.Value(benchExtractorKey{}).(testSpanCarrier)
		if !ok {
			return [16]byte{}, [8]byte{}, false
		}
		return sc.trace, [8]byte{sc.trace[0]}, true
	}
	benchmarkCallNoop(b, ctx, WithTraceExtractor(extractor))
}

// A SetNonblock failure on the duplicated write end must fail Open, wrap the
// cause, and close both descriptors of the pipe pair: Rust would otherwise own
// a blocking write end, and a full pipe would block a worker inside write.
func TestOpenSetNonblockFailureFailsAndClosesBothDescriptors(t *testing.T) {
	injected := errors.New("injected SetNonblock failure")
	prev := setNonblock
	t.Cleanup(func() { setNonblock = prev })
	setNonblock = func(int, bool) error { return injected }

	const rounds = 50
	before := procstat.RequireOpenFDs(t)
	for range rounds {
		h, err := Open(WithPoolSize(1))
		if err == nil {
			_ = h.Close()
			t.Fatal("Open succeeded although SetNonblock failed")
		}
		if !errors.Is(err, injected) {
			t.Fatalf("Open error %v does not wrap the injected failure", err)
		}
	}
	// A leaked descriptor per Open is 50 or 100 here; 10 absorbs background noise.
	if after := procstat.RequireOpenFDs(t); after-before > 10 {
		t.Fatalf("descriptors grew from %d to %d over %d failed Opens", before, after, rounds)
	}
}

// Pre-cancelled Wait on a live ticket marks it abandoned and returns ctx.Err()
// without allocating a wait channel.
func TestWaitPreCancelledSkipsWaitChanAndAbandons(t *testing.T) {
	const ticket = 42
	s := fakeWaitState(ticket)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := s.waitInternal(ctx, ticket)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled waitInternal returned %v, want context.Canceled", err)
	}

	s.mu.Lock()
	_, isAbandoned := s.abandoned[ticket]
	pendingLen := len(s.pending)
	waitChansLen := len(s.waitChans)
	abandonedCount := s.abandonedCount.Load()
	s.mu.Unlock()

	if !isAbandoned || abandonedCount != 1 {
		t.Fatalf("abandoned=%v abandonedCount=%d, want true and 1", isAbandoned, abandonedCount)
	}
	if pendingLen != 0 {
		t.Fatalf("pending has %d entries, want 0", pendingLen)
	}
	if waitChansLen != 0 {
		t.Fatalf("waitChans has %d entries, want 0 (no channel should be allocated)", waitChansLen)
	}

	// Second Wait on the now-abandoned ticket is refused as unknown.
	if _, _, err := s.waitInternal(context.Background(), ticket); !errors.Is(err, ErrUnknownTicket) {
		t.Fatalf("re-Wait on abandoned ticket returned %v, want ErrUnknownTicket", err)
	}
}

// In the ctx.Done() race window, when ticketCh already holds a panic result,
// waitInternal reports ErrPanic rather than ctx.Err() and does not abandon the
// ticket.
func TestWaitCtxDoneRacePreservesPanic(t *testing.T) {
	const ticket = 99
	s := fakeWaitState(ticket)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		_, _, err := s.waitInternal(ctx, ticket)
		done <- err
	}()

	var ch chan callResult
	discardTestWait(t, s, "waiter to register", func() bool {
		ch = s.pending[ticket]
		return ch != nil
	})

	// Hold mu across cancel so the waiter enters the ctx.Done() branch and
	// blocks on mu until we deliver ErrPanic into ticketCh.
	s.mu.Lock()
	cancel()
	time.Sleep(2 * time.Millisecond)
	s.pending[ticket] = nil
	ch <- callResult{err: &Error{Code: ffi.FFI_PANIC, Msg: "PANIC: raced"}}
	s.mu.Unlock()

	err := <-done
	if !errors.Is(err, ErrPanic) {
		t.Fatalf("raced ctx.Done with panic returned %v, want ErrPanic", err)
	}
	if got := s.abandonedCount.Load(); got != 0 {
		t.Fatalf("abandonedCount=%d after raced completion, want 0", got)
	}
	if len(s.sem) != 0 {
		t.Fatalf("sem len=%d after raced completion, want 0", len(s.sem))
	}
}

// An abandoned non-inline ticket whose job panics must still latch s.poisoned
// in drainPipe so later calls fail with ErrPoisoned (I2).
func TestAbandonedNonInlinePanicLatchesPoisoned(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := h.state

	// Mode 9 delay prefix: sleep 50 ms then run mode 1 (plain panic).
	ticket, err := h.Submit(context.Background(), []byte{9, 5, 1})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Abandon via Discard (which does not cancel the job) so the worker
	// deterministically reaches mode 1 and panics.
	if err := h.Discard(ticket); err != nil {
		t.Fatalf("Discard: %v", err)
	}

	// Wait until drainPipe processes the abandoned panic, clears abandoned
	// bookkeeping, releases the permit, and latches poisoned.
	discardTestWait(t, s, "abandoned panic to poison handle and release permit", func() bool {
		return s.poisoned.Load() && len(s.abandoned) == 0 && s.abandonedCount.Load() == 0 && len(s.sem) == 0
	})

	if _, err := h.Call(context.Background(), []byte{0, 1}); !errors.Is(err, ErrPoisoned) {
		t.Fatalf("Call after abandoned panic returned %v, want ErrPoisoned", err)
	}
}

func TestInlineCancelErrorsMatchSentinels(t *testing.T) {
	cases := []struct {
		tag    uint64
		target error
	}{
		{ffi.InlineCancelExplicit, context.Canceled},
		{ffi.InlineCancelDeadline, context.DeadlineExceeded},
		{ffi.InlineCancelShutdown, ErrShutdown},
	}
	for _, tc := range cases {
		err := inlineCancelError(tc.tag)
		if err == nil {
			t.Fatalf("tag %#x returned nil", tc.tag)
		}
		if !errors.Is(err, tc.target) {
			t.Fatalf("inlineCancelError(%#x) = %v, does not match %v", tc.tag, err, tc.target)
		}
		if !errors.Is(err, ffi.ErrGeneric) {
			t.Fatalf("inlineCancelError(%#x) = %v, does not match ErrGeneric", tc.tag, err)
		}
	}
}

func TestDeliverAbandonedSkipsInlineCopyAndReleasesPermit(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := h.state

	// Non-abandoned inline delivery must copy out of the caller's slice.
	buf := []byte("hello")
	s.sem <- struct{}{}
	s.mu.Lock()
	s.semTickets[1001] = struct{}{}
	s.mu.Unlock()
	s.deliver(1001, callResult{data: buf}, 0, slotTelemetry{}, true)
	buf[0] = 'X'
	got, err := h.Wait(context.Background(), 1001)
	if err != nil || string(got) != "hello" {
		t.Fatalf("non-abandoned inline copy: got (%q, %v), want (\"hello\", nil)", got, err)
	}
	if len(s.sem) != 0 {
		t.Fatalf("permit not released after Wait: len(sem)=%d", len(s.sem))
	}

	// Abandoned inline delivery must release the permit and perform zero allocations.
	payload := []byte("abandoned-payload")
	allocs := testing.AllocsPerRun(100, func() {
		s.sem <- struct{}{}
		s.mu.Lock()
		s.semTickets[1002] = struct{}{}
		s.markAbandonedLocked(1002)
		s.mu.Unlock()
		s.deliver(1002, callResult{data: payload}, 0, slotTelemetry{}, true)
	})
	if allocs != 0 {
		t.Fatalf("abandoned inline deliver allocated %.2f allocs/op, want 0", allocs)
	}
	if len(s.sem) != 0 {
		t.Fatalf("permit not released after abandoned deliver: len(sem)=%d", len(s.sem))
	}
}

func TestSubmitInputFastPathChecksCtxErrBeforeSemaphore(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := h.state

	// Fill the single semaphore slot so entering the select would only unblock
	// on ctx.Done; the fast path returns before touching s.sem or callHeaderIDs.
	s.sem <- struct{}{}
	defer func() { <-s.sem }()

	expired, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()

	// Precedence: input validation still runs before ctx.Err().
	if _, err := h.Submit(expired, make([]byte, MaxInlineBytes+1)); !errors.Is(err, ErrInputTooLarge) {
		t.Fatalf("oversized input with expired ctx: got %v, want ErrInputTooLarge", err)
	}

	// Valid input with expired ctx returns DeadlineExceeded with 0 allocs and without touching s.sem.
	if _, err := h.Submit(expired, []byte{0}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired ctx: got %v, want DeadlineExceeded", err)
	}
	if len(s.sem) != 1 {
		t.Fatalf("s.sem length changed: got %d, want 1", len(s.sem))
	}
}

func TestWaitInternalFastPathSkipsCancelWhenResultReady(t *testing.T) {
	t.Run("normal result returns ctx.Err and releases permit", func(t *testing.T) {
		h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		s := h.state

		// Submit a fast noop job and let it complete into s.completed, then test
		// waitInternal when ticketCh is pre-populated before ctx.Done fires.
		s.sem <- struct{}{}
		ticket := uint64(9001)
		s.mu.Lock()
		s.semTickets[ticket] = struct{}{}
		s.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// Simulate completion arriving while waiter is registered (or after it
		// already abandoned the ticket under an already-cancelled ctx).
		delivered := make(chan struct{})
		go func() {
			defer close(delivered)
			for {
				s.mu.Lock()
				_, inPending := s.pending[ticket]
				_, inAbandoned := s.abandoned[ticket]
				s.mu.Unlock()
				if inPending || inAbandoned {
					s.deliver(ticket, callResult{data: []byte("ok")}, 0, slotTelemetry{}, false)
					return
				}
				runtime.Gosched()
			}
		}()

		_, err = h.Wait(ctx, ticket)
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("got unexpected err: %v", err)
		}
		<-delivered
		if len(s.sem) != 0 {
			t.Fatalf("permit leaked: len(sem)=%d", len(s.sem))
		}
	})

	t.Run("panic result preserved over ctx.Err", func(t *testing.T) {
		h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		s := h.state

		s.sem <- struct{}{}
		ticket := uint64(9002)
		s.mu.Lock()
		s.semTickets[ticket] = struct{}{}
		s.completed[ticket] = callResult{err: ErrPanic}
		s.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err = h.Wait(ctx, ticket)
		if !errors.Is(err, ErrPanic) {
			t.Fatalf("got %v, want ErrPanic", err)
		}
		if len(s.sem) != 0 {
			t.Fatalf("permit leaked: len(sem)=%d", len(s.sem))
		}
	})
}
