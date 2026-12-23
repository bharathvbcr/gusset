// Package isolate is the Phase 4 out-of-process crash isolation runtime
// (docs/ipc.md): the same Handle contract served from a worker process, so a
// fault the in-process firewall cannot catch — SIGKILL from the OOM killer,
// SIGABRT, a segfault in unsafe engine code, a GPU driver reset — ends the
// worker and not the Go service.
//
// The transport uses fixed-header binary frames (protocol version 2) over the
// worker's stdin and a dedicated protocol pipe (EnvProtocolFD), a POSIX
// shared-memory carrier (memfd_create on Linux, unlinked shm_open on macOS)
// for zero-copy *gusset.Buffer payloads, and a dedicated AF_UNIX control
// channel (EnvControlFD) for out-of-band heartbeats, worker AllocStats
// snapshots, and SCM_RIGHTS segment attachment.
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

// protocolVersion is checked in the worker's hello frame. A host and worker
// built from different revisions refuse each other instead of misreading a
// frame (the I6 rule, applied to the process contract).
// Version 2 uses fixed binary framing, POSIX shared-memory buffers, and a
// dedicated control channel.
const protocolVersion = 2

// Data channel request opcodes (host -> worker).
const (
	opBinSubmit uint8 = 1
	opBinCancel uint8 = 2
)

// Data channel response opcodes (worker -> host).
const (
	opBinHello  uint8 = 1
	opBinResult uint8 = 2
)

// Request frame flags.
const (
	reqFlagHasOpcode  uint8 = 1 << 0
	reqFlagHasTrace   uint8 = 1 << 1
	reqFlagShmPayload uint8 = 1 << 2
	reqFlagWantShm    uint8 = 1 << 3
)

// Response frame flags.
const (
	respFlagHasError   uint8 = 1 << 0
	respFlagShmPayload uint8 = 1 << 1
)

// Control channel opcodes (full-duplex AF_UNIX socketpair).
const (
	ctrlOpPing        uint8 = 1 // host -> worker: Arg1=probeTimeoutNS
	ctrlOpPong        uint8 = 2 // worker -> host: Arg1=Live, Arg2=Peak, Arg3=AllocCount, Flags=ctrlFlagUnhealthy
	ctrlOpStats       uint8 = 3 // worker -> host: Arg1=Live, Arg2=Peak, Arg3=AllocCount
	ctrlOpShmAttach   uint8 = 4 // either -> peer (+ SCM_RIGHTS fd): Arg1=shmID, Arg2=size
	ctrlOpShmAttachOK uint8 = 5 // peer -> sender: Arg1=shmID
	ctrlOpShmRelease  uint8 = 6 // host -> worker: Arg1=shmID (output segment freed, reusable)
	ctrlOpShmUnmap    uint8 = 7 // host -> worker: Arg1=shmID (host unmapping host-owned segment)
	ctrlOpShmUnmapOK  uint8 = 8 // worker -> host: Arg1=shmID
)

const (
	ctrlFlagUnhealthy uint8 = 1 << 0
)

// Fixed header sizes.
const (
	reqHeaderSize  = 64
	respHeaderSize = 32
	ctrlHeaderSize = 32
)

// maxInlineInput is the in-process copy limit (R16), kept for []byte Call
// parity. Larger inputs use NewBuffer + CallBuffer over POSIX shared memory.
const maxInlineInput = 4096

// Frame payload bounds. Inline requests carry at most maxInlineInput bytes;
// inline responses carry at most gusset.MaxBufferBytes (+ small error header).
const (
	maxRequestFrame  = maxInlineInput
	maxResponseFrame = gusset.MaxBufferBytes + 64<<10
)

type request struct {
	Op    uint8
	Flags uint8
	ID    uint64
	In    []byte
	// ShmID and PayloadLen carry shared-memory input metadata when
	// Flags&reqFlagShmPayload != 0.
	ShmID      uint64
	PayloadLen uint32
	// TimeoutNS is relative to the moment the host stamped it, as in the
	// in-process CallHeader (R9): 0 means no deadline, 1 already expired.
	TimeoutNS  uint64
	Opcode     uint32
	Trace      [24]byte
	TraceFlags uint8
}

type response struct {
	Op         uint8
	Flags      uint8
	Version    uint16
	PoolSize   int
	ID         uint64
	ShmID      uint64
	PayloadLen uint32
	Out        []byte
	Err        *wireError
}

type ctrlFrame struct {
	Op    uint8
	Flags uint8
	Seq   uint32
	Arg1  uint64
	Arg2  uint64
	Arg3  uint64
}

func encodeCtrl(f ctrlFrame) [ctrlHeaderSize]byte {
	var b [ctrlHeaderSize]byte
	b[0] = f.Op
	b[1] = f.Flags
	binary.LittleEndian.PutUint32(b[4:8], f.Seq)
	binary.LittleEndian.PutUint64(b[8:16], f.Arg1)
	binary.LittleEndian.PutUint64(b[16:24], f.Arg2)
	binary.LittleEndian.PutUint64(b[24:32], f.Arg3)
	return b
}

func decodeCtrl(b [ctrlHeaderSize]byte) ctrlFrame {
	return ctrlFrame{
		Op:    b[0],
		Flags: b[1],
		Seq:   binary.LittleEndian.Uint32(b[4:8]),
		Arg1:  binary.LittleEndian.Uint64(b[8:16]),
		Arg2:  binary.LittleEndian.Uint64(b[16:24]),
		Arg3:  binary.LittleEndian.Uint64(b[24:32]),
	}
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
	Kind uint8
}

const (
	kindFFI      uint8 = 0
	kindClosed   uint8 = 1
	kindShutdown uint8 = 2
	kindDeadline uint8 = 3
	kindCanceled uint8 = 4
	kindOther    uint8 = 5
)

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

const wireErrorHeaderSize = 17 // 1B kind + 4B code + 4B line + 4B msgLen + 4B fileLen

func marshalWireError(w *wireError) []byte {
	buf := make([]byte, wireErrorHeaderSize+len(w.Msg)+len(w.File))
	buf[0] = w.Kind
	binary.LittleEndian.PutUint32(buf[1:5], uint32(int32(w.Code)))
	binary.LittleEndian.PutUint32(buf[5:9], uint32(int32(w.Line)))
	binary.LittleEndian.PutUint32(buf[9:13], uint32(len(w.Msg)))
	binary.LittleEndian.PutUint32(buf[13:17], uint32(len(w.File)))
	copy(buf[wireErrorHeaderSize:], w.Msg)
	copy(buf[wireErrorHeaderSize+len(w.Msg):], w.File)
	return buf
}

func unmarshalWireError(b []byte) (*wireError, error) {
	if len(b) < wireErrorHeaderSize {
		return nil, fmt.Errorf("isolate: truncated wire error (%d bytes)", len(b))
	}
	kind := b[0]
	code := int(int32(binary.LittleEndian.Uint32(b[1:5])))
	line := int(int32(binary.LittleEndian.Uint32(b[5:9])))
	msgLen := binary.LittleEndian.Uint32(b[9:13])
	fileLen := binary.LittleEndian.Uint32(b[13:17])
	if uint64(wireErrorHeaderSize)+uint64(msgLen)+uint64(fileLen) != uint64(len(b)) {
		return nil, fmt.Errorf("isolate: malformed wire error lengths (%d, %d in %d bytes)", msgLen, fileLen, len(b))
	}
	off := wireErrorHeaderSize
	msg := string(b[off : off+int(msgLen)])
	off += int(msgLen)
	file := string(b[off : off+int(fileLen)])
	return &wireError{
		Kind: kind,
		Code: code,
		Line: line,
		Msg:  msg,
		File: file,
	}, nil
}

// remoteError keeps the worker's text and the sentinel it matched there.
type remoteError struct {
	msg  string
	base error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.base }

// frameError is an incomplete frame. consumed is every byte already copied
// out of the reader, in order. Unwrap is the read error.
type frameError struct {
	err      error
	consumed []byte
}

func (e *frameError) Error() string { return e.err.Error() }
func (e *frameError) Unwrap() error { return e.err }

var inlineWritePool = sync.Pool{
	New: func() any {
		b := make([]byte, reqHeaderSize+maxInlineInput)
		return &b
	},
}

// writeRequest writes req as a fixed 64-byte binary header followed by raw
// inline payload bytes (0 bytes when reqFlagShmPayload is set).
func writeRequest(w io.Writer, req *request) error {
	bp := inlineWritePool.Get().(*[]byte)
	err := writeRequestWithBuf(w, req, *bp)
	inlineWritePool.Put(bp)
	return err
}

// writeRequestWithBuf writes req using caller-owned scratch (at least
// reqHeaderSize+maxInlineInput bytes) so the header never escapes to the heap.
func writeRequestWithBuf(w io.Writer, req *request, scratch []byte) error {
	isShm := req.Flags&reqFlagShmPayload != 0
	var payloadLen uint32
	if isShm {
		payloadLen = req.PayloadLen
	} else {
		if len(req.In) > maxRequestFrame {
			return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", len(req.In), maxRequestFrame)
		}
		payloadLen = uint32(len(req.In))
	}

	hdr := scratch[:reqHeaderSize]
	clear(hdr)
	hdr[0] = req.Op
	hdr[1] = req.Flags
	hdr[2] = req.TraceFlags
	binary.LittleEndian.PutUint32(hdr[4:8], req.Opcode)
	binary.LittleEndian.PutUint64(hdr[8:16], req.ID)
	binary.LittleEndian.PutUint64(hdr[16:24], req.TimeoutNS)
	binary.LittleEndian.PutUint64(hdr[24:32], req.ShmID)
	binary.LittleEndian.PutUint32(hdr[32:36], payloadLen)
	if req.Flags&reqFlagHasTrace != 0 {
		copy(hdr[40:64], req.Trace[:])
	}

	if isShm || len(req.In) == 0 {
		_, err := w.Write(hdr)
		return err
	}
	copy(scratch[reqHeaderSize:], req.In)
	_, err := w.Write(scratch[:reqHeaderSize+len(req.In)])
	return err
}

// readRequest reads one binary request frame using io.ReadFull.
func readRequest(r *bufio.Reader, req *request) error {
	var hdr [reqHeaderSize]byte
	n, err := io.ReadFull(r, hdr[:])
	if err != nil {
		if n > 0 {
			return &frameError{err: err, consumed: append([]byte(nil), hdr[:n]...)}
		}
		return err
	}
	op := hdr[0]
	flags := hdr[1]
	if op != opBinSubmit && op != opBinCancel {
		return fmt.Errorf("isolate: unknown op %d", op)
	}
	payloadLen := binary.LittleEndian.Uint32(hdr[32:36])
	isShm := flags&reqFlagShmPayload != 0

	*req = request{
		Op:         op,
		Flags:      flags,
		TraceFlags: hdr[2],
		Opcode:     binary.LittleEndian.Uint32(hdr[4:8]),
		ID:         binary.LittleEndian.Uint64(hdr[8:16]),
		TimeoutNS:  binary.LittleEndian.Uint64(hdr[16:24]),
		ShmID:      binary.LittleEndian.Uint64(hdr[24:32]),
		PayloadLen: payloadLen,
	}
	if flags&reqFlagHasTrace != 0 {
		copy(req.Trace[:], hdr[40:64])
	}
	if isShm || payloadLen == 0 {
		return nil
	}
	if uint64(payloadLen) > uint64(maxRequestFrame) {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", payloadLen, maxRequestFrame)
	}
	body := make([]byte, payloadLen)
	bn, err := io.ReadFull(r, body)
	if err != nil {
		consumed := make([]byte, reqHeaderSize+bn)
		copy(consumed, hdr[:])
		copy(consumed[reqHeaderSize:], body[:bn])
		return &frameError{err: err, consumed: consumed}
	}
	req.In = body
	return nil
}

// writeResponse writes resp as a fixed 32-byte binary header followed by raw
// body bytes (0 bytes for hello and SHM results).
func writeResponse(w io.Writer, resp *response) error {
	var body []byte
	flags := resp.Flags
	payloadLen := resp.PayloadLen

	if resp.Err != nil {
		flags |= respFlagHasError
		flags &^= respFlagShmPayload
		body = marshalWireError(resp.Err)
		payloadLen = 0
	} else if flags&respFlagShmPayload == 0 && len(resp.Out) > 0 {
		body = resp.Out
		payloadLen = uint32(len(resp.Out))
	}

	if len(body) > maxResponseFrame {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", len(body), maxResponseFrame)
	}

	var hdr [respHeaderSize]byte
	hdr[0] = resp.Op
	hdr[1] = flags
	binary.LittleEndian.PutUint16(hdr[2:4], resp.Version)
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(resp.PoolSize))
	binary.LittleEndian.PutUint64(hdr[8:16], resp.ID)
	binary.LittleEndian.PutUint64(hdr[16:24], resp.ShmID)
	binary.LittleEndian.PutUint32(hdr[24:28], payloadLen)
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(len(body)))

	if len(body) == 0 {
		_, err := w.Write(hdr[:])
		return err
	}
	if len(body) <= 256 {
		var stack [respHeaderSize + 256]byte
		copy(stack[:respHeaderSize], hdr[:])
		copy(stack[respHeaderSize:], body)
		_, err := w.Write(stack[:respHeaderSize+len(body)])
		return err
	}
	if len(body) <= maxInlineInput {
		bp := inlineWritePool.Get().(*[]byte)
		buf := *bp
		copy(buf[:respHeaderSize], hdr[:])
		copy(buf[respHeaderSize:], body)
		_, err := w.Write(buf[:respHeaderSize+len(body)])
		inlineWritePool.Put(bp)
		return err
	}
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

// readResponse reads one binary response frame using io.ReadFull, refusing a
// declared body length over maxResponseFrame before allocating it.
func readResponse(r *bufio.Reader, resp *response) error {
	var hdr [respHeaderSize]byte
	return readResponseWithHdr(r, resp, &hdr)
}

func readResponseWithHdr(r *bufio.Reader, resp *response, hdr *[respHeaderSize]byte) error {
	n, err := io.ReadFull(r, hdr[:])
	if err != nil {
		if n > 0 {
			return &frameError{err: err, consumed: append([]byte(nil), hdr[:n]...)}
		}
		return err
	}
	op := hdr[0]
	flags := hdr[1]
	if op != opBinHello && op != opBinResult {
		return fmt.Errorf("isolate: unknown response op %d", op)
	}
	bodyLen := binary.LittleEndian.Uint32(hdr[28:32])
	if uint64(bodyLen) > uint64(maxResponseFrame) {
		return fmt.Errorf("isolate: frame of %d bytes exceeds the %d-byte limit", bodyLen, maxResponseFrame)
	}

	*resp = response{
		Op:         op,
		Flags:      flags,
		Version:    binary.LittleEndian.Uint16(hdr[2:4]),
		PoolSize:   int(binary.LittleEndian.Uint32(hdr[4:8])),
		ID:         binary.LittleEndian.Uint64(hdr[8:16]),
		ShmID:      binary.LittleEndian.Uint64(hdr[16:24]),
		PayloadLen: binary.LittleEndian.Uint32(hdr[24:28]),
	}

	if bodyLen == 0 {
		return nil
	}
	const chunkThreshold = 64 << 10
	var body []byte
	if bodyLen <= chunkThreshold {
		body = make([]byte, bodyLen)
		bn, err := io.ReadFull(r, body)
		if err != nil {
			consumed := make([]byte, respHeaderSize+bn)
			copy(consumed, hdr[:])
			copy(consumed[respHeaderSize:], body[:bn])
			return &frameError{err: err, consumed: consumed}
		}
	} else {
		// Read the first 64 KiB chunk before allocating the full frame so a
		// truncated oversized header cannot trigger a huge heap allocation.
		first := make([]byte, chunkThreshold)
		bn, err := io.ReadFull(r, first)
		if err != nil {
			consumed := make([]byte, respHeaderSize+bn)
			copy(consumed, hdr[:])
			copy(consumed[respHeaderSize:], first[:bn])
			return &frameError{err: err, consumed: consumed}
		}
		body = make([]byte, bodyLen)
		copy(body, first)
		rem, err := io.ReadFull(r, body[chunkThreshold:])
		if err != nil {
			consumed := make([]byte, respHeaderSize+chunkThreshold+rem)
			copy(consumed, hdr[:])
			copy(consumed[respHeaderSize:], body[:chunkThreshold+rem])
			return &frameError{err: err, consumed: consumed}
		}
	}
	if flags&respFlagHasError != 0 {
		we, uerr := unmarshalWireError(body)
		if uerr != nil {
			return uerr
		}
		resp.Err = we
		return nil
	}
	resp.Out = body
	return nil
}
