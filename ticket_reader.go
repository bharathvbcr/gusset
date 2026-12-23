package gusset

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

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

	// Completion ring (gusset_handle_ring); ring.Owner is nil without one.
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
}

// readOnce behaviours on EAGAIN.
const (
	readSpin = iota // poll the pipe for the spin budget, then park (no ring)
	readPark        // park at once: the ring was already polled
	readNow         // return with nothing: never block
)

// attachRing switches the reader to the shared-memory ring.
func (tr *ticketReader) attachRing(r ffi.Ring) {
	if r.Owner == nil || r.Shared == nil || r.Slots == nil || r.Capacity == 0 || r.Capacity&(r.Capacity-1) != 0 {
		tr.ring = ffi.Ring{}
		tr.mask = 0
		return
	}
	tr.ring = r
	tr.mask = r.Capacity - 1
}

func newTicketReader(f *os.File) *ticketReader {
	tr := &ticketReader{f: f}
	if rc, err := f.SyscallConn(); err == nil {
		tr.rc = rc
	}
	tr.readFn = tr.readOnce
	return tr
}

// ringFrame is one decoded completion or intermediate frame from the ring or pipe.
// data aliases the reader's buffer and is valid only until the next read.
type ringFrame struct {
	ticket   uint64
	kind     uint64
	inline   bool
	data     []byte
	frameKey uint64
	hostOp   uint32
}

// next returns the next completion: its ticket and, for an inline record
// (GUSSET_FLAG_INLINE_COMPLETION), the result bytes, which alias the reader's
// buffers and are valid only until the following call. inline is false for a
// bare ticket, whose outcome is collected with gusset_take.
func (tr *ticketReader) next() (ticket uint64, data []byte, inline bool, err error) {
	f, err := tr.nextFrame()
	if err != nil {
		return 0, nil, false, err
	}
	return f.ticket, f.data, f.inline, nil
}

// nextFrame returns the next final completion, streaming chunk, or host-call frame.
func (tr *ticketReader) nextFrame() (ringFrame, error) {
	if tr.ring.Owner == nil {
		return tr.nextPipe()
	}
	for {
		if tr.ringReady() {
			return tr.popRing()
		}
		// Whole records already read from the pipe: overflow, or wake tokens.
		if f, size, err := tr.parseBufferedFrame(); err != nil {
			return ringFrame{}, err
		} else if size > 0 {
			tr.start += size
			if f.ticket == 0 && f.kind == ffi.FrameKindFinal && !f.inline {
				if tr.tokensOwed > 0 {
					tr.tokensOwed--
				}
				continue
			}
			tr.overflowSeen++
			tr.completed()
			return f, nil
		}
		// Bytes are in the pipe, or about to be: take what is there without
		// blocking. Tokens must not pile up unread, or the pipe would fill.
		if tr.overflowPending() || tr.tokensOwed > 0 {
			before := tr.end
			if err := tr.fillMode(readNow); err != nil {
				return ringFrame{}, err
			}
			if tr.end != before {
				continue
			}
		}
		if err := tr.waitRing(); err != nil {
			return ringFrame{}, err
		}
	}
}

// ringSlot is the slot at the reader's position.
func (tr *ticketReader) ringSlot() unsafe.Pointer {
	return unsafe.Add(tr.ring.Slots, uintptr(tr.head&tr.mask)*ffi.RingSlotBytes)
}

// ringReady reports whether the slot at the reader's position is published.
func (tr *ticketReader) ringReady() bool {
	return atomic.LoadUint64((*uint64)(tr.ringSlot())) == tr.head+1
}

// popRing takes the published slot at the reader's position and hands it
// back to the producers.
func (tr *ticketReader) popRing() (ringFrame, error) {
	slot := tr.ringSlot()
	rec := unsafe.Add(slot, ffi.RingSlotOffRecord)
	w := atomic.LoadUint64((*uint64)(rec))
	inline := w&ffi.InlineRecordFlag != 0
	kind := w & ffi.FrameKindMask
	ticket := w &^ (ffi.InlineRecordFlag | ffi.FrameKindMask)
	f := ringFrame{ticket: ticket, kind: kind, inline: inline}

	switch kind {
	case ffi.FrameKindFinal:
		if inline {
			n := atomic.LoadUint64((*uint64)(unsafe.Add(rec, 8)))
			if n > uint64(ffi.InlineResultMax) {
				return ringFrame{}, fmt.Errorf("gusset: corrupt ring record (length %d)", n)
			}
			// Ordered after the acquire load of the sequence in ringReady.
			copy(tr.ringData[:n], unsafe.Slice((*byte)(unsafe.Add(rec, inlineHeaderBytes)), n))
			f.data = tr.ringData[:n]
		}
	case ffi.FrameKindChunk:
		if inline {
			n := atomic.LoadUint64((*uint64)(unsafe.Add(rec, 8)))
			if n > uint64(ffi.InlineResultMax) {
				return ringFrame{}, fmt.Errorf("gusset: corrupt ring chunk record (length %d)", n)
			}
			copy(tr.ringData[:n], unsafe.Slice((*byte)(unsafe.Add(rec, inlineHeaderBytes)), n))
			f.data = tr.ringData[:n]
		} else {
			f.frameKey = atomic.LoadUint64((*uint64)(unsafe.Add(rec, 8)))
		}
	case ffi.FrameKindHostCall:
		if inline {
			meta := atomic.LoadUint64((*uint64)(unsafe.Add(rec, 8)))
			f.hostOp = uint32(meta >> 32)
			n := meta & 0xFFFFFFFF
			if n > uint64(ffi.InlineResultMax) {
				return ringFrame{}, fmt.Errorf("gusset: corrupt ring host_call record (length %d)", n)
			}
			copy(tr.ringData[:n], unsafe.Slice((*byte)(unsafe.Add(rec, inlineHeaderBytes)), n))
			f.data = tr.ringData[:n]
		} else {
			f.frameKey = atomic.LoadUint64((*uint64)(unsafe.Add(rec, 8)))
			f.hostOp = uint32(atomic.LoadUint64((*uint64)(unsafe.Add(rec, inlineHeaderBytes))))
		}
	default:
		return ringFrame{}, fmt.Errorf("gusset: corrupt ring record (unknown frame kind %d)", kind>>ffi.FrameKindShift)
	}

	if ticket == 0 {
		// Tickets start at 1 and a ring slot never carries a wake token, so a
		// zero id is a corrupt slot, not a completion.
		return ringFrame{}, fmt.Errorf("gusset: corrupt ring record (ticket 0)")
	}
	atomic.StoreUint64((*uint64)(slot), tr.head+tr.ring.Capacity)
	tr.head++
	tr.completed()
	return f, nil
}

// overflowPending reports records the workers sent through the pipe that
// this reader has not read yet.
func (tr *ticketReader) overflowPending() bool {
	ov := atomic.LoadUint64((*uint64)(unsafe.Add(tr.ring.Shared, ffi.RingOffOverflow)))
	return int64(ov-tr.overflowSeen) > 0
}

// waitRing polls the ring until something arrives or the spin budget runs
// out, then parks on the pipe behind the waiting flag (gusset.h).
func (tr *ticketReader) waitRing() error {
	if !tr.lastTicket.IsZero() {
		budget := tr.spinBudget()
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
	waiting := (*uint32)(unsafe.Add(tr.ring.Shared, ffi.RingOffWaiting))
	// atomic.SwapUint32 emits SWPALW on ARM64 (AcqRel), enforcing sequential
	// consistency before reading the ring slot sequence in ringReady.
	atomic.SwapUint32(waiting, 1)
	var err error
	if !tr.ringReady() && !tr.overflowPending() {
		err = tr.fillMode(readPark)
	}
	// A 0 here means a worker took the flag and owes a token (possibly
	// already read into the buffer, which then pays it off).
	if atomic.SwapUint32(waiting, 0) == 0 {
		tr.tokensOwed++
	}
	return err
}

// parseBuffered parses one whole record from bytes already read, without
// reading more. size is 0 when no whole record is buffered.
func (tr *ticketReader) parseBuffered() (ticket uint64, data []byte, inline bool, size int, err error) {
	f, size, err := tr.parseBufferedFrame()
	if err != nil {
		return 0, nil, false, 0, err
	}
	return f.ticket, f.data, f.inline, size, nil
}

// parseBufferedFrame parses one whole completion or intermediate frame from
// bytes already read, without reading more. size is 0 when no whole record is buffered.
func (tr *ticketReader) parseBufferedFrame() (f ringFrame, size int, err error) {
	b := tr.buf[tr.start:tr.end]
	if len(b) < 8 {
		return ringFrame{}, 0, nil
	}
	w := binary.NativeEndian.Uint64(b)
	inline := w&ffi.InlineRecordFlag != 0
	kind := w & ffi.FrameKindMask
	ticket := w &^ (ffi.InlineRecordFlag | ffi.FrameKindMask)
	f = ringFrame{ticket: ticket, kind: kind, inline: inline}

	switch kind {
	case ffi.FrameKindFinal:
		if !inline {
			return f, 8, nil
		}
		if len(b) < inlineHeaderBytes {
			return ringFrame{}, 0, nil
		}
		n := binary.NativeEndian.Uint64(b[8:inlineHeaderBytes])
		if n > uint64(ffi.InlineResultMax) {
			// Rust never writes this; a stream that does is not ours to parse.
			return ringFrame{}, 0, fmt.Errorf("gusset: corrupt completion record (length %d)", n)
		}
		size = inlineHeaderBytes + (int(n)+7)&^7
		if len(b) < size {
			return ringFrame{}, 0, nil
		}
		if ticket == 0 {
			return ringFrame{}, 0, fmt.Errorf("gusset: corrupt completion record (inline ticket 0)")
		}
		f.data = b[inlineHeaderBytes : inlineHeaderBytes+int(n)]
		return f, size, nil

	case ffi.FrameKindChunk:
		if len(b) < inlineHeaderBytes {
			return ringFrame{}, 0, nil
		}
		if !inline {
			if ticket == 0 {
				return ringFrame{}, 0, fmt.Errorf("gusset: corrupt chunk record (ticket 0)")
			}
			f.frameKey = binary.NativeEndian.Uint64(b[8:inlineHeaderBytes])
			return f, inlineHeaderBytes, nil
		}
		n := binary.NativeEndian.Uint64(b[8:inlineHeaderBytes])
		if n > uint64(ffi.InlineResultMax) {
			return ringFrame{}, 0, fmt.Errorf("gusset: corrupt chunk record (length %d)", n)
		}
		size = inlineHeaderBytes + (int(n)+7)&^7
		if len(b) < size {
			return ringFrame{}, 0, nil
		}
		if ticket == 0 {
			return ringFrame{}, 0, fmt.Errorf("gusset: corrupt chunk record (inline ticket 0)")
		}
		f.data = b[inlineHeaderBytes : inlineHeaderBytes+int(n)]
		return f, size, nil

	case ffi.FrameKindHostCall:
		if !inline {
			const hostBufSize = inlineHeaderBytes + 8
			if len(b) < hostBufSize {
				return ringFrame{}, 0, nil
			}
			if ticket == 0 {
				return ringFrame{}, 0, fmt.Errorf("gusset: corrupt host_call record (ticket 0)")
			}
			f.frameKey = binary.NativeEndian.Uint64(b[8:inlineHeaderBytes])
			f.hostOp = uint32(binary.NativeEndian.Uint64(b[inlineHeaderBytes:hostBufSize]))
			return f, hostBufSize, nil
		}
		if len(b) < inlineHeaderBytes {
			return ringFrame{}, 0, nil
		}
		meta := binary.NativeEndian.Uint64(b[8:inlineHeaderBytes])
		f.hostOp = uint32(meta >> 32)
		n := meta & 0xFFFFFFFF
		if n > uint64(ffi.InlineResultMax) {
			return ringFrame{}, 0, fmt.Errorf("gusset: corrupt host_call record (length %d)", n)
		}
		size = inlineHeaderBytes + (int(n)+7)&^7
		if len(b) < size {
			return ringFrame{}, 0, nil
		}
		if ticket == 0 {
			return ringFrame{}, 0, fmt.Errorf("gusset: corrupt host_call record (inline ticket 0)")
		}
		f.data = b[inlineHeaderBytes : inlineHeaderBytes+int(n)]
		return f, size, nil

	default:
		return ringFrame{}, 0, fmt.Errorf("gusset: corrupt completion record (unknown frame kind %d)", kind>>ffi.FrameKindShift)
	}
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
func (tr *ticketReader) nextPipe() (ringFrame, error) {
	var readErr error
	for {
		f, size, err := tr.parseBufferedFrame()
		if err != nil {
			return ringFrame{}, err
		}
		if size > 0 {
			if f.ticket == 0 {
				// Without a ring nothing writes wake tokens, and tickets start at 1.
				return ringFrame{}, fmt.Errorf("gusset: corrupt completion record (ticket 0)")
			}
			tr.start += size
			tr.completed()
			return f, nil
		}
		if readErr != nil {
			return ringFrame{}, readErr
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
			if !tr.lastTicket.IsZero() && time.Since(tr.lastTicket) < tr.spinBudget() {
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
