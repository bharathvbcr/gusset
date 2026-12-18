package isolate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// stubCaller is an in-memory Caller for testing Serve's dispatch pool and
// error handling without spawning a Rust handle.
type stubCaller struct {
	mu       sync.Mutex
	next     uint64
	inFlight atomic.Int64
	maxSeen  atomic.Int64
	gate     chan struct{}
	entered  chan struct{}
	waitErr  error
}

func (s *stubCaller) Call(ctx context.Context, in []byte) ([]byte, error) {
	t, err := s.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return s.Wait(ctx, t)
}

func (s *stubCaller) Submit(ctx context.Context, _ any) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.next++
	id := s.next
	s.mu.Unlock()
	return id, nil
}

func (s *stubCaller) Wait(ctx context.Context, _ uint64) ([]byte, error) {
	cur := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		prev := s.maxSeen.Load()
		if cur <= prev || s.maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	if s.entered != nil {
		select {
		case s.entered <- struct{}{}:
		default:
		}
	}
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s.waitErr != nil {
		return nil, s.waitErr
	}
	return []byte("ok"), nil
}

func (s *stubCaller) Discard(uint64) error { return nil }
func (s *stubCaller) Close() error         { return nil }

func TestServe_NilArgumentsRejected(t *testing.T) {
	h := &stubCaller{}
	cases := []struct {
		name string
		r    io.Reader
		w    io.Writer
		h    Caller
	}{
		{"nil reader", nil, io.Discard, h},
		{"nil writer", &bytes.Buffer{}, nil, h},
		{"nil caller", &bytes.Buffer{}, io.Discard, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			var panicked any
			func() {
				defer func() { panicked = recover() }()
				err = Serve(tc.r, tc.w, tc.h, 1)
			}()
			if panicked != nil {
				t.Fatalf("Serve panicked on %s: %v", tc.name, panicked)
			}
			if err == nil {
				t.Fatalf("Serve(%s) = nil; want error", tc.name)
			}
		})
	}
}

func TestStart_NilCommandRejected(t *testing.T) {
	var err error
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		_, err = Start(context.Background(), nil)
	}()
	if panicked != nil {
		t.Fatalf("Start(ctx, nil) panicked: %v", panicked)
	}
	if err == nil {
		t.Fatal("Start(ctx, nil) = nil; want error")
	}
}

func TestServe_FixedWorkerPoolAndOverflowRejected(t *testing.T) {
	const poolSize = 2

	t.Run("overflow rejected as protocol violation", func(t *testing.T) {
		gate := make(chan struct{})
		entered := make(chan struct{}, poolSize+2)
		h := &stubCaller{gate: gate, entered: entered}

		pr, pw := io.Pipe()
		outR, outW := io.Pipe()
		defer func() {
			_ = pw.Close()
			_ = outR.Close()
		}()

		serveDone := make(chan error, 1)
		go func() {
			serveDone <- Serve(pr, outW, h, poolSize)
			_ = outW.Close()
		}()

		// Drain the hello frame and any responses so Serve's writer never blocks.
		go func() { _, _ = io.Copy(io.Discard, outR) }()

		// Fill all poolSize slots.
		for id := uint64(1); id <= poolSize; id++ {
			if err := writeFrame(pw, &request{Op: opSubmit, ID: id, In: []byte{0}}, maxRequestFrame); err != nil {
				t.Fatalf("writeFrame(%d): %v", id, err)
			}
		}
		for range poolSize {
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("workers did not enter Wait")
			}
		}

		// Submit a (poolSize + 1)-th concurrent request: must fail fast as a
		// protocol violation and cancel/drain the in-flight jobs.
		if err := writeFrame(pw, &request{Op: opSubmit, ID: poolSize + 1, In: []byte{0}}, maxRequestFrame); err != nil {
			t.Fatalf("writeFrame(overflow): %v", err)
		}

		select {
		case err := <-serveDone:
			if err == nil {
				t.Fatal("Serve returned nil on concurrency overflow; want protocol error")
			}
		case <-time.After(3 * time.Second):
			close(gate)
			t.Fatal("Serve did not reject (poolSize + 1)-th concurrent opSubmit")
		}
		if got := h.maxSeen.Load(); got > poolSize {
			t.Fatalf("observed %d concurrent executions; want <= %d", got, poolSize)
		}
	})

	t.Run("fixed goroutine count across sequential requests", func(t *testing.T) {
		h := &stubCaller{}
		pr, pw := io.Pipe()
		outR, outW := io.Pipe()
		defer func() {
			_ = pw.Close()
			_ = outR.Close()
		}()

		serveDone := make(chan error, 1)
		go func() {
			serveDone <- Serve(pr, outW, h, poolSize)
			_ = outW.Close()
		}()

		br := bufio.NewReader(outR)
		var hello response
		if err := readFrame(br, 4<<10, &hello); err != nil {
			t.Fatalf("read hello: %v", err)
		}
		if hello.Op != opHello || hello.PoolSize != poolSize {
			t.Fatalf("hello = %+v; want opHello poolSize=%d", hello, poolSize)
		}

		for id := uint64(1); id <= 20; id++ {
			if err := writeFrame(pw, &request{Op: opSubmit, ID: id, In: []byte{0}}, maxRequestFrame); err != nil {
				t.Fatalf("writeFrame(%d): %v", id, err)
			}
			var resp response
			if err := readFrame(br, maxResponseFrame, &resp); err != nil {
				t.Fatalf("readFrame(%d): %v", id, err)
			}
			if resp.ID != id || resp.Err != nil {
				t.Fatalf("resp(%d) = %+v; want ok", id, resp)
			}
		}

		_ = pw.Close()
		select {
		case err := <-serveDone:
			if err != nil {
				t.Fatalf("Serve = %v; want nil on clean EOF", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Serve did not exit cleanly on EOF")
		}
	})
}

func TestStart_OversizeHelloRejected(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), workerEnv+"=1", modeEnv+"=oversize-hello")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	startTime := time.Now()
	p, err := Start(ctx, cmd)
	if err == nil {
		_ = p.Close()
		t.Fatal("Start accepted an opHello frame over 4 KiB")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Start = %v; want frame size refusal", err)
	}
	if elapsed := time.Since(startTime); elapsed > 2*time.Second {
		t.Fatalf("Start took %v; expected immediate refusal, not deadline expiry", elapsed)
	}
	if cmd.ProcessState == nil {
		t.Fatal("oversize-hello worker was not reaped")
	}
}

// deadlineOnceReader delivers up to cut bytes, then returns
// os.ErrDeadlineExceeded once, and then delivers the rest.
type deadlineOnceReader struct {
	data    []byte
	pos     int
	cut     int
	tripped bool
}

func (d *deadlineOnceReader) Read(p []byte) (int, error) {
	if !d.tripped && d.pos >= d.cut {
		d.tripped = true
		return 0, os.ErrDeadlineExceeded
	}
	limit := len(d.data)
	if !d.tripped && d.cut < limit {
		limit = d.cut
	}
	if d.pos >= limit {
		if d.pos >= len(d.data) {
			return 0, io.EOF
		}
		d.tripped = true
		return 0, os.ErrDeadlineExceeded
	}
	n := copy(p, d.data[d.pos:limit])
	d.pos += n
	return n, nil
}

func TestReadFrame_EagerExactAllocAndLargeChunkedReplay(t *testing.T) {
	t.Run("forged 1 GiB truncated header does not allocate 1 GiB", func(t *testing.T) {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], 1<<30)
		raw := append(hdr[:], "{\"op\":"...)
		r := bufio.NewReader(bytes.NewReader(raw))

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var resp response
		err := readFrame(r, maxResponseFrame, &resp)
		runtime.ReadMemStats(&after)

		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("readFrame = %v; want io.ErrUnexpectedEOF", err)
		}
		var fe *frameError
		if !errors.As(err, &fe) {
			t.Fatalf("readFrame error %T does not wrap *frameError", err)
		}
		if !bytes.Equal(fe.consumed, raw) {
			t.Fatalf("consumed = %q; want %q", fe.consumed, raw)
		}
		if got := after.TotalAlloc - before.TotalAlloc; got > 4<<20 {
			t.Fatalf("readFrame allocated %d bytes for a 7-byte truncated 1 GiB frame", got)
		}
	})

	t.Run("truncated immediately after header returns ErrUnexpectedEOF", func(t *testing.T) {
		for _, declared := range []uint32{64, 2 << 20} {
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], declared)
			var resp response
			err := readFrame(bufio.NewReader(bytes.NewReader(hdr[:])), maxResponseFrame, &resp)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("declared=%d: readFrame = %v; want io.ErrUnexpectedEOF", declared, err)
			}
			var fe *frameError
			if !errors.As(err, &fe) || !bytes.Equal(fe.consumed, hdr[:]) {
				t.Fatalf("declared=%d: consumed = %v; want %v", declared, fe, hdr[:])
			}
		}
	})

	t.Run("large valid frame replays cleanly across deadline probe", func(t *testing.T) {
		// Payload over 1 MiB so the base64 JSON frame exceeds the eager threshold.
		payload := bytes.Repeat([]byte("A"), (1<<20)+1024)
		var framed bytes.Buffer
		if err := writeFrame(&framed, &response{ID: 42, Out: payload}, maxResponseFrame); err != nil {
			t.Fatalf("writeFrame: %v", err)
		}
		raw := framed.Bytes()

		// Cut mid-frame after 300 KiB to exercise chunked frameError.consumed replay.
		src := &streamSrc{r: &deadlineOnceReader{data: raw, cut: 300 << 10}}
		br := bufio.NewReader(src)

		var resp response
		err := readFrame(br, maxResponseFrame, &resp)
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("first readFrame = %v; want os.ErrDeadlineExceeded", err)
		}
		var fe *frameError
		if !errors.As(err, &fe) || len(fe.consumed) == 0 {
			t.Fatalf("first readFrame did not preserve consumed bytes: %v", err)
		}

		// Replay the same way Proc.read does.
		br = detachBufio(br, src)
		kept := make([]byte, len(fe.consumed)+len(src.pending))
		copy(kept, fe.consumed)
		copy(kept[len(fe.consumed):], src.pending)
		src.pending = kept

		if err := readFrame(br, maxResponseFrame, &resp); err != nil {
			t.Fatalf("replayed readFrame = %v; want nil", err)
		}
		if resp.ID != 42 || !bytes.Equal(resp.Out, payload) {
			t.Fatalf("replayed response mismatch: id=%d len=%d", resp.ID, len(resp.Out))
		}
	})

	t.Run("eager frame does not double-allocate via ReadAll", func(t *testing.T) {
		// 512 KiB JSON frame (under 1 MiB eager threshold): io.ReadAll starts
		// at 512 bytes and doubles repeatedly, allocating > 1.5 MiB total.
		// Exact-length io.ReadFull allocates ~512 KiB once for the body.
		payload := bytes.Repeat([]byte("B"), 300<<10)
		var framed bytes.Buffer
		if err := writeFrame(&framed, &response{ID: 7, Out: payload}, maxResponseFrame); err != nil {
			t.Fatalf("writeFrame: %v", err)
		}
		raw := framed.Bytes()

		// Warm up.
		var warm response
		if err := readFrame(bufio.NewReader(bytes.NewReader(raw)), maxResponseFrame, &warm); err != nil {
			t.Fatalf("warm readFrame: %v", err)
		}

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var resp response
		err := readFrame(bufio.NewReader(bytes.NewReader(raw)), maxResponseFrame, &resp)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatalf("readFrame: %v", err)
		}
		// io.ReadAll for a ~400 KiB body allocates ~1.0 MiB+ just in buffer
		// doubling, plus json.Unmarshal + base64 decode (~300 KiB). Exact
		// io.ReadFull allocates ~400 KiB once + ~300 KiB for json.Unmarshal.
		// Check total alloc stays under 2.2x raw length (io.ReadAll exceeds 3x).
		if got := after.TotalAlloc - before.TotalAlloc; got > uint64(len(raw))*2+256<<10 {
			t.Fatalf("eager readFrame allocated %d bytes for %d-byte frame (expected single exact body alloc)", got, len(raw))
		}
	})
}

func TestWireError_MultiCauseAndPublicSentinels(t *testing.T) {
	roundTrip := func(t *testing.T, err error) error {
		t.Helper()
		we := encodeError(err)
		data, merr := json.Marshal(we)
		if merr != nil {
			t.Fatalf("json.Marshal(wireError): %v", merr)
		}
		var decoded wireError
		if uerr := json.Unmarshal(data, &decoded); uerr != nil {
			t.Fatalf("json.Unmarshal(wireError): %v", uerr)
		}
		return decoded.decode()
	}

	t.Run("wrapped ErrShutdown over *gusset.Error preserves both", func(t *testing.T) {
		inner := &gusset.Error{
			Code: gusset.ErrGeneric.Code,
			Msg:  "cancelled: Explicit",
			File: "engine.rs",
			Line: 99,
		}
		wrapped := fmt.Errorf("%w: %w", gusset.ErrShutdown, inner)
		got := roundTrip(t, wrapped)

		if !errors.Is(got, gusset.ErrShutdown) {
			t.Fatalf("errors.Is(got, ErrShutdown) = false; got = %v", got)
		}
		if !errors.Is(got, context.Canceled) {
			t.Fatalf("errors.Is(got, context.Canceled) = false; got = %v", got)
		}
		var fe *gusset.Error
		if !errors.As(got, &fe) {
			t.Fatalf("errors.As(got, *gusset.Error) = false; got = %v", got)
		}
		if fe.Code != inner.Code || fe.Msg != inner.Msg || fe.File != inner.File || fe.Line != inner.Line {
			t.Fatalf("decoded *gusset.Error = %+v; want %+v", fe, inner)
		}
	})

	t.Run("all five public sentinels round-trip", func(t *testing.T) {
		sentinels := []struct {
			name string
			err  error
		}{
			{"ErrInputTooLarge", gusset.ErrInputTooLarge},
			{"ErrBufferBudget", gusset.ErrBufferBudget},
			{"ErrTooManyUncollected", gusset.ErrTooManyUncollected},
			{"ErrUnknownTicket", gusset.ErrUnknownTicket},
			{"ErrTicketBusy", gusset.ErrTicketBusy},
		}
		for _, tc := range sentinels {
			t.Run(tc.name, func(t *testing.T) {
				got := roundTrip(t, tc.err)
				if !errors.Is(got, tc.err) {
					t.Fatalf("errors.Is(%v, %s) = false", got, tc.name)
				}
				if got.Error() != tc.err.Error() {
					t.Fatalf("text = %q; want %q", got.Error(), tc.err.Error())
				}
			})
		}
	})

	t.Run("multi-sentinel errors.Join preserves all causes", func(t *testing.T) {
		joined := errors.Join(gusset.ErrShutdown, gusset.ErrBufferBudget)
		got := roundTrip(t, joined)
		if !errors.Is(got, gusset.ErrShutdown) {
			t.Fatalf("errors.Is(got, ErrShutdown) = false; got = %v", got)
		}
		if !errors.Is(got, gusset.ErrBufferBudget) {
			t.Fatalf("errors.Is(got, ErrBufferBudget) = false; got = %v", got)
		}
	})
}
