package ffi

import (
	"strings"
	"testing"
	"unsafe"
)

// makeFakeRingHeader allocates a 256-byte aligned buffer representing RingShared
// with the requested capacity and slot_bytes fields populated at their ABI offsets.
func makeFakeRingHeader(capacity, slotBytes uint64) []uint64 {
	buf := make([]uint64, 32)
	base := unsafe.Pointer(&buf[0])
	*(*uint64)(unsafe.Add(base, RingOffCapacity)) = capacity
	*(*uint64)(unsafe.Add(base, RingOffSlotBytes)) = slotBytes
	return buf
}

func TestHandleRing_RejectsBadSlotBytesMismatchedAndNonPowerOfTwoCapacity(t *testing.T) {
	origAttach, origRelease := cHandleRing, cRingRelease
	t.Cleanup(func() {
		cHandleRing = origAttach
		cRingRelease = origRelease
	})

	var sentinelOwner byte
	var sentinelSlots [16]uint64

	cases := []struct {
		name        string
		headerCap   uint64
		returnedCap uint64
		slotBytes   uint64
		nilShared   bool
		nilSlots    bool
		wantSubstr  string
	}{
		{
			name:        "bad slot_bytes",
			headerCap:   4,
			returnedCap: 4,
			slotBytes:   uint64(RingSlotBytes) / 2,
			wantSubstr:  "slot_bytes",
		},
		{
			name:        "mismatched capacity",
			headerCap:   4,
			returnedCap: 8,
			slotBytes:   uint64(RingSlotBytes),
			wantSubstr:  "capacity",
		},
		{
			name:        "zero capacity",
			headerCap:   0,
			returnedCap: 0,
			slotBytes:   uint64(RingSlotBytes),
			wantSubstr:  "power of two",
		},
		{
			name:        "capacity one",
			headerCap:   1,
			returnedCap: 1,
			slotBytes:   uint64(RingSlotBytes),
			wantSubstr:  "power of two",
		},
		{
			name:        "non-power-of-two capacity 3",
			headerCap:   3,
			returnedCap: 3,
			slotBytes:   uint64(RingSlotBytes),
			wantSubstr:  "power of two",
		},
		{
			name:        "non-power-of-two capacity 6",
			headerCap:   6,
			returnedCap: 6,
			slotBytes:   uint64(RingSlotBytes),
			wantSubstr:  "power of two",
		},
		{
			name:        "nil shared pointer",
			headerCap:   4,
			returnedCap: 4,
			slotBytes:   uint64(RingSlotBytes),
			nilShared:   true,
			wantSubstr:  "null ring memory pointer",
		},
		{
			name:        "nil slots pointer",
			headerCap:   4,
			returnedCap: 4,
			slotBytes:   uint64(RingSlotBytes),
			nilSlots:    true,
			wantSubstr:  "null ring memory pointer",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			hdr := makeFakeRingHeader(tc.headerCap, tc.slotBytes)
			ownerPtr := unsafe.Pointer(&sentinelOwner)
			sharedPtr := unsafe.Pointer(&hdr[0])
			slotsPtr := unsafe.Pointer(&sentinelSlots[0])
			if tc.nilShared {
				sharedPtr = nil
			}
			if tc.nilSlots {
				slotsPtr = nil
			}

			released := 0
			var releasedOwner unsafe.Pointer
			cHandleRing = func(unsafe.Pointer) (Ring, error) {
				return Ring{
					Owner:    ownerPtr,
					Shared:   sharedPtr,
					Slots:    slotsPtr,
					Capacity: tc.returnedCap,
				}, nil
			}
			cRingRelease = func(owner unsafe.Pointer) {
				released++
				releasedOwner = owner
			}

			got, err := HandleRing(nil)
			if err == nil {
				t.Fatalf("HandleRing accepted invalid ring (%+v)", got)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSubstr)
			}
			if released != 1 || releasedOwner != ownerPtr {
				t.Fatalf("expected RingRelease called once with owner %p, got count=%d owner=%p", ownerPtr, released, releasedOwner)
			}
		})
	}
}

func TestHandleRing_AcceptsValidRingWithoutReleasing(t *testing.T) {
	origAttach, origRelease := cHandleRing, cRingRelease
	t.Cleanup(func() {
		cHandleRing = origAttach
		cRingRelease = origRelease
	})

	var sentinelOwner byte
	var sentinelSlots [16]uint64
	hdr := makeFakeRingHeader(8, uint64(RingSlotBytes))

	cHandleRing = func(unsafe.Pointer) (Ring, error) {
		return Ring{
			Owner:    unsafe.Pointer(&sentinelOwner),
			Shared:   unsafe.Pointer(&hdr[0]),
			Slots:    unsafe.Pointer(&sentinelSlots[0]),
			Capacity: 8,
		}, nil
	}
	cRingRelease = func(unsafe.Pointer) {
		t.Fatal("RingRelease must not be called on a valid ring")
	}

	r, err := HandleRing(nil)
	if err != nil {
		t.Fatalf("HandleRing rejected valid ring: %v", err)
	}
	if r.Capacity != 8 || r.Owner != unsafe.Pointer(&sentinelOwner) {
		t.Fatalf("unexpected ring returned: %+v", r)
	}
}
