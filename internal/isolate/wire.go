// Package isolate is the Phase 4 spike (docs/ipc.md): the same Handle
// contract served from a worker process, so a fault the in-process firewall
// cannot catch — SIGKILL from the OOM killer, SIGABRT, a segfault in unsafe
// engine code, a GPU driver reset — ends the worker and not the Go service.
//
// It is internal on purpose. Inline payloads up to maxInlineInput (4096 B) use
// compact binary length-prefixed frames over the worker's stdin and protocol
// pipe (EnvProtocolFD), while payloads above 4096 B and *gusset.Buffer handles
// transfer via sealed memfd (Linux) or unlinked temporary file (macOS)
// descriptors passed over a companion AF_UNIX socketpair (EnvControlFD) via
// SCM_RIGHTS. That same control socket carries out-of-band supervisor
// heartbeats and worker AllocStats snapshots without contending for the
// data-pipe write lock.
package isolate

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/bharathvbcr/gusset"
)

// protocolVersion is checked in the worker's hello frame and control socket
// handshake. A host and worker built from different revisions refuse each
// other instead of misreading a frame (the I6 rule, applied to the process
// contract).
const protocolVersion = 2

const (
	opHello  = "hello"
	opSubmit = "submit"
	opCancel = "cancel"
)

// Binary frame opcodes (protocol version 2).
const (
	binOpHello   uint8 = 1
	binOpSubmit  uint8 = 2
	binOpCancel  uint8 = 3
	binOpResult  uint8 = 4
	binOpUnknown uint8 = 0xff
)

// Request flag bits.
const (
	reqFlagTimeout uint8 = 1 << 0
	reqFlagOpcode  uint8 = 1 << 1
	reqFlagTrace   uint8 = 1 << 2
	reqFlagFD      uint8 = 1 << 3
)

// Response flag bits.
const (
	respFlagErr    uint8 = 1 << 0
	respFlagFD     uint8 = 1 << 1
	respFlagHasOut uint8 = 1 << 2
)

// maxInlineInput is the in-process copy limit (R16). Payloads up to this size
// travel inline in compact binary pipe frames; larger payloads travel via
// SCM_RIGHTS fd passing on the companion AF_UNIX socketpair.
const maxInlineInput = 4096

// Frame bounds. Inline payloads are at most maxInlineInput (4096 B); larger
// payloads travel via SCM_RIGHTS fd passing, so pipe frames stay compact.
// Error messages and metadata fit comfortably within 64 KiB.
const (
	maxRequestFrame  = 64 << 10
	maxResponseFrame = 64 << 10
	readChunkCeiling = 64 << 10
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
	// HasFD indicates the request payload (> maxInlineInput) was sent via
	// SCM_RIGHTS on the control socket with token ID and byte length FDLen.
	HasFD bool
	FDLen uint32
}

type response struct {
	Op       string
	ID       uint64
	Out      []byte
	Err      *wireError
	Version  int
	PoolSize int
	// HasFD indicates the response payload (> maxInlineInput) was sent via
	// SCM_RIGHTS on the control socket with token ID and byte length FDLen.
	HasFD bool
	FDLen uint32
}

// wireError carries a worker-side error. A *gusset.Error crosses as its
// fields, so errors.Is by code, and the cancel-message matches
// (context.DeadlineExceeded, ErrShutdown), work on the host unchanged.
// Anything else crosses as a kind plus its text.
type wireError struct {
	Code int
	Msg  string
	File string
	Line int
	Kind string
}

const (
	kindFFI      = ""
	kindClosed   = "closed"
	kindShutdown = "shutdown"
	kindDeadline = "deadline"
	kindCanceled = "canceled"
	kindOther    = "other"
)

const (
	errKindCodeFFI      uint8 = 0
	errKindCodeClosed   uint8 = 1
	errKindCodeShutdown uint8 = 2
	errKindCodeDeadline uint8 = 3
	errKindCodeCanceled uint8 = 4
	errKindCodeOther    uint8 = 5
)

func kindToCode(k string) uint8 {
	switch k {
	case kindFFI:
		return errKindCodeFFI
	case kindClosed:
		return errKindCodeClosed
	case kindShutdown:
		return errKindCodeShutdown
	case kindDeadline:
		return errKindCodeDeadline
	case kindCanceled:
		return errKindCodeCanceled
	default:
		return errKindCodeOther
	}
}

func codeToKind(c uint8) string {
	switch c {
	case errKindCodeFFI:
		return kindFFI
	case errKindCodeClosed:
		return kindClosed
	case errKindCodeShutdown:
		return kindShutdown
	case errKindCodeDeadline:
		return kindDeadline
	case errKindCodeCanceled:
		return kindCanceled
	default:
		return kindOther
	}
}

func encodeError(err error) *wireError {
	if err == nil {
		return nil
	}
	var fe *gusset.Error
	if errors.As(err, &fe) {
		return &wireError{Code: fe.Code, Msg: fe.Msg, File: fe.File, Line: fe.Line, Kind: kindFFI}
	}
	kind := kindOther
	switch {
	case errors.Is(err, gusset.ErrClosed):
		kind = kindClosed
	case errors.Is(err, gusset.ErrShutdown):
		kind = kindShutdown
	case errors.Is(err, contextDeadlineExceeded):
		kind = kindDeadline
	case errors.Is(err, contextCanceled):
		kind = kindCanceled
	}
	return &wireError{Msg: err.Error(), Kind: kind}
}

func (w *wireError) decode() error {
	switch w.Kind {
	case kindFFI:
		return &gusset.Error{Code: w.Code, Msg: w.Msg, File: w.File, Line: w.Line}
	case kindClosed:
		return &remoteError{msg: w.Msg, base: gusset.ErrClosed}
	case kindShutdown:
		return &remoteError{msg: w.Msg, base: gusset.ErrShutdown}
	case kindDeadline:
		return &remoteError{msg: w.Msg, base: contextDeadlineExceeded}
	case kindCanceled:
		return &remoteError{msg: w.Msg, base: contextCanceled}
	default:
		return &remoteError{msg: w.Msg}
	}
}

// remoteError keeps the worker's text and the sentinel it matched there.
type remoteError struct {
	msg  string
	base error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.base }

// frameBufPool pools scratch buffers for binary frame encoding and decoding
// so inline calls avoid heap churn on the hot path.
var frameBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4+4096+128)
		return &b
	},
}

func encodeRequest(dst []byte, req *request) []byte {
	switch req.Op {
	case opSubmit:
		var flags uint8
		if req.TimeoutNS != 0 {
			flags |= reqFlagTimeout
		}
		if req.Opcode != nil {
			flags |= reqFlagOpcode
		}
		if req.Trace != nil {
			flags |= reqFlagTrace
		}
		if req.HasFD {
			flags |= reqFlagFD
		}
		dst = append(dst, binOpSubmit, flags)
		dst = binary.LittleEndian.AppendUint64(dst, req.ID)
		if flags&reqFlagTimeout != 0 {
			dst = binary.LittleEndian.AppendUint64(dst, req.TimeoutNS)
		}
		if flags&reqFlagOpcode != 0 {
			dst = binary.LittleEndian.AppendUint32(dst, *req.Opcode)
		}
		if flags&reqFlagTrace != 0 {
			dst = append(dst, req.Trace[:]...)
		}
		if flags&reqFlagFD != 0 {
			dst = binary.LittleEndian.AppendUint32(dst, req.FDLen)
		} else {
			dst = binary.LittleEndian.AppendUint32(dst, uint32(len(req.In)))
			dst = append(dst, req.In...)
		}
	case opCancel:
		dst = append(dst, binOpCancel, 0)
		dst = binary.LittleEndian.AppendUint64(dst, req.ID)
	default:
		dst = append(dst, binOpUnknown, 0)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(req.Op)))
		dst = append(dst, req.Op...)
	}
	return dst
}

func decodeRequest(body []byte, req *request) error {
	*req = request{}
	if len(body) < 2 {
		return fmt.Errorf("isolate: truncated binary request frame (%d bytes)", len(body))
	}
	op := body[0]
	flags := body[1]
	pos := 2
	switch op {
	case binOpSubmit:
		req.Op = opSubmit
		if len(body)-pos < 8 {
			return fmt.Errorf("isolate: truncated submit id")
		}
		req.ID = binary.LittleEndian.Uint64(body[pos : pos+8])
		pos += 8
		if flags&reqFlagTimeout != 0 {
			if len(body)-pos < 8 {
				return fmt.Errorf("isolate: truncated submit timeout")
			}
			req.TimeoutNS = binary.LittleEndian.Uint64(body[pos : pos+8])
			pos += 8
		}
		if flags&reqFlagOpcode != 0 {
			if len(body)-pos < 4 {
				return fmt.Errorf("isolate: truncated submit opcode")
			}
			v := binary.LittleEndian.Uint32(body[pos : pos+4])
			req.Opcode = &v
			pos += 4
		}
		if flags&reqFlagTrace != 0 {
			if len(body)-pos < 24 {
				return fmt.Errorf("isolate: truncated submit trace")
			}
			var tr [24]byte
			copy(tr[:], body[pos:pos+24])
			req.Trace = &tr
			pos += 24
		}
		if flags&reqFlagFD != 0 {
			if len(body)-pos < 4 {
				return fmt.Errorf("isolate: truncated submit fd length")
			}
			req.HasFD = true
			req.FDLen = binary.LittleEndian.Uint32(body[pos : pos+4])
			pos += 4
		} else {
			if len(body)-pos < 4 {
				return fmt.Errorf("isolate: truncated submit payload length")
			}
			n := int(binary.LittleEndian.Uint32(body[pos : pos+4]))
			pos += 4
			if len(body)-pos < n {
				return fmt.Errorf("isolate: truncated submit payload (%d < %d)", len(body)-pos, n)
			}
			if n > 0 {
				in := make([]byte, n)
				copy(in, body[pos:pos+n])
				req.In = in
			}
			pos += n
		}
		if pos != len(body) {
			return fmt.Errorf("isolate: trailing bytes in submit frame (%d)", len(body)-pos)
		}
		return nil
	case binOpCancel:
		req.Op = opCancel
		if len(body)-pos != 8 {
			return fmt.Errorf("isolate: malformed cancel frame (%d bytes)", len(body))
		}
		req.ID = binary.LittleEndian.Uint64(body[pos : pos+8])
		return nil
	case binOpUnknown:
		if len(body)-pos < 2 {
			return fmt.Errorf("isolate: truncated unknown op frame")
		}
		n := int(binary.LittleEndian.Uint16(body[pos : pos+2]))
		pos += 2
		if len(body)-pos != n {
			return fmt.Errorf("isolate: malformed unknown op frame")
		}
		req.Op = string(body[pos : pos+n])
		return nil
	default:
		return fmt.Errorf("isolate: corrupt request opcode 0x%02x", op)
	}
}

func encodeResponse(dst []byte, resp *response) []byte {
	if resp.Op == opHello {
		dst = append(dst, binOpHello)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(resp.Version))
		dst = binary.LittleEndian.AppendUint32(dst, uint32(resp.PoolSize))
		return dst
	}
	var flags uint8
	if resp.Err != nil {
		flags |= respFlagErr
	}
	if resp.HasFD {
		flags |= respFlagFD
	} else if len(resp.Out) > 0 {
		flags |= respFlagHasOut
	}
	dst = append(dst, binOpResult, flags)
	dst = binary.LittleEndian.AppendUint64(dst, resp.ID)
	if flags&respFlagFD != 0 {
		dst = binary.LittleEndian.AppendUint32(dst, resp.FDLen)
	} else if flags&respFlagHasOut != 0 {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(resp.Out)))
		dst = append(dst, resp.Out...)
	}
	if flags&respFlagErr != 0 {
		dst = append(dst, kindToCode(resp.Err.Kind))
		dst = binary.LittleEndian.AppendUint32(dst, uint32(int32(resp.Err.Code)))
		dst = binary.LittleEndian.AppendUint32(dst, uint32(int32(resp.Err.Line)))
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(resp.Err.Msg)))
		dst = append(dst, resp.Err.Msg...)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(resp.Err.File)))
		dst = append(dst, resp.Err.File...)
	}
	return dst
}

func decodeResponse(body []byte, resp *response) error {
	*resp = response{}
	if len(body) < 1 {
		return fmt.Errorf("isolate: empty binary response frame")
	}
	switch body[0] {
	case binOpHello:
		if len(body) != 9 {
			return fmt.Errorf("isolate: malformed hello frame (%d bytes)", len(body))
		}
		resp.Op = opHello
		resp.Version = int(binary.LittleEndian.Uint32(body[1:5]))
		resp.PoolSize = int(binary.LittleEndian.Uint32(body[5:9]))
		return nil
	case binOpResult:
		if len(body) < 10 {
			return fmt.Errorf("isolate: truncated result frame (%d bytes)", len(body))
		}
		flags := body[1]
		resp.ID = binary.LittleEndian.Uint64(body[2:10])
		pos := 10
		if flags&respFlagFD != 0 {
			if len(body)-pos < 4 {
				return fmt.Errorf("isolate: truncated result fd length")
			}
			resp.HasFD = true
			resp.FDLen = binary.LittleEndian.Uint32(body[pos : pos+4])
			pos += 4
		} else if flags&respFlagHasOut != 0 {
			if len(body)-pos < 4 {
				return fmt.Errorf("isolate: truncated result payload length")
			}
			n := int(binary.LittleEndian.Uint32(body[pos : pos+4]))
			pos += 4
			if len(body)-pos < n {
				return fmt.Errorf("isolate: truncated result payload (%d < %d)", len(body)-pos, n)
			}
			if n > 0 {
				out := make([]byte, n)
				copy(out, body[pos:pos+n])
				resp.Out = out
			}
			pos += n
		}
		if flags&respFlagErr != 0 {
			if len(body)-pos < 1+4+4+4 {
				return fmt.Errorf("isolate: truncated wire error header")
			}
			kind := codeToKind(body[pos])
			pos++
			code := int(int32(binary.LittleEndian.Uint32(body[pos : pos+4])))
			pos += 4
			line := int(int32(binary.LittleEndian.Uint32(body[pos : pos+4])))
			pos += 4
			msgLen := int(binary.LittleEndian.Uint32(body[pos : pos+4]))
			pos += 4
			if len(body)-pos < msgLen+2 {
				return fmt.Errorf("isolate: truncated wire error msg")
			}
			msg := string(body[pos : pos+msgLen])
			pos += msgLen
			fileLen := int(binary.LittleEndian.Uint16(body[pos : pos+2]))
			pos += 2
			if len(body)-pos < fileLen {
				return fmt.Errorf("isolate: truncated wire error file")
			}
			file := string(body[pos : pos+fileLen])
			pos += fileLen
			resp.Err = &wireError{
				Code: code,
				Msg:  msg,
				File: file,
				Line: line,
				Kind: kind,
			}
		}
		if pos != len(body) {
			return fmt.Errorf("isolate: trailing bytes in result frame (%d)", len(body)-pos)
		}
		return nil
	default:
		return fmt.Errorf("isolate: corrupt response opcode 0x%02x", body[0])
	}
}

// writeFrame writes v as a 4-byte big-endian length and a compact binary body
// in a single Write call.
func writeFrame(w io.Writer, v any, limit int) error {
	bp := frameBufPool.Get().(*[]byte)
	buf := (*bp)[:0]
	buf = append(buf, 0, 0, 0, 0) // reserve 4-byte length prefix
	switch msg := v.(type) {
	case *request:
		buf = encodeRequest(buf, msg)
	case *response:
		buf = encodeResponse(buf, msg)
	default:
		*bp = buf[:0]
		frameBufPool.Put(bp)
		return fmt.Errorf("isolate: unsupported frame type %T", v)
	}
	bodyLen := len(buf) - 4
	if bodyLen > limit {
		*bp = buf[:0]
		frameBufPool.Put(bp)
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, limit)
	}
	binary.BigEndian.PutUint32(buf[:4], uint32(bodyLen))
	_, err := w.Write(buf)
	if cap(buf) <= 64<<10 {
		*bp = buf[:0]
		frameBufPool.Put(bp)
	}
	return err
}

// frameError is an incomplete frame. consumed is every byte already copied
// out of the reader, in order. Unwrap is the read error.
type frameError struct {
	err      error
	consumed []byte
}

func (e *frameError) Error() string { return e.err.Error() }
func (e *frameError) Unwrap() error { return e.err }

// readFrame reads one binary frame into v using io.ReadFull, refusing a
// declared length over limit before allocating it. A clean EOF between frames
// is io.EOF; EOF inside one is io.ErrUnexpectedEOF.
func readFrame(r *bufio.Reader, limit int, v any) error {
	var hdr [4]byte
	n, err := io.ReadFull(r, hdr[:])
	if err != nil {
		if n > 0 {
			return &frameError{err: err, consumed: append([]byte(nil), hdr[:n]...)}
		}
		return err
	}
	length := binary.BigEndian.Uint32(hdr[:])
	if uint64(length) > uint64(limit) {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", length, limit)
	}

	var body []byte
	var pooled *[]byte
	if length <= readChunkCeiling {
		bp := frameBufPool.Get().(*[]byte)
		if cap(*bp) < int(length) {
			*bp = make([]byte, int(length))
		}
		body = (*bp)[:int(length)]
		pooled = bp
		rn, rerr := io.ReadFull(r, body)
		if rerr != nil {
			consumed := make([]byte, 4+rn)
			copy(consumed, hdr[:])
			copy(consumed[4:], body[:rn])
			*pooled = (*pooled)[:0]
			frameBufPool.Put(pooled)
			if errors.Is(rerr, io.EOF) {
				rerr = io.ErrUnexpectedEOF
			}
			return &frameError{err: rerr, consumed: consumed}
		}
	} else {
		// Defensive bounded growth for callers passing a huge limit (e.g.
		// unit tests checking truncated-header allocation bounds): read in
		// chunks so a lying header with a 7-byte body never allocates 512 MiB.
		rem := int(length)
		body = make([]byte, 0, readChunkCeiling)
		var chunk [readChunkCeiling]byte
		for rem > 0 {
			want := min(rem, len(chunk))
			rn, rerr := io.ReadFull(r, chunk[:want])
			body = append(body, chunk[:rn]...)
			rem -= rn
			if rerr != nil {
				consumed := make([]byte, 4+len(body))
				copy(consumed, hdr[:])
				copy(consumed[4:], body)
				if errors.Is(rerr, io.EOF) {
					rerr = io.ErrUnexpectedEOF
				}
				return &frameError{err: rerr, consumed: consumed}
			}
		}
	}

	var decErr error
	switch msg := v.(type) {
	case *request:
		decErr = decodeRequest(body, msg)
	case *response:
		decErr = decodeResponse(body, msg)
	default:
		decErr = fmt.Errorf("isolate: unsupported frame type %T", v)
	}
	if pooled != nil {
		if cap(*pooled) <= 64<<10 {
			*pooled = (*pooled)[:0]
			frameBufPool.Put(pooled)
		}
	}
	return decErr
}
