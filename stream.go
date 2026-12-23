package gusset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync/atomic"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// streamChunkCap is the per-ticket chunk channel capacity. It exceeds Rust's
// MAX_IN_FLIGHT_CHUNKS (4) so drainPipe can always enqueue a chunk without
// blocking.
const streamChunkCap = 8

type streamChunk struct {
	data      []byte
	takeID    uint64
	inlineLen int
}

type streamState struct {
	ch       chan streamChunk
	done     chan callResult
	doneSent bool
	closed   atomic.Bool
}

func newStreamState() *streamState {
	return &streamState{
		ch:   make(chan streamChunk, streamChunkCap),
		done: make(chan callResult, 1),
	}
}

// Stream is an active streaming call whose Rust engine emits intermediate
// chunks via JobContext::emit_chunk before returning its final completion.
//
// Call Next repeatedly until it returns io.EOF (or a non-EOF error), and always
// call Close when done so any unread chunks and the pool permit are released.
type Stream struct {
	h        *Handle
	state    *handleState
	ctx      context.Context
	ticket   uint64
	st       *streamState
	finished bool
}

// Stream submits a streaming job (with GUSSET_FLAG_STREAMING set) and returns a
// Stream that yields chunks as the Rust worker emits them.
//
// Invariant: callers park on the Go semaphore, never blocking an OS thread, and
// Rust backpressure caps live chunk buffer memory per stream (I4).
func (h *Handle) Stream(ctx context.Context, in []byte) (*Stream, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	st, err := h.state.submitStream(ctx, h, in)
	runtime.KeepAlive(h)
	return st, err
}

func (s *handleState) submitStream(ctx context.Context, h *Handle, raw []byte) (*Stream, error) {
	if s.closed.Load() || s.drainExited.Load() {
		return nil, s.closedErr()
	}
	if s.poisoned.Load() {
		return nil, errHandlePoisoned
	}
	if len(raw) > inlineResultBytes {
		return nil, ErrInputTooLarge
	}

	header, err := callHeaderIDs(ctx, s.callFlags|ffi.FlagStreaming, s.defaultOpcode, s.allowedOpcodes)
	if err != nil {
		return nil, err
	}

	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.drainDone:
		return nil, s.closedErr()
	}

	if err := ctx.Err(); err != nil {
		<-s.sem
		return nil, err
	}
	if s.closed.Load() || s.drainExited.Load() {
		<-s.sem
		return nil, s.closedErr()
	}
	if s.poisoned.Load() {
		<-s.sem
		return nil, errHandlePoisoned
	}

	stampTimeout(ctx, &header)
	if !s.enterCgo() {
		<-s.sem
		return nil, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		<-s.sem
		return nil, errHandlePoisoned
	}
	ticket, err := ffi.Submit(s.ptr, header, raw, 0)
	if err != nil {
		s.cgoMu.RUnlock()
		<-s.sem
		if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return nil, err
	}

	s.mu.Lock()
	s.semTickets[ticket] = struct{}{}
	st := s.streams[ticket]
	if st == nil {
		st = newStreamState()
		s.streams[ticket] = st
	}
	// If the job already completed before we inserted s.streams[ticket],
	// transfer its completion into st.done and release the permit if still held.
	if res, done := s.completed[ticket]; done {
		delete(s.completed, ticket)
		if takeID, ok := s.takeIDs[ticket]; ok {
			delete(s.takeIDs, ticket)
			s.discardTake(takeID)
		}
		if !st.doneSent {
			st.doneSent = true
			st.done <- res
		}
	}
	s.mu.Unlock()
	s.cgoMu.RUnlock()

	return &Stream{
		h:      h,
		state:  s,
		ctx:    ctx,
		ticket: ticket,
		st:     st,
	}, nil
}

// Next returns the next chunk emitted by the Rust engine, or io.EOF once the
// stream finishes cleanly. Any Rust error, panic, or context cancellation is
// returned as a non-EOF error.
func (st *Stream) Next() ([]byte, error) {
	if st == nil || st.state == nil {
		return nil, ErrNilHandle
	}
	if st.finished {
		return nil, io.EOF
	}
	defer runtime.KeepAlive(st.h)

	// Prioritize any already-buffered chunk before checking final completion.
	select {
	case chunk := <-st.st.ch:
		return st.consumeChunk(chunk)
	default:
	}

	select {
	case chunk := <-st.st.ch:
		return st.consumeChunk(chunk)
	case res := <-st.st.done:
		// Drain any chunk that arrived before the final completion.
		select {
		case chunk := <-st.st.ch:
			st.st.done <- res
			return st.consumeChunk(chunk)
		default:
		}
		st.finishLocked(false)
		if res.err != nil {
			return nil, shutdownCause(st.ctx, res.err)
		}
		return nil, io.EOF
	case <-st.ctx.Done():
		st.cancelAndCleanup()
		return nil, st.ctx.Err()
	}
}

// Close cancels the stream if it is still running, frees any unread chunk
// buffers, and releases resources. Calling Close multiple times is safe.
func (st *Stream) Close() error {
	if st == nil || st.state == nil {
		return nil
	}
	defer runtime.KeepAlive(st.h)
	if !st.finished {
		st.cancelAndCleanup()
	}
	return nil
}

func (st *Stream) consumeChunk(chunk streamChunk) ([]byte, error) {
	if chunk.takeID != 0 {
		if !st.state.enterCgo() {
			return nil, ErrClosed
		}
		out := make([]byte, len(chunk.data))
		copy(out, chunk.data)
		st.state.cgoMu.RUnlock()
		// Freeing the stream-chunk buffer also releases Rust's backpressure credit.
		_ = st.state.bufFree(chunk.takeID)
		return out, nil
	}
	// Inline chunk: acknowledge byte length so Rust releases backpressure credit.
	_ = st.state.resume(st.ticket, ffi.ResumeStreamAck, nil, uint64(chunk.inlineLen))
	return chunk.data, nil
}

func (st *Stream) finishLocked(abandon bool) {
	st.finished = true
	st.st.closed.Store(true)
	s := st.state
	s.mu.Lock()
	delete(s.streams, st.ticket)
	if takeID, ok := s.takeIDs[st.ticket]; ok {
		delete(s.takeIDs, st.ticket)
		defer s.discardTake(takeID)
	}
	heldPermit := false
	if abandon {
		// If the final completion already arrived in st.done, return the permit now;
		// otherwise mark abandoned so deliver returns the permit when the worker stops.
		select {
		case <-st.st.done:
			if _, held := s.semTickets[st.ticket]; held {
				delete(s.semTickets, st.ticket)
				heldPermit = true
			}
		default:
			if _, held := s.semTickets[st.ticket]; held {
				s.abandoned[st.ticket] = struct{}{}
			}
		}
	} else {
		if _, held := s.semTickets[st.ticket]; held {
			delete(s.semTickets, st.ticket)
			heldPermit = true
		}
	}
	s.mu.Unlock()
	if heldPermit {
		<-s.sem
	}
	st.drainUnreadChunks()
}

func (st *Stream) cancelAndCleanup() {
	s := st.state
	if s.hostHandler != nil {
		s.cancelHostCall(st.ticket)
	}
	if s.enterCgo() {
		_ = ffi.Cancel(s.ptr, st.ticket)
		s.cgoMu.RUnlock()
	}
	st.finishLocked(true)
}

func (st *Stream) drainUnreadChunks() {
	for {
		select {
		case chunk := <-st.st.ch:
			if chunk.takeID != 0 {
				_ = st.state.bufFree(chunk.takeID)
			} else {
				_ = st.state.resume(st.ticket, ffi.ResumeStreamAck, nil, uint64(chunk.inlineLen))
			}
		default:
			return
		}
	}
}

// deliverChunkFrame routes an intermediate chunk frame from drainPipe without
// ever blocking drainPipe.
func (s *handleState) deliverChunkFrame(frame ringFrame) {
	var chunk streamChunk
	if frame.inline {
		var out []byte
		if len(frame.data) > 0 {
			out = make([]byte, len(frame.data))
			copy(out, frame.data)
		}
		chunk = streamChunk{data: out, inlineLen: len(out)}
	} else {
		if !s.enterCgo() {
			return
		}
		bufID, outBytes, takeErr := ffi.Take(s.ptr, frame.frameKey)
		s.cgoMu.RUnlock()
		if takeErr != nil {
			return
		}
		takeID := bufID &^ ffi.TakeOwnedFlag
		chunk = streamChunk{data: outBytes, takeID: takeID}
	}

	s.mu.Lock()
	if _, gone := s.abandoned[frame.ticket]; gone {
		s.mu.Unlock()
		s.discardChunk(frame.ticket, chunk)
		return
	}
	st := s.streams[frame.ticket]
	if st == nil {
		st = newStreamState()
		s.streams[frame.ticket] = st
	}
	if st.closed.Load() {
		s.mu.Unlock()
		s.discardChunk(frame.ticket, chunk)
		return
	}
	select {
	case st.ch <- chunk:
		s.mu.Unlock()
	default:
		s.mu.Unlock()
		s.discardChunk(frame.ticket, chunk)
	}
}

func (s *handleState) discardChunk(ticket uint64, chunk streamChunk) {
	if chunk.takeID != 0 {
		_ = s.bufFree(chunk.takeID)
	} else {
		_ = s.resume(ticket, ffi.ResumeStreamAck, nil, uint64(chunk.inlineLen))
	}
}

// dispatchHostCallFrame extracts a host-call payload and spawns an independent
// goroutine bounded by hostSem so drainPipe and Handle.sem are never blocked.
func (s *handleState) dispatchHostCallFrame(frame ringFrame) {
	var payload []byte
	if frame.inline {
		if len(frame.data) > 0 {
			payload = make([]byte, len(frame.data))
			copy(payload, frame.data)
		}
	} else {
		if !s.enterCgo() {
			return
		}
		bufID, outBytes, takeErr := ffi.Take(s.ptr, frame.frameKey)
		if takeErr == nil && len(outBytes) > 0 {
			payload = make([]byte, len(outBytes))
			copy(payload, outBytes)
		}
		takeID := bufID &^ ffi.TakeOwnedFlag
		if takeID != 0 {
			_ = ffi.BufFree(s.ptr, takeID)
		}
		s.cgoMu.RUnlock()
		if takeErr != nil {
			_ = s.resume(frame.ticket, ffi.ResumeErr, []byte(takeErr.Error()), 0)
			return
		}
	}

	ticket := frame.ticket
	hostOp := frame.hostOp
	go s.runHostCall(ticket, hostOp, payload)
}

func (s *handleState) runHostCall(ticket uint64, hostOp uint32, payload []byte) {
	select {
	case s.hostSem <- struct{}{}:
	case <-s.closeCtx.Done():
		return
	}
	defer func() { <-s.hostSem }()

	if s.hostHandler == nil {
		_ = s.resume(ticket, ffi.ResumeErr, []byte("no Go host handler registered"), 0)
		return
	}

	ctx, cancel := context.WithCancel(s.closeCtx)
	s.hostMu.Lock()
	s.hostCancels[ticket] = cancel
	s.hostMu.Unlock()
	defer func() {
		s.hostMu.Lock()
		delete(s.hostCancels, ticket)
		s.hostMu.Unlock()
		cancel()
	}()

	var (
		reply []byte
		err   error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("host handler panicked: %v", r)
			}
		}()
		reply, err = s.hostHandler(ctx, hostOp, payload)
	}()

	if err != nil {
		msg := []byte(err.Error())
		if len(msg) > inlineResultBytes {
			msg = msg[:inlineResultBytes]
		}
		_ = s.resume(ticket, ffi.ResumeErr, msg, 0)
		return
	}

	if len(reply) <= inlineResultBytes {
		_ = s.resume(ticket, ffi.ResumeOK, reply, 0)
		return
	}

	// Large reply: allocate a Rust-owned buffer, copy into it, resume, then free.
	if !s.enterCgo() {
		return
	}
	bufID, dst, allocErr := ffi.BufAlloc(s.ptr, len(reply))
	if allocErr != nil {
		s.cgoMu.RUnlock()
		_ = s.resume(ticket, ffi.ResumeErr, []byte(allocErr.Error()), 0)
		return
	}
	copy(dst, reply)
	_ = ffi.Resume(s.ptr, ticket, ffi.ResumeOK, nil, bufID)
	_ = ffi.BufFree(s.ptr, bufID)
	s.cgoMu.RUnlock()
}

func (s *handleState) cancelHostCall(ticket uint64) {
	s.hostMu.Lock()
	cancel := s.hostCancels[ticket]
	s.hostMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *handleState) resume(ticket uint64, code uint32, payload []byte, bufID uint64) error {
	if !s.enterCgo() {
		return ErrClosed
	}
	err := ffi.Resume(s.ptr, ticket, code, payload, bufID)
	s.cgoMu.RUnlock()
	return err
}
