package isolate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/formal"
)

const isolateOracleTimeout = 10 * time.Second

func classifyIsolateError(err error) formal.ErrorClass {
	switch {
	case err == nil:
		return formal.ErrOK
	case errors.Is(err, gusset.ErrClosed):
		return formal.ErrClosed
	case errors.Is(err, gusset.ErrPoisoned):
		return formal.ErrPoisoned
	case errors.Is(err, gusset.ErrPanic):
		return formal.ErrPanic
	case errors.Is(err, gusset.ErrInputTooLarge):
		return formal.ErrInputTooLarge
	case errors.Is(err, gusset.ErrBadArg):
		return formal.ErrBadArg
	case errors.Is(err, gusset.ErrUnknownTicket):
		return formal.ErrUnknownTicket
	case errors.Is(err, gusset.ErrTicketBusy):
		return formal.ErrTicketBusy
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return formal.ErrCanceled
	case errors.Is(err, ErrBufferUnsupported):
		return formal.ErrUnsupported
	case errors.Is(err, gusset.ErrGeneric):
		return formal.ErrGeneric
	default:
		return formal.ErrGeneric
	}
}

type procOracleBackend struct {
	p *Proc
}

func newProcOracleBackend(t *testing.T) *procOracleBackend {
	t.Helper()
	return &procOracleBackend{p: startWorker(t)}
}

func (b *procOracleBackend) Name() string          { return "isolate.Proc" }
func (b *procOracleBackend) SupportsBuffers() bool { return false }

func (b *procOracleBackend) makeCtx(doneCtx bool) (context.Context, context.CancelFunc) {
	if doneCtx {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), isolateOracleTimeout)
}

func (b *procOracleBackend) Submit(in []byte, doneCtx bool) (uint64, formal.ErrorClass, error) {
	ctx, cancel := b.makeCtx(doneCtx)
	defer cancel()
	tk, err := b.p.Submit(ctx, in)
	return tk, classifyIsolateError(err), err
}

func (b *procOracleBackend) Wait(ticket uint64, doneCtx bool) ([]byte, formal.ErrorClass, error) {
	ctx, cancel := b.makeCtx(doneCtx)
	defer cancel()
	out, err := b.p.Wait(ctx, ticket)
	return out, classifyIsolateError(err), err
}

func (b *procOracleBackend) Discard(ticket uint64) (formal.ErrorClass, error) {
	err := b.p.Discard(ticket)
	return classifyIsolateError(err), err
}

func (b *procOracleBackend) NewBuffer(int64) (uint64, formal.ErrorClass, error) {
	return 0, formal.ErrUnsupported, ErrBufferUnsupported
}

func (b *procOracleBackend) FreeBuffer(uint64) (formal.ErrorClass, error) {
	return formal.ErrOK, nil
}

func (b *procOracleBackend) Close() (formal.ErrorClass, error) {
	err := b.p.Close()
	return classifyIsolateError(err), err
}

func (b *procOracleBackend) DrainAndCheckLeaks() error {
	b.p.mu.Lock()
	remaining := len(b.p.tickets)
	b.p.mu.Unlock()
	if remaining != 0 {
		return fmt.Errorf("I4: *isolate.Proc retained %d tickets after Close", remaining)
	}
	return nil
}

type handleParityBackend struct {
	h        *gusset.Handle
	bufs     map[uint64]*gusset.Buffer
	baseline uint64
}

func newHandleParityBackend(t *testing.T, poolSize int) *handleParityBackend {
	t.Helper()
	baseline := gusset.Stats().LiveBytes
	h, err := gusset.Open(gusset.WithPoolSize(poolSize), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("gusset.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return &handleParityBackend{
		h:        h,
		bufs:     make(map[uint64]*gusset.Buffer),
		baseline: baseline,
	}
}

func (b *handleParityBackend) Name() string          { return "gusset.Handle" }
func (b *handleParityBackend) SupportsBuffers() bool { return true }

func (b *handleParityBackend) makeCtx(doneCtx bool) (context.Context, context.CancelFunc) {
	if doneCtx {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), isolateOracleTimeout)
}

func (b *handleParityBackend) Submit(in []byte, doneCtx bool) (uint64, formal.ErrorClass, error) {
	ctx, cancel := b.makeCtx(doneCtx)
	defer cancel()
	tk, err := b.h.Submit(ctx, in)
	return tk, classifyIsolateError(err), err
}

func (b *handleParityBackend) Wait(ticket uint64, doneCtx bool) ([]byte, formal.ErrorClass, error) {
	ctx, cancel := b.makeCtx(doneCtx)
	defer cancel()
	out, err := b.h.Wait(ctx, ticket)
	return out, classifyIsolateError(err), err
}

func (b *handleParityBackend) Discard(ticket uint64) (formal.ErrorClass, error) {
	err := b.h.Discard(ticket)
	return classifyIsolateError(err), err
}

func (b *handleParityBackend) NewBuffer(size int64) (uint64, formal.ErrorClass, error) {
	buf, err := b.h.NewBuffer(int(size))
	if err != nil {
		return 0, classifyIsolateError(err), err
	}
	id := buf.ID()
	b.bufs[id] = buf
	return id, formal.ErrOK, nil
}

func (b *handleParityBackend) FreeBuffer(bufID uint64) (formal.ErrorClass, error) {
	buf, ok := b.bufs[bufID]
	if !ok {
		return formal.ErrOK, nil
	}
	err := buf.Free()
	delete(b.bufs, bufID)
	return classifyIsolateError(err), err
}

func (b *handleParityBackend) Close() (formal.ErrorClass, error) {
	err := b.h.Close()
	clear(b.bufs)
	return classifyIsolateError(err), err
}

func (b *handleParityBackend) DrainAndCheckLeaks() error {
	if live := gusset.Stats().LiveBytes; live > b.baseline {
		return fmt.Errorf("I1: Stats().LiveBytes leaked %d bytes (got %d, baseline %d)", live-b.baseline, live, b.baseline)
	}
	return nil
}

// TestDifferentialOracle_ProcAndHandleLockstep replays every deterministic seed
// trace against the pure-Go formal model and both live backends (*gusset.Handle
// and *isolate.Proc), enforcing behavioral parity between specs/001 and specs/002.
func TestDifferentialOracle_ProcAndHandleLockstep(t *testing.T) {
	for _, trace := range formal.SeedCorpus() {
		// workerMain in isolate_internal_test.go opens a pool of size workerPool (2).
		tr := trace
		tr.PoolSize = workerPool
		t.Run(tr.Name, func(t *testing.T) {
			t.Run("handle", func(t *testing.T) {
				if err := formal.RunTrace(tr, newHandleParityBackend(t, tr.PoolSize)); err != nil {
					t.Fatal(err)
				}
			})
			t.Run("proc", func(t *testing.T) {
				if err := formal.RunTrace(tr, newProcOracleBackend(t)); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestDifferentialOracle_ProcPlantedFaults(t *testing.T) {
	corpus := formal.SeedCorpus()
	findTrace := func(name string) formal.Trace {
		for _, tr := range corpus {
			if tr.Name == name {
				tr.PoolSize = workerPool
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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := findTrace(tc.traceName)
			fb := &formal.FaultBackend{Inner: newProcOracleBackend(t), Fault: tc.fault}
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
