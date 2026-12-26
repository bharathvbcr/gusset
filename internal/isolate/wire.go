// Package isolate is the Phase 4 spike (docs/ipc.md): the same Handle
// contract served from a worker process, so a fault the in-process firewall
// cannot catch — SIGKILL from the OOM killer, SIGABRT, a segfault in unsafe
// engine code, a GPU driver reset — ends the worker and not the Go service.
//
// It is internal on purpose. The default transport is length-prefixed binary
// frames over POSIX pipes: requests on the worker's stdin, responses on a
// protocol pipe Start appends to cmd.ExtraFiles and names in EnvProtocolFD,
// and heartbeats plus AllocStats on a dedicated control pipe pair named in
// EnvControlInFD and EnvControlOutFD, so the worker's stdout stays its own and
// large data writes never starve liveness checks. Frame I/O sits behind the
// internal Transport interface so iceoryx2-go shared memory can drop in as a
// second transport without rewriting Proc or Supervisor. No public entry point
// is added; DECISIONS.md 2026-10-08 records what the spike found and what a
// public one would still need.
package isolate

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
)

// protocolVersion is checked in the worker's hello frame. A host and worker
// built from different revisions refuse each other instead of misreading a
// frame (the I6 rule, applied to the process contract).
// Version 2 replaced length-prefixed JSON/base64 frames with raw binary frames.
const protocolVersion = 2

const (
	opHello  = "hello"
	opSubmit = "submit"
	opCancel = "cancel"
)

// Binary wire opcodes.
const (
	wireReqSubmit  uint8 = 1
	wireReqCancel  uint8 = 2
	wireReqUnknown uint8 = 0xFF

	wireRespHello   uint8 = 1
	wireRespResult  uint8 = 2
	wireRespUnknown uint8 = 0xFF

	wireCtrlPing uint8 = 1
	wireCtrlPong uint8 = 2
)

// Binary wire flag bits.
const (
	reqFlagOpcode uint8 = 1 << 0
	reqFlagTrace  uint8 = 1 << 1
	reqFlagHasIn  uint8 = 1 << 2

	respFlagHasErr uint8 = 1 << 0
	respFlagHasOut uint8 = 1 << 1
)

// inProcInlineLimit is the in-process copy limit (R16) enforced by
// *gusset.Handle. Serve promotes larger []byte inputs into a *gusset.Buffer on
// the worker side before submitting them to the handle.
const inProcInlineLimit = gusset.MaxInlineBytes

// defaultMaxInlineInput is the default maximum []byte request payload accepted
// over pipes. Callers can configure a different ceiling up to
// gusset.MaxBufferBytes via WithMaxInputBytes or Policy.MaxInputBytes.
const defaultMaxInlineInput = 4 << 20

// maxInlineInput is kept as an alias for defaultMaxInlineInput for internal
// callers and tests.
const maxInlineInput = defaultMaxInlineInput

// Frame bounds. Binary frames carry raw []byte payloads with no base64
// inflation, bounded by gusset.MaxBufferBytes plus fixed header/error overhead.
const (
	maxFrameOverhead = 64 << 10
	maxRequestFrame  = gusset.MaxBufferBytes + maxFrameOverhead
	maxResponseFrame = gusset.MaxBufferBytes + maxFrameOverhead
	maxControlFrame  = 4 << 10

	// directAllocLimit is the largest payload readFrame allocates upfront in a
	// single make([]byte, n) + io.ReadFull. Payloads up to this size (covering
	// all normal RPCs including 1 MiB) perform a single exact-size allocation.
	// Larger declared lengths read in growing chunks starting at 64 KiB so a
	// truncated frame claiming hundreds of MiB cannot trigger a giant upfront
	// allocation before hitting EOF.
	directAllocLimit = 4 << 20
	smallWriteBuf    = 4096
)

type request struct {
	Op string
	ID uint64
	In []byte
	// TimeoutNS is relative to the moment the host stamped it, as in the
	// in-process CallHeader (R9): 0 means no deadline, 1 already expired.
	// Absolute monotonic readings never cross a process boundary either.
	TimeoutNS uint64
	Opcode    *uint32
	// Trace is the context's TraceCarrier, trace id then span id, so R9
	// correlation survives the hop.
	Trace *[24]byte
	// TraceFlags is the W3C trace-flags byte from TraceFlagsCarrier (or the
	// IsSampled() fallback), carried alongside Trace.
	TraceFlags uint8
}

type response struct {
	Op       string
	ID       uint64
	Out      []byte
	Err      *wireError
	Version  int
	PoolSize int
}

type ctrlPing struct {
	Seq uint64
}

type ctrlPong struct {
	Seq                uint64
	LiveBytes          uint64
	PeakBytes          uint64
	AllocCount         uint64
	DeviceLiveBytes    uint64
	UnifiedDeviceBytes uint64
	OldestCancelledNS  uint64
}

// wireError carries a worker-side error. A *gusset.Error crosses as its
// fields plus the runtime kind Rust stamped on it (FFIKind), so errors.Is by
// code and by runtime sentinel work on the host without reading Msg.
// Sentinels carries stable tags for every exported gusset and context sentinel
// matched on the worker, so outer wrappers (such as ErrShutdown on a
// *gusset.Error) and non-FFI sentinels survive the binary v2 hop losslessly.
type wireError struct {
	Code       int
	FFIKind    uint32
	DomainCode uint32
	Msg        string
	File       string
	Line       int
	Kind       string
	Sentinels  []string
}

const (
	kindFFI                = ""
	kindClosed             = "closed"
	kindShutdown           = "shutdown"
	kindShutdownIncomplete = "shutdown_incomplete"
	kindDeadline           = "deadline"
	kindCanceled           = "canceled"
	kindOther              = "other"
)

const (
	wireKindFFI                uint8 = 0
	wireKindClosed             uint8 = 1
	wireKindShutdown           uint8 = 2
	wireKindDeadline           uint8 = 3
	wireKindCanceled           uint8 = 4
	wireKindOther              uint8 = 5
	wireKindShutdownIncomplete uint8 = 6
)

func kindToWire(kind string) uint8 {
	switch kind {
	case kindFFI:
		return wireKindFFI
	case kindClosed:
		return wireKindClosed
	case kindShutdown:
		return wireKindShutdown
	case kindShutdownIncomplete:
		return wireKindShutdownIncomplete
	case kindDeadline:
		return wireKindDeadline
	case kindCanceled:
		return wireKindCanceled
	default:
		return wireKindOther
	}
}

func wireToKind(b uint8) string {
	switch b {
	case wireKindFFI:
		return kindFFI
	case wireKindClosed:
		return kindClosed
	case wireKindShutdown:
		return kindShutdown
	case wireKindShutdownIncomplete:
		return kindShutdownIncomplete
	case wireKindDeadline:
		return kindDeadline
	case wireKindCanceled:
		return kindCanceled
	default:
		return kindOther
	}
}

type sentinelEntry struct {
	tag string
	err error
}

// wireSentinels lists every sentinel preserved across the wire in a fixed
// order so encoded frames are deterministic.
var wireSentinels = []sentinelEntry{
	{tag: kindClosed, err: gusset.ErrClosed},
	{tag: kindShutdown, err: gusset.ErrShutdown},
	{tag: "shutdown_incomplete", err: gusset.ErrShutdownIncomplete},
	{tag: "nil_handle", err: gusset.ErrNilHandle},
	{tag: "nil_context", err: gusset.ErrNilContext},
	{tag: "nil_buffer", err: gusset.ErrNilBuffer},
	{tag: "input_too_large", err: gusset.ErrInputTooLarge},
	{tag: "unknown_ticket", err: gusset.ErrUnknownTicket},
	{tag: "ticket_busy", err: gusset.ErrTicketBusy},
	{tag: "too_many_uncollected", err: gusset.ErrTooManyUncollected},
	{tag: kindDeadline, err: contextDeadlineExceeded},
	{tag: kindCanceled, err: contextCanceled},
}

var sentinelByTag = map[string]error{
	kindClosed:             gusset.ErrClosed,
	kindShutdown:           gusset.ErrShutdown,
	"shutdown_incomplete":  gusset.ErrShutdownIncomplete,
	"nil_handle":           gusset.ErrNilHandle,
	"nil_context":          gusset.ErrNilContext,
	"nil_buffer":           gusset.ErrNilBuffer,
	"input_too_large":      gusset.ErrInputTooLarge,
	"unknown_ticket":       gusset.ErrUnknownTicket,
	"ticket_busy":          gusset.ErrTicketBusy,
	"too_many_uncollected": gusset.ErrTooManyUncollected,
	kindDeadline:           contextDeadlineExceeded,
	kindCanceled:           contextCanceled,
}

func encodeError(err error) *wireError {
	if err == nil {
		return nil
	}
	var sentinels []string
	for _, s := range wireSentinels {
		if errors.Is(err, s.err) {
			sentinels = append(sentinels, s.tag)
		}
	}
	if fe, ok := errors.AsType[*gusset.Error](err); ok {
		return &wireError{
			Code:       fe.Code,
			FFIKind:    ffi.ErrorKind(fe),
			DomainCode: fe.DomainCode,
			Msg:        fe.Msg,
			File:       fe.File,
			Line:       fe.Line,
			Kind:       kindFFI,
			Sentinels:  sentinels,
		}
	}
	kind := kindOther
	switch {
	case errors.Is(err, gusset.ErrClosed):
		kind = kindClosed
	case errors.Is(err, gusset.ErrShutdownIncomplete):
		kind = kindShutdownIncomplete
	case errors.Is(err, gusset.ErrShutdown):
		kind = kindShutdown
	case errors.Is(err, contextDeadlineExceeded):
		kind = kindDeadline
	case errors.Is(err, contextCanceled):
		kind = kindCanceled
	}
	return &wireError{Msg: err.Error(), Kind: kind, Sentinels: sentinels}
}

func (w *wireError) decode() error {
	if w == nil {
		return nil
	}
	var matched []error
	appendUnique := func(target error) {
		if target == nil {
			return
		}
		if slices.Contains(matched, target) {
			return
		}
		matched = append(matched, target)
	}
	for _, tag := range w.Sentinels {
		appendUnique(sentinelByTag[tag])
	}

	if w.Kind == kindFFI {
		fe := ffi.NewError(w.Code, w.FFIKind, w.Msg, w.File, w.Line)
		fe.DomainCode = w.DomainCode
		if len(matched) == 0 {
			return fe
		}
		errs := make([]error, 0, 1+len(matched))
		errs = append(errs, fe)
		errs = append(errs, matched...)
		return &remoteMultiError{msg: fe.Error(), errs: errs}
	}

	var kindBase error
	switch w.Kind {
	case kindClosed:
		kindBase = gusset.ErrClosed
	case kindShutdown:
		kindBase = gusset.ErrShutdown
	case kindShutdownIncomplete:
		kindBase = gusset.ErrShutdownIncomplete
	case kindDeadline:
		kindBase = contextDeadlineExceeded
	case kindCanceled:
		kindBase = contextCanceled
	}
	if len(matched) == 0 {
		if kindBase != nil {
			return &remoteError{msg: w.Msg, base: kindBase}
		}
		return &remoteError{msg: w.Msg}
	}
	appendUnique(kindBase)
	return &remoteMultiError{msg: w.Msg, errs: matched}
}

// remoteError keeps the worker's text and the sentinel it matched there.
type remoteError struct {
	msg  string
	base error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.base }

// remoteMultiError keeps the error text and every sentinel or FFI error
// reconstructed from wireError.Sentinels.
type remoteMultiError struct {
	msg  string
	errs []error
}

func (e *remoteMultiError) Error() string   { return e.msg }
func (e *remoteMultiError) Unwrap() []error { return e.errs }

// frameError is an incomplete frame. consumed is every byte already copied
// out of the reader, in order. Unwrap is the read error.
type frameError struct {
	err      error
	consumed []byte
}

func (e *frameError) Error() string { return e.err.Error() }
func (e *frameError) Unwrap() error { return e.err }

// writeFrame writes a binary request or response frame prefixed by its 4-byte
// big-endian body length.
func writeFrame(w io.Writer, v any, limit int) error {
	switch m := v.(type) {
	case *request:
		return writeRequest(w, m, limit)
	case *response:
		return writeResponse(w, m, limit)
	default:
		return fmt.Errorf("isolate: unsupported frame type %T", v)
	}
}

// readFrame reads one binary request or response frame into v, refusing a
// declared length over limit before allocating it. A clean EOF between frames
// is io.EOF; EOF inside one is io.ErrUnexpectedEOF.
func readFrame(r *bufio.Reader, limit int, v any) error {
	switch m := v.(type) {
	case *request:
		return readRequest(r, limit, m)
	case *response:
		return readResponse(r, limit, m)
	default:
		return fmt.Errorf("isolate: unsupported frame type %T", v)
	}
}

func writeRequest(w io.Writer, req *request, limit int) error {
	return writeRequestBuf(w, req, limit, nil)
}

func writeRequestBuf(w io.Writer, req *request, limit int, scratch []byte) error {
	switch req.Op {
	case opCancel:
		const bodyLen = 1 + 8
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}
		var buf []byte
		if len(scratch) >= 4+bodyLen {
			buf = scratch[:4+bodyLen]
		} else {
			var tmp [4 + bodyLen]byte
			buf = tmp[:]
		}
		binary.BigEndian.PutUint32(buf[0:4], bodyLen)
		buf[4] = wireReqCancel
		binary.BigEndian.PutUint64(buf[5:13], req.ID)
		_, err := w.Write(buf)
		return err

	case opSubmit:
		hdrLen := 1 + 1 + 8 + 8 // op, flags, id, timeoutNS
		var flags uint8
		if req.Opcode != nil {
			flags |= reqFlagOpcode
			hdrLen += 4
		}
		if req.Trace != nil {
			flags |= reqFlagTrace
			hdrLen += 25
		}
		if req.In != nil {
			flags |= reqFlagHasIn
		}
		bodyLen := hdrLen + len(req.In)
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}

		// Coalesce small requests into scratch (or stack buffer) for a single
		// Write syscall with zero heap allocations. Large requests write header
		// then payload directly without copying the payload.
		if len(req.In) <= smallWriteBuf {
			var buf []byte
			if len(scratch) >= 4+47+smallWriteBuf {
				buf = scratch
			} else {
				var tmp [4 + 47 + smallWriteBuf]byte
				buf = tmp[:]
			}
			n := encodeSubmitHeader(buf, uint32(bodyLen), flags, req)
			n += copy(buf[n:], req.In)
			_, err := w.Write(buf[:n])
			return err
		}
		var hdr []byte
		if len(scratch) >= 4+47 {
			hdr = scratch[:4+47]
		} else {
			var tmp [4 + 47]byte
			hdr = tmp[:]
		}
		n := encodeSubmitHeader(hdr, uint32(bodyLen), flags, req)
		if _, err := w.Write(hdr[:n]); err != nil {
			return err
		}
		if len(req.In) > 0 {
			_, err := w.Write(req.In)
			return err
		}
		return nil

	default:
		// Encode unknown ops with wireReqUnknown so Serve can reject them
		// cleanly on the wire (exercised by TestServe_FailsLoudOnProtocolErrors).
		const bodyLen = 1
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}
		var buf []byte
		if len(scratch) >= 5 {
			buf = scratch[:5]
		} else {
			var tmp [5]byte
			buf = tmp[:]
		}
		binary.BigEndian.PutUint32(buf[0:4], bodyLen)
		buf[4] = wireReqUnknown
		_, err := w.Write(buf)
		return err
	}
}

func encodeSubmitHeader(dst []byte, bodyLen uint32, flags uint8, req *request) int {
	binary.BigEndian.PutUint32(dst[0:4], bodyLen)
	dst[4] = wireReqSubmit
	dst[5] = flags
	binary.BigEndian.PutUint64(dst[6:14], req.ID)
	binary.BigEndian.PutUint64(dst[14:22], req.TimeoutNS)
	pos := 22
	if req.Opcode != nil {
		binary.BigEndian.PutUint32(dst[pos:pos+4], *req.Opcode)
		pos += 4
	}
	if req.Trace != nil {
		copy(dst[pos:pos+24], req.Trace[:])
		pos += 24
		dst[pos] = req.TraceFlags
		pos++
	}
	return pos
}

func writeResponse(w io.Writer, resp *response, limit int) error {
	if resp.Op == opHello {
		const bodyLen = 1 + 4 + 4
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}
		var buf [4 + bodyLen]byte
		binary.BigEndian.PutUint32(buf[0:4], bodyLen)
		buf[4] = wireRespHello
		binary.BigEndian.PutUint32(buf[5:9], uint32(resp.Version))
		binary.BigEndian.PutUint32(buf[9:13], uint32(resp.PoolSize))
		_, err := w.Write(buf[:])
		return err
	}
	if resp.Op != "" {
		bodyLen := 1 + 4 + 4 + len(resp.Op)
		if bodyLen > limit {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
		}
		buf := make([]byte, 4+bodyLen)
		binary.BigEndian.PutUint32(buf[0:4], uint32(bodyLen))
		buf[4] = wireRespUnknown
		binary.BigEndian.PutUint32(buf[5:9], uint32(resp.Version))
		binary.BigEndian.PutUint32(buf[9:13], uint32(resp.PoolSize))
		copy(buf[13:], resp.Op)
		_, err := w.Write(buf)
		return err
	}

	var flags uint8
	errLen := 0
	if resp.Err != nil {
		flags |= respFlagHasErr
		errLen = 1 + 4 + 4 + 4 + 4 + 4 + len(resp.Err.Msg) + 4 + len(resp.Err.File) + 2
		for _, tag := range resp.Err.Sentinels {
			errLen += 2 + len(tag)
		}
	}
	if resp.Out != nil {
		flags |= respFlagHasOut
	}
	hdrLen := 1 + 1 + 8 + errLen
	bodyLen := hdrLen + len(resp.Out)
	if bodyLen > limit {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
	}

	if resp.Err == nil {
		if len(resp.Out) <= smallWriteBuf {
			var buf [4 + 10 + smallWriteBuf]byte
			binary.BigEndian.PutUint32(buf[0:4], uint32(bodyLen))
			buf[4] = wireRespResult
			buf[5] = flags
			binary.BigEndian.PutUint64(buf[6:14], resp.ID)
			n := 14 + copy(buf[14:], resp.Out)
			_, err := w.Write(buf[:n])
			return err
		}
		var hdr [14]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(bodyLen))
		hdr[4] = wireRespResult
		hdr[5] = flags
		binary.BigEndian.PutUint64(hdr[6:14], resp.ID)
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
		if len(resp.Out) > 0 {
			_, err := w.Write(resp.Out)
			return err
		}
		return nil
	}

	// Error response (cold path): assemble header + error fields, then write
	// optional payload.
	meta := make([]byte, 4+hdrLen)
	binary.BigEndian.PutUint32(meta[0:4], uint32(bodyLen))
	meta[4] = wireRespResult
	meta[5] = flags
	binary.BigEndian.PutUint64(meta[6:14], resp.ID)
	pos := 14
	meta[pos] = kindToWire(resp.Err.Kind)
	pos++
	binary.BigEndian.PutUint32(meta[pos:pos+4], uint32(int32(resp.Err.Code)))
	pos += 4
	binary.BigEndian.PutUint32(meta[pos:pos+4], resp.Err.FFIKind)
	pos += 4
	binary.BigEndian.PutUint32(meta[pos:pos+4], resp.Err.DomainCode)
	pos += 4
	binary.BigEndian.PutUint32(meta[pos:pos+4], uint32(int32(resp.Err.Line)))
	pos += 4
	binary.BigEndian.PutUint32(meta[pos:pos+4], uint32(len(resp.Err.Msg)))
	pos += 4
	pos += copy(meta[pos:], resp.Err.Msg)
	binary.BigEndian.PutUint32(meta[pos:pos+4], uint32(len(resp.Err.File)))
	pos += 4
	pos += copy(meta[pos:], resp.Err.File)
	binary.BigEndian.PutUint16(meta[pos:pos+2], uint16(len(resp.Err.Sentinels)))
	pos += 2
	for _, tag := range resp.Err.Sentinels {
		binary.BigEndian.PutUint16(meta[pos:pos+2], uint16(len(tag)))
		pos += 2
		pos += copy(meta[pos:], tag)
	}
	if _, err := w.Write(meta); err != nil {
		return err
	}
	if len(resp.Out) > 0 {
		_, err := w.Write(resp.Out)
		return err
	}
	return nil
}

func readFrameLengthBuf(r *bufio.Reader, limit int, hdr []byte) (int, error) {
	n, rerr := io.ReadFull(r, hdr[:4])
	if rerr != nil {
		if n > 0 {
			return 0, &frameError{err: rerr, consumed: append([]byte(nil), hdr[:n]...)}
		}
		return 0, rerr
	}
	u := binary.BigEndian.Uint32(hdr[:4])
	if uint64(u) > uint64(limit) {
		return 0, fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", u, limit)
	}
	if u == 0 {
		return 0, errors.New("isolate: empty frame")
	}
	return int(u), nil
}

func readFrameLength(r *bufio.Reader, limit int) (hdr [4]byte, length int, err error) {
	length, err = readFrameLengthBuf(r, limit, hdr[:])
	return hdr, length, err
}

// readFullStrict reads len(buf) bytes from r and returns any non-EOF error
// reported by r even when the final Read also filled the last bytes of buf
// (unlike io.ReadFull, which discards err once n == len(buf)).
func readFullStrict(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			if err == io.EOF && total == len(buf) {
				return total, nil
			}
			return total, err
		}
	}
	return total, nil
}

// readExactPayload reads n bytes from r. For payloads up to directAllocLimit
// (4 MiB), it allocates a single exact-size buffer and calls readFullStrict.
// Larger lengths are read in growing chunks starting at 64 KiB so a truncated
// frame with a huge declared length cannot allocate gigabytes before EOF.
func readExactPayload(r *bufio.Reader, n int) ([]byte, int, error) {
	if n == 0 {
		return nil, 0, nil
	}
	if n <= directAllocLimit {
		buf := make([]byte, n)
		got, err := readFullStrict(r, buf)
		if err != nil {
			return buf[:got], got, err
		}
		return buf, got, nil
	}
	const initChunk = 64 << 10
	buf := make([]byte, 0, initChunk)
	rem := n
	for rem > 0 {
		step := cap(buf) - len(buf)
		if step == 0 {
			nextCap := min(cap(buf)*2, n)
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
			step = cap(buf) - len(buf)
		}
		step = min(step, rem)
		start := len(buf)
		got, err := readFullStrict(r, buf[start:start+step])
		buf = buf[:start+got]
		rem -= got
		if err != nil {
			return buf, len(buf), err
		}
	}
	return buf, len(buf), nil
}

func makeFrameError(err error, parts ...[]byte) error {
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	consumed := make([]byte, 0, total)
	for _, p := range parts {
		consumed = append(consumed, p...)
	}
	return &frameError{err: err, consumed: consumed}
}

func readRequest(r *bufio.Reader, limit int, req *request) error {
	*req = request{}
	hdr, length, err := readFrameLength(r, limit)
	if err != nil {
		return err
	}
	var opBuf [1]byte
	if n, rerr := readFullStrict(r, opBuf[:]); rerr != nil {
		return makeFrameError(rerr, hdr[:], opBuf[:n])
	}
	switch opBuf[0] {
	case wireReqCancel:
		if length != 9 {
			return fmt.Errorf("isolate: cancel frame length %d, want 9", length)
		}
		var idBuf [8]byte
		if n, rerr := readFullStrict(r, idBuf[:]); rerr != nil {
			return makeFrameError(rerr, hdr[:], opBuf[:], idBuf[:n])
		}
		req.Op = opCancel
		req.ID = binary.BigEndian.Uint64(idBuf[:])
		return nil

	case wireReqSubmit:
		if length < 18 {
			return fmt.Errorf("isolate: submit frame length %d too short", length)
		}
		var fixed [17]byte // flags(1) + id(8) + timeoutNS(8)
		if n, rerr := readFullStrict(r, fixed[:]); rerr != nil {
			return makeFrameError(rerr, hdr[:], opBuf[:], fixed[:n])
		}
		flags := fixed[0]
		id := binary.BigEndian.Uint64(fixed[1:9])
		timeoutNS := binary.BigEndian.Uint64(fixed[9:17])
		rem := length - 18

		var optBuf [29]byte // max optional: opcode(4) + trace(24) + traceFlags(1)
		optLen := 0
		if flags&reqFlagOpcode != 0 {
			optLen += 4
		}
		if flags&reqFlagTrace != 0 {
			optLen += 25
		}
		if rem < optLen {
			return fmt.Errorf("isolate: submit frame truncated in optional header (%d < %d)", rem, optLen)
		}
		var opcode *uint32
		var trace *[24]byte
		var traceFlags uint8
		if optLen > 0 {
			if n, rerr := readFullStrict(r, optBuf[:optLen]); rerr != nil {
				return makeFrameError(rerr, hdr[:], opBuf[:], fixed[:], optBuf[:n])
			}
			pos := 0
			if flags&reqFlagOpcode != 0 {
				op := binary.BigEndian.Uint32(optBuf[pos : pos+4])
				opcode = &op
				pos += 4
			}
			if flags&reqFlagTrace != 0 {
				var tr [24]byte
				copy(tr[:], optBuf[pos:pos+24])
				trace = &tr
				traceFlags = optBuf[pos+24]
			}
			rem -= optLen
		}
		var in []byte
		if rem > 0 {
			payload, _, rerr := readExactPayload(r, rem)
			if rerr != nil {
				return makeFrameError(rerr, hdr[:], opBuf[:], fixed[:], optBuf[:optLen], payload)
			}
			in = payload
		} else if flags&reqFlagHasIn != 0 {
			in = []byte{}
		}
		req.Op = opSubmit
		req.ID = id
		req.TimeoutNS = timeoutNS
		req.Opcode = opcode
		req.Trace = trace
		req.TraceFlags = traceFlags
		req.In = in
		return nil

	default:
		// Consume any remaining bytes in the frame if small, or report unknown op.
		rem := length - 1
		if rem > 0 {
			discard, _, rerr := readExactPayload(r, rem)
			if rerr != nil {
				return makeFrameError(rerr, hdr[:], opBuf[:], discard)
			}
		}
		req.Op = fmt.Sprintf("unknown(%d)", opBuf[0])
		return nil
	}
}

func readResponse(r *bufio.Reader, limit int, resp *response) error {
	var scratch [14]byte
	return readResponseBuf(r, limit, resp, &scratch)
}

func readResponseBuf(r *bufio.Reader, limit int, resp *response, scratch *[14]byte) error {
	*resp = response{}
	hdr := scratch[0:4]
	length, err := readFrameLengthBuf(r, limit, hdr)
	if err != nil {
		return err
	}
	opBuf := scratch[4:5]
	if n, rerr := readFullStrict(r, opBuf); rerr != nil {
		return makeFrameError(rerr, hdr, opBuf[:n])
	}
	switch opBuf[0] {
	case wireRespHello:
		if length != 9 {
			return fmt.Errorf("isolate: hello frame length %d, want 9", length)
		}
		body := scratch[5:13]
		if n, rerr := readFullStrict(r, body); rerr != nil {
			return makeFrameError(rerr, hdr, opBuf, body[:n])
		}
		resp.Op = opHello
		resp.Version = int(binary.BigEndian.Uint32(body[0:4]))
		resp.PoolSize = int(binary.BigEndian.Uint32(body[4:8]))
		return nil

	case wireRespResult:
		if length < 10 {
			return fmt.Errorf("isolate: result frame length %d too short", length)
		}
		fixed := scratch[5:14] // flags(1) + id(8)
		if n, rerr := readFullStrict(r, fixed); rerr != nil {
			return makeFrameError(rerr, hdr, opBuf, fixed[:n])
		}
		flags := fixed[0]
		id := binary.BigEndian.Uint64(fixed[1:9])
		rem := length - 10

		if flags&respFlagHasErr == 0 {
			var out []byte
			if rem > 0 {
				payload, _, rerr := readExactPayload(r, rem)
				if rerr != nil {
					return makeFrameError(rerr, hdr, opBuf, fixed, payload)
				}
				out = payload
			} else if flags&respFlagHasOut != 0 {
				out = []byte{}
			}
			resp.ID = id
			resp.Out = out
			return nil
		}

		// Error response path: read remaining body (error fields + optional out).
		rest, _, rerr := readExactPayload(r, rem)
		if rerr != nil {
			return makeFrameError(rerr, hdr, opBuf, fixed, rest)
		}
		if len(rest) < 27 {
			return fmt.Errorf("isolate: error response truncated (%d bytes)", len(rest))
		}
		kind := wireToKind(rest[0])
		code := int(int32(binary.BigEndian.Uint32(rest[1:5])))
		ffiKind := binary.BigEndian.Uint32(rest[5:9])
		domainCode := binary.BigEndian.Uint32(rest[9:13])
		line := int(int32(binary.BigEndian.Uint32(rest[13:17])))
		msgLen := int(binary.BigEndian.Uint32(rest[17:21]))
		pos := 21
		if len(rest)-pos < msgLen+4 {
			return fmt.Errorf("isolate: error message truncated")
		}
		msg := string(rest[pos : pos+msgLen])
		pos += msgLen
		fileLen := int(binary.BigEndian.Uint32(rest[pos : pos+4]))
		pos += 4
		if len(rest)-pos < fileLen+2 {
			return fmt.Errorf("isolate: error file truncated")
		}
		file := string(rest[pos : pos+fileLen])
		pos += fileLen
		sentCount := int(binary.BigEndian.Uint16(rest[pos : pos+2]))
		pos += 2
		var sentinels []string
		if sentCount > 0 {
			sentinels = make([]string, 0, sentCount)
			for range sentCount {
				if len(rest)-pos < 2 {
					return fmt.Errorf("isolate: error sentinel length truncated")
				}
				tagLen := int(binary.BigEndian.Uint16(rest[pos : pos+2]))
				pos += 2
				if len(rest)-pos < tagLen {
					return fmt.Errorf("isolate: error sentinel truncated")
				}
				sentinels = append(sentinels, string(rest[pos:pos+tagLen]))
				pos += tagLen
			}
		}
		resp.ID = id
		resp.Err = &wireError{
			Code:       code,
			FFIKind:    ffiKind,
			DomainCode: domainCode,
			Msg:        msg,
			File:       file,
			Line:       line,
			Kind:       kind,
			Sentinels:  sentinels,
		}
		if pos < len(rest) {
			resp.Out = append([]byte(nil), rest[pos:]...)
		} else if flags&respFlagHasOut != 0 {
			resp.Out = []byte{}
		}
		return nil

	case wireRespUnknown:
		if length < 9 {
			return fmt.Errorf("isolate: unknown-op response frame length %d too short", length)
		}
		body := scratch[5:13]
		if n, rerr := readFullStrict(r, body); rerr != nil {
			return makeFrameError(rerr, hdr, opBuf, body[:n])
		}
		version := int(binary.BigEndian.Uint32(body[0:4]))
		poolSize := int(binary.BigEndian.Uint32(body[4:8]))
		var op string
		if rem := length - 9; rem > 0 {
			name, _, rerr := readExactPayload(r, rem)
			if rerr != nil {
				return makeFrameError(rerr, hdr, opBuf, body, name)
			}
			op = string(name)
		}
		resp.Version = version
		resp.PoolSize = poolSize
		resp.Op = op
		return nil

	default:
		if length-1 > 0 {
			_, _, rerr := readExactPayload(r, length-1)
			if rerr != nil {
				return makeFrameError(rerr, hdr, opBuf)
			}
		}
		return fmt.Errorf("isolate: unknown response frame op %d", opBuf[0])
	}
}

func writeControlPing(w io.Writer, ping ctrlPing) error {
	const bodyLen = 1 + 8
	var buf [4 + bodyLen]byte
	binary.BigEndian.PutUint32(buf[0:4], bodyLen)
	buf[4] = wireCtrlPing
	binary.BigEndian.PutUint64(buf[5:13], ping.Seq)
	_, err := w.Write(buf[:])
	return err
}

func readControlPing(r *bufio.Reader) (ctrlPing, error) {
	_, length, err := readFrameLength(r, maxControlFrame)
	if err != nil {
		return ctrlPing{}, err
	}
	if length != 9 {
		return ctrlPing{}, fmt.Errorf("isolate: control ping length %d, want 9", length)
	}
	var body [9]byte
	if _, err := io.ReadFull(r, body[:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return ctrlPing{}, err
	}
	if body[0] != wireCtrlPing {
		return ctrlPing{}, fmt.Errorf("isolate: unexpected control request op %d", body[0])
	}
	return ctrlPing{Seq: binary.BigEndian.Uint64(body[1:9])}, nil
}

func writeControlPong(w io.Writer, pong ctrlPong) error {
	const bodyLen = 1 + 8*7
	var buf [4 + bodyLen]byte
	binary.BigEndian.PutUint32(buf[0:4], bodyLen)
	buf[4] = wireCtrlPong
	binary.BigEndian.PutUint64(buf[5:13], pong.Seq)
	binary.BigEndian.PutUint64(buf[13:21], pong.LiveBytes)
	binary.BigEndian.PutUint64(buf[21:29], pong.PeakBytes)
	binary.BigEndian.PutUint64(buf[29:37], pong.AllocCount)
	binary.BigEndian.PutUint64(buf[37:45], pong.DeviceLiveBytes)
	binary.BigEndian.PutUint64(buf[45:53], pong.UnifiedDeviceBytes)
	binary.BigEndian.PutUint64(buf[53:61], pong.OldestCancelledNS)
	_, err := w.Write(buf[:])
	return err
}

func readControlPong(r *bufio.Reader) (ctrlPong, error) {
	_, length, err := readFrameLength(r, maxControlFrame)
	if err != nil {
		return ctrlPong{}, err
	}
	if length != 57 {
		return ctrlPong{}, fmt.Errorf("isolate: control pong length %d, want 57", length)
	}
	var body [57]byte
	if _, err := io.ReadFull(r, body[:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return ctrlPong{}, err
	}
	if body[0] != wireCtrlPong {
		return ctrlPong{}, fmt.Errorf("isolate: unexpected control response op %d", body[0])
	}
	return ctrlPong{
		Seq:                binary.BigEndian.Uint64(body[1:9]),
		LiveBytes:          binary.BigEndian.Uint64(body[9:17]),
		PeakBytes:          binary.BigEndian.Uint64(body[17:25]),
		AllocCount:         binary.BigEndian.Uint64(body[25:33]),
		DeviceLiveBytes:    binary.BigEndian.Uint64(body[33:41]),
		UnifiedDeviceBytes: binary.BigEndian.Uint64(body[41:49]),
		OldestCancelledNS:  binary.BigEndian.Uint64(body[49:57]),
	}, nil
}
