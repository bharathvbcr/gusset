package formal

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
)

// OpKind identifies an abstract runtime operation replayed by the differential oracle.
type OpKind uint8

const (
	OpSubmitEcho      OpKind = iota // Submit diagnostic mode 0 (echo payload)
	OpSubmitError                   // Submit diagnostic mode 16 with short payload (ErrGeneric, non-poisoning)
	OpSubmitSlow                    // Submit diagnostic mode 5 (cooperative slow job for deterministic cancel)
	OpSubmitOversized               // Submit inline []byte > 4096 bytes (ErrInputTooLarge)
	OpSubmitDoneCtx                 // Submit with already-cancelled context
	OpWait                          // Wait on a live ticket
	OpDiscard                       // Discard a live ticket
	OpCancel                        // Wait with already-cancelled context on a live ticket
	OpPanic                         // Submit diagnostic mode 1 (panic) + Wait to deterministically latch poison (I2)
	OpWaitUnknown                   // Wait on a never-issued ticket ID
	OpWaitSpent                     // Wait on a previously retired (spent) ticket ID
	OpNewBuffer                     // Allocate a Rust-owned buffer (if backend supports buffers)
	OpFreeBuffer                    // Free a live Rust-owned buffer (if backend supports buffers)
	OpClose                         // Close handle / proc (idempotent)
	opKindCount
)

func (k OpKind) String() string {
	switch k {
	case OpSubmitEcho:
		return "SubmitEcho"
	case OpSubmitError:
		return "SubmitError"
	case OpSubmitSlow:
		return "SubmitSlow"
	case OpSubmitOversized:
		return "SubmitOversized"
	case OpSubmitDoneCtx:
		return "SubmitDoneCtx"
	case OpWait:
		return "Wait"
	case OpDiscard:
		return "Discard"
	case OpCancel:
		return "Cancel"
	case OpPanic:
		return "Panic"
	case OpWaitUnknown:
		return "WaitUnknown"
	case OpWaitSpent:
		return "WaitSpent"
	case OpNewBuffer:
		return "NewBuffer"
	case OpFreeBuffer:
		return "FreeBuffer"
	case OpClose:
		return "Close"
	default:
		return fmt.Sprintf("OpKind(%d)", k)
	}
}

// Op is a single step in a differential trace.
type Op struct {
	Kind OpKind
	Arg  uint8
}

// Trace is a deterministic sequence of abstract operations with a pool size.
type Trace struct {
	Name     string
	PoolSize int
	Ops      []Op
}

// Backend adapts a live runtime (*gusset.Handle or *isolate.Proc) to the
// differential oracle.
type Backend interface {
	Name() string
	SupportsBuffers() bool
	Submit(in []byte, doneCtx bool) (ticket uint64, cls ErrorClass, rawErr error)
	Wait(ticket uint64, doneCtx bool) (out []byte, cls ErrorClass, rawErr error)
	Discard(ticket uint64) (cls ErrorClass, rawErr error)
	NewBuffer(size int64) (bufID uint64, cls ErrorClass, rawErr error)
	FreeBuffer(bufID uint64) (cls ErrorClass, rawErr error)
	Close() (cls ErrorClass, rawErr error)
	// DrainAndCheckLeaks is called after Close to verify permit return (I4) and
	// allocator LiveBytes == baseline (I1).
	DrainAndCheckLeaks() error
}

// DecodeTrace translates raw fuzzer bytes into a bounded Trace.
func DecodeTrace(cfg uint8, raw []byte) Trace {
	if len(raw) > 80 {
		raw = raw[:80]
	}
	pool := int(cfg%4) + 1
	ops := make([]Op, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		ops = append(ops, Op{
			Kind: OpKind(raw[i] % uint8(opKindCount)),
			Arg:  raw[i+1],
		})
	}
	return Trace{
		Name:     fmt.Sprintf("fuzz(pool=%d,len=%d)", pool, len(ops)),
		PoolSize: pool,
		Ops:      ops,
	}
}

// SeedCorpus returns deterministic traces exercising all core invariants:
// I1 (buffer ownership & leak check), I2 (panic poisoning & post-poison refusal),
// I4 (permit bounds & discard/cancel permit return), R16 (inline copy limit),
// ticket retirement, and idempotent Close.
func SeedCorpus() []Trace {
	return []Trace{
		{
			Name:     "echo_submit_wait_retire",
			PoolSize: 2,
			Ops: []Op{
				{Kind: OpSubmitEcho, Arg: 1},
				{Kind: OpSubmitEcho, Arg: 48},
				{Kind: OpWait, Arg: 0},
				{Kind: OpWaitSpent, Arg: 0},
				{Kind: OpWait, Arg: 0},
				{Kind: OpWaitSpent, Arg: 1},
				{Kind: OpWaitUnknown, Arg: 7},
				{Kind: OpClose},
				{Kind: OpClose},
			},
		},
		{
			Name:     "engine_error_does_not_poison",
			PoolSize: 2,
			Ops: []Op{
				{Kind: OpSubmitError, Arg: 1},
				{Kind: OpWait, Arg: 0},
				{Kind: OpSubmitEcho, Arg: 12},
				{Kind: OpWait, Arg: 0},
				{Kind: OpWaitSpent, Arg: 0},
				{Kind: OpClose},
			},
		},
		{
			Name:     "panic_poisons_and_preserves_completed_result",
			PoolSize: 2,
			Ops: []Op{
				// Submit echo first, then panic and wait for panic to latch poison.
				{Kind: OpSubmitEcho, Arg: 5},
				{Kind: OpPanic, Arg: 1},
				// Subsequent submits and buffer allocs must return ErrPoisoned.
				{Kind: OpSubmitEcho, Arg: 6},
				{Kind: OpSubmitOversized, Arg: 0},
				{Kind: OpSubmitDoneCtx, Arg: 0},
				{Kind: OpNewBuffer, Arg: 4},
				// Unknown/spent waits on poisoned (still open) handle return ErrUnknownTicket.
				{Kind: OpWaitUnknown, Arg: 3},
				// The earlier echo ticket is still collectible until Close.
				{Kind: OpWait, Arg: 0},
				// Close transitions Poisoned -> Closed; Closed takes precedence over Poisoned.
				{Kind: OpClose},
				{Kind: OpSubmitEcho, Arg: 7},
				{Kind: OpWaitUnknown, Arg: 3},
				{Kind: OpNewBuffer, Arg: 4},
			},
		},
		{
			Name:     "discard_and_cancel_retire_tickets_and_return_permits",
			PoolSize: 2,
			Ops: []Op{
				{Kind: OpSubmitSlow, Arg: 40},
				{Kind: OpCancel, Arg: 0},
				{Kind: OpWaitSpent, Arg: 0},
				{Kind: OpSubmitEcho, Arg: 9},
				{Kind: OpDiscard, Arg: 0},
				{Kind: OpWaitSpent, Arg: 1},
				// Permits must be returned so subsequent submits succeed.
				{Kind: OpSubmitEcho, Arg: 10},
				{Kind: OpSubmitEcho, Arg: 11},
				{Kind: OpWait, Arg: 0},
				{Kind: OpWait, Arg: 0},
				{Kind: OpClose},
			},
		},
		{
			Name:     "oversized_and_bad_arg_and_buffer_lifecycle",
			PoolSize: 2,
			Ops: []Op{
				{Kind: OpSubmitOversized, Arg: 0},
				{Kind: OpSubmitDoneCtx, Arg: 1},
				{Kind: OpNewBuffer, Arg: 0}, // size 0 -> ErrBadArg
				{Kind: OpNewBuffer, Arg: 8}, // valid buffer
				{Kind: OpNewBuffer, Arg: 16},
				{Kind: OpFreeBuffer, Arg: 0},
				{Kind: OpSubmitEcho, Arg: 20},
				{Kind: OpWait, Arg: 0},
				{Kind: OpClose}, // frees remaining live buffer cleanly
				{Kind: OpFreeBuffer, Arg: 0},
				{Kind: OpSubmitOversized, Arg: 0}, // closed beats oversized
			},
		},
		{
			Name:     "close_drops_uncollected_tickets_and_refuses_later_ops",
			PoolSize: 2,
			Ops: []Op{
				{Kind: OpSubmitEcho, Arg: 3},
				{Kind: OpSubmitEcho, Arg: 4},
				{Kind: OpClose},
				{Kind: OpWait, Arg: 0},
				{Kind: OpDiscard, Arg: 0},
				{Kind: OpSubmitEcho, Arg: 5},
				{Kind: OpClose},
			},
		},
	}
}

func makeEchoInput(arg uint8) []byte {
	lens := []int{1, 2, 16, 48, 49, 256}
	n := lens[int(arg)%len(lens)]
	in := make([]byte, n)
	in[0] = 0 // diagnostic mode 0: echo
	for i := 1; i < n; i++ {
		in[i] = byte(i*7) ^ arg
	}
	return in
}

func makeSlowInput(arg uint8) []byte {
	// Diagnostic mode 5: cooperative sleep loop (10ms per iteration, checks ctx.check()).
	// Keep between 20 (200ms) and 50 (500ms) so Cancel reliably catches it running
	// while Close/Cancel still completes swiftly.
	iters := byte(20 + int(arg)%31)
	return []byte{5, iters}
}

func bufferSizeForArg(arg uint8) int64 {
	// arg == 0 deliberately triggers ErrBadArg (size 0).
	if arg == 0 {
		return 0
	}
	sizes := []int64{64, 512, 4096, 8192}
	return sizes[int(arg-1)%len(sizes)]
}

// RunTrace executes trace in lockstep against the pure-Go Model and live Backend,
// returning a detailed step-indexed mismatch error on any divergence.
func RunTrace(trace Trace, b Backend) error {
	m, cls := NewModel(trace.PoolSize)
	if cls != ErrOK {
		return fmt.Errorf("NewModel(%d): %s", trace.PoolSize, cls)
	}

	var (
		order    []uint64 // live ticket IDs in submission order
		spent    []uint64 // retired ticket IDs
		liveBufs []uint64 // live buffer IDs in allocation order
		history  []string // human-readable trace log for failure diagnostics
	)

	defer func() {
		if !m.Closed {
			_, _ = b.Close()
		}
	}()

	fail := func(step int, format string, args ...any) error {
		msg := fmt.Sprintf(format, args...)
		var sb strings.Builder
		fmt.Fprintf(&sb, "differential mismatch on backend=%s trace=%s at step %d: %s\n", b.Name(), trace.Name, step, msg)
		sb.WriteString("step trace:\n")
		for _, h := range history {
			sb.WriteString("  ")
			sb.WriteString(h)
			sb.WriteByte('\n')
		}
		return fmt.Errorf("%s", sb.String())
	}

	pickTicket := func(arg uint8) (uint64, bool) {
		if len(order) == 0 {
			return 0, false
		}
		return order[int(arg)%len(order)], true
	}

	retireTicket := func(tk uint64) {
		order = slices.DeleteFunc(order, func(x uint64) bool { return x == tk })
		spent = append(spent, tk)
	}

	for step, op := range trace.Ops {
		switch op.Kind {
		case OpSubmitEcho, OpSubmitError, OpSubmitSlow:
			var in []byte
			var outcome Outcome
			switch op.Kind {
			case OpSubmitEcho:
				in = makeEchoInput(op.Arg)
				outcome = Outcome{Class: ErrOK, Data: in}
			case OpSubmitError:
				in = []byte{16, 1} // diagnostic mode 16 short payload -> FFI_ERR
				outcome = Outcome{Class: ErrGeneric}
			case OpSubmitSlow:
				in = makeSlowInput(op.Arg)
				outcome = Outcome{Class: ErrOK, Data: []byte{5, 0}}
			}

			wantCls := m.PredictSubmit(len(in), false)
			if wantCls == ErrOK && !m.CanAcceptWork() {
				// Avoid blocking on a full pool in single-threaded trace replay:
				// wait on the oldest live ticket first if permits are saturated,
				// otherwise skip if all permits are held by abandoned work.
				history = append(history, fmt.Sprintf("[%d] %s(arg=%d) skipped (pool saturated: held=%d/%d)", step, op.Kind, op.Arg, m.HeldPermits, m.PoolSize))
				continue
			}

			tk, gotCls, rawErr := b.Submit(in, false)
			history = append(history, fmt.Sprintf("[%d] %s(arg=%d) -> tk=%d got=%s want=%s (raw=%v)", step, op.Kind, op.Arg, tk, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "%s returned %s (%v), model predicted %s", op.Kind, gotCls, rawErr, wantCls)
			}
			if wantCls == ErrOK {
				if err := m.RecordSubmitted(tk, outcome); err != nil {
					return fail(step, "%v", err)
				}
				order = append(order, tk)
			}

		case OpSubmitOversized:
			in := make([]byte, MaxInlineInput+1)
			wantCls := m.PredictSubmit(len(in), false)
			_, gotCls, rawErr := b.Submit(in, false)
			history = append(history, fmt.Sprintf("[%d] SubmitOversized -> got=%s want=%s (raw=%v)", step, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "SubmitOversized returned %s (%v), model predicted %s", gotCls, rawErr, wantCls)
			}

		case OpSubmitDoneCtx:
			in := []byte{0, op.Arg}
			wantCls := m.PredictSubmit(len(in), true)
			_, gotCls, rawErr := b.Submit(in, true)
			history = append(history, fmt.Sprintf("[%d] SubmitDoneCtx -> got=%s want=%s (raw=%v)", step, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "SubmitDoneCtx returned %s (%v), model predicted %s", gotCls, rawErr, wantCls)
			}

		case OpPanic:
			in := []byte{1} // diagnostic mode 1: plain panic
			wantSub := m.PredictSubmit(len(in), false)
			if wantSub == ErrOK && !m.CanAcceptWork() {
				history = append(history, fmt.Sprintf("[%d] Panic skipped (pool saturated)", step))
				continue
			}
			tk, gotSub, subErr := b.Submit(in, false)
			history = append(history, fmt.Sprintf("[%d] Panic.Submit -> tk=%d got=%s want=%s (raw=%v)", step, tk, gotSub, wantSub, subErr))
			if gotSub != wantSub {
				return fail(step, "Panic.Submit returned %s (%v), model predicted %s", gotSub, subErr, wantSub)
			}
			if wantSub != ErrOK {
				break
			}
			if err := m.RecordSubmitted(tk, Outcome{Class: ErrPanic}); err != nil {
				return fail(step, "%v", err)
			}
			// Wait immediately so the poison latch point is serialized and deterministic
			// across Linux x86_64, ARM64, and macOS runners.
			_, wantWait := m.Wait(tk)
			_, gotWait, waitErr := b.Wait(tk, false)
			spent = append(spent, tk)
			history = append(history, fmt.Sprintf("[%d] Panic.Wait(tk=%d) -> got=%s want=%s (raw=%v)", step, tk, gotWait, wantWait, waitErr))
			if gotWait != wantWait {
				return fail(step, "Panic.Wait(tk=%d) returned %s (%v), model predicted %s", tk, gotWait, waitErr, wantWait)
			}

		case OpWait:
			tk, ok := pickTicket(op.Arg)
			if !ok {
				continue
			}
			wantOut, wantCls := m.Wait(tk)
			gotOut, gotCls, rawErr := b.Wait(tk, false)
			retireTicket(tk)
			history = append(history, fmt.Sprintf("[%d] Wait(tk=%d) -> got=%s want=%s (raw=%v)", step, tk, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "Wait(tk=%d) returned %s (%v), model predicted %s", tk, gotCls, rawErr, wantCls)
			}
			if wantCls == ErrOK && !bytes.Equal(gotOut, wantOut.Data) {
				return fail(step, "Wait(tk=%d) payload mismatch: got %d bytes, want %d bytes", tk, len(gotOut), len(wantOut.Data))
			}

		case OpDiscard:
			tk, ok := pickTicket(op.Arg)
			if !ok {
				continue
			}
			wantCls := m.Discard(tk)
			gotCls, rawErr := b.Discard(tk)
			retireTicket(tk)
			history = append(history, fmt.Sprintf("[%d] Discard(tk=%d) -> got=%s want=%s (raw=%v)", step, tk, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "Discard(tk=%d) returned %s (%v), model predicted %s", tk, gotCls, rawErr, wantCls)
			}

		case OpCancel:
			tk, ok := pickTicket(op.Arg)
			if !ok {
				continue
			}
			gotOut, gotCls, rawErr := b.Wait(tk, true)
			// Reconcile race where a fast job already completed before Wait(doneCtx) ran:
			// a real answer wins over context.Canceled per Gusset's contract.
			completedBeforeCancel := !m.Closed && gotCls != ErrCanceled
			wantOut, wantCls := m.Cancel(tk, completedBeforeCancel)
			retireTicket(tk)
			history = append(history, fmt.Sprintf("[%d] Cancel(tk=%d) -> got=%s want=%s (raw=%v)", step, tk, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "Cancel(tk=%d) returned %s (%v), model predicted %s", tk, gotCls, rawErr, wantCls)
			}
			if wantCls == ErrOK && !bytes.Equal(gotOut, wantOut.Data) {
				return fail(step, "Cancel(tk=%d) completed payload mismatch: got %d bytes, want %d bytes", tk, len(gotOut), len(wantOut.Data))
			}

		case OpWaitUnknown:
			tk := uint64(1<<40) + uint64(op.Arg)
			_, wantCls := m.Wait(tk)
			_, gotCls, rawErr := b.Wait(tk, false)
			history = append(history, fmt.Sprintf("[%d] WaitUnknown(tk=%d) -> got=%s want=%s (raw=%v)", step, tk, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "WaitUnknown(tk=%d) returned %s (%v), model predicted %s", tk, gotCls, rawErr, wantCls)
			}

		case OpWaitSpent:
			if len(spent) == 0 {
				continue
			}
			tk := spent[int(op.Arg)%len(spent)]
			_, wantCls := m.Wait(tk)
			_, gotCls, rawErr := b.Wait(tk, false)
			history = append(history, fmt.Sprintf("[%d] WaitSpent(tk=%d) -> got=%s want=%s (raw=%v)", step, tk, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "WaitSpent(tk=%d) returned %s (%v), model predicted %s", tk, gotCls, rawErr, wantCls)
			}

		case OpNewBuffer:
			if !b.SupportsBuffers() {
				continue
			}
			sz := bufferSizeForArg(op.Arg)
			wantCls := m.PredictNewBuffer(sz)
			id, gotCls, rawErr := b.NewBuffer(sz)
			history = append(history, fmt.Sprintf("[%d] NewBuffer(size=%d) -> id=%d got=%s want=%s (raw=%v)", step, sz, id, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "NewBuffer(size=%d) returned %s (%v), model predicted %s", sz, gotCls, rawErr, wantCls)
			}
			if wantCls == ErrOK {
				if err := m.RecordBuffer(id, sz); err != nil {
					return fail(step, "%v", err)
				}
				liveBufs = append(liveBufs, id)
			}

		case OpFreeBuffer:
			if !b.SupportsBuffers() || len(liveBufs) == 0 {
				continue
			}
			idx := int(op.Arg) % len(liveBufs)
			id := liveBufs[idx]
			liveBufs = slices.Delete(liveBufs, idx, idx+1)
			wantCls := m.FreeBuffer(id)
			gotCls, rawErr := b.FreeBuffer(id)
			history = append(history, fmt.Sprintf("[%d] FreeBuffer(id=%d) -> got=%s want=%s (raw=%v)", step, id, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "FreeBuffer(id=%d) returned %s (%v), model predicted %s", id, gotCls, rawErr, wantCls)
			}

		case OpClose:
			wantCls := m.Close()
			gotCls, rawErr := b.Close()
			history = append(history, fmt.Sprintf("[%d] Close -> got=%s want=%s (raw=%v)", step, gotCls, wantCls, rawErr))
			if gotCls != wantCls {
				return fail(step, "Close returned %s (%v), model predicted %s", gotCls, rawErr, wantCls)
			}
		}

		if err := m.CheckInvariants(); err != nil {
			return fail(step, "model invariant violated: %v", err)
		}
	}

	// Drain any remaining live tickets before closing.
	for _, tk := range slices.Clone(order) {
		wantOut, wantCls := m.Wait(tk)
		gotOut, gotCls, rawErr := b.Wait(tk, false)
		retireTicket(tk)
		history = append(history, fmt.Sprintf("[drain] Wait(tk=%d) -> got=%s want=%s (raw=%v)", tk, gotCls, wantCls, rawErr))
		if gotCls != wantCls {
			return fail(len(trace.Ops), "drain Wait(tk=%d) returned %s (%v), model predicted %s", tk, gotCls, rawErr, wantCls)
		}
		if wantCls == ErrOK && !bytes.Equal(gotOut, wantOut.Data) {
			return fail(len(trace.Ops), "drain Wait(tk=%d) payload mismatch: got %d bytes, want %d bytes", tk, len(gotOut), len(wantOut.Data))
		}
	}

	// Close if not already closed.
	if !m.Closed {
		wantCls := m.Close()
		gotCls, rawErr := b.Close()
		history = append(history, fmt.Sprintf("[final] Close -> got=%s want=%s (raw=%v)", gotCls, wantCls, rawErr))
		if gotCls != wantCls {
			return fail(len(trace.Ops), "final Close returned %s (%v), model predicted %s", gotCls, rawErr, wantCls)
		}
	}

	if err := m.CheckInvariants(); err != nil {
		return fail(len(trace.Ops), "final model invariant violated: %v", err)
	}

	if err := b.DrainAndCheckLeaks(); err != nil {
		return fail(len(trace.Ops), "leak/permit check failed: %v", err)
	}

	return nil
}

// PlantedFault selects a deliberate behavioral bug for negative oracle testing.
type PlantedFault int

const (
	FaultNone PlantedFault = iota
	FaultSuppressPoisonOnSubmit
	FaultFailToRetireSpentTicket
	FaultReportLeakedBytes
)

// FaultBackend wraps a real Backend and injects a planted fault to prove the
// differential oracle catches regressions with a diverging step trace.
type FaultBackend struct {
	Inner Backend
	Fault PlantedFault
}

func (f *FaultBackend) Name() string          { return fmt.Sprintf("%s+fault(%d)", f.Inner.Name(), f.Fault) }
func (f *FaultBackend) SupportsBuffers() bool { return f.Inner.SupportsBuffers() }

func (f *FaultBackend) Submit(in []byte, doneCtx bool) (uint64, ErrorClass, error) {
	tk, cls, err := f.Inner.Submit(in, doneCtx)
	if f.Fault == FaultSuppressPoisonOnSubmit && cls == ErrPoisoned {
		return 999999, ErrOK, nil
	}
	return tk, cls, err
}

func (f *FaultBackend) Wait(ticket uint64, doneCtx bool) ([]byte, ErrorClass, error) {
	out, cls, err := f.Inner.Wait(ticket, doneCtx)
	if f.Fault == FaultFailToRetireSpentTicket && cls == ErrUnknownTicket {
		return nil, ErrOK, nil
	}
	return out, cls, err
}

func (f *FaultBackend) Discard(ticket uint64) (ErrorClass, error) {
	return f.Inner.Discard(ticket)
}

func (f *FaultBackend) NewBuffer(size int64) (uint64, ErrorClass, error) {
	return f.Inner.NewBuffer(size)
}

func (f *FaultBackend) FreeBuffer(bufID uint64) (ErrorClass, error) {
	return f.Inner.FreeBuffer(bufID)
}

func (f *FaultBackend) Close() (ErrorClass, error) {
	return f.Inner.Close()
}

func (f *FaultBackend) DrainAndCheckLeaks() error {
	if err := f.Inner.DrainAndCheckLeaks(); err != nil {
		return err
	}
	if f.Fault == FaultReportLeakedBytes {
		return fmt.Errorf("I1: Stats().LiveBytes leaked 4096 bytes after Close")
	}
	return nil
}
