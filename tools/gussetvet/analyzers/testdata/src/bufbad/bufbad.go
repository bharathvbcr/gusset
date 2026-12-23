package bufbad

import (
	"bytes"
	"context"

	"gusset"
)

func SafeBytesBuffer() []byte {
	var b bytes.Buffer
	b.WriteString("hello")
	return b.Bytes()
}

func SafeCopyOut(h *gusset.Handle) ([]byte, error) {
	b, err := h.NewBuffer(64)
	if err != nil {
		return nil, err
	}
	defer b.Free()
	out := append([]byte(nil), b.Bytes()...)
	return out, nil
}

func SafeSubmitThenWaitThenWrite(ctx context.Context, h *gusset.Handle) error {
	b, err := h.NewBuffer(64)
	if err != nil {
		return err
	}
	defer b.Free()
	s := b.Bytes()
	s[0] = 1
	tk, err := h.Submit(ctx, b)
	if err != nil {
		return err
	}
	_, err = h.Wait(ctx, tk)
	if err != nil {
		return err
	}
	s[0] = 2
	return nil
}

func SafeEarlyReturnAndSwitchFree(h *gusset.Handle) (byte, error) {
	b, err := h.NewBuffer(64)
	if err != nil {
		return 0, err
	}
	raw := b.Bytes()
	if len(raw) < 2 {
		_ = b.Free()
		return 0, nil
	}
	switch raw[0] {
	case 1:
		v := raw[1]
		_ = b.Free()
		return v, nil
	case 2:
		v := raw[1]
		_ = b.Free()
		return v, nil
	default:
		_ = b.Free()
		return 0, nil
	}
}

func BadUseAfterFree(h *gusset.Handle) byte {
	b, _ := h.NewBuffer(64)
	s := b.Bytes()
	_ = b.Free()
	return s[0] // want "gussetbuf: slice from Buffer.Bytes\\(\\) used after Buffer.Free\\(\\)"
}

func BadBytesAfterFree(h *gusset.Handle) {
	b, _ := h.NewBuffer(64)
	_ = b.Free()
	_ = b.Bytes() // want "gussetbuf: Buffer.Bytes\\(\\) called after Buffer.Free\\(\\)"
}

func BadReturnAfterDeferFree(h *gusset.Handle) []byte {
	b, _ := h.NewBuffer(64)
	defer b.Free()
	return b.Bytes() // want "gussetbuf: returning slice from Buffer.Bytes\\(\\) after Buffer is freed"
}

func BadReturnDropsBuffer(h *gusset.Handle) []byte {
	b, _ := h.NewBuffer(64)
	return b.Bytes() // want "gussetbuf: returning Buffer.Bytes\\(\\) without returning \\*Buffer allows GC to reclaim Rust memory"
}

func BadWriteWhileInFlight(ctx context.Context, h *gusset.Handle) {
	b, _ := h.NewBuffer(64)
	defer b.Free()
	s := b.Bytes()
	tk, _ := h.Submit(ctx, b)
	s[0] = 42          // want "gussetbuf: writing to Buffer.Bytes\\(\\) while Buffer is in flight from Submit"
	copy(s, []byte{1}) // want "gussetbuf: writing to Buffer.Bytes\\(\\) while Buffer is in flight from Submit"
	_, _ = h.Wait(ctx, tk)
}
