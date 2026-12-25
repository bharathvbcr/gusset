package gusset

import (
	"math"
	"testing"
)

func TestMemoryLimitFor(t *testing.T) {
	const (
		mib = 1 << 20
		gib = 1 << 30
	)
	for _, tc := range []struct {
		name  string
		total int64
		st    AllocStats
		extra []uint64
		want  int64
	}{
		{"rust heap", gib, AllocStats{LiveBytes: 100 * mib}, nil, gib - 100*mib},
		{"unified device memory counts", gib, AllocStats{LiveBytes: 100 * mib, DeviceLiveBytes: 300 * mib, UnifiedDeviceBytes: 250 * mib}, nil, gib - 350*mib},
		{"discrete device memory does not", gib, AllocStats{LiveBytes: 100 * mib, DeviceLiveBytes: 8 * gib}, nil, gib - 100*mib},
		{"extra counts are added", gib, AllocStats{LiveBytes: 100 * mib, UnifiedDeviceBytes: 50 * mib}, []uint64{10 * mib, 20 * mib}, gib - 180*mib},
		{"exactly the floor left", 116 * mib, AllocStats{LiveBytes: 100 * mib}, nil, 16 * mib},
		{"less than the floor left", 110 * mib, AllocStats{LiveBytes: 100 * mib}, nil, 16 * mib},
		{"zero total", 0, AllocStats{}, nil, 16 * mib},
		{"no limit in use", math.MaxInt64, AllocStats{}, nil, math.MaxInt64},
		{"saturated counters", gib, AllocStats{LiveBytes: math.MaxUint64, UnifiedDeviceBytes: math.MaxUint64}, []uint64{math.MaxUint64}, 16 * mib},
		{"a sum over uint64 does not wrap", gib, AllocStats{LiveBytes: 1 << 63, UnifiedDeviceBytes: 1 << 63}, nil, 16 * mib},
	} {
		if got := memoryLimitFor(tc.total, tc.st, tc.extra...); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}
