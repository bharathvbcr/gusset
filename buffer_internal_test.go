package gusset

import (
	"context"
	"errors"
	"math"
	"testing"
)

func TestReserveBudget_GuardsAndOverflow(t *testing.T) {
	t.Run("negative request is rejected even without budget", func(t *testing.T) {
		s := &handleState{bufBudget: 0}
		if s.reserveBudget(-1) {
			t.Fatal("reserveBudget(-1) succeeded with unlimited budget")
		}
		s.bufBudget = 1024
		if s.reserveBudget(-1) {
			t.Fatal("reserveBudget(-1) succeeded with positive budget")
		}
		if s.reserveBudget(math.MinInt64) {
			t.Fatal("reserveBudget(math.MinInt64) succeeded")
		}
		if got := s.bufBytes.Load(); got != 0 {
			t.Fatalf("bufBytes mutated to %d after rejected negative reservations", got)
		}
	})

	t.Run("zero request succeeds without changing bufBytes", func(t *testing.T) {
		s := &handleState{bufBudget: 100}
		s.bufBytes.Store(100)
		if !s.reserveBudget(0) {
			t.Fatal("reserveBudget(0) failed at full budget")
		}
		if got := s.bufBytes.Load(); got != 100 {
			t.Fatalf("bufBytes changed from 100 to %d", got)
		}
	})

	t.Run("signed int64 addition overflow is rejected", func(t *testing.T) {
		s := &handleState{bufBudget: math.MaxInt64}
		s.bufBytes.Store(1024)
		if s.reserveBudget(math.MaxInt64) {
			t.Fatal("reserveBudget(math.MaxInt64) wrapped around and succeeded")
		}
		if got := s.bufBytes.Load(); got != 1024 {
			t.Fatalf("bufBytes corrupted to %d after overflow attempt", got)
		}

		s.bufBytes.Store(math.MaxInt64 - 10)
		if s.reserveBudget(11) {
			t.Fatal("reserveBudget(11) overflowed math.MaxInt64 and succeeded")
		}
		if !s.reserveBudget(10) {
			t.Fatal("reserveBudget(10) should fit exact remaining budget")
		}
		if got := s.bufBytes.Load(); got != math.MaxInt64 {
			t.Fatalf("bufBytes = %d, want math.MaxInt64", got)
		}
	})

	t.Run("corrupted negative or over-budget current accounting fails closed", func(t *testing.T) {
		s := &handleState{bufBudget: 100}
		s.bufBytes.Store(-1)
		if s.reserveBudget(1) {
			t.Fatal("reserveBudget succeeded when cur < 0")
		}
		s.bufBytes.Store(101)
		if s.reserveBudget(1) {
			t.Fatal("reserveBudget succeeded when cur > bufBudget")
		}
	})

	t.Run("valid in-budget reservations succeed", func(t *testing.T) {
		s := &handleState{bufBudget: 100}
		if !s.reserveBudget(60) {
			t.Fatal("reserveBudget(60) failed")
		}
		if !s.reserveBudget(40) {
			t.Fatal("reserveBudget(40) failed")
		}
		if s.reserveBudget(1) {
			t.Fatal("reserveBudget(1) exceeded budget")
		}
		if got := s.bufBytes.Load(); got != 100 {
			t.Fatalf("bufBytes = %d, want 100", got)
		}
	})
}

func TestClampUint64ToInt64(t *testing.T) {
	cases := []struct {
		in   uint64
		want int64
	}{
		{0, 0},
		{1, 1},
		{42, 42},
		{uint64(math.MaxInt64), math.MaxInt64},
		{uint64(math.MaxInt64) + 1, math.MaxInt64},
		{math.MaxUint64, math.MaxInt64},
	}
	for _, tc := range cases {
		if got := clampUint64ToInt64(tc.in); got != tc.want {
			t.Errorf("clampUint64ToInt64(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// A Submit the engine refuses leaves the buffer writable. Submit marks the
// buffer as submitted before Rust answers, and that mark must not stop Write.
func TestBufferWriteAfterRejectedSubmit(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	buf, err := h.NewBuffer(8192)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Free()

	// An id Rust never issued is refused inside ffi.Submit.
	id := buf.id
	buf.id = 1 << 40
	_, err = h.Submit(context.Background(), buf)
	buf.id = id
	if err == nil {
		t.Fatal("Submit with an unknown buffer id succeeded, want a refusal")
	}
	if !buf.sealed.Load() {
		t.Fatalf("Submit failed (%v) before reaching the engine", err)
	}

	if err := buf.Write(func(dst []byte) error { dst[0] = 0; return nil }); err != nil {
		t.Fatalf("Write after a rejected Submit = %v, want nil", err)
	}
	buf.Seal()
	if err := buf.Write(func([]byte) error { return nil }); !errors.Is(err, ErrBufferSealed) {
		t.Fatalf("Write after Seal = %v, want ErrBufferSealed", err)
	}
}
