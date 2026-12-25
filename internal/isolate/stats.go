package isolate

import "github.com/bharathvbcr/gusset"

// AdviseMemoryLimit adjusts Go's runtime memory limit for the host process,
// incorporating both local in-process Rust allocations (via gusset.Stats) and
// remote worker Rust LiveBytes and UnifiedDeviceBytes from workers.
//
// If total < 0, it queries the current limit non-destructively. Otherwise it
// delegates to gusset.AdviseMemoryLimitWithExtra, which saturates the sum and
// enforces the 16 MiB floor.
func AdviseMemoryLimit(total int64, workers ...gusset.AllocStats) int64 {
	extra := make([]uint64, 0, len(workers)*2)
	for _, w := range workers {
		extra = append(extra, w.LiveBytes, w.UnifiedDeviceBytes)
	}
	return gusset.AdviseMemoryLimitWithExtra(total, extra...)
}
