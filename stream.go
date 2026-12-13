package gusset

import (
	"context"
	"errors"
	"runtime"
	"sync"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// streamBufferCap bounds how many streaming chunks may sit buffered in Go for
// a single in-flight streaming call before backpressure pauses drainPipe and
// the Rust worker's JobContext::emit.
const streamBufferCap = 32

type streamState struct {
	ch        chan []byte
	done      chan struct{}
	closeOnce sync.Once
}

func newStreamState() *streamState {
	return &streamState{
		ch:   make(chan []byte, streamBufferCap),
		done: make(chan struct{}),
	}
}

func (st *streamState) stop() {
	st.closeOnce.Do(func() {
		close(st.done)
	})
}

// deliverStream delivers one streaming chunk from drainPipe to the ticket's
// bounded channel. If the consumer is slow and the channel is full, drainPipe
// blocks until the consumer drains a chunk, stops/cancels the stream, or the
// handle begins closing — applying bounded backpressure back to Rust's
// completion ring/pipe.
func (s *handleState) deliverStream(ticket uint64, chunk []byte) bool {
	s.mu.Lock()
	if _, gone := s.abandoned[ticket]; gone {
		s.mu.Unlock()
		return false
	}
	st := s.streams[ticket]
	if st == nil {
		// Chunk arrived in the brief window between gusset_submit returning
		// and submitInputFlags inserting s.streams[ticket] under s.mu.
		if len(s.earlyChunks[ticket]) < streamBufferCap {
			s.earlyChunks[ticket] = append(s.earlyChunks[ticket], chunk)
		}
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()

	select {
	case <-st.done:
		return false
	case <-s.closeNotify:
		return false
	default:
	}

	select {
	case st.ch <- chunk:
		return true
	case <-st.done:
		return false
	case <-s.closeNotify:
		return false
	}
}

// CallStream executes a streaming unit of work synchronously within the
// caller's context deadline, invoking onChunk on the caller's goroutine for
// each incremental chunk emitted by Rust's JobContext::emit before the final
// result is returned.
//
// If onChunk returns a non-nil error, CallStream signals cancellation to Rust,
// waits (bounded by ctx) for the worker to stop, and returns onChunk's error
// (or ctx.Err() if ctx ends first). If ctx ends while streaming, CallStream
// signals cancellation, detaches the ticket, and returns ctx.Err().
func (h *Handle) CallStream(ctx context.Context, in []byte, onChunk func([]byte) error) ([]byte, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	if onChunk == nil {
		return nil, &Error{Code: ErrBadArg.Code, Msg: "nil stream callback"}
	}
	res, err := h.state.callStream(ctx, in, nil, onChunk)
	runtime.KeepAlive(h)
	return res, err
}

// CallStreamBuffer is CallStream for a Rust-owned input *Buffer (for inputs
// over 4 KiB). The caller still owns in and must Free it after CallStreamBuffer
// returns.
func (h *Handle) CallStreamBuffer(ctx context.Context, in *Buffer, onChunk func([]byte) error) ([]byte, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	if in == nil {
		return nil, ErrNilBuffer
	}
	if in.state == nil {
		return nil, errors.New("gusset: buffer is not initialized")
	}
	if onChunk == nil {
		return nil, &Error{Code: ErrBadArg.Code, Msg: "nil stream callback"}
	}
	defer runtime.KeepAlive(in)
	res, err := h.state.callStream(ctx, nil, in, onChunk)
	runtime.KeepAlive(h)
	return res, err
}

func (s *handleState) callStream(ctx context.Context, raw []byte, buf *Buffer, onChunk func([]byte) error) ([]byte, error) {
	st := newStreamState()
	ticket, err := s.submitInputFlags(ctx, raw, buf, ffi.FlagStream, st)
	if err != nil {
		st.stop()
		return nil, err
	}

	// Ensure stream state is always stopped and cleaned up even if onChunk panics.
	finished := false
	defer func() {
		st.stop()
		if !finished {
			if s.enterCgo() {
				_ = ffi.Cancel(s.ptr, ticket)
				s.cgoMu.RUnlock()
			}
		}
		s.mu.Lock()
		delete(s.streams, ticket)
		delete(s.earlyChunks, ticket)
		s.mu.Unlock()
	}()

	// Claim any early chunks and either the already-completed result or a waiter channel.
	s.mu.Lock()
	early := s.earlyChunks[ticket]
	delete(s.earlyChunks, ticket)

	if res, takeID, done, claimErr := s.claimLocked(ticket); done || claimErr != nil {
		delete(s.streams, ticket)
		s.mu.Unlock()
		finished = true
		if claimErr != nil {
			return nil, claimErr
		}
		for _, c := range early {
			if cbErr := onChunk(c); cbErr != nil {
				s.discardTake(takeID)
				return nil, cbErr
			}
		}
		return s.finishStreamResult(ctx, res, takeID)
	}

	ticketCh := s.waitChanLocked()
	s.pending[ticket] = ticketCh
	s.mu.Unlock()

	// Helper to stop the stream and cancel/wait (bounded by ctx) when onChunk
	// returns an error, so the worker finishes before CallStream returns.
	stopAndDrain := func(cbErr error) ([]byte, error) {
		st.stop()
		if s.enterCgo() {
			_ = ffi.Cancel(s.ptr, ticket)
			s.cgoMu.RUnlock()
		}
		select {
		case res := <-ticketCh:
			s.mu.Lock()
			s.recycleWaitChanLocked(ticketCh)
			takeID := s.collectLocked(ticket)
			delete(s.streams, ticket)
			s.mu.Unlock()
			s.discardTake(takeID)
			finished = true
			if res.err != nil && errors.Is(res.err, ErrPanic) {
				return nil, res.err
			}
			return nil, cbErr
		case <-ctx.Done():
			return nil, s.abandonStream(ctx, ticket, ticketCh, &finished)
		}
	}

	// Deliver any chunks that arrived before s.streams[ticket] was installed.
	for _, c := range early {
		if cbErr := onChunk(c); cbErr != nil {
			return stopAndDrain(cbErr)
		}
	}

	// Main streaming loop: drain chunks as they arrive until final completion or cancellation.
	for {
		select {
		case chunk := <-st.ch:
			if cbErr := onChunk(chunk); cbErr != nil {
				return stopAndDrain(cbErr)
			}
		case res := <-ticketCh:
			s.mu.Lock()
			s.recycleWaitChanLocked(ticketCh)
			takeID := s.collectLocked(ticket)
			delete(s.streams, ticket)
			s.mu.Unlock()
			finished = true

			// All chunks emitted before the worker returned were already sent
			// into st.ch by drainPipe before it sent res into ticketCh.
			for {
				select {
				case chunk := <-st.ch:
					if cbErr := onChunk(chunk); cbErr != nil {
						s.discardTake(takeID)
						if res.err != nil && errors.Is(res.err, ErrPanic) {
							return nil, res.err
						}
						return nil, cbErr
					}
				default:
					return s.finishStreamResult(ctx, res, takeID)
				}
			}
		case <-ctx.Done():
			st.stop()
			if s.enterCgo() {
				_ = ffi.Cancel(s.ptr, ticket)
				s.cgoMu.RUnlock()
			}
			return nil, s.abandonStream(ctx, ticket, ticketCh, &finished)
		}
	}
}

func (s *handleState) abandonStream(ctx context.Context, ticket uint64, ticketCh chan callResult, finished *bool) error {
	s.mu.Lock()
	delete(s.streams, ticket)
	select {
	case res := <-ticketCh:
		s.recycleWaitChanLocked(ticketCh)
		takeID := s.collectLocked(ticket)
		s.mu.Unlock()
		s.discardTake(takeID)
		*finished = true
		if res.err != nil && errors.Is(res.err, ErrPanic) {
			return res.err
		}
		return ctx.Err()
	default:
		delete(s.pending, ticket)
		s.recycleWaitChanLocked(ticketCh)
	}
	s.abandoned[ticket] = struct{}{}
	s.mu.Unlock()
	*finished = true
	return ctx.Err()
}

func (s *handleState) finishStreamResult(ctx context.Context, res callResult, takeID uint64) ([]byte, error) {
	if res.err != nil {
		s.discardTake(takeID)
		return nil, shutdownCause(ctx, res.err)
	}
	if takeID != 0 {
		if !s.enterCgo() {
			return nil, ErrClosed
		}
		out := make([]byte, len(res.data))
		copy(out, res.data)
		s.cgoMu.RUnlock()
		_ = s.bufFree(takeID)
		return out, nil
	}
	return res.data, nil
}
