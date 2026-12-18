package gusset

import "context"

type Handle struct{}

type Buffer struct{}

func Open() (*Handle, error) { return &Handle{}, nil }

func (h *Handle) Close() error                                        { return nil }
func (h *Handle) NewBuffer(n int) (*Buffer, error)                    { return &Buffer{}, nil }
func (h *Handle) Call(ctx context.Context, in []byte) ([]byte, error) { return nil, nil }
func (h *Handle) CallBuffer(ctx context.Context, in *Buffer) (*Buffer, error) {
	return &Buffer{}, nil
}
func (h *Handle) Submit(ctx context.Context, in any) (uint64, error)      { return 1, nil }
func (h *Handle) Wait(ctx context.Context, ticket uint64) ([]byte, error) { return nil, nil }
func (h *Handle) WaitBuffer(ctx context.Context, ticket uint64) (*Buffer, error) {
	return &Buffer{}, nil
}
func (h *Handle) Discard(ticket uint64) error { return nil }

func (b *Buffer) Bytes() []byte { return nil }
func (b *Buffer) Free() error   { return nil }
