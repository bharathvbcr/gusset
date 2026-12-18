package gusset

import "context"

type Handle struct{}
type Buffer struct{}

func (h *Handle) NewBuffer(n int) (*Buffer, error)                            { return nil, nil }
func (h *Handle) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) { return nil, nil }
func (h *Handle) Submit(ctx context.Context, in any) (uint64, error)          { return 0, nil }
func (h *Handle) Wait(ctx context.Context, ticket uint64) ([]byte, error)     { return nil, nil }
func (h *Handle) WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	return nil, nil
}
func (h *Handle) Discard(ticket uint64) error { return nil }
func (h *Handle) Close() error                { return nil }

func (b *Buffer) Bytes() []byte { return nil }
func (b *Buffer) Free() error   { return nil }
