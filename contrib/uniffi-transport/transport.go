// Package uniffitransport provides the adaptive Gusset transport adapter for
// uniffi-bindgen-go generated clients.
//
// Payloads up to InlineThreshold (4096 bytes) are sent inline via Handle.Call.
// Larger payloads are automatically promoted to Rust-owned buffers via
// Handle.NewBuffer and Handle.CallBuffer (R16), with deterministic Free() of
// both input and output buffers and zero retained slices after Free() (I1, R6).
package uniffitransport

import (
	"context"
	"errors"
	"fmt"

	"github.com/bharathvbcr/gusset"
)

// InlineThreshold is the maximum payload size in bytes sent inline via
// Handle.Call (R16). Payloads larger than this are automatically promoted to
// Handle.NewBuffer + Handle.CallBuffer.
const InlineThreshold = 4096

var (
	// ErrEnginePanic is returned when a Rust panic was caught by Gusset's panic firewall.
	ErrEnginePanic = errors.New("uniffi: engine panicked (contained by Gusset panic firewall)")
	// ErrHandlePoisoned is returned when attempting an operation on a poisoned Gusset handle.
	ErrHandlePoisoned = errors.New("uniffi: handle is poisoned from prior engine panic")
	// ErrTransportClosed is returned when the underlying Gusset handle has been closed.
	ErrTransportClosed = errors.New("uniffi: transport handle is closed")
)

// Transport defines the execution layer between UniFFI serialization and the native engine.
// Gusset implements this interface to provide bounded concurrency, panic containment,
// deadlines, poisoned handle semantics, and transparent > 4 KiB buffer transport.
type Transport interface {
	// Call executes a synchronous call with context deadline/cancellation.
	Call(ctx context.Context, payload []byte) ([]byte, error)
	// Submit submits an asynchronous job returning a ticket.
	Submit(ctx context.Context, payload []byte) (uint64, error)
	// Wait waits for completion of a submitted ticket.
	Wait(ctx context.Context, ticket uint64) ([]byte, error)
	// Close terminates the transport and joins worker threads.
	Close() error
}

// GussetTransport wraps a *gusset.Handle to serve as the UniFFI execution transport
// with automatic threshold routing at InlineThreshold (4096 bytes).
type GussetTransport struct {
	handle *gusset.Handle
}

// NewGussetTransport creates a new GussetTransport wrapping an active Gusset handle.
func NewGussetTransport(h *gusset.Handle) *GussetTransport {
	return &GussetTransport{handle: h}
}

// Handle returns the underlying *gusset.Handle.
func (g *GussetTransport) Handle() *gusset.Handle {
	return g.handle
}

// Call executes payload on the Gusset worker pool.
//
// Payloads <= 4096 bytes use Handle.Call directly. Payloads > 4096 bytes are
// allocated in a Rust-owned Buffer via Handle.NewBuffer, copied into
// Buffer.Bytes(), executed via Handle.CallBuffer, copied out to a Go slice, and
// both Rust buffers are deterministically freed before Call returns.
func (g *GussetTransport) Call(ctx context.Context, payload []byte) ([]byte, error) {
	if g.handle == nil {
		return nil, ErrTransportClosed
	}

	if len(payload) <= InlineThreshold {
		res, err := g.handle.Call(ctx, payload)
		if err != nil {
			return nil, mapGussetError(err)
		}
		return res, nil
	}

	inBuf, err := g.handle.NewBuffer(len(payload))
	if err != nil {
		return nil, mapGussetError(err)
	}
	defer func() { _ = inBuf.Free() }()

	if err := inBuf.Write(func(dst []byte) error {
		copy(dst, payload)
		return nil
	}); err != nil {
		return nil, mapGussetError(err)
	}

	outBuf, err := g.handle.CallBuffer(ctx, inBuf)
	if err != nil {
		return nil, mapGussetError(err)
	}
	defer func() { _ = outBuf.Free() }()

	var out []byte
	if err := outBuf.Read(func(raw []byte) error {
		out = make([]byte, len(raw))
		copy(out, raw)
		return nil
	}); err != nil {
		return nil, mapGussetError(err)
	}
	return out, nil
}

// Submit enqueues payload on Gusset's bounded queue, automatically promoting
// payloads > 4096 bytes through Handle.NewBuffer.
func (g *GussetTransport) Submit(ctx context.Context, payload []byte) (uint64, error) {
	if g.handle == nil {
		return 0, ErrTransportClosed
	}

	if len(payload) <= InlineThreshold {
		ticket, err := g.handle.Submit(ctx, payload)
		if err != nil {
			return 0, mapGussetError(err)
		}
		return ticket, nil
	}

	inBuf, err := g.handle.NewBuffer(len(payload))
	if err != nil {
		return 0, mapGussetError(err)
	}
	defer func() { _ = inBuf.Free() }()

	if err := inBuf.Write(func(dst []byte) error {
		copy(dst, payload)
		return nil
	}); err != nil {
		return 0, mapGussetError(err)
	}

	ticket, err := g.handle.Submit(ctx, inBuf)
	if err != nil {
		return 0, mapGussetError(err)
	}
	return ticket, nil
}

// Wait waits for completion of a ticket.
func (g *GussetTransport) Wait(ctx context.Context, ticket uint64) ([]byte, error) {
	if g.handle == nil {
		return nil, ErrTransportClosed
	}

	res, err := g.handle.Wait(ctx, ticket)
	if err != nil {
		return nil, mapGussetError(err)
	}
	return res, nil
}

// Close closes the underlying Gusset handle.
func (g *GussetTransport) Close() error {
	if g.handle == nil {
		return nil
	}
	return g.handle.Close()
}

// mapGussetError translates Gusset runtime errors into typed UniFFI transport errors.
func mapGussetError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gusset.ErrPanic) {
		return fmt.Errorf("%w: %v", ErrEnginePanic, err)
	}
	if errors.Is(err, gusset.ErrPoisoned) {
		return fmt.Errorf("%w: %v", ErrHandlePoisoned, err)
	}
	if errors.Is(err, gusset.ErrClosed) {
		return fmt.Errorf("%w: %v", ErrTransportClosed, err)
	}
	return err
}
