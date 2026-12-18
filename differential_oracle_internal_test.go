package gusset

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/formal"
)

const oracleOpTimeout = 10 * time.Second

func classifyHandleError(err error) formal.ErrorClass {
	switch {
	case err == nil:
		return formal.ErrOK
	case errors.Is(err, ErrClosed):
		return formal.ErrClosed
	case errors.Is(err, ErrPoisoned):
		return formal.ErrPoisoned
	case errors.Is(err, ErrPanic):
		return formal.ErrPanic
	case errors.Is(err, ErrInputTooLarge):
		return formal.ErrInputTooLarge
	case errors.Is(err, ErrBadArg):
		return formal.ErrBadArg
	case errors.Is(err, ErrUnknownTicket):
		return formal.ErrUnknownTicket
	case errors.Is(err, ErrTicketBusy):
		return formal.ErrTicketBusy
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return formal.ErrCanceled
	case errors.Is(err, ErrGeneric):
		return formal.ErrGeneric
	default:
		return formal.ErrGeneric
	}
}

type handleOracleBackend struct {
	name     string
	h        *Handle
	bufs     map[uint64]*Buffer
	baseline uint64
}

func newHandleOracleBackend(t *testing.T, poolSize int, pipeOnly bool) *handleOracleBackend {
	t.Helper()
	opts := []Option{WithPoolSize(poolSize), WithDiagnosticEngine()}
	name := fmt.Sprintf("gusset.Handle(pool=%d,ring)", poolSize)
	if pipeOnly {
		opts = append(opts, withPipeOnly())
		name = fmt.Sprintf("gusset.Handle(pool=%d,pipe)", poolSize)
	}
	baseline := Stats().LiveBytes
	h, err := Open(opts...)
	if err != nil {
		t.Fatalf("Open(%s): %v", name, err)
	}
	return &handleOracleBackend{
		name:     name,
		h:        h,
		bufs:     make(map[uint64]*Buffer),
		baseline: baseline,
	}
}

func (b *handleOracleBackend) Name() string          { return b.name }
func (b *handleOracleBackend) SupportsBuffers() bool { return true }

func (b *handleOracleBackend) makeCtx(doneCtx bool) (context.Context, context.CancelFunc) {
	if doneCtx {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), oracleOpTimeout)
}

func (b *handleOracleBackend) Submit(in []byte, doneCtx bool) (uint64, formal.ErrorClass, error) {
	ctx, cancel := b.makeCtx(doneCtx)
	defer cancel()
	tk, err := b.h.Submit(ctx, in)
	return tk, classifyHandleError(err), err
}

func (b *handleOracleBackend) Wait(ticket uint64, doneCtx bool) ([]byte, formal.ErrorClass, error) {
	ctx, cancel := b.makeCtx(doneCtx)
	defer cancel()
	out, err := b.h.Wait(ctx, ticket)
	return out, classifyHandleError(err), err
}

func (b *handleOracleBackend) Discard(ticket uint64) (formal.ErrorClass, error) {
	err := b.h.Discard(ticket)
	return classifyHandleError(err), err
}

func (b *handleOracleBackend) NewBuffer(size int64) (uint64, formal.ErrorClass, error) {
	buf, err := b.h.NewBuffer(int(size))
	if err != nil {
		return 0, classifyHandleError(err), err
	}
	id := buf.ID()
	b.bufs[id] = buf
	return id, formal.ErrOK, nil
}

func (b *handleOracleBackend) FreeBuffer(bufID uint64) (formal.ErrorClass, error) {
	buf, ok := b.bufs[bufID]
	if !ok {
		return formal.ErrOK, nil
	}
	err := buf.Free()
	delete(b.bufs, bufID)
	return classifyHandleError(err), err
}

func (b *handleOracleBackend) Close() (formal.ErrorClass, error) {
	err := b.h.Close()
	clear(b.bufs)
	return classifyHandleError(err), err
}

func (b *handleOracleBackend) DrainAndCheckLeaks() error {
	s := b.h.state
	s.mu.Lock()
	heldTickets := len(s.semTickets)
	heldSem := len(s.sem)
	uncollected := len(s.completed)
	s.mu.Unlock()
	if heldTickets != 0 || heldSem != 0 || uncollected != 0 {
		return fmt.Errorf("I4: post-Close state not drained (semTickets=%d sem=%d completed=%d)", heldTickets, heldSem, uncollected)
	}
	if live := Stats().LiveBytes; live > b.baseline {
		return fmt.Errorf("I1: Stats().LiveBytes leaked %d bytes (got %d, baseline %d)", live-b.baseline, live, b.baseline)
	}
	return nil
}

func TestDifferentialOracle_Handle(t *testing.T) {
	for _, trace := range formal.SeedCorpus() {
		for _, pipeOnly := range []bool{false, true} {
			mode := "ring"
			if pipeOnly {
				mode = "pipe"
			}
			t.Run(trace.Name+"/"+mode, func(t *testing.T) {
				b := newHandleOracleBackend(t, trace.PoolSize, pipeOnly)
				if err := formal.RunTrace(trace, b); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestDifferentialOracle_HandlePlantedFaults(t *testing.T) {
	corpus := formal.SeedCorpus()
	findTrace := func(name string) formal.Trace {
		for _, tr := range corpus {
			if tr.Name == name {
				return tr
			}
		}
		t.Fatalf("seed trace %q not found", name)
		return formal.Trace{}
	}

	cases := []struct {
		name      string
		traceName string
		fault     formal.PlantedFault
		wantSub   string
	}{
		{
			name:      "suppressed poison on submit",
			traceName: "panic_poisons_and_preserves_completed_result",
			fault:     formal.FaultSuppressPoisonOnSubmit,
			wantSub:   "model predicted ErrPoisoned",
		},
		{
			name:      "failed ticket retirement",
			traceName: "echo_submit_wait_retire",
			fault:     formal.FaultFailToRetireSpentTicket,
			wantSub:   "model predicted ErrUnknownTicket",
		},
		{
			name:      "leaked live bytes",
			traceName: "oversized_and_bad_arg_and_buffer_lifecycle",
			fault:     formal.FaultReportLeakedBytes,
			wantSub:   "LiveBytes leaked",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := findTrace(tc.traceName)
			inner := newHandleOracleBackend(t, tr.PoolSize, false)
			fb := &formal.FaultBackend{Inner: inner, Fault: tc.fault}
			err := formal.RunTrace(tr, fb)
			if err == nil {
				t.Fatalf("expected differential oracle to fail for planted fault %q", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) || !strings.Contains(err.Error(), "step trace:") {
				t.Fatalf("expected mismatch containing %q and step trace, got:\n%v", tc.wantSub, err)
			}
		})
	}
}
