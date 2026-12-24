package gusset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// Stream is a pull-based result stream opened from a [Handle] (I4, R5, R16).
//
// Each call to [Stream.Next] or [Stream.NextBuffer] submits a non-blocking pull
// through the handle's semaphore and collects the chunk from the standard
// completion ring/pipe. No Rust-to-Go callbacks are used.
//
// Always call [Stream.Close] when done (even if Next returned an error or
// io.EOF) to release Rust-side stream state promptly. A runtime.AddCleanup
// backstop closes abandoned streams on GC as a safety net.
type Stream struct {
	state   *handleState
	owner   *Handle
	id      uint64
	closed  atomic.Bool
	eof     atomic.Bool
	mu      sync.Mutex
	cleanup runtime.Cleanup
}

type streamCleanupArg struct {
	state *handleState
	id    uint64
}

func cleanupStream(arg streamCleanupArg) {
	slog.Warn("gusset: stream was garbage collected without explicit Close()")
	if arg.state == nil || arg.id == 0 {
		return
	}
	if !arg.state.enterCgo() {
		return
	}
	_ = ffi.StreamClose(arg.state.ptr, arg.id)
	arg.state.cgoMu.RUnlock()
}

// Stream opens a pull-based stream on the handle, accepting either []byte,
// *Buffer, or nil as the initial request payload (matching [Handle.Submit]).
//
// The returned [*Stream] yields chunks via [Stream.Next] (copying into []byte)
// or [Stream.NextBuffer] (zero-copy [*Buffer] for chunks over 4 KiB). When the
// stream reaches end-of-stream, Next and NextBuffer return io.EOF.
func (h *Handle) Stream(ctx context.Context, in any) (*Stream, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	st, err := h.state.openStream(ctx, h, in)
	runtime.KeepAlive(h)
	runtime.KeepAlive(in)
	return st, err
}

func (s *handleState) openStream(ctx context.Context, owner *Handle, in any) (*Stream, error) {
	var raw []byte
	var buf *Buffer
	switch v := in.(type) {
	case []byte:
		raw = v
	case *Buffer:
		if v == nil {
			return nil, ErrNilBuffer
		}
		buf = v
	case nil:
	default:
		return nil, errors.New("gusset: input must be []byte or *Buffer")
	}

	if s.closed.Load() || s.drainExited.Load() {
		return nil, s.closedErr()
	}
	if s.poisoned.Load() {
		return nil, errHandlePoisoned
	}

	var rawInput []byte
	var bufferID uint64
	if buf == nil {
		if len(raw) > inlineResultBytes {
			return nil, ErrInputTooLarge
		}
		rawInput = raw
	} else {
		if buf.state == nil {
			return nil, errors.New("gusset: buffer is not initialized")
		}
		if buf.freed.Load() || buf.state.closed.Load() {
			if buf.state == s && s.closed.Load() {
				return nil, errBufferClosed
			}
			return nil, errors.New("gusset: buffer is freed or closed")
		}
		if buf.state != s {
			return nil, errors.New("gusset: buffer belongs to a different handle")
		}
		bufferID = buf.id
		if bufferID == 0 {
			data := buf.data
			if len(data) > inlineResultBytes {
				return nil, errBufferInputTooLarge
			}
			rawInput = data
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	header, err := callHeaderIDs(ctx, s.callFlags, s.defaultOpcode, s.allowedOpcodes)
	if err != nil {
		return nil, err
	}
	stampTimeout(ctx, &header)

	if !s.enterCgo() {
		return nil, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		return nil, errHandlePoisoned
	}
	streamID, err := ffi.StreamOpen(s.ptr, header, rawInput, bufferID)
	s.cgoMu.RUnlock()
	if err != nil {
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return nil, err
	}

	st := &Stream{
		state: s,
		owner: owner,
		id:    streamID,
	}
	st.cleanup = runtime.AddCleanup(st, cleanupStream, streamCleanupArg{state: s, id: streamID})
	return st, nil
}

// Next pulls the next chunk from the stream as a Go []byte slice.
//
// Returns io.EOF when the stream finishes cleanly. A zero-length non-EOF chunk
// returns (nil, nil). Cancelling ctx cancels the active pull cooperatively (I3).
func (st *Stream) Next(ctx context.Context) ([]byte, error) {
	if st == nil || st.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	if st.eof.Load() {
		return nil, io.EOF
	}
	if st.closed.Load() {
		return nil, ErrClosed
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	if st.eof.Load() {
		return nil, io.EOF
	}
	if st.closed.Load() {
		return nil, ErrClosed
	}

	ticket, err := st.state.submitStreamNext(ctx, st.id)
	if err != nil {
		if st.eof.Load() {
			return nil, io.EOF
		}
		if st.closed.Load() {
			return nil, ErrClosed
		}
		runtime.KeepAlive(st)
		return nil, err
	}

	data, err := st.state.wait(ctx, ticket)
	runtime.KeepAlive(st)
	if err != nil {
		if errors.Is(err, ffi.ErrStreamEOF) {
			st.markEOF()
			return nil, io.EOF
		}
		return nil, err
	}
	return data, nil
}

// NextBuffer pulls the next chunk from the stream as a [*Buffer], avoiding a
// Go-heap copy for chunks over 4 KiB (R16).
//
// The caller owns the returned Buffer and should call Free when finished.
// Returns (nil, io.EOF) when the stream finishes cleanly.
func (st *Stream) NextBuffer(ctx context.Context) (*Buffer, error) {
	if st == nil || st.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	if st.eof.Load() {
		return nil, io.EOF
	}
	if st.closed.Load() {
		return nil, ErrClosed
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	if st.eof.Load() {
		return nil, io.EOF
	}
	if st.closed.Load() {
		return nil, ErrClosed
	}

	ticket, err := st.state.submitStreamNext(ctx, st.id)
	if err != nil {
		if st.eof.Load() {
			return nil, io.EOF
		}
		if st.closed.Load() {
			return nil, ErrClosed
		}
		runtime.KeepAlive(st)
		return nil, err
	}

	buf, err := st.state.waitBuffer(ctx, ticket)
	if buf != nil {
		buf.owner = st.owner
	}
	runtime.KeepAlive(st)
	if err != nil {
		if errors.Is(err, ffi.ErrStreamEOF) {
			st.markEOF()
			return nil, io.EOF
		}
		return nil, err
	}
	return buf, nil
}

func (st *Stream) markEOF() {
	st.eof.Store(true)
	st.closed.Store(true)
	st.cleanup.Stop()
}

// Close closes the stream, cancelling any in-flight pull and releasing its
// Rust-side resources. Safe to call concurrently with Next/NextBuffer and safe
// to call multiple times (idempotent).
func (st *Stream) Close() error {
	if st == nil || st.state == nil {
		return nil
	}
	if st.closed.Swap(true) {
		return nil
	}
	st.cleanup.Stop()

	if !st.state.enterCgo() {
		// Handle is already closing or closed; Handle::close drops all streams.
		runtime.KeepAlive(st)
		return nil
	}
	err := ffi.StreamClose(st.state.ptr, st.id)
	st.state.cgoMu.RUnlock()
	if err != nil && (errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned)) {
		st.state.poisoned.Store(true)
	}
	runtime.KeepAlive(st)
	return err
}

func (s *handleState) submitStreamNext(ctx context.Context, streamID uint64) (uint64, error) {
	if s.closed.Load() || s.drainExited.Load() {
		return 0, s.closedErr()
	}
	if s.poisoned.Load() {
		return 0, errHandlePoisoned
	}

	header, err := callHeaderIDs(ctx, s.callFlags, s.defaultOpcode, s.allowedOpcodes)
	if err != nil {
		return 0, err
	}

	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-s.drainDone:
		return 0, s.closedErr()
	}

	if err := ctx.Err(); err != nil {
		<-s.sem
		return 0, err
	}
	if s.closed.Load() || s.drainExited.Load() {
		<-s.sem
		return 0, s.closedErr()
	}
	if s.poisoned.Load() {
		<-s.sem
		return 0, errHandlePoisoned
	}

	if s.maxUncollected > 0 {
		s.mu.Lock()
		for len(s.completed) >= s.maxUncollected && !s.closed.Load() && !s.drainExited.Load() {
			s.mu.Unlock()
			select {
			case <-s.uncollectedCh:
				s.mu.Lock()
			case <-ctx.Done():
				<-s.sem
				return 0, fmt.Errorf("%w: %w", ErrTooManyUncollected, ctx.Err())
			case <-s.drainDone:
				<-s.sem
				return 0, s.closedErr()
			}
		}
		if s.closed.Load() || s.drainExited.Load() {
			s.mu.Unlock()
			<-s.sem
			return 0, s.closedErr()
		}
		if len(s.completed)+1 < s.maxUncollected {
			s.notifyUncollectedLocked()
		}
		s.mu.Unlock()
	}

	stampTimeout(ctx, &header)
	if !s.enterCgo() {
		<-s.sem
		return 0, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		<-s.sem
		return 0, errHandlePoisoned
	}
	ticket, err := ffi.StreamNext(s.ptr, streamID, header)
	if err != nil {
		s.cgoMu.RUnlock()
		<-s.sem
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return 0, err
	}

	s.mu.Lock()
	s.semTickets[ticket] = struct{}{}
	releaseNow := false
	if _, done := s.completed[ticket]; done {
		delete(s.semTickets, ticket)
		releaseNow = true
	}
	s.mu.Unlock()
	s.cgoMu.RUnlock()
	if releaseNow {
		<-s.sem
	}

	return ticket, nil
}
