package gusset

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// TestPoisonLearnedOutsideSubmitWakesParkedSubmitters covers the two paths that
// learn a handle is poisoned without going through submitInput or drainPipe: a
// spilled Call whose buffer allocation fails, and Cancel. Both must wake a
// Submit parked at the uncollected ceiling, not only mark the handle (I2).
func TestPoisonLearnedOutsideSubmitWakesParkedSubmitters(t *testing.T) {
	poisoned := &Error{Code: ErrPoisoned.Code, Msg: "injected poison"}
	for _, tc := range []struct {
		name    string
		trigger func(t *testing.T, h *Handle)
	}{
		{"spilled Call", func(t *testing.T, h *Handle) {
			orig := bufAllocFn
			bufAllocFn = func(ffi.Handle, int) (uint64, []byte, error) { return 0, nil, poisoned }
			defer func() { bufAllocFn = orig }()
			if _, err := h.Call(context.Background(), make([]byte, MaxInlineBytes+1)); !errors.Is(err, ErrPoisoned) {
				t.Fatalf("spilled Call = %v, want ErrPoisoned", err)
			}
		}},
		{"Cancel", func(t *testing.T, h *Handle) {
			orig := cancelFn
			cancelFn = func(ffi.Handle, uint64) error { return poisoned }
			defer func() { cancelFn = orig }()
			const live = 1 << 40 // never issued here; registered so Cancel reaches Rust
			h.state.mu.Lock()
			h.state.semTickets[live] = struct{}{}
			h.state.mu.Unlock()
			err := h.Cancel(live)
			h.state.mu.Lock()
			delete(h.state.semTickets, live)
			h.state.mu.Unlock()
			if !errors.Is(err, ErrPoisoned) {
				t.Fatalf("Cancel = %v, want ErrPoisoned", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := Open(WithPoolSize(1), WithMaxUncollected(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer h.Close()
			if _, err := h.Submit(context.Background(), []byte{0, 1}); err != nil {
				t.Fatalf("Submit: %v", err)
			}
			eventually(t, "first completion stored uncollected", func() bool {
				h.state.mu.Lock()
				defer h.state.mu.Unlock()
				return len(h.state.completed) == 1 && len(h.state.sem) == 0
			})
			done := make(chan error, 1)
			go func() {
				_, err := h.Submit(context.Background(), []byte{0, 2})
				done <- err
			}()
			time.Sleep(50 * time.Millisecond)
			tc.trigger(t, h)
			select {
			case err := <-done:
				if !errors.Is(err, ErrPoisoned) {
					t.Fatalf("parked Submit = %v, want ErrPoisoned", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("parked Submit was not woken by the poison")
			}
		})
	}
}
