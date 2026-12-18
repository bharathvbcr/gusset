package isolate

import (
	"math"

	"github.com/bharathvbcr/gusset"
)

// AdviseMemoryLimit adjusts Go's runtime memory limit for the host process,
// incorporating both local in-process Rust allocations (via gusset.Stats) and
// remote worker Rust LiveBytes from workers.
//
// If total < 0, it queries the current limit non-destructively via
// gusset.AdviseMemoryLimit(total). Otherwise it subtracts the combined remote
// LiveBytes (clamped at 0 so the 16 MiB floor inside gusset.AdviseMemoryLimit
// still applies) and delegates to gusset.AdviseMemoryLimit.
func AdviseMemoryLimit(total int64, workers ...gusset.AllocStats) int64 {
	if total < 0 {
		return gusset.AdviseMemoryLimit(total)
	}
	var remoteLive uint64
	for _, w := range workers {
		if math.MaxUint64-remoteLive < w.LiveBytes {
			remoteLive = math.MaxUint64
			break
		}
		remoteLive += w.LiveBytes
	}
	var adjusted int64
	if remoteLive < uint64(total) {
		adjusted = total - int64(remoteLive)
	}
	return gusset.AdviseMemoryLimit(adjusted)
}
