package gusset

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	sessionHeaderLen = 16

	turnOpen     uint32 = 1
	turnNext     uint32 = 2
	turnHostResp uint32 = 3
	turnClose    uint32 = 4

	turnOpenAck  uint32 = 9
	turnChunk    uint32 = 10
	turnHostCall uint32 = 11
	turnDone     uint32 = 12

	sessionCloseTimeout = 5 * time.Second
)

// HostHandler handles host-callback requests emitted by a Rust StreamEngine
// during a pull-based [Session]. Returning a non-nil error aborts the session
// and releases its Rust state.
type HostHandler func(ctx context.Context, req []byte) ([]byte, error)

type sessionConfig struct {
	hostHandler HostHandler
}

// SessionOption configures a pull-based streaming [Session] opened via [Handle.OpenSession].
type SessionOption func(*sessionConfig)

// WithHostHandler registers the callback invoked whenever a Rust StreamEngine
// yields a host-callback turn during [Session.Next].
func WithHostHandler(fn HostHandler) SessionOption {
	return func(c *sessionConfig) {
		c.hostHandler = fn
	}
}

// Session represents an open pull-based cursor streaming session over a [Handle] (R5).
//
// Each [Session.Next] call executes one or more short [Handle.CallBuffer] turns
// carrying a 16-byte little-endian header (session_id, turn_kind, seq), freeing
// every Rust [Buffer] before returning so streaming memory stays bounded to a
// single page. Host callbacks execute on the calling goroutine between turns,
// never from a Rust worker thread.
//
// Call [Session.Close] when finished (even after [io.EOF] or an error) to
// guarantee immediate release of Rust session state.
type Session struct {
	mu          sync.Mutex
	handle      *Handle
	opcode      uint32
	hasOpcode   bool
	id          uint64
	seq         uint32
	hostHandler HostHandler
	done        bool
}

// OpenSession opens a pull-based streaming [Session] on h against the Rust
// StreamEngine selected by h's default opcode (or ctx's opcode via
// [ContextWithOpcode] / [ContextWithEngineName]).
func (h *Handle) OpenSession(ctx context.Context, req []byte, opts ...SessionOption) (*Session, error) {
	if h == nil || h.state == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	var cfg sessionConfig
	for _, opt := range opts {
		if opt == nil {
			return nil, &Error{Code: ErrBadArg.Code, Msg: "nil SessionOption passed to OpenSession"}
		}
		opt(&cfg)
	}

	var op uint32
	var hasOp bool
	if opVal := ctx.Value(OpcodeContextKey); opVal != nil {
		parsed, err := opcodeFromContext(opVal)
		if err != nil {
			return nil, err
		}
		op = parsed
		hasOp = true
	}

	s := &Session{
		handle:      h,
		opcode:      op,
		hasOpcode:   hasOp,
		hostHandler: cfg.hostHandler,
	}

	sid, kind, seq, _, err := s.roundTrip(ctx, 0, turnOpen, 0, req)
	if err != nil {
		return nil, err
	}
	if kind != turnOpenAck || sid == 0 || seq != 0 {
		return nil, fmt.Errorf("gusset: unexpected stream open reply (session_id=%d, kind=%d, seq=%d)", sid, kind, seq)
	}
	s.id = sid
	s.seq = 1
	return s, nil
}

// ID returns the Rust-assigned session identifier.
func (s *Session) ID() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// Next pulls the next chunk from the Rust StreamEngine.
//
// Any host-callback turns emitted by Rust are serviced automatically by the
// [HostHandler] configured via [WithHostHandler] before Next returns the next
// data chunk or [io.EOF] on clean completion. If the engine emits a final
// payload with completion, Next returns that payload with [io.EOF].
//
// If ctx is cancelled or expires, Next releases the remote Rust session state
// immediately before returning ctx.Err().
func (s *Session) Next(ctx context.Context) ([]byte, error) {
	if s == nil || s.handle == nil {
		return nil, ErrNilHandle
	}
	if ctx == nil {
		return nil, ErrNilContext
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.done {
		return nil, io.EOF
	}

	turnKind := turnNext
	var payload []byte

	for {
		callCtx := s.withPinnedOpcode(ctx)
		seq := s.seq
		sid, kind, rseq, body, err := s.roundTrip(callCtx, s.id, turnKind, seq, payload)
		if err != nil {
			if errors.Is(err, ErrPanic) || errors.Is(err, ErrPoisoned) || errors.Is(err, ErrClosed) {
				// Rust already dropped all sessions on poison/close.
				s.done = true
				return nil, err
			}
			// Context cancelled, timed out, or engine error: ensure remote session is dropped.
			s.closeRemoteLocked()
			return nil, err
		}
		if sid != s.id || rseq != seq {
			s.closeRemoteLocked()
			return nil, fmt.Errorf("gusset: stream protocol mismatch (got sid=%d seq=%d, want sid=%d seq=%d)", sid, rseq, s.id, seq)
		}
		s.seq++

		switch kind {
		case turnChunk:
			return body, nil
		case turnDone:
			s.done = true
			return body, io.EOF
		case turnHostCall:
			if s.hostHandler == nil {
				s.closeRemoteLocked()
				return nil, &Error{Code: ErrGeneric.Code, Msg: "stream engine requested host callback but no WithHostHandler was configured"}
			}
			hostResp, hostErr := s.hostHandler(ctx, body)
			if hostErr != nil {
				s.closeRemoteLocked()
				return nil, hostErr
			}
			turnKind = turnHostResp
			payload = hostResp
		default:
			s.closeRemoteLocked()
			return nil, fmt.Errorf("gusset: unexpected stream response turn kind %d", kind)
		}
	}
}

// Close releases the session's Rust state if it has not already completed.
// Calling Close multiple times is safe and idempotent.
func (s *Session) Close() error {
	if s == nil || s.handle == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeRemoteLocked()
	return nil
}

func (s *Session) withPinnedOpcode(ctx context.Context) context.Context {
	if s.hasOpcode {
		return ContextWithOpcode(ctx, s.opcode)
	}
	return ctx
}

func (s *Session) closeRemoteLocked() {
	if s.done {
		return
	}
	s.done = true
	if s.id == 0 || s.handle == nil || s.handle.state == nil {
		return
	}
	if s.handle.state.closed.Load() || s.handle.state.poisoned.Load() {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), sessionCloseTimeout)
	defer cancel()
	closeCtx = s.withPinnedOpcode(closeCtx)
	_, _, _, _, _ = s.roundTrip(closeCtx, s.id, turnClose, s.seq, nil)
}

func (s *Session) roundTrip(
	ctx context.Context,
	sessionID uint64,
	turnKind uint32,
	seq uint32,
	payload []byte,
) (uint64, uint32, uint32, []byte, error) {
	total := sessionHeaderLen + len(payload)
	inBuf, err := s.handle.NewBuffer(total)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	defer func() { _ = inBuf.Free() }()

	dst := inBuf.Bytes()
	if len(dst) != total {
		return 0, 0, 0, nil, ErrClosed
	}
	binary.LittleEndian.PutUint64(dst[0:8], sessionID)
	binary.LittleEndian.PutUint32(dst[8:12], turnKind)
	binary.LittleEndian.PutUint32(dst[12:16], seq)
	copy(dst[sessionHeaderLen:], payload)

	outBuf, err := s.handle.CallBuffer(ctx, inBuf)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	defer func() { _ = outBuf.Free() }()

	src := outBuf.Bytes()
	if src == nil {
		return 0, 0, 0, nil, ErrClosed
	}
	if len(src) < sessionHeaderLen {
		return 0, 0, 0, nil, fmt.Errorf("gusset: stream response too short (%d bytes)", len(src))
	}
	outSID := binary.LittleEndian.Uint64(src[0:8])
	outKind := binary.LittleEndian.Uint32(src[8:12])
	outSeq := binary.LittleEndian.Uint32(src[12:16])

	var body []byte
	if len(src) > sessionHeaderLen {
		body = make([]byte, len(src)-sessionHeaderLen)
		copy(body, src[sessionHeaderLen:])
	}
	return outSID, outKind, outSeq, body, nil
}
