package isolate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// blockingCaller is a Caller stub for Serve unit tests. Submit blocks until
// ctx is cancelled or release is closed, counting every invocation so tests
// can prove invalid opSubmit frames never reach Submit or spawn a goroutine.
type blockingCaller struct {
	submits atomic.Int64
	started chan uint64
	release chan struct{}
	mu      sync.Mutex
	next    uint64
}

func (c *blockingCaller) Call(ctx context.Context, in []byte) ([]byte, error) {
	return nil, errors.New("unexpected Call")
}

func (c *blockingCaller) Submit(ctx context.Context, in any) (uint64, error) {
	c.submits.Add(1)
	c.mu.Lock()
	c.next++
	id := c.next
	c.mu.Unlock()
	if c.started != nil {
		c.started <- id
	}
	return id, nil
}

func (c *blockingCaller) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.release:
		return []byte("ok"), nil
	}
}

func (c *blockingCaller) Discard(ticket uint64) error { return nil }
func (c *blockingCaller) Close() error                { return nil }

func TestServe_RejectsZeroIDAndOversizedInputBeforeSpawn(t *testing.T) {
	cases := []struct {
		name string
		req  request
		want string
	}{
		{
			name: "zero id",
			req:  request{Op: opSubmit, ID: 0, In: []byte{1}},
			want: "id 0",
		},
		{
			name: "oversized inline input",
			req:  request{Op: opSubmit, ID: 1, In: make([]byte, maxInlineInput+1)},
			want: "exceeds",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var in bytes.Buffer
			if err := writeFrame(&in, &tc.req, maxRequestFrame); err != nil {
				t.Fatalf("writeFrame: %v", err)
			}
			caller := &blockingCaller{release: make(chan struct{})}
			err := Serve(&in, io.Discard, caller, 2)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Serve = %v; want error containing %q", err, tc.want)
			}
			if got := caller.submits.Load(); got != 0 {
				t.Fatalf("Submit called %d times on invalid frame; want 0", got)
			}
		})
	}
}

func TestServe_RejectsSubmitOverPoolSizeWithoutSpawningExtraGoroutine(t *testing.T) {
	const pool = 2
	pr, pw := io.Pipe()
	caller := &blockingCaller{
		started: make(chan uint64, pool+2),
		release: make(chan struct{}),
	}

	done := make(chan error, 1)
	go func() {
		done <- Serve(pr, io.Discard, caller, pool)
	}()

	// Fill all poolSize slots and wait for them to start running.
	for id := uint64(1); id <= pool; id++ {
		if err := writeFrame(pw, &request{Op: opSubmit, ID: id, In: []byte{0}}, maxRequestFrame); err != nil {
			t.Fatalf("writeFrame(%d): %v", id, err)
		}
		select {
		case <-caller.started:
		case <-time.After(3 * time.Second):
			t.Fatalf("job %d never started", id)
		}
	}

	// Send one more concurrent submit exceeding poolSize: Serve must fail closed,
	// cancel the in-flight jobs via stop(), and never invoke Submit a 3rd time.
	if err := writeFrame(pw, &request{Op: opSubmit, ID: pool + 1, In: []byte{0}}, maxRequestFrame); err != nil {
		t.Fatalf("writeFrame(overflow): %v", err)
	}
	_ = pw.Close()

	var serveErr error
	select {
	case serveErr = <-done:
	case <-time.After(3 * time.Second):
		close(caller.release)
		t.Fatal("Serve did not fail closed on over-capacity submit")
	}
	if serveErr == nil || !strings.Contains(serveErr.Error(), "pool size") {
		t.Fatalf("Serve = %v; want pool size protocol error", serveErr)
	}
	if got := caller.submits.Load(); got != pool {
		t.Fatalf("Submit called %d times; want exactly %d", got, pool)
	}
}

func TestWireError_PreservesFFIErrorAndOuterSentinels(t *testing.T) {
	ffiErr := &gusset.Error{
		Code: gusset.ErrGeneric.Code,
		Msg:  "engine failed during drain",
		File: "engine.rs",
		Line: 42,
	}
	wrapped := fmt.Errorf("%w: %w", gusset.ErrShutdown, ffiErr)

	we := encodeError(wrapped)
	raw, err := json.Marshal(we)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decodedWire wireError
	if err := json.Unmarshal(raw, &decodedWire); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	got := decodedWire.decode()

	var gotFE *gusset.Error
	if !errors.As(got, &gotFE) {
		t.Fatalf("errors.As(*gusset.Error) failed on %T: %v", got, got)
	}
	if gotFE.Code != ffiErr.Code || gotFE.Msg != ffiErr.Msg || gotFE.File != ffiErr.File || gotFE.Line != ffiErr.Line {
		t.Fatalf("decoded *gusset.Error = %+v; want %+v", gotFE, ffiErr)
	}
	if !errors.Is(got, gusset.ErrGeneric) {
		t.Fatalf("decoded error %v does not match ErrGeneric", got)
	}
	if !errors.Is(got, gusset.ErrShutdown) {
		t.Fatalf("decoded error %v lost outer ErrShutdown sentinel", got)
	}
	var multi interface{ Unwrap() []error }
	if !errors.As(got, &multi) {
		t.Fatalf("decoded error %T does not implement Unwrap() []error", got)
	}
}

func TestWireError_PreservesAllMappedSentinels(t *testing.T) {
	allSentinels := []struct {
		name string
		err  error
	}{
		{"ErrClosed", gusset.ErrClosed},
		{"ErrShutdown", gusset.ErrShutdown},
		{"ErrShutdownIncomplete", gusset.ErrShutdownIncomplete},
		{"ErrNilHandle", gusset.ErrNilHandle},
		{"ErrNilContext", gusset.ErrNilContext},
		{"ErrNilBuffer", gusset.ErrNilBuffer},
		{"ErrInputTooLarge", gusset.ErrInputTooLarge},
		{"ErrUnknownTicket", gusset.ErrUnknownTicket},
		{"ErrTicketBusy", gusset.ErrTicketBusy},
		{"ErrTooManyUncollected", gusset.ErrTooManyUncollected},
		{"DeadlineExceeded", context.DeadlineExceeded},
		{"Canceled", context.Canceled},
	}

	for _, tc := range allSentinels {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := fmt.Errorf("worker context: %w", tc.err)
			we := encodeError(wrapped)
			raw, err := json.Marshal(we)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			var decodedWire wireError
			if err := json.Unmarshal(raw, &decodedWire); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			got := decodedWire.decode()
			if !errors.Is(got, tc.err) {
				t.Fatalf("round-tripped %q does not match %s", got, tc.name)
			}
			if got.Error() != wrapped.Error() {
				t.Fatalf("text = %q; want %q", got.Error(), wrapped.Error())
			}
		})
	}

	t.Run("multiple joined sentinels", func(t *testing.T) {
		joined := errors.Join(gusset.ErrShutdown, gusset.ErrInputTooLarge)
		got := encodeError(joined).decode()
		if !errors.Is(got, gusset.ErrShutdown) || !errors.Is(got, gusset.ErrInputTooLarge) {
			t.Fatalf("joined round-trip %v lost a sentinel", got)
		}
	})

	t.Run("legacy v1 wireError without sentinels", func(t *testing.T) {
		legacy := wireError{Msg: "old worker closed", Kind: kindClosed}
		got := legacy.decode()
		if !errors.Is(got, gusset.ErrClosed) {
			t.Fatalf("legacy kindClosed %v does not match ErrClosed", got)
		}
		if got.Error() != "old worker closed" {
			t.Fatalf("legacy text = %q; want %q", got.Error(), "old worker closed")
		}
	})
}

func TestProc_SubmitCountedRefusesIDAtOrAboveCeiling(t *testing.T) {
	for _, startNext := range []uint64{supervisorIDCeiling - 1, supervisorIDCeiling, math.MaxUint64} {
		t.Run(fmt.Sprintf("next=%d", startNext), func(t *testing.T) {
			p := &Proc{
				sem:        make(chan struct{}, 1),
				tickets:    make(map[uint64]*ticketState),
				readerDone: make(chan struct{}),
				procExited: make(chan struct{}),
				next:       startNext,
			}

			id, unsent, err := p.submitCounted(context.Background(), []byte{0})
			if !errors.Is(err, errTicketSpace) {
				t.Fatalf("submitCounted err = %v; want errTicketSpace", err)
			}
			if !unsent {
				t.Fatal("submitCounted unsent = false; want true")
			}
			if id != 0 {
				t.Fatalf("submitCounted id = %d; want 0", id)
			}
			if p.next != startNext {
				t.Fatalf("p.next advanced from %d to %d", startNext, p.next)
			}
			if got := len(p.sem); got != 0 {
				t.Fatalf("semaphore permit leaked: len(p.sem) = %d; want 0", got)
			}
		})
	}
}

func TestProc_SubmitOpcodeParityWithInProcess(t *testing.T) {
	p := startWorker(t)
	ctx := bg(t)

	type namedUint16 uint16
	type namedInt int
	type namedInt64 int64

	// Opcode 7 has no registered handler in the diagnostic worker, so a valid
	// opcode crosses the wire and reaches Rust ("no engine handler registered
	// for opcode 7").
	validOpcodes := []any{
		int(7),
		int8(7),
		int16(7),
		int32(7),
		int64(7),
		uint(7),
		uint8(7),
		uint16(7),
		uint32(7),
		uint64(7),
		uintptr(7),
		namedUint16(7),
		namedInt(7),
		namedInt64(7),
	}
	for _, op := range validOpcodes {
		t.Run(fmt.Sprintf("valid/%T", op), func(t *testing.T) {
			opCtx := context.WithValue(ctx, gusset.OpcodeContextKey, op)
			ticket, err := p.Submit(opCtx, []byte{0})
			if err != nil {
				t.Fatalf("Proc.Submit(%T) = %v; want accepted", op, err)
			}
			_, err = p.Wait(opCtx, ticket)
			if err == nil || !strings.Contains(err.Error(), "opcode 7") {
				t.Fatalf("Proc.Wait(%T) = %v; want Rust refusal for opcode 7", op, err)
			}
		})
	}

	// Boundary values 0 and math.MaxUint32 are valid in readContext.
	for _, op := range []any{int(0), int64(math.MaxUint32), uint64(math.MaxUint32), namedInt64(math.MaxUint32)} {
		var req request
		if err := readContext(context.WithValue(ctx, gusset.OpcodeContextKey, op), &req, nil); err != nil {
			t.Fatalf("readContext(%T(%v)) = %v; want nil", op, op, err)
		}
		if req.Opcode == nil {
			t.Fatalf("readContext(%T(%v)) left req.Opcode nil", op, op)
		}
	}

	invalidOpcodes := []any{
		int(-1),
		int8(-1),
		int64(-1),
		int64(math.MaxUint32) + 1,
		uint64(1 << 32),
		namedInt(-1),
		namedInt64(math.MaxUint32 + 1),
		"7",
		7.0,
		struct{}{},
	}
	for _, op := range invalidOpcodes {
		t.Run(fmt.Sprintf("invalid/%T(%v)", op, op), func(t *testing.T) {
			opCtx := context.WithValue(ctx, gusset.OpcodeContextKey, op)
			if _, err := p.Submit(opCtx, []byte{0}); err == nil {
				t.Fatalf("Proc.Submit(%T(%v)) succeeded; want refusal", op, op)
			}
		})
	}

	// Confirm no permits were leaked by invalid submits.
	for range workerPool + 1 {
		out, err := p.Call(ctx, []byte{0, 1, 2})
		if err != nil || !bytes.Equal(out, []byte{0, 1, 2}) {
			t.Fatalf("Proc.Call after opcode tests = %v, %v", out, err)
		}
	}
}
