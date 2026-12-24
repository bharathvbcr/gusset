package ffi

import (
	"errors"
	"math"
	"testing"
	"unsafe"
)

func TestTake_RejectsOverflowAndNilPointerOutput(t *testing.T) {
	origTake := cTake
	t.Cleanup(func() { cTake = origTake })

	t.Run("length exceeding math.MaxInt", func(t *testing.T) {
		var dummy byte
		cTake = func(unsafe.Pointer, uint64) (uint64, unsafe.Pointer, uint64, error) {
			return 7, unsafe.Pointer(&dummy), uint64(math.MaxInt) + 1, nil
		}
		bufID, slice, err := Take(Handle{}, 1)
		if !errors.Is(err, ErrGeneric) {
			t.Fatalf("got (%d, %v, %v), want ErrGeneric", bufID, slice, err)
		}
		if bufID != 0 || slice != nil {
			t.Fatalf("expected zero bufID and nil slice on error, got (%d, %v)", bufID, slice)
		}
	})

	t.Run("non-zero length with nil pointer", func(t *testing.T) {
		cTake = func(unsafe.Pointer, uint64) (uint64, unsafe.Pointer, uint64, error) {
			return 9, nil, 16, nil
		}
		bufID, slice, err := Take(Handle{}, 2)
		if !errors.Is(err, ErrGeneric) {
			t.Fatalf("got (%d, %v, %v), want ErrGeneric", bufID, slice, err)
		}
		if bufID != 0 || slice != nil {
			t.Fatalf("expected zero bufID and nil slice on error, got (%d, %v)", bufID, slice)
		}
	})

	t.Run("zero length preserves nil slice and nil error", func(t *testing.T) {
		cTake = func(unsafe.Pointer, uint64) (uint64, unsafe.Pointer, uint64, error) {
			return 11, nil, 0, nil
		}
		bufID, slice, err := Take(Handle{}, 3)
		if err != nil || bufID != 11 || slice != nil {
			t.Fatalf("got (%d, %v, %v), want (11, nil, nil)", bufID, slice, err)
		}
	})
}

func TestBufAlloc_RejectsNonPositiveLengthAndNilPointer(t *testing.T) {
	origBufAlloc := cBufAlloc
	t.Cleanup(func() { cBufAlloc = origBufAlloc })

	for _, length := range []int{0, -1, math.MinInt} {
		called := false
		cBufAlloc = func(unsafe.Pointer, int) (uint64, unsafe.Pointer, error) {
			called = true
			return 1, nil, nil
		}
		id, slice, err := BufAlloc(Handle{}, length)
		if called {
			t.Fatalf("BufAlloc(%d) entered Rust instead of rejecting non-positive length", length)
		}
		if !errors.Is(err, ErrBadArg) {
			t.Fatalf("BufAlloc(%d): got (%d, %v, %v), want ErrBadArg", length, id, slice, err)
		}
		if id != 0 || slice != nil {
			t.Fatalf("BufAlloc(%d): expected zero id and nil slice, got (%d, %v)", length, id, slice)
		}
	}

	t.Run("nil pointer on FFI_OK", func(t *testing.T) {
		cBufAlloc = func(unsafe.Pointer, int) (uint64, unsafe.Pointer, error) {
			return 42, nil, nil
		}
		id, slice, err := BufAlloc(Handle{}, 64)
		if !errors.Is(err, ErrGeneric) {
			t.Fatalf("got (%d, %v, %v), want ErrGeneric", id, slice, err)
		}
		if id != 0 || slice != nil {
			t.Fatalf("expected zero id and nil slice on error, got (%d, %v)", id, slice)
		}
	})
}

func TestHandleRing_RejectsInvalidMetadataAndReleasesOwner(t *testing.T) {
	origHandleRing, origRelease := cHandleRing, ringRelease
	t.Cleanup(func() {
		cHandleRing = origHandleRing
		ringRelease = origRelease
	})

	var ownerMarker, sharedMarker, slotsMarker byte
	validOwner := unsafe.Pointer(&ownerMarker)
	validShared := unsafe.Pointer(&sharedMarker)
	validSlots := unsafe.Pointer(&slotsMarker)

	cases := []struct {
		name        string
		ring        Ring
		wantRelease bool
	}{
		{
			name:        "nil owner",
			ring:        Ring{owner: nil, shared: validShared, slots: validSlots, Capacity: 4},
			wantRelease: false,
		},
		{
			name:        "nil shared",
			ring:        Ring{owner: validOwner, shared: nil, slots: validSlots, Capacity: 4},
			wantRelease: true,
		},
		{
			name:        "nil slots",
			ring:        Ring{owner: validOwner, shared: validShared, slots: nil, Capacity: 4},
			wantRelease: true,
		},
		{
			name:        "zero capacity",
			ring:        Ring{owner: validOwner, shared: validShared, slots: validSlots, Capacity: 0},
			wantRelease: true,
		},
		{
			name:        "non-power-of-two capacity",
			ring:        Ring{owner: validOwner, shared: validShared, slots: validSlots, Capacity: 3},
			wantRelease: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var released unsafe.Pointer
			releaseCalls := 0
			cHandleRing = func(unsafe.Pointer) (Ring, error) {
				return tc.ring, nil
			}
			ringRelease = func(owner unsafe.Pointer) {
				releaseCalls++
				released = owner
			}

			got, err := HandleRing(Handle{})
			if !errors.Is(err, ErrGeneric) {
				t.Fatalf("got (%+v, %v), want ErrGeneric", got, err)
			}
			if got != (Ring{}) {
				t.Fatalf("expected zero Ring on error, got %+v", got)
			}
			if tc.wantRelease {
				if releaseCalls != 1 || released != tc.ring.owner {
					t.Fatalf("expected ringRelease(%p) once, got %d calls (%p)", tc.ring.owner, releaseCalls, released)
				}
			} else if releaseCalls != 0 {
				t.Fatalf("expected no ringRelease when owner is nil, got %d calls", releaseCalls)
			}
		})
	}
}

func TestDrainLogs_ClampsOutOfRangeCounts(t *testing.T) {
	origDrain := cDrainLogs
	t.Cleanup(func() { cDrainLogs = origDrain })

	buf := make([]byte, 32)
	for _, tc := range []struct {
		name    string
		written uint64
		want    int
	}{
		{"within bounds", 12, 12},
		{"exact length", 32, 32},
		{"exceeds length", 64, 32},
		{"max uint64 overflow", ^uint64(0), 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cDrainLogs = func([]byte) uint64 { return tc.written }
			if got := DrainLogs(buf); got != tc.want {
				t.Fatalf("DrainLogs returned %d, want %d", got, tc.want)
			}
		})
	}
}

func TestInit_ClampsNegativeDrainCount(t *testing.T) {
	origInit, origDrain := cInit, drainLogs
	t.Cleanup(func() { cInit, drainLogs = origInit, origDrain })

	cInit = func() int { return FFI_ERR }
	drainLogs = func([]byte) int { return -5 }

	err := Init()
	var e *Error
	if !errors.As(err, &e) || e.Code != FFI_ERR || e.Msg != "initialization failed" {
		t.Fatalf("got %v, want constant message with FFI_ERR", err)
	}
}
