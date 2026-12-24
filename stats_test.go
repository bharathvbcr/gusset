package gusset_test

import (
	"math"
	"runtime/debug"
	"testing"

	"github.com/bharathvbcr/gusset"
)

func TestAdviseMemoryLimitWithExtra(t *testing.T) {
	const floor = int64(16 * 1024 * 1024)
	orig := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(orig) })

	t.Run("negative total queries without modifying", func(t *testing.T) {
		want := int64(200 * 1024 * 1024)
		debug.SetMemoryLimit(want)
		if got := gusset.AdviseMemoryLimitWithExtra(-1, 64*1024*1024); got != want {
			t.Fatalf("AdviseMemoryLimitWithExtra(-1, ...) = %d, want %d", got, want)
		}
		if cur := debug.SetMemoryLimit(-1); cur != want {
			t.Fatalf("limit changed to %d on negative query, want %d", cur, want)
		}
	})

	t.Run("subtracts extra live bytes from total", func(t *testing.T) {
		total := int64(256 * 1024 * 1024)
		extraA := uint64(32 * 1024 * 1024)
		extraB := uint64(16 * 1024 * 1024)

		before := gusset.Stats().LiveBytes
		gusset.AdviseMemoryLimitWithExtra(total, extraA, extraB)
		after := gusset.Stats().LiveBytes
		applied := debug.SetMemoryLimit(-1)

		maxExpected := total - int64(extraA+extraB)
		if applied > maxExpected {
			t.Fatalf("applied limit %d exceeds total - extras (%d) (rustLive before=%d after=%d)",
				applied, maxExpected, before, after)
		}
		if applied < floor {
			t.Fatalf("applied limit %d is below 16 MiB floor (%d)", applied, floor)
		}
	})

	t.Run("clamps at 16 MiB floor", func(t *testing.T) {
		cases := []struct {
			name   string
			total  int64
			extras []uint64
		}{
			{"zero total", 0, nil},
			{"total below floor", 8 * 1024 * 1024, nil},
			{"extras exceed total", 64 * 1024 * 1024, []uint64{128 * 1024 * 1024}},
			{"extras leave less than floor", 64 * 1024 * 1024, []uint64{30 * 1024 * 1024, 30 * 1024 * 1024}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gusset.AdviseMemoryLimitWithExtra(tc.total, tc.extras...)
				if got := debug.SetMemoryLimit(-1); got != floor {
					t.Fatalf("applied limit = %d, want 16 MiB floor (%d)", got, floor)
				}
			})
		}
	})

	t.Run("handles uint64 overflow safely", func(t *testing.T) {
		cases := []struct {
			name   string
			total  int64
			extras []uint64
		}{
			{"single MaxUint64", math.MaxInt64, []uint64{math.MaxUint64}},
			{"single MaxInt64+1", math.MaxInt64, []uint64{uint64(math.MaxInt64) + 1}},
			{"sum overflows uint64", 512 * 1024 * 1024, []uint64{math.MaxUint64 - 10, 100}},
			{"sum overflows int64", 512 * 1024 * 1024, []uint64{uint64(math.MaxInt64) - 10, 100}},
			{"multiple huge values", 512 * 1024 * 1024, []uint64{1 << 62, 1 << 62, 1 << 62}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gusset.AdviseMemoryLimitWithExtra(tc.total, tc.extras...)
				if got := debug.SetMemoryLimit(-1); got != floor {
					t.Fatalf("overflow case %s: applied limit = %d, want 16 MiB floor (%d)", tc.name, got, floor)
				}
			})
		}
	})
}
