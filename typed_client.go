package gusset

import (
	"context"
	"encoding/json"
	"fmt"
)

// Codec marshals typed Go requests into wire bytes and unmarshals response
// bytes into typed Go values.
//
// Structured wire marshalling and schema evolution remain the responsibility
// of the adopter's chosen codec (such as Protobuf, CBOR, or JSON); Gusset owns
// the runtime boundary, buffer lifecycle, and zero-copy dispatch above the
// 4 KiB inline threshold.
type Codec interface {
	// Marshal encodes v into wire bytes.
	Marshal(v any) ([]byte, error)
	// Unmarshal decodes data into v, which is a non-nil pointer to the target value.
	Unmarshal(data []byte, v any) error
}

// JSONCodec implements [Codec] using the standard library encoding/json package.
type JSONCodec struct{}

// Marshal encodes v as JSON.
func (JSONCodec) Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// Unmarshal decodes JSON bytes into v.
func (JSONCodec) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

// TypedClient is a generic client wrapper over a [Handle] and pluggable [Codec].
//
// Requests whose marshalled representation fits within the 4 KiB inline limit
// (R16) are dispatched via [Handle.Call]. Larger requests automatically switch
// to Rust-owned [Buffer] allocation and [Handle.CallBuffer], freeing both the
// input and output buffers before Call returns so no [Buffer] can leak.
type TypedClient[Req, Resp any] struct {
	handle *Handle
	codec  Codec
}

// NewTypedClient constructs a [TypedClient] bound to h and codec.
func NewTypedClient[Req, Resp any](h *Handle, codec Codec) *TypedClient[Req, Resp] {
	return &TypedClient[Req, Resp]{
		handle: h,
		codec:  codec,
	}
}

// Call marshals req with the client's [Codec], dispatches it to the Rust engine
// using [Handle.Call] (<= 4 KiB) or [Handle.CallBuffer] (> 4 KiB), unmarshals
// the response into Resp, and frees any allocated [Buffer] objects before returning.
func (c *TypedClient[Req, Resp]) Call(ctx context.Context, req Req) (Resp, error) {
	var zero Resp
	if c == nil || c.handle == nil {
		return zero, ErrNilHandle
	}
	if c.codec == nil {
		return zero, &Error{Code: ErrBadArg.Code, Msg: "typed client codec is nil"}
	}
	if ctx == nil {
		return zero, ErrNilContext
	}

	payload, err := c.codec.Marshal(req)
	if err != nil {
		return zero, fmt.Errorf("gusset: marshal request: %w", err)
	}

	if len(payload) <= inlineResultBytes {
		raw, err := c.handle.Call(ctx, payload)
		if err != nil {
			return zero, err
		}
		var resp Resp
		if err := c.codec.Unmarshal(raw, &resp); err != nil {
			return zero, fmt.Errorf("gusset: unmarshal response: %w", err)
		}
		return resp, nil
	}

	inBuf, err := c.handle.NewBuffer(len(payload))
	if err != nil {
		return zero, err
	}
	defer func() { _ = inBuf.Free() }()

	dst := inBuf.Bytes()
	if len(dst) != len(payload) {
		return zero, ErrClosed
	}
	copy(dst, payload)

	outBuf, err := c.handle.CallBuffer(ctx, inBuf)
	if err != nil {
		return zero, err
	}
	defer func() { _ = outBuf.Free() }()

	src := outBuf.Bytes()
	if src == nil {
		return zero, ErrClosed
	}

	var resp Resp
	if err := c.codec.Unmarshal(src, &resp); err != nil {
		return zero, fmt.Errorf("gusset: unmarshal response: %w", err)
	}
	return resp, nil
}
