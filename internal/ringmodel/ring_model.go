package ringmodel

import (
	"encoding/binary"
	"fmt"
	"strings"
)

// RingConfig configures a small-step exploration of Gusset's Vyukov MPSC
// completion ring (crates/gusset/src/pool/ring.rs) and ticketReader wake-up
// handshake (ticket_reader.go).
type RingConfig struct {
	// Capacity is the number of ring slots (power of two, e.g. 2 or 4).
	Capacity uint64
	// ProducerTickets defines each concurrent producer's ticket sequence.
	// Every ticket must be unique and non-zero (ticket 0 is the wake token).
	ProducerTickets [][]uint64
	// PipeCap is the bounded capacity of the completion/wake pipe in records.
	// Defaults to max(len(ProducerTickets), 2) if <= 0.
	PipeCap int
	// StoreBuffer enables a 1-entry TSO store buffer per producer for
	// Release stores (slot.seq = pos+1), allowing deterministic Dekker fence
	// proofs for Ring::take_waiter (ring.rs:L159).
	StoreBuffer bool

	// Fault-injection mutations (all false for the contracted production protocol):

	// SkipWaitingRecheck omits the `!ringReady() && !overflowPending()` check
	// after `SwapUint32(waiting, 1)` in ticketReader.waitRing (ticket_reader.go:L228).
	SkipWaitingRecheck bool
	// OmitDekkerFence omits `fence(Ordering::SeqCst)` in Ring::take_waiter
	// (ring.rs:L159). Requires StoreBuffer=true to expose weak-memory reordering.
	OmitDekkerFence bool
	// ReorderPublishAndWaitingLoad loads `waiting` before storing `slot.seq = pos+1`
	// (models compiler/CPU reordering of ring.rs:L138 and ring.rs:L160 under SC).
	ReorderPublishAndWaitingLoad bool
	// OverflowBeforePipeWrite calls `note_overflow()` before writing the
	// overflow record to the pipe (violates completion.rs:L181-L189).
	OverflowBeforePipeWrite bool
	// SkipTokensOwed omits `tokensOwed++` and the `tokensOwed > 0` non-blocking
	// pipe drain (violates ticket_reader.go:L147, L233-L235).
	SkipTokensOwed bool
	// PublishSeqBeforePayload stores `slot.seq = pos+1` before writing the
	// slot's payload words (violates ring.rs:L135-L138).
	PublishSeqBeforePayload bool
	// SkipTailCAS replaces the `tail` CAS with a non-atomic load+increment
	// (violates ring.rs:L127-L132).
	SkipTailCAS bool
}

type ringSlot struct {
	seq   uint64
	word0 uint64
	word1 uint64
}

type pipeRecord struct {
	ticket uint64 // 0 = wake token; non-zero = overflow completion ticket
	word1  uint64 // checksum ^ticket for overflow completions
}

type storeBufEntry struct {
	active bool
	slot   uint64
	seqVal uint64
}

type prodPC uint8

const (
	pLoadTail prodPC = iota
	pLoadSeq
	pCASTail
	pWriteWord0
	pWriteWord1
	pStoreSeq
	pFence
	pCheckWaiting
	pCheckWaitingEarly // only used when ReorderPublishAndWaitingLoad=true
	pSwapWaiting
	pPipeWriteToken
	pPipeWriteOverflow
	pNoteOverflow
	pDone
)

type producerState struct {
	tickets       []uint64
	idx           int
	pc            prodPC
	pos           uint64
	claimedPos    uint64
	sawWaiting    bool
	publishedInSB bool
	sb            storeBufEntry
}

type readerPC uint8

const (
	rCheckRing readerPC = iota
	rReadWord0
	rReadWord1
	rReleaseSlot
	rCheckBuf
	rCheckPipeDrain
	rAnnounceWait
	rRecheckRing
	rParkPipe
	rClearWait
)

type readerState struct {
	pc           readerPC
	head         uint64
	overflowSeen uint64
	tokensOwed   int
	buf          []pipeRecord
	latchedW0    uint64
	latchedW1    uint64
	delivered    uint64 // bitmask for tickets 1..63
	deliveredCnt int
}

// RingModel implements Model for Gusset's MPSC ring and wake-up handshake.
type RingModel struct {
	cfg           RingConfig
	mask          uint64
	totalExpected int

	// Shared ring state (crates/gusset/src/pool/ring.rs:L46-L72)
	tail     uint64
	slots    []ringSlot
	waiting  uint32
	overflow uint64

	// Bounded POSIX pipe state (ticket_reader.go / completion.rs)
	pipe []pipeRecord

	producers []producerState
	reader    readerState
}

// NewRingModel constructs an initial RingModel for exploration.
func NewRingModel(cfg RingConfig) *RingModel {
	if cfg.Capacity < 2 || cfg.Capacity&(cfg.Capacity-1) != 0 {
		panic(fmt.Sprintf("ringmodel: capacity must be a power of two >= 2, got %d", cfg.Capacity))
	}
	if cfg.PipeCap <= 0 {
		cfg.PipeCap = max(len(cfg.ProducerTickets)*2, 4)
	}

	slots := make([]ringSlot, cfg.Capacity)
	for i := uint64(0); i < cfg.Capacity; i++ {
		slots[i].seq = i // ring.rs:L87
	}

	prods := make([]producerState, len(cfg.ProducerTickets))
	total := 0
	for i, ts := range cfg.ProducerTickets {
		pc := pLoadTail
		if len(ts) == 0 {
			pc = pDone
		}
		prods[i] = producerState{
			tickets: ts,
			pc:      pc,
		}
		total += len(ts)
	}

	return &RingModel{
		cfg:           cfg,
		mask:          cfg.Capacity - 1,
		totalExpected: total,
		slots:         slots,
		producers:     prods,
	}
}

func (m *RingModel) NumActors() int {
	n := len(m.producers) + 1 // producers + reader
	if m.cfg.StoreBuffer {
		n++ // store-buffer flush actor
	}
	return n
}

func (m *RingModel) readerID() int { return len(m.producers) }
func (m *RingModel) flushID() int  { return len(m.producers) + 1 }

func (m *RingModel) ActorName(id int) string {
	if id < len(m.producers) {
		return fmt.Sprintf("P%d", id)
	}
	if id == m.readerID() {
		return "Reader"
	}
	return "FlushSB"
}

func (m *RingModel) Clone() Model {
	cp := *m
	cp.slots = make([]ringSlot, len(m.slots))
	copy(cp.slots, m.slots)
	cp.pipe = make([]pipeRecord, len(m.pipe))
	copy(cp.pipe, m.pipe)
	cp.producers = make([]producerState, len(m.producers))
	copy(cp.producers, m.producers)
	cp.reader.buf = make([]pipeRecord, len(m.reader.buf))
	copy(cp.reader.buf, m.reader.buf)
	return &cp
}

func (m *RingModel) CanonicalKey() string {
	buf := make([]byte, 0, 96)
	buf = binary.LittleEndian.AppendUint64(buf, m.tail)
	buf = binary.LittleEndian.AppendUint32(buf, m.waiting)
	buf = binary.LittleEndian.AppendUint64(buf, m.overflow)
	for _, s := range m.slots {
		buf = binary.LittleEndian.AppendUint64(buf, s.seq)
		buf = binary.LittleEndian.AppendUint64(buf, s.word0)
		buf = binary.LittleEndian.AppendUint64(buf, s.word1)
	}
	buf = append(buf, byte(len(m.pipe)))
	for _, pr := range m.pipe {
		buf = binary.LittleEndian.AppendUint64(buf, pr.ticket)
	}
	buf = append(buf, byte(m.reader.pc))
	buf = binary.LittleEndian.AppendUint64(buf, m.reader.head)
	buf = binary.LittleEndian.AppendUint64(buf, m.reader.overflowSeen)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.reader.tokensOwed))
	buf = binary.LittleEndian.AppendUint64(buf, m.reader.latchedW0)
	buf = binary.LittleEndian.AppendUint64(buf, m.reader.latchedW1)
	buf = binary.LittleEndian.AppendUint64(buf, m.reader.delivered)
	buf = append(buf, byte(len(m.reader.buf)))
	for _, br := range m.reader.buf {
		buf = binary.LittleEndian.AppendUint64(buf, br.ticket)
	}
	for _, p := range m.producers {
		flags := byte(0)
		if p.sawWaiting {
			flags |= 1
		}
		if p.sb.active {
			flags |= 2
		}
		buf = append(buf, byte(p.pc), byte(p.idx), flags)
		buf = binary.LittleEndian.AppendUint64(buf, p.pos)
		buf = binary.LittleEndian.AppendUint64(buf, p.claimedPos)
		if p.sb.active {
			buf = binary.LittleEndian.AppendUint64(buf, p.sb.slot)
			buf = binary.LittleEndian.AppendUint64(buf, p.sb.seqVal)
		}
	}
	return string(buf)
}

func (m *RingModel) Snapshot() string {
	var sb strings.Builder
	sb.WriteString("slots=[")
	for i, s := range m.slots {
		if i > 0 {
			sb.WriteByte(' ')
		}
		fmt.Fprintf(&sb, "%d:seq=%d/t=%d", i, s.seq, s.word0)
	}
	fmt.Fprintf(&sb, "] tail=%d head=%d wait=%d ov=%d/%d owed=%d pipe=%d buf=%d deliv=%d/%d",
		m.tail, m.reader.head, m.waiting, m.overflow, m.reader.overflowSeen,
		m.reader.tokensOwed, len(m.pipe), len(m.reader.buf), m.reader.deliveredCnt, m.totalExpected)
	if m.cfg.StoreBuffer {
		for i, p := range m.producers {
			if p.sb.active {
				fmt.Fprintf(&sb, " sbP%d=(slot%d<-seq%d)", i, p.sb.slot, p.sb.seqVal)
			}
		}
	}
	return sb.String()
}

func (m *RingModel) anySBActive() bool {
	for _, p := range m.producers {
		if p.sb.active {
			return true
		}
	}
	return false
}

func (m *RingModel) allProducersDone() bool {
	for _, p := range m.producers {
		if p.pc != pDone {
			return false
		}
	}
	return true
}

func (m *RingModel) Done(id int) bool {
	if id < len(m.producers) {
		return m.producers[id].pc == pDone
	}
	if id == m.readerID() {
		return m.reader.deliveredCnt == m.totalExpected && m.overflow == m.reader.overflowSeen
	}
	return m.allProducersDone() && !m.anySBActive()
}

func (m *RingModel) Enabled(id int) bool {
	if m.Done(id) {
		return false
	}
	if id < len(m.producers) {
		return true
	}
	if id == m.readerID() {
		if m.reader.pc == rParkPipe {
			// Blocked in fillMode(readPark) until the pipe has bytes (ticket_reader.go:L229, L395).
			return len(m.pipe) > 0
		}
		return true
	}
	// FlushSB actor is enabled whenever any producer has a buffered store.
	return m.anySBActive()
}

func (m *RingModel) pipeAndBufOverflowCount() uint64 {
	var c uint64
	for _, r := range m.pipe {
		if r.ticket != 0 {
			c++
		}
	}
	for _, r := range m.reader.buf {
		if r.ticket != 0 {
			c++
		}
	}
	return c
}

func fmtAct(describe bool, format string, args ...any) string {
	if !describe {
		return ""
	}
	return fmt.Sprintf(format, args...)
}

func (m *RingModel) Step(id int, describe bool) (string, []Fault) {
	if id < len(m.producers) {
		return m.stepProducer(id, describe)
	}
	if id == m.readerID() {
		return m.stepReader(describe)
	}
	return m.stepFlushSB(describe)
}

func (m *RingModel) stepFlushSB(describe bool) (string, []Fault) {
	for i := range m.producers {
		p := &m.producers[i]
		if p.sb.active {
			m.slots[p.sb.slot].seq = p.sb.seqVal
			act := fmtAct(describe, "flush P%d sb: slot[%d].seq=%d", i, p.sb.slot, p.sb.seqVal)
			p.sb = storeBufEntry{}
			return act, nil
		}
	}
	return "flush noop", nil
}

func (m *RingModel) advanceProducerItem(p *producerState) {
	p.idx++
	p.sawWaiting = false
	if p.idx >= len(p.tickets) {
		p.pc = pDone
		return
	}
	// Flush any pending store buffer before starting the next item so a single
	// producer's 1-entry buffer cannot overwrite itself.
	if p.sb.active {
		m.slots[p.sb.slot].seq = p.sb.seqVal
		p.sb = storeBufEntry{}
	}
	p.pc = pLoadTail
}

func (m *RingModel) stepProducer(id int, describe bool) (string, []Fault) {
	p := &m.producers[id]
	ticket := p.tickets[p.idx]

	switch p.pc {
	case pLoadTail:
		// crates/gusset/src/pool/ring.rs:L122
		p.pos = m.tail
		p.pc = pLoadSeq
		return fmtAct(describe, "load tail=%d (t=%d)", p.pos, ticket), nil

	case pLoadSeq:
		// crates/gusset/src/pool/ring.rs:L124-L126
		slotIdx := p.pos & m.mask
		seq := m.slots[slotIdx].seq
		// TSO store-buffer forwarding for this producer's own pending store.
		if p.sb.active && p.sb.slot == slotIdx {
			seq = p.sb.seqVal
		}
		diff := int64(seq - p.pos)
		switch {
		case diff == 0:
			p.pc = pCASTail
			return fmtAct(describe, "slot[%d].seq==%d (free)", slotIdx, seq), nil
		case diff < 0:
			// Ring full -> overflow to pipe (crates/gusset/src/pool/completion.rs:L173-L189).
			if m.cfg.OverflowBeforePipeWrite {
				p.pc = pNoteOverflow
			} else {
				p.pc = pPipeWriteOverflow
			}
			return fmtAct(describe, "slot[%d].seq=%d<%d (full->overflow)", slotIdx, seq, p.pos), nil
		default:
			// Another producer claimed pos; reload tail (ring.rs:L146).
			p.pc = pLoadTail
			return fmtAct(describe, "slot[%d].seq=%d>%d (contended)", slotIdx, seq, p.pos), nil
		}

	case pCASTail:
		// crates/gusset/src/pool/ring.rs:L127-L133
		if m.cfg.SkipTailCAS {
			p.claimedPos = p.pos
			m.tail = p.pos + 1
			p.pc = m.firstPublishPC()
			return fmtAct(describe, "UNSAFE tail=%d (no CAS, t=%d)", m.tail, ticket), nil
		}
		if m.tail == p.pos {
			m.tail = p.pos + 1
			p.claimedPos = p.pos
			p.pc = m.firstPublishPC()
			return fmtAct(describe, "CAS tail %d->%d ok (t=%d)", p.pos, m.tail, ticket), nil
		}
		p.pos = m.tail
		p.pc = pLoadSeq
		return fmtAct(describe, "CAS tail fail (now=%d)", p.pos), nil

	case pWriteWord0:
		// crates/gusset/src/pool/ring.rs:L136 (word 0 = ticket)
		slotIdx := p.claimedPos & m.mask
		m.slots[slotIdx].word0 = ticket
		p.pc = pWriteWord1
		return fmtAct(describe, "slot[%d].w0=%d", slotIdx, ticket), nil

	case pWriteWord1:
		// crates/gusset/src/pool/ring.rs:L136 (word 1 = ^ticket checksum)
		slotIdx := p.claimedPos & m.mask
		m.slots[slotIdx].word1 = ^ticket
		switch {
		case m.cfg.PublishSeqBeforePayload:
			p.pc = pFence
		case m.cfg.ReorderPublishAndWaitingLoad:
			p.pc = pCheckWaitingEarly
		default:
			p.pc = pStoreSeq
		}
		return fmtAct(describe, "slot[%d].w1=^%d", slotIdx, ticket), nil

	case pCheckWaitingEarly:
		// Mutated ordering: load waiting BEFORE storing slot.seq = pos+1.
		p.sawWaiting = m.waiting != 0
		p.pc = pStoreSeq
		return fmtAct(describe, "REORDERED load waiting=%v", p.sawWaiting), nil

	case pStoreSeq:
		// crates/gusset/src/pool/ring.rs:L138 (Release store seq = pos + 1)
		slotIdx := p.claimedPos & m.mask
		newSeq := p.claimedPos + 1
		if m.cfg.StoreBuffer {
			p.sb = storeBufEntry{active: true, slot: slotIdx, seqVal: newSeq}
		} else {
			m.slots[slotIdx].seq = newSeq
		}
		switch {
		case m.cfg.PublishSeqBeforePayload:
			p.pc = pWriteWord0
		case m.cfg.ReorderPublishAndWaitingLoad:
			if p.sawWaiting {
				p.pc = pSwapWaiting
			} else {
				m.advanceProducerItem(p)
			}
		default:
			p.pc = pFence
		}
		if m.cfg.StoreBuffer {
			return fmtAct(describe, "sb<-slot[%d].seq=%d (buffered)", slotIdx, newSeq), nil
		}
		return fmtAct(describe, "slot[%d].seq=%d (publish)", slotIdx, newSeq), nil

	case pFence:
		// crates/gusset/src/pool/ring.rs:L159 (fence(Ordering::SeqCst))
		p.pc = pCheckWaiting
		if m.cfg.StoreBuffer && !m.cfg.OmitDekkerFence && p.sb.active {
			m.slots[p.sb.slot].seq = p.sb.seqVal
			act := fmtAct(describe, "SeqCst fence (flush slot[%d].seq=%d)", p.sb.slot, p.sb.seqVal)
			p.sb = storeBufEntry{}
			return act, nil
		}
		if m.cfg.OmitDekkerFence {
			return "OMITTED SeqCst fence", nil
		}
		return "SeqCst fence", nil

	case pCheckWaiting:
		// crates/gusset/src/pool/ring.rs:L160
		if m.waiting != 0 {
			p.pc = pSwapWaiting
			return "load waiting==1 (take_waiter)", nil
		}
		m.advanceProducerItem(p)
		return "load waiting==0 (no wake)", nil

	case pSwapWaiting:
		// crates/gusset/src/pool/ring.rs:L161
		prev := m.waiting
		m.waiting = 0
		if prev != 0 {
			p.pc = pPipeWriteToken
			return "swap waiting 1->0 (owe token)", nil
		}
		m.advanceProducerItem(p)
		return "swap waiting 0->0 (already taken)", nil

	case pPipeWriteToken:
		// crates/gusset/src/pool/completion.rs:L169 (wake token: ticket 0)
		var faults []Fault
		if len(m.pipe) >= m.cfg.PipeCap {
			faults = append(faults, Fault{
				Kind:   FaultTokenLeak,
				Detail: fmt.Sprintf("wake token write hit full bounded pipe (len=%d == cap=%d); unread tokens piled up", len(m.pipe), m.cfg.PipeCap),
			})
		} else {
			m.pipe = append(m.pipe, pipeRecord{ticket: 0})
		}
		m.advanceProducerItem(p)
		return "pipe.Write(wake_token=0)", faults

	case pPipeWriteOverflow:
		// crates/gusset/src/pool/completion.rs:L181 (overflow record in pipe)
		m.pipe = append(m.pipe, pipeRecord{ticket: ticket, word1: ^ticket})
		if m.cfg.OverflowBeforePipeWrite {
			m.advanceProducerItem(p)
		} else {
			p.pc = pNoteOverflow
		}
		return fmtAct(describe, "pipe.Write(overflow t=%d)", ticket), nil

	case pNoteOverflow:
		// crates/gusset/src/pool/ring.rs:L166 & completion.rs:L188
		m.overflow++
		var faults []Fault
		// Contracted invariant: every counted overflow record is already in
		// the pipe, in reader.buf, or already accounted for in overflowSeen.
		if m.overflow > m.reader.overflowSeen+m.pipeAndBufOverflowCount() {
			faults = append(faults, Fault{
				Kind: FaultUnreadOverflow,
				Detail: fmt.Sprintf("overflow=%d exceeds overflowSeen(%d)+inPipe/Buf(%d): overflow incremented before pipe write",
					m.overflow, m.reader.overflowSeen, m.pipeAndBufOverflowCount()),
			})
		}
		if m.cfg.OverflowBeforePipeWrite {
			p.pc = pPipeWriteOverflow
		} else {
			m.advanceProducerItem(p)
		}
		return fmtAct(describe, "note_overflow -> %d", m.overflow), faults
	}

	return "producer done", nil
}

func (m *RingModel) firstPublishPC() prodPC {
	if m.cfg.PublishSeqBeforePayload {
		return pStoreSeq
	}
	return pWriteWord0
}

func (m *RingModel) recordDelivery(ticket, word1 uint64, source string) []Fault {
	var faults []Fault
	if ticket == 0 {
		faults = append(faults, Fault{
			Kind:   FaultDuplicateDelivery,
			Detail: fmt.Sprintf("%s surfaced ticket 0 (wake token) as a completion", source),
		})
		return faults
	}
	if word1 != ^ticket {
		faults = append(faults, Fault{
			Kind:   FaultTornDelivery,
			Detail: fmt.Sprintf("%s torn record for ticket %d: word1=%#x != ^ticket=%#x", source, ticket, word1, ^ticket),
		})
	}
	bit := uint64(1) << ticket
	if m.reader.delivered&bit != 0 {
		faults = append(faults, Fault{
			Kind:   FaultDuplicateDelivery,
			Detail: fmt.Sprintf("%s delivered ticket %d more than once", source, ticket),
		})
		return faults
	}
	m.reader.delivered |= bit
	m.reader.deliveredCnt++
	return faults
}

func (m *RingModel) stepReader(describe bool) (string, []Fault) {
	r := &m.reader
	switch r.pc {
	case rCheckRing:
		// ticket_reader.go:L127, L169
		slotIdx := r.head & m.mask
		if m.slots[slotIdx].seq == r.head+1 {
			r.pc = rReadWord0
			return fmtAct(describe, "ringReady true (slot[%d].seq==%d)", slotIdx, r.head+1), nil
		}
		r.pc = rCheckBuf
		return fmtAct(describe, "ringReady false (slot[%d].seq=%d)", slotIdx, m.slots[slotIdx].seq), nil

	case rReadWord0:
		// ticket_reader.go:L177
		slotIdx := r.head & m.mask
		r.latchedW0 = m.slots[slotIdx].word0
		r.pc = rReadWord1
		return fmtAct(describe, "popRing slot[%d].w0=%d", slotIdx, r.latchedW0), nil

	case rReadWord1:
		// ticket_reader.go:L186
		slotIdx := r.head & m.mask
		r.latchedW1 = m.slots[slotIdx].word1
		faults := m.recordDelivery(r.latchedW0, r.latchedW1, "ring")
		r.pc = rReleaseSlot
		return fmtAct(describe, "popRing slot[%d].w1 (deliver t=%d)", slotIdx, r.latchedW0), faults

	case rReleaseSlot:
		// ticket_reader.go:L195-L196
		slotIdx := r.head & m.mask
		newSeq := r.head + m.cfg.Capacity
		m.slots[slotIdx].seq = newSeq
		r.head++
		r.pc = rCheckRing
		return fmtAct(describe, "release slot[%d].seq=%d head=%d", slotIdx, newSeq, r.head), nil

	case rCheckBuf:
		// ticket_reader.go:L131-L144
		if len(r.buf) > 0 {
			rec := r.buf[0]
			r.buf = r.buf[1:]
			r.pc = rCheckRing
			if rec.ticket == 0 {
				if r.tokensOwed > 0 {
					r.tokensOwed--
				}
				return fmtAct(describe, "parseBuffered wake token (owed=%d)", r.tokensOwed), nil
			}
			r.overflowSeen++
			faults := m.recordDelivery(rec.ticket, rec.word1, "pipe-overflow")
			return fmtAct(describe, "parseBuffered overflow t=%d (ovSeen=%d)", rec.ticket, r.overflowSeen), faults
		}
		r.pc = rCheckPipeDrain
		return "parseBuffered empty", nil

	case rCheckPipeDrain:
		// ticket_reader.go:L147-L155
		ovPending := int64(m.overflow-r.overflowSeen) > 0
		needDrain := ovPending || (!m.cfg.SkipTokensOwed && r.tokensOwed > 0)
		if needDrain {
			if len(m.pipe) > 0 {
				n := len(m.pipe)
				r.buf = append(r.buf, m.pipe...)
				m.pipe = m.pipe[:0]
				r.pc = rCheckRing
				return fmtAct(describe, "fillMode(readNow) read %d rec(s)", n), nil
			}
			r.pc = rAnnounceWait
			return "fillMode(readNow) EAGAIN", nil
		}
		r.pc = rAnnounceWait
		return "no pipe drain needed -> waitRing", nil

	case rAnnounceWait:
		// ticket_reader.go:L226 (atomic.SwapUint32(waiting, 1))
		m.waiting = 1
		if m.cfg.SkipWaitingRecheck {
			r.pc = rParkPipe
			return "Swap(waiting,1) [SKIP RECHECK]", nil
		}
		r.pc = rRecheckRing
		return "Swap(waiting,1)", nil

	case rRecheckRing:
		// ticket_reader.go:L228 (!tr.ringReady() && !tr.overflowPending())
		slotIdx := r.head & m.mask
		ready := m.slots[slotIdx].seq == r.head+1
		ovPending := int64(m.overflow-r.overflowSeen) > 0
		if ready || ovPending {
			r.pc = rClearWait
			return fmtAct(describe, "recheck skip park (ready=%v ov=%v)", ready, ovPending), nil
		}
		r.pc = rParkPipe
		return "recheck clear -> park on pipe", nil

	case rParkPipe:
		// ticket_reader.go:L229 (fillMode(readPark))
		n := len(m.pipe)
		r.buf = append(r.buf, m.pipe...)
		m.pipe = m.pipe[:0]
		r.pc = rClearWait
		return fmtAct(describe, "unparked: read %d rec(s) from pipe", n), nil

	case rClearWait:
		// ticket_reader.go:L233-L235
		prev := m.waiting
		m.waiting = 0
		if prev == 0 && !m.cfg.SkipTokensOwed {
			r.tokensOwed++
		}
		r.pc = rCheckRing
		return fmtAct(describe, "Swap(waiting,0)==%d (owed=%d)", prev, r.tokensOwed), nil
	}

	return "reader noop", nil
}

func (m *RingModel) CheckTerminal(allDone bool) []Fault {
	if allDone {
		if m.reader.deliveredCnt != m.totalExpected {
			return []Fault{{
				Kind:   FaultLostCompletion,
				Detail: fmt.Sprintf("completed with %d/%d completions delivered", m.reader.deliveredCnt, m.totalExpected),
			}}
		}
		if m.overflow != m.reader.overflowSeen {
			return []Fault{{
				Kind:   FaultUnreadOverflow,
				Detail: fmt.Sprintf("completed with overflow=%d != overflowSeen=%d", m.overflow, m.reader.overflowSeen),
			}}
		}
		return nil
	}

	// Not allDone and no actor enabled -> stall/deadlock!
	// Classify using the three failure signatures from fuzz_internal_test.go:L575-L582.
	slotIdx := m.reader.head & m.mask
	if m.reader.pc == rParkPipe && m.slots[slotIdx].seq == m.reader.head+1 {
		return []Fault{{
			Kind: FaultLostWakeup,
			Detail: fmt.Sprintf("reader parked on empty pipe while slot[%d].seq==%d (head+1) is published (%d/%d delivered)",
				slotIdx, m.slots[slotIdx].seq, m.reader.deliveredCnt, m.totalExpected),
		}}
	}
	if int64(m.overflow-m.reader.overflowSeen) > 0 {
		return []Fault{{
			Kind: FaultUnreadOverflow,
			Detail: fmt.Sprintf("reader stalled with overflow=%d ahead of overflowSeen=%d (%d/%d delivered)",
				m.overflow, m.reader.overflowSeen, m.reader.deliveredCnt, m.totalExpected),
		}}
	}
	if m.reader.deliveredCnt < m.totalExpected {
		return []Fault{{
			Kind: FaultLostCompletion,
			Detail: fmt.Sprintf("reader stalled with %d/%d completions delivered (waiting=%d, slot[%d].seq=%d)",
				m.reader.deliveredCnt, m.totalExpected, m.waiting, slotIdx, m.slots[slotIdx].seq),
		}}
	}
	return []Fault{{
		Kind:   FaultDeadlock,
		Detail: fmt.Sprintf("no actor enabled while unfinished (reader pc=%d)", m.reader.pc),
	}}
}
