package gusset

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"
	"syscall"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// inlineHeaderBytes is the ticket word and the length word that precede an
// inline result in a completion record: what a full record weighs beyond the
// result bytes it can carry. Taken from the header's two maxima rather than
// typed, so the reader cannot disagree with gusset.h about where the payload
// starts; tests/rust/constants_match.rs pins the difference to those two u64 words
// and fails if this file goes back to a literal.
const inlineHeaderBytes = ffi.InlineRecordMax - ffi.InlineResultMax

// ticketReaderSpin is how long the drain reader polls the pipe after a
// completion before parking in the netpoller.
//
// Parking hands the wake-up to epoll, and on virtualized hosts waking an idle
// thread costs tens of microseconds — the same cost the Rust workers avoid by
// polling their queue (pool::queue). A caller that submits again right after
// its result lands gets its next completion read by a goroutine that is still
// running. The budget restarts only when a ticket arrives, so an idle handle
// polls once and then parks: no CPU at rest.
const ticketReaderSpin = 50 * time.Microsecond

// ticketReaderSpinBusy is the longer poll used while exactly one submitted job
// is in flight, when that completion is the next thing to happen. A serial caller running
// ~100 µs jobs outlasted the 50 µs window and paid the wake cost on every call
// (~58 µs of overhead against raw cgo). Capped: a job longer than this parks
// the reader as before, so a long-running engine never costs a busy core.
//
// It is the ceiling, not a fixed window: see ticketReader.gapEWMA.
const ticketReaderSpinBusy = 200 * time.Microsecond

// slotTelemetry is the worker telemetry of one completion. available is false
// for a completion that came through the pipe, which carries none.
type slotTelemetry struct {
	ffi.SlotTelemetry
	available bool
}

// ticketReader reads completion records, several per system call.
//
// It used to be one io.ReadFull of 8 bytes per ticket, which under parallel
// load is one read syscall and one netpoller round per completion; a burst of
// completions now drains in a single read.
type ticketReader struct {
	f     *os.File
	rc    syscall.RawConn
	buf   [512]byte
	start int
	end   int
	// lastTicket is when the previous ticket was consumed.
	lastTicket time.Time
	// gapEWMA tracks the time between consecutive completions (1/8 weight
	// per sample). A lone job's poll lasts twice this, between
	// ticketReaderSpin and ticketReaderSpinBusy. A flat 200 us made the
	// reader spin through every GC pause of a 33 us-per-call stream of 64 KiB
	// results, keeping its P from the GC's idle mark workers (+10%), while
	// ~115 us jobs need the full window to avoid a park per call.
	gapEWMA time.Duration
	// inFlight reports whether a completion is imminent enough to poll for.
	inFlight func() bool
	// State for readFn, which is built once: a closure created per read
	// escapes through the RawConn interface and cost three allocations per
	// call (3 -> 6 allocs/op on CallNoop).
	dst    []byte
	n      int
	rerr   error
	readFn func(uintptr) bool
	// readMode selects readOnce's behaviour on EAGAIN (see readSpin etc.).
	readMode int

	// Completion ring (gusset_handle_ring); !ring.Attached() without one.
	ring ffi.Ring
	// head is the next ring position to consume; only this reader moves it.
	head uint64
	mask uint64
	// ringData holds the last inline result taken from the ring: the slot
	// is handed back to the producers before next returns.
	ringData [ffi.InlineResultMax]byte
	// overflowSeen counts records read from the pipe while a ring is attached,
	// to compare with the ring's overflow counter.
	overflowSeen uint64
	// tokensOwed counts wake tokens a worker has written, or is about to
	// write, and this reader has not read yet.
	tokensOwed int
	// yieldEachPoll reports whether a poll must yield its P (see pollPause).
	// nil means always, for a reader that is not attached to a handle.
	yieldEachPoll func() bool
	// noSpin disables polling completely so the reader parks immediately
	// (SpinLowCPU).
	noSpin bool
	// readTelemetry is true when the handle has a CallObserver configured
	// (GUSSET_FLAG_TELEMETRY). When false, popRing never loads a slot's
	// telemetry.
	readTelemetry bool
	// lastTelemetry holds the telemetry for the most recently returned record.
	lastTelemetry slotTelemetry
}

// readOnce behaviours on EAGAIN.
const (
	readSpin = iota // poll the pipe for the spin budget, then park (no ring)
	readPark        // park at once: the ring was already polled
	readNow         // return with nothing: never block
)

// attachRing switches the reader to the shared-memory ring.
func (tr *ticketReader) attachRing(r ffi.Ring) error {
	if err := ffi.ValidateRing(r); err != nil {
		return err
	}
	tr.ring = r
	tr.mask = r.Capacity - 1
	return nil
}

func newTicketReader(f *os.File) *ticketReader {
	tr := &ticketReader{f: f}
	if rc, err := f.SyscallConn(); err == nil {
		tr.rc = rc
	}
	tr.readFn = tr.readOnce
	return tr
}

// isInlineCancelTag reports whether word 1 of an inline record is one of the
// three cancel-reason sentinels (16-byte record, zero payload bytes).
func isInlineCancelTag(n uint64) bool {
	return ffi.IsInlineCancelTag(n)
}

// next returns the next completion: its ticket and, for an inline record
// (GUSSET_FLAG_INLINE_COMPLETION, GUSSET_FLAG_INLINE_ERROR), the result bytes,
// error message (which alias the reader's buffers and are valid only until the
// following call), or a non-zero CancelTag. A bare ticket's outcome is
// collected with gusset_take.
func (tr *ticketReader) next() (ffi.Record, error) {
	if !tr.ring.Attached() {
		return tr.nextPipe()
	}
	for {
		if tr.ringReady() {
			return tr.popRing()
		}
		// Whole records already read from the pipe: overflow, or wake tokens.
		if rec, size, err := tr.parseBuffered(); err != nil {
			return ffi.Record{}, err
		} else if size > 0 {
			tr.start += size
			if rec.Ticket == 0 && !rec.Inline {
				if tr.tokensOwed > 0 {
					tr.tokensOwed--
				}
				continue
			}
			tr.overflowSeen++
			if tr.readTelemetry {
				tr.lastTelemetry = slotTelemetry{}
			}
			tr.completed()
			return rec, nil
		}
		if tr.tokensOwed > 0 {
			tr.reconcileFailedWakes()
		}
		// Bytes are in the pipe, or about to be: take what is there without
		// blocking. Tokens must not pile up unread, or the pipe would fill.
		if tr.overflowPending() || tr.tokensOwed > 0 {
			before := tr.end
			if err := tr.fillMode(readNow); err != nil {
				tr.tokensOwed = 0
				return ffi.Record{}, err
			}
			if tr.end != before {
				continue
			}
		}
		if err := tr.waitRing(); err != nil {
			return ffi.Record{}, err
		}
	}
}

// ringReady reports whether the slot at the reader's position is published.
func (tr *ticketReader) ringReady() bool {
	return tr.ring.Ready(tr.head, tr.mask)
}

// popRing takes the published slot at the reader's position and hands it
// back to the producers.
func (tr *ticketReader) popRing() (ffi.Record, error) {
	if tr.readTelemetry {
		tr.lastTelemetry = slotTelemetry{tr.ring.Telemetry(tr.head, tr.mask), true}
	}
	rec, err := tr.ring.Pop(tr.head, tr.mask, tr.ringData[:])
	if err != nil {
		return ffi.Record{}, err
	}
	tr.head++
	tr.completed()
	return rec, nil
}

// overflowPending reports records the workers sent through the pipe that
// this reader has not read yet.
func (tr *ticketReader) overflowPending() bool {
	ov := tr.ring.Overflow()
	return int64(ov-tr.overflowSeen) > 0
}

// waitRing polls the ring until something arrives or the spin budget runs
// out, then parks on the pipe behind the waiting flag (gusset.h).
func (tr *ticketReader) waitRing() error {
	if !tr.noSpin && !tr.lastTicket.IsZero() {
		budget := tr.spinBudget()
		if budget > 0 {
			for i := 0; ; i++ {
				if tr.ringReady() || tr.overflowPending() {
					return nil
				}
				if i&7 == 7 && time.Since(tr.lastTicket) >= budget {
					break
				}
				tr.pollPause()
			}
		}
	}
	// OrWaiting sets bit 0 (waiting flag) with sequential consistency
	// before reading the ring slot sequence in ringReady, without clobbering
	// any failed-wake count recorded by Rust in bits 1..31.
	tr.ring.OrWaiting(1)
	var err error
	if !tr.ringReady() && !tr.overflowPending() {
		err = tr.fillMode(readPark)
	}
	// Bit 0 == 0 means a worker took the flag and owes a token (possibly
	// already read into the buffer, which then pays it off). Bits 1..31 hold
	// the count of wake-token pipe writes that failed and will never arrive.
	prev := tr.ring.SwapWaiting(0)
	if prev&1 == 0 {
		tr.tokensOwed++
	}
	if failed := int(prev >> 1); failed > 0 {
		tr.tokensOwed -= failed
		if tr.tokensOwed < 0 {
			tr.tokensOwed = 0
		}
	}
	if err != nil {
		tr.tokensOwed = 0
	}
	return err
}

// reconcileFailedWakes drains any failed wake-token writes recorded in bits
// 1..31 of RingShared.waiting after waitRing returned, preventing permanent
// tokensOwed drift and continuous fillMode(readNow) polling.
func (tr *ticketReader) reconcileFailedWakes() {
	if tr.ring.Waiting()>>1 == 0 {
		return
	}
	prev := tr.ring.SwapWaiting(0)
	if failed := int(prev >> 1); failed > 0 {
		tr.tokensOwed -= failed
		if tr.tokensOwed < 0 {
			tr.tokensOwed = 0
		}
	}
}

// parseBuffered parses one whole record from bytes already read, without
// reading more. size is 0 when no whole record is buffered.
func (tr *ticketReader) parseBuffered() (rec ffi.Record, size int, err error) {
	b := tr.buf[tr.start:tr.end]
	if len(b) < 8 {
		return ffi.Record{}, 0, nil
	}
	word0 := binary.NativeEndian.Uint64(b)
	size = 8
	var word1 uint64
	if word0&ffi.InlineRecordFlag != 0 {
		if len(b) < inlineHeaderBytes {
			return ffi.Record{}, 0, nil
		}
		size = inlineHeaderBytes
		word1 = binary.NativeEndian.Uint64(b[8:])
	}
	rec, n, err := ffi.DecodeRecordHeader(word0, word1)
	if err != nil {
		// Rust never writes this; a stream that does is not ours to parse.
		return ffi.Record{}, 0, err
	}
	if !rec.Inline {
		return rec, size, nil
	}
	size += (n + 7) &^ 7
	if len(b) < size {
		return ffi.Record{}, 0, nil
	}
	if rec.Ticket == 0 {
		return ffi.Record{}, 0, errors.New("gusset: corrupt completion record (inline ticket 0)")
	}
	if rec.CancelTag == 0 {
		rec.Data = b[inlineHeaderBytes : inlineHeaderBytes+n]
	}
	return rec, size, nil
}

// fillMode reads more pipe bytes after the buffered ones, with the given
// EAGAIN behaviour. A record is one atomic write under PIPE_BUF, but a read
// may still end partway through one when the buffer fills, so the unread tail
// moves to the front and the next read completes it.
func (tr *ticketReader) fillMode(mode int) error {
	if tr.start > 0 {
		copy(tr.buf[:], tr.buf[tr.start:tr.end])
		tr.end -= tr.start
		tr.start = 0
	}
	tr.readMode = mode
	n, err := tr.fill(tr.buf[tr.end:])
	tr.readMode = readSpin
	tr.end += n
	return err
}

// nextPipe is next without a ring: every completion comes through the pipe.
//
// A read error is returned only once the bytes read before it hold no whole
// record, so a record that arrived with the error is still delivered.
func (tr *ticketReader) nextPipe() (ffi.Record, error) {
	var readErr error
	for {
		rec, size, err := tr.parseBuffered()
		if err != nil {
			return ffi.Record{}, err
		}
		if size > 0 {
			if rec.Ticket == 0 {
				// Without a ring nothing writes wake tokens, and tickets start at 1.
				return ffi.Record{}, errors.New("gusset: corrupt completion record (ticket 0)")
			}
			tr.start += size
			if tr.readTelemetry {
				tr.lastTelemetry = slotTelemetry{}
			}
			tr.completed()
			return rec, nil
		}
		if readErr != nil {
			return ffi.Record{}, readErr
		}
		readErr = tr.fillMode(readSpin)
	}
}

// fill reads what is available, polling briefly before letting the netpoller
// park the goroutine. Returns io.EOF when every write end is closed.
func (tr *ticketReader) fill(p []byte) (int, error) {
	if tr.rc == nil {
		return io.ReadAtLeast(tr.f, p, 1)
	}
	tr.dst, tr.n, tr.rerr = p, 0, nil
	err := tr.rc.Read(tr.readFn)
	tr.dst = nil
	if err != nil {
		return tr.n, err // deadline set by close, or the file was closed
	}
	return tr.n, tr.rerr
}

// pollPause runs between two polls.
//
// A goroutine readied by a delivery goes to this P's runnext slot, which
// another P steals only after a pause of its own (~3 us), so the reader
// yields on every poll to let it run. Each yield also queues the reader
// globally and, with a P idle and no thread spinning, wakes a thread with a
// system call (pthread_cond_signal on darwin), several microseconds each.
// Polled through a lone job, those wakes grew a serial Call's overhead with
// the job's length: 200k serial Calls on an M5 Pro spent 1.5 us each in
// runtime.wakep at ~0.7 us jobs and 5.9 us at ~7 us jobs, 78% of it from the
// reader's own yields.
//
// So for a lone call with a P to spare (quietAt) the poll does not yield: its
// waiter polls for the result itself (waitInternal), and drainPipe yields once
// after a delivery that readied someone. With one P nothing else runs until
// the reader yields, and that yield wakes no thread because no P is idle; with
// two, the quiet reader and its polling waiter held both and every other
// goroutine waited for a preemption. Under parallel load quiet polling held up
// the callers the reader readies (0.7 us and 7 us jobs on 18 Ps regressed), so
// it yields there as before.
func (tr *ticketReader) pollPause() {
	if tr.yieldsEachPoll() {
		runtime.Gosched()
	}
}

// yieldsEachPoll reports whether pollPause yields.
func (tr *ticketReader) yieldsEachPoll() bool {
	return tr.yieldEachPoll == nil || tr.yieldEachPoll()
}

func (tr *ticketReader) spinBudget() time.Duration {
	if tr.noSpin {
		return 0
	}
	if tr.inFlight != nil && tr.inFlight() {
		return min(max(2*tr.gapEWMA, ticketReaderSpin), ticketReaderSpinBusy)
	}
	return ticketReaderSpin
}

// completed stamps a consumed completion and folds the gap since the last
// one into gapEWMA. Gaps past the busy ceiling are idle time, not job
// length, and are left out.
func (tr *ticketReader) completed() {
	now := time.Now()
	if !tr.lastTicket.IsZero() {
		if gap := now.Sub(tr.lastTicket); gap < 4*ticketReaderSpinBusy {
			tr.gapEWMA += (gap - tr.gapEWMA) / 8
		}
	}
	tr.lastTicket = now
}

// readOnce is the RawConn.Read callback: true when done, false to park.
func (tr *ticketReader) readOnce(fd uintptr) bool {
	for {
		m, e := syscall.Read(int(fd), tr.dst)
		switch {
		case m > 0:
			tr.n = m
			return true
		case e == nil && m == 0:
			tr.rerr = io.EOF
			return true
		case e == syscall.EINTR:
			continue
		case e == syscall.EAGAIN:
			switch tr.readMode {
			case readNow:
				return true // tr.n stays 0
			case readPark:
				return false
			}
			if !tr.noSpin && !tr.lastTicket.IsZero() && time.Since(tr.lastTicket) < tr.spinBudget() {
				tr.pollPause()
				continue
			}
			return false // park until readable
		default:
			tr.rerr = e
			return true
		}
	}
}
