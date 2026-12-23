// Package ipc is Gusset's Phase 4 out-of-process crash-isolation runtime
// (docs/ipc.md). It serves the same Handle contract (Call, Submit, Wait,
// Discard, Close, plus NewBuffer, CallBuffer, WaitBuffer over POSIX
// shared-memory segments) from a supervised child worker process so uncatchable
// faults (GPU driver resets, OOM SIGKILL, SIGABRT, wedged GPU kernels, or
// parked drop threads) terminate only the worker process and never the Go host.
//
// Control telemetry (host heap, Metal VRAM, wgpu residency, parked drop counts)
// streams on a dedicated control pipe independent of the blocking data pipe,
// enabling memory admission control and proactive worker recycling.
package ipc

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
)

// protocolVersion is checked in the worker's hello frame. Host and worker built
// from incompatible revisions refuse each other instead of misreading frames.
const protocolVersion = 2

const (
	opHello     = "hello"
	opSubmit    = "submit"
	opCancel    = "cancel"
	opTelemetry = "telemetry"
)

// maxInlineInput is the in-process copy limit (R16). Payloads up to this size
// travel inline; larger payloads and *Buffer inputs/outputs travel over POSIX
// shared-memory segments without base64 JSON copying.
const maxInlineInput = 4096

// Frame bounds for control/metadata JSON frames. Large payloads travel via
// shared memory (shmRef), so control frames remain small; maxResponseFrame
// still allows fallback inline responses when no shm directory is configured.
const (
	maxRequestFrame  = 64 << 10
	maxResponseFrame = gusset.MaxBufferBytes/3*4 + 64<<10
	maxControlFrame  = 64 << 10
)

// shmRef names a shared-memory payload file relative to the host-owned shm
// directory (EnvShmDir). Base filenames only; path separators are refused.
type shmRef struct {
	File string `json:"file"`
	Len  int    `json:"len"`
}

type request struct {
	Op        string    `json:"op"`
	ID        uint64    `json:"id,omitempty"`
	In        []byte    `json:"in,omitempty"`
	Shm       *shmRef   `json:"shm,omitempty"`
	TimeoutNS uint64    `json:"timeout_ns,omitempty"`
	Opcode    *uint32   `json:"opcode,omitempty"`
	Trace     *[24]byte `json:"trace,omitempty"`
}

type response struct {
	Op       string     `json:"op,omitempty"`
	ID       uint64     `json:"id,omitempty"`
	Out      []byte     `json:"out,omitempty"`
	Shm      *shmRef    `json:"shm,omitempty"`
	Err      *wireError `json:"err,omitempty"`
	Version  int        `json:"version,omitempty"`
	PoolSize int        `json:"pool_size,omitempty"`
}

// Telemetry is one periodic memory and liveness snapshot streamed from the
// worker over the dedicated control pipe (EnvControlFD).
type Telemetry struct {
	Op                string `json:"op,omitempty"`
	Generation        uint64 `json:"generation,omitempty"`
	TimestampUnixNano int64  `json:"ts_ns,omitempty"`

	// Host heap accounting from gusset::Counting (gusset.Stats()).
	HostHeapLiveBytes uint64 `json:"host_heap_live_bytes,omitempty"`
	HostHeapPeakBytes uint64 `json:"host_heap_peak_bytes,omitempty"`

	// Metal device memory from ojas_metal::MetalMemory.
	MetalAllocatedBytes             uint64 `json:"metal_allocated_bytes,omitempty"`
	MetalPeakAllocatedBytes         uint64 `json:"metal_peak_allocated_bytes,omitempty"`
	MetalRecommendedWorkingSetBytes uint64 `json:"metal_recommended_working_set_bytes,omitempty"`
	MetalPoolCacheBytes             uint64 `json:"metal_pool_cache_bytes,omitempty"`

	// wgpu device residency and parked drop threads from ojas_wgpu::WgpuMemory
	// and ojas_wgpu::DropStats.
	WgpuReservedBytes  uint64 `json:"wgpu_reserved_bytes,omitempty"`
	WgpuPoolCacheBytes uint64 `json:"wgpu_pool_cache_bytes,omitempty"`
	WgpuDropsParked    uint64 `json:"wgpu_drops_parked,omitempty"`
	WgpuDropsTimedOut  uint64 `json:"wgpu_drops_timed_out,omitempty"`

	// ActiveSessions is the number of live engine sessions inside the worker.
	ActiveSessions uint32 `json:"active_sessions,omitempty"`
}

// VRAMBytes returns combined observed GPU device residency (Metal allocated +
// wgpu reserved), saturating on overflow.
func (t Telemetry) VRAMBytes() uint64 {
	return satAddU64(t.MetalAllocatedBytes, t.WgpuReservedBytes)
}

// CombinedBytes returns combined host heap live bytes plus observed GPU device
// residency (Metal allocated + wgpu reserved), saturating on overflow.
func (t Telemetry) CombinedBytes() uint64 {
	return satAddU64(t.HostHeapLiveBytes, t.VRAMBytes())
}

func satAddU64(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// wireError carries a worker-side error across the process boundary while
// preserving errors.Is targets (*gusset.Error, context errors, ErrClosed,
// ErrShutdown, ErrShutdownIncomplete) without consulting Msg.
type wireError struct {
	Code    int    `json:"code,omitempty"`
	FFIKind uint32 `json:"ffi_kind,omitempty"`
	Msg     string `json:"msg"`
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Kind    string `json:"kind,omitempty"`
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

func encodeError(err error) *wireError {
	if err == nil {
		return nil
	}
	var fe *gusset.Error
	if errors.As(err, &fe) {
		return &wireError{
			Code:    fe.Code,
			FFIKind: ffi.ErrorKind(fe),
			Msg:     fe.Msg,
			File:    fe.File,
			Line:    fe.Line,
			Kind:    kindFFI,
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
	case errors.Is(err, context.DeadlineExceeded):
		kind = kindDeadline
	case errors.Is(err, context.Canceled):
		kind = kindCanceled
	}
	return &wireError{Msg: err.Error(), Kind: kind}
}

func (w *wireError) decode() error {
	switch w.Kind {
	case kindFFI:
		return ffi.NewError(w.Code, w.FFIKind, w.Msg, w.File, w.Line)
	case kindClosed:
		return &remoteError{msg: w.Msg, base: gusset.ErrClosed}
	case kindShutdown:
		return &remoteError{msg: w.Msg, base: gusset.ErrShutdown}
	case kindShutdownIncomplete:
		return &remoteError{msg: w.Msg, base: gusset.ErrShutdownIncomplete}
	case kindDeadline:
		return &remoteError{msg: w.Msg, base: context.DeadlineExceeded}
	case kindCanceled:
		return &remoteError{msg: w.Msg, base: context.Canceled}
	default:
		return &remoteError{msg: w.Msg}
	}
}

type remoteError struct {
	msg  string
	base error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.base }

// writeFrame writes v as a 4-byte big-endian length followed by a JSON body.
func writeFrame(w io.Writer, v any, limit int) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) > limit {
		return fmt.Errorf("ipc: frame of %d bytes exceeds the %d-byte limit", len(body), limit)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

// frameError is an incomplete frame read before an error/deadline.
type frameError struct {
	err      error
	consumed []byte
}

func (e *frameError) Error() string { return e.err.Error() }
func (e *frameError) Unwrap() error { return e.err }

// readFrame reads one length-prefixed JSON frame into v.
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
		return fmt.Errorf("ipc: frame of %d bytes exceeds the %d-byte limit", length, limit)
	}
	body, err := io.ReadAll(io.LimitReader(r, int64(length)))
	if len(body) == int(length) {
		return json.Unmarshal(body, v)
	}
	consumed := make([]byte, 4+len(body))
	copy(consumed, hdr[:])
	copy(consumed[4:], body)
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return &frameError{err: err, consumed: consumed}
}
