package ffi

import (
	"strings"
	"testing"
	"unsafe"
)

func TestValidateRingHeader(t *testing.T) {
	makeHeader := func(capacity, slotBytes uint64) []byte {
		buf := make([]byte, 256)
		*(*uint64)(unsafe.Add(unsafe.Pointer(&buf[0]), RingOffCapacity)) = capacity
		*(*uint64)(unsafe.Add(unsafe.Pointer(&buf[0]), RingOffSlotBytes)) = slotBytes
		return buf
	}

	t.Run("valid", func(t *testing.T) {
		buf := makeHeader(4, uint64(RingSlotBytes))
		if err := validateRingHeader(unsafe.Pointer(&buf[0]), 4); err != nil {
			t.Fatalf("unexpected error for valid ring header: %v", err)
		}
	})

	t.Run("nil shared pointer", func(t *testing.T) {
		err := validateRingHeader(nil, 4)
		if err == nil || !strings.Contains(err.Error(), "nil") {
			t.Fatalf("want nil error, got %v", err)
		}
	})

	t.Run("slot_bytes mismatch", func(t *testing.T) {
		buf := makeHeader(4, uint64(RingSlotBytes)+64)
		err := validateRingHeader(unsafe.Pointer(&buf[0]), 4)
		if err == nil || !strings.Contains(err.Error(), "slot_bytes mismatch") {
			t.Fatalf("want slot_bytes mismatch error, got %v", err)
		}
	})

	t.Run("capacity mismatch with header", func(t *testing.T) {
		buf := makeHeader(8, uint64(RingSlotBytes))
		err := validateRingHeader(unsafe.Pointer(&buf[0]), 4)
		if err == nil || !strings.Contains(err.Error(), "capacity invalid or mismatched") {
			t.Fatalf("want capacity mismatch error, got %v", err)
		}
	})

	t.Run("zero capacity", func(t *testing.T) {
		buf := makeHeader(0, uint64(RingSlotBytes))
		err := validateRingHeader(unsafe.Pointer(&buf[0]), 0)
		if err == nil || !strings.Contains(err.Error(), "capacity invalid or mismatched") {
			t.Fatalf("want capacity invalid error, got %v", err)
		}
	})

	t.Run("non power of two capacity", func(t *testing.T) {
		buf := makeHeader(3, uint64(RingSlotBytes))
		err := validateRingHeader(unsafe.Pointer(&buf[0]), 3)
		if err == nil || !strings.Contains(err.Error(), "capacity invalid or mismatched") {
			t.Fatalf("want capacity invalid error, got %v", err)
		}
	})
}
