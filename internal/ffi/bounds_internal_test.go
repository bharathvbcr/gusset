package ffi

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"
	"unsafe"
)

func TestValidateRing_RejectsMalformedOutputs(t *testing.T) {
	var owner, shared, slots byte
	valid := Ring{
		owner:    unsafe.Pointer(&owner),
		shared:   unsafe.Pointer(&shared),
		slots:    unsafe.Pointer(&slots),
		Capacity: 4,
	}
	if err := ValidateRing(valid); err != nil {
		t.Fatalf("ValidateRing rejected valid ring: %v", err)
	}

	overflowCap := uint64(1) << 63
	for overflowCap <= uint64(^uintptr(0)/RingSlotBytes) {
		t.Fatalf("expected %d to overflow uintptr/RingSlotBytes (%d)", overflowCap, uint64(^uintptr(0)/RingSlotBytes))
	}

	cases := []struct {
		name string
		ring Ring
	}{
		{
			name: "nil owner",
			ring: Ring{owner: nil, shared: valid.shared, slots: valid.slots, Capacity: 4},
		},
		{
			name: "nil shared",
			ring: Ring{owner: valid.owner, shared: nil, slots: valid.slots, Capacity: 4},
		},
		{
			name: "nil slots",
			ring: Ring{owner: valid.owner, shared: valid.shared, slots: nil, Capacity: 4},
		},
		{
			name: "zero capacity",
			ring: Ring{owner: valid.owner, shared: valid.shared, slots: valid.slots, Capacity: 0},
		},
		{
			name: "non-power-of-two capacity 3",
			ring: Ring{owner: valid.owner, shared: valid.shared, slots: valid.slots, Capacity: 3},
		},
		{
			name: "non-power-of-two capacity 6",
			ring: Ring{owner: valid.owner, shared: valid.shared, slots: valid.slots, Capacity: 6},
		},
		{
			name: "slot offset overflow capacity",
			ring: Ring{owner: valid.owner, shared: valid.shared, slots: valid.slots, Capacity: overflowCap},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRing(tc.ring)
			if err == nil {
				t.Fatalf("ValidateRing accepted %s", tc.name)
			}
			if !errors.Is(err, ErrGeneric) {
				t.Fatalf("want ErrGeneric, got %v", err)
			}
		})
	}
}

func TestTakeSlice_BoundsAndNilGuards(t *testing.T) {
	payload := []byte("hello")
	ptr := unsafe.Pointer(&payload[0])

	t.Run("empty nil pointer is valid", func(t *testing.T) {
		got, err := takeSlice(nil, 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			t.Fatalf("want nil slice, got %v", got)
		}
	})

	t.Run("empty non-nil pointer is valid", func(t *testing.T) {
		got, err := takeSlice(ptr, 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			t.Fatalf("want nil slice, got %v", got)
		}
	})

	t.Run("non-empty valid slice", func(t *testing.T) {
		got, err := takeSlice(ptr, uint64(len(payload)))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("got %q, want %q", got, payload)
		}
	})

	t.Run("non-zero length with nil pointer", func(t *testing.T) {
		got, err := takeSlice(nil, 1)
		if err == nil {
			t.Fatal("takeSlice accepted nil pointer with non-zero length")
		}
		if got != nil {
			t.Fatalf("want nil slice on error, got %v", got)
		}
		if !errors.Is(err, ErrGeneric) {
			t.Fatalf("want ErrGeneric, got %v", err)
		}
	})

	t.Run("length exceeding math.MaxInt", func(t *testing.T) {
		got, err := takeSlice(ptr, uint64(math.MaxInt)+1)
		if err == nil {
			t.Fatal("takeSlice accepted length > math.MaxInt")
		}
		if got != nil {
			t.Fatalf("want nil slice on error, got %v", got)
		}
		if !errors.Is(err, ErrGeneric) {
			t.Fatalf("want ErrGeneric, got %v", err)
		}
	})

	t.Run("max uint64 length", func(t *testing.T) {
		got, err := takeSlice(ptr, math.MaxUint64)
		if err == nil {
			t.Fatal("takeSlice accepted math.MaxUint64 length")
		}
		if got != nil {
			t.Fatalf("want nil slice on error, got %v", got)
		}
		if !errors.Is(err, ErrGeneric) {
			t.Fatalf("want ErrGeneric, got %v", err)
		}
	})
}

func TestBufAlloc_Guards(t *testing.T) {
	for _, length := range []int{0, -1, math.MinInt} {
		id, slice, err := BufAlloc(Handle{}, length)
		if err == nil {
			t.Fatalf("BufAlloc(Handle{}, %d) succeeded", length)
		}
		if id != 0 || slice != nil {
			t.Fatalf("BufAlloc(Handle{}, %d) returned non-zero outputs (%d, %v)", length, id, slice)
		}
		if !errors.Is(err, ErrBadArg) {
			t.Fatalf("BufAlloc(Handle{}, %d): want ErrBadArg, got %v", length, err)
		}
		if !strings.Contains(err.Error(), "greater than zero") {
			t.Fatalf("BufAlloc(Handle{}, %d): want error containing %q, got %q", length, "greater than zero", err.Error())
		}
	}

	t.Run("nil pointer after allocation fails closed", func(t *testing.T) {
		got, err := bufAllocSlice(nil, 64)
		if err == nil {
			t.Fatal("bufAllocSlice accepted nil pointer")
		}
		if got != nil {
			t.Fatalf("want nil slice on error, got %v", got)
		}
		if !errors.Is(err, ErrGeneric) {
			t.Fatalf("want ErrGeneric, got %v", err)
		}
	})

	t.Run("non-positive length in helper returns ErrBadArg", func(t *testing.T) {
		var b [4]byte
		got, err := bufAllocSlice(unsafe.Pointer(&b[0]), 0)
		if err == nil {
			t.Fatal("bufAllocSlice accepted length 0")
		}
		if got != nil {
			t.Fatalf("want nil slice on error, got %v", got)
		}
		if !errors.Is(err, ErrBadArg) || !strings.Contains(err.Error(), "greater than zero") {
			t.Fatalf("want ErrBadArg containing 'greater than zero', got %v", err)
		}
	})

	t.Run("valid slice", func(t *testing.T) {
		buf := []byte{1, 2, 3, 4}
		got, err := bufAllocSlice(unsafe.Pointer(&buf[0]), len(buf))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, buf) {
			t.Fatalf("got %v, want %v", got, buf)
		}
	})
}
