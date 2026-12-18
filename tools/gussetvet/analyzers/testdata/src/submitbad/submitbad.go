package submitbad

import (
	"context"
	"fmt"

	"gusset"
)

func GoodWait(ctx context.Context, h *gusset.Handle, in []byte) ([]byte, error) {
	tk, err := h.Submit(ctx, in)
	if err != nil {
		return nil, err
	}
	return h.Wait(ctx, tk)
}

func GoodDiscard(ctx context.Context, h *gusset.Handle, in []byte) error {
	tk, err := h.Submit(ctx, in)
	if err != nil {
		return err
	}
	return h.Discard(tk)
}

func GoodReturnTicket(ctx context.Context, h *gusset.Handle, in []byte) (uint64, error) {
	tk, err := h.Submit(ctx, in)
	if err != nil {
		return 0, err
	}
	return tk, nil
}

func BadIgnored(ctx context.Context, h *gusset.Handle, in []byte) {
	h.Submit(ctx, in) // want "gussetsubmit: Submit ticket is ignored"
}

func BadDiscarded(ctx context.Context, h *gusset.Handle, in []byte) error {
	_, err := h.Submit(ctx, in) // want "gussetsubmit: Submit ticket is discarded"
	return err
}

func BadNeverCollected(ctx context.Context, h *gusset.Handle, in []byte) error {
	tk, err := h.Submit(ctx, in) // want "gussetsubmit: Submit ticket \"tk\" is never collected"
	if err != nil {
		return err
	}
	fmt.Println(tk)
	return nil
}
