package lifetime

import (
	"context"

	"gusset"
)

func badUseAfterFree(ctx context.Context, h *gusset.Handle) byte {
	buf, err := h.NewBuffer(64)
	if err != nil {
		return 0
	}
	s := buf.Bytes()
	_ = buf.Free()
	return s[0] // want `Buffer\.Bytes\(\) slice s used after Buffer\.Free\(\)`
}

func badUseAfterClose(ctx context.Context, h *gusset.Handle) byte {
	buf, err := h.NewBuffer(64)
	if err != nil {
		return 0
	}
	defer buf.Free()
	s := buf.Bytes()
	_ = h.Close()
	return s[0] // want `Buffer\.Bytes\(\) slice s used after Handle\.Close\(\)`
}

func badEscapeDeferFree(h *gusset.Handle) []byte {
	buf, err := h.NewBuffer(64)
	if err != nil {
		return nil
	}
	defer buf.Free()
	s := buf.Bytes()
	return s // want `Buffer\.Bytes\(\) slice escapes function after Buffer\.Free\(\)`
}

func badEscapeDeferClose() []byte {
	h, err := gusset.Open()
	if err != nil {
		return nil
	}
	defer h.Close()
	buf, err := h.NewBuffer(64) // want `missing Buffer\.Free\(\) for buf`
	if err != nil {
		return nil
	}
	s := buf.Bytes()
	return s // want `Buffer\.Bytes\(\) slice escapes function after Handle\.Close\(\)`
}

func badMissingFree(h *gusset.Handle) int {
	buf, err := h.NewBuffer(64) // want `missing Buffer\.Free\(\) for buf`
	if err != nil {
		return 0
	}
	return len(buf.Bytes())
}

func badConcurrentSubmitWriteIndex(ctx context.Context, h *gusset.Handle) error {
	buf, err := h.NewBuffer(64)
	if err != nil {
		return err
	}
	defer buf.Free()
	s := buf.Bytes()
	s[0] = 1
	tk, err := h.Submit(ctx, buf)
	if err != nil {
		return err
	}
	s[0] = 2 // want `concurrent write to input Buffer buf while Submit job is in flight`
	_, err = h.Wait(ctx, tk)
	return err
}

func badConcurrentSubmitWriteCopy(ctx context.Context, h *gusset.Handle, src []byte) error {
	buf, err := h.NewBuffer(64)
	if err != nil {
		return err
	}
	defer buf.Free()
	tk, err := h.Submit(ctx, buf)
	if err != nil {
		return err
	}
	copy(buf.Bytes(), src) // want `concurrent write to input Buffer buf while Submit job is in flight`
	out, err := h.WaitBuffer(ctx, tk)
	if err != nil {
		return err
	}
	return out.Free()
}

func badConcurrentSubmitWriteGoroutine(ctx context.Context, h *gusset.Handle) error {
	buf, err := h.NewBuffer(64)
	if err != nil {
		return err
	}
	defer buf.Free()
	s := buf.Bytes()
	tk, err := h.Submit(ctx, buf)
	if err != nil {
		return err
	}
	go func() {
		s[1] = 9 // want `concurrent write to input Buffer buf while Submit job is in flight`
	}()
	_, err = h.Wait(ctx, tk)
	return err
}

func badDiscardedTicket(ctx context.Context, h *gusset.Handle) error {
	_, err := h.Submit(ctx, []byte{1}) // want `uncollected Submit ticket`
	return err
}

func badBareSubmit(ctx context.Context, h *gusset.Handle) {
	h.Submit(ctx, []byte{1}) // want `uncollected Submit ticket`
}

func badUncollectedTicketVar(ctx context.Context, h *gusset.Handle) error {
	tk, err := h.Submit(ctx, []byte{1}) // want `uncollected Submit ticket tk`
	if err != nil {
		return err
	}
	_ = tk
	return nil
}

// --- Clean positive cases (must produce zero diagnostics) ---

func goodCopyBeforeReturn(ctx context.Context, h *gusset.Handle, frame []byte) ([]byte, error) {
	in, err := h.NewBuffer(len(frame))
	if err != nil {
		return nil, err
	}
	defer in.Free()
	copy(in.Bytes(), frame)

	out, err := h.CallBuffer(ctx, in)
	if err != nil {
		return nil, err
	}
	defer out.Free()
	src := out.Bytes()
	return append([]byte(nil), src...), nil
}

func goodWriteAfterWait(ctx context.Context, h *gusset.Handle) error {
	buf, err := h.NewBuffer(64)
	if err != nil {
		return err
	}
	defer buf.Free()
	s := buf.Bytes()
	s[0] = 1
	tk, err := h.Submit(ctx, buf)
	if err != nil {
		return err
	}
	if _, err := h.Wait(ctx, tk); err != nil {
		return err
	}
	s[0] = 2 // safe: Wait has returned
	return nil
}

func goodDiscardTicket(ctx context.Context, h *gusset.Handle) error {
	tk, err := h.Submit(ctx, []byte{1})
	if err != nil {
		return err
	}
	return h.Discard(tk)
}

func goodBytesNilCheckAfterFree(h *gusset.Handle) bool {
	buf, err := h.NewBuffer(64)
	if err != nil {
		return false
	}
	_ = buf.Free()
	if b := buf.Bytes(); b != nil {
		return true
	}
	return false
}
