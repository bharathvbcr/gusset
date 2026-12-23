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
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

type hardeningBlockingCaller struct {
	started chan struct{}
	release chan struct{}
}

func (b *hardeningBlockingCaller) Call(ctx context.Context, in []byte) ([]byte, error) {
	return nil, errors.New("unexpected Call")
}

func (b *hardeningBlockingCaller) Submit(ctx context.Context, in any) (uint64, error) {
	b.started <- struct{}{}
	return 1, nil
}

func (b *hardeningBlockingCaller) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.release:
		return []byte("ok"), nil
	}
}

func (b *hardeningBlockingCaller) Discard(ticket uint64) error { return nil }
func (b *hardeningBlockingCaller) Close() error                { return nil }

func TestServe_RejectsNilArgumentsWithoutPanic(t *testing.T) {
	h := &hardeningBlockingCaller{started: make(chan struct{}, 1), release: make(chan struct{})}
	for _, tc := range []struct {
		name string
		r    io.Reader
		w    io.Writer
		h    Caller
	}{
		{"nil reader", nil, &bytes.Buffer{}, h},
		{"nil writer", &bytes.Buffer{}, nil, h},
		{"nil caller", &bytes.Buffer{}, &bytes.Buffer{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out *bytes.Buffer
			if buf, ok := tc.w.(*bytes.Buffer); ok {
				out = buf
			}
			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("Serve panicked on %s: %v", tc.name, r)
					}
				}()
				err = Serve(tc.r, tc.w, tc.h, 1)
			}()
			if err == nil {
				t.Fatalf("Serve(%s) = nil; want non-nil error", tc.name)
			}
			if out != nil && out.Len() != 0 {
				t.Fatalf("Serve(%s) wrote %d bytes before validating arguments", tc.name, out.Len())
			}
		})
	}
}

func TestStart_RejectsNilCommandWithoutPanic(t *testing.T) {
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Start(ctx, nil) panicked: %v", r)
			}
		}()
		_, err = Start(context.Background(), nil)
	}()
	if err == nil {
		t.Fatal("Start(ctx, nil) = nil; want non-nil error")
	}
}

func TestServe_RejectsConcurrentSubmitsAbovePoolSize(t *testing.T) {
	const poolSize = 2
	pr, pw := io.Pipe()
	defer func() {
		_ = pr.Close()
		_ = pw.Close()
	}()

	caller := &hardeningBlockingCaller{
		started: make(chan struct{}, poolSize+2),
		release: make(chan struct{}),
	}
	defer close(caller.release)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- Serve(pr, io.Discard, caller, poolSize)
	}()

	// Fill the worker pool with poolSize concurrent requests.
	for id := uint64(1); id <= poolSize; id++ {
		if err := writeFrame(pw, &request{Op: opSubmit, ID: id, In: []byte{0}}, maxRequestFrame); err != nil {
			t.Fatalf("writeFrame(%d): %v", id, err)
		}
		select {
		case <-caller.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("request %d never started", id)
		}
	}

	// Sending poolSize+1 must be rejected as a protocol violation and cancel in-flight work.
	if err := writeFrame(pw, &request{Op: opSubmit, ID: poolSize + 1, In: []byte{0}}, maxRequestFrame); err != nil {
		t.Fatalf("writeFrame(excess): %v", err)
	}

	select {
	case err := <-serveErr:
		if err == nil {
			t.Fatal("Serve returned nil after excess concurrent opSubmit; want error")
		}
		if !strings.Contains(err.Error(), "pool size") {
			t.Fatalf("Serve = %v; want error mentioning pool size", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not reject excess concurrent opSubmit within 3s")
	}

	// The excess request must not have been submitted to the caller.
	select {
	case <-caller.started:
		t.Fatal("excess opSubmit was dispatched to Caller instead of rejected")
	default:
	}
}

func TestStart_RejectsOversizeHelloFrame(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), workerEnv+"=1", modeEnv+"=oversize-hello")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	p, err := Start(ctx, cmd)
	if p != nil {
		_ = p.close(2 * time.Second)
	}
	if err == nil {
		t.Fatal("Start accepted an opHello frame > 4 KiB; want refusal")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Start = %v; want frame-limit refusal naming \"exceeds\"", err)
	}
}

type splitDeadlineReader struct {
	mu      sync.Mutex
	chunks  [][]byte
	hitOnce bool
}

func (s *splitDeadlineReader) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.chunks) == 0 {
		return 0, io.EOF
	}
	if !s.hitOnce && len(s.chunks) == 1 {
		s.hitOnce = true
		return 0, os.ErrDeadlineExceeded
	}
	n := copy(p, s.chunks[0])
	if n == len(s.chunks[0]) {
		s.chunks = s.chunks[1:]
	} else {
		s.chunks[0] = s.chunks[0][n:]
	}
	return n, nil
}

func TestReadFrame_ExactAllocationAndMidFrameReplay(t *testing.T) {
	// 1. Exact allocation bound: reading a 256 KiB valid frame must not
	// pay io.ReadAll's ~2x doubling overhead.
	payload := make([]byte, 192<<10)
	for i := range payload {
		payload[i] = byte(i)
	}
	rawBody, err := json.Marshal(&response{ID: 42, Out: payload})
	if err != nil {
		t.Fatal(err)
	}
	var frame bytes.Buffer
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(rawBody)))
	frame.Write(hdr[:])
	frame.Write(rawBody)
	frameBytes := frame.Bytes()

	// Warm up once, then measure body allocation overhead.
	var warm response
	if err := readFrame(bufio.NewReader(bytes.NewReader(frameBytes)), maxResponseFrame, &warm); err != nil {
		t.Fatalf("warmup readFrame: %v", err)
	}

	// Measure json.Unmarshal alone as baseline so we isolate readFrame's buffer allocation.
	var unmarshalBefore, unmarshalAfter runtime.MemStats
	runtime.ReadMemStats(&unmarshalBefore)
	var baseResp response
	if err := json.Unmarshal(rawBody, &baseResp); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&unmarshalAfter)
	unmarshalBytes := unmarshalAfter.TotalAlloc - unmarshalBefore.TotalAlloc

	br := bufio.NewReader(bytes.NewReader(frameBytes))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var got response
	if err := readFrame(br, maxResponseFrame, &got); err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	runtime.ReadMemStats(&after)
	readOnlyBytes := (after.TotalAlloc - before.TotalAlloc) - unmarshalBytes
	// With make([]byte, length), readOnlyBytes is ~1x len(rawBody).
	// With io.ReadAll doubling, readOnlyBytes is > 1.9x len(rawBody).
	maxAllowed := uint64(len(rawBody)) + 64<<10
	if readOnlyBytes > maxAllowed {
		t.Fatalf("readFrame body allocation = %d bytes for %d-byte frame (want <= %d; io.ReadAll doubling?)", readOnlyBytes, len(rawBody), maxAllowed)
	}
	if !bytes.Equal(got.Out, payload) {
		t.Fatal("readFrame corrupted payload")
	}

	// 2. Mid-frame EOF with 0 body bytes after header maps to io.ErrUnexpectedEOF
	// and preserves hdr[:] in frameError.consumed.
	binary.BigEndian.PutUint32(hdr[:], 32)
	var eofResp response
	err = readFrame(bufio.NewReader(bytes.NewReader(hdr[:])), maxRequestFrame, &eofResp)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("0-byte body EOF = %v; want io.ErrUnexpectedEOF", err)
	}
	var fe *frameError
	if !errors.As(err, &fe) || !bytes.Equal(fe.consumed, hdr[:]) {
		t.Fatalf("0-byte body EOF consumed = %v; want %v", fe, hdr[:])
	}

	// 3. Mid-frame os.ErrDeadlineExceeded preserves hdr[:] + partial body for replay.
	smallBody, err := json.Marshal(&response{ID: 7, Out: []byte("hello-replay")})
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(hdr[:], uint32(len(smallBody)))
	full := append(append([]byte(nil), hdr[:]...), smallBody...)
	splitAt := 4 + len(smallBody)/2

	src := &streamSrc{
		r: &splitDeadlineReader{
			chunks: [][]byte{full[:splitAt], full[splitAt:]},
		},
	}
	sbr := bufio.NewReader(src)
	var replayResp response
	err = readFrame(sbr, maxResponseFrame, &replayResp)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("first readFrame = %v; want os.ErrDeadlineExceeded", err)
	}
	var incomplete *frameError
	if !errors.As(err, &incomplete) {
		t.Fatalf("first readFrame did not return *frameError: %T", err)
	}
	if !bytes.Equal(incomplete.consumed, full[:splitAt]) {
		t.Fatalf("consumed = %q; want %q", incomplete.consumed, full[:splitAt])
	}
	sbr = detachBufio(sbr, src)
	kept := make([]byte, len(incomplete.consumed)+len(src.pending))
	copy(kept, incomplete.consumed)
	copy(kept[len(incomplete.consumed):], src.pending)
	src.pending = kept
	if err := readFrame(sbr, maxResponseFrame, &replayResp); err != nil {
		t.Fatalf("replayed readFrame = %v; want nil", err)
	}
	if replayResp.ID != 7 || string(replayResp.Out) != "hello-replay" {
		t.Fatalf("replayed response = %+v; want ID=7 Out=hello-replay", replayResp)
	}
}

func TestWireError_PreservesShutdownWrapperAndPublicSentinels(t *testing.T) {
	shutdownWrappingFFI := fmt.Errorf("%w: %w", gusset.ErrShutdown, &gusset.Error{
		Code: gusset.ErrGeneric.Code,
		Msg:  "cancelled: Explicit",
	})
	t.Run("ErrShutdown wrapping *gusset.Error", func(t *testing.T) {
		got := encodeError(shutdownWrappingFFI).decode()
		if !errors.Is(got, gusset.ErrShutdown) {
			t.Errorf("errors.Is(%q, ErrShutdown) = false; want true", got)
		}
		if !errors.Is(got, gusset.ErrGeneric) {
			t.Errorf("errors.Is(%q, ErrGeneric) = false; want true", got)
		}
	})
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"ErrInputTooLarge", gusset.ErrInputTooLarge, gusset.ErrInputTooLarge},
		{"wrapped ErrInputTooLarge", fmt.Errorf("submit: %w", gusset.ErrInputTooLarge), gusset.ErrInputTooLarge},
		{"ErrBufferBudget", gusset.ErrBufferBudget, gusset.ErrBufferBudget},
		{"ErrTooManyUncollected", gusset.ErrTooManyUncollected, gusset.ErrTooManyUncollected},
		{"ErrUnknownTicket", gusset.ErrUnknownTicket, gusset.ErrUnknownTicket},
		{"ErrTicketBusy", gusset.ErrTicketBusy, gusset.ErrTicketBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := encodeError(tc.err).decode()
			if got.Error() != tc.err.Error() {
				t.Errorf("text %q became %q", tc.err, got)
			}
			if !errors.Is(got, tc.want) {
				t.Errorf("errors.Is(%q, %v) = false; want true", got, tc.want)
			}
		})
	}
}
