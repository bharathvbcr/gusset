package gusset

import (
	"math"
	"runtime/debug"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// Outcome flag bits reported in [CallStats.OutcomeFlags] when
// [CallStats.TelemetryAvailable] is true.
const (
	// TelemetryOutcomeOK indicates the job succeeded with byte output.
	TelemetryOutcomeOK uint32 = ffi.TelemetryOutcomeOK
	// TelemetryOutcomeBuffer indicates the job succeeded with a Rust buffer output.
	TelemetryOutcomeBuffer uint32 = ffi.TelemetryOutcomeBuffer
	// TelemetryOutcomeErr indicates the engine or runtime returned an error.
	TelemetryOutcomeErr uint32 = ffi.TelemetryOutcomeErr
	// TelemetryOutcomePanic indicates a panic was caught by the Rust worker firewall.
	TelemetryOutcomePanic uint32 = ffi.TelemetryOutcomePanic
	// TelemetryOutcomeCancelled indicates the job was cancelled before or during execution.
	TelemetryOutcomeCancelled uint32 = ffi.TelemetryOutcomeCancelled
	// TelemetryOutcomeDeadline indicates cancellation was caused by deadline expiry.
	TelemetryOutcomeDeadline uint32 = ffi.TelemetryOutcomeDeadline
	// TelemetryOutcomeInline indicates a small result was carried inline in the ring slot.
	TelemetryOutcomeInline uint32 = ffi.TelemetryOutcomeInline
)

// CallStats carries per-call timings, Rust worker telemetry, and a live
// snapshot of per-handle gauges delivered to a [WithCallObserver] callback
// when a call completes.
type CallStats struct {
	// Ticket is the completed call's ticket identifier.
	Ticket uint64
	// Err is the call's error, or nil on success.
	Err error

	// TelemetryAvailable is true when Rust worker telemetry was read from the
	// completion ring slot. It is false on pipe overflow or pipe-only
	// completions, where Go-side timings and handle gauges are still populated.
	TelemetryAvailable bool
	// QueueDelay is the time the job spent waiting in the Rust worker queue
	// before a worker dequeued it (valid when TelemetryAvailable is true).
	QueueDelay time.Duration
	// ExecDuration is the time the Rust worker spent executing the job
	// (valid when TelemetryAvailable is true).
	ExecDuration time.Duration
	// WorkerID is the monotonic ID of the Rust worker that ran the job
	// (valid when TelemetryAvailable is true).
	WorkerID uint32
	// OutcomeFlags is the bitmask of TelemetryOutcome* flags written by the
	// Rust worker into the ring slot (valid when TelemetryAvailable is true).
	OutcomeFlags uint32

	// SemWait is the time the Go caller spent waiting to acquire a pool permit.
	SemWait time.Duration
	// TotalDuration is the end-to-end Go-side duration from submit start to
	// completion delivery.
	TotalDuration time.Duration

	// Per-handle gauge snapshot taken when the completion is delivered.
	InFlight    int
	Uncollected int
	Abandoned   int
	// BufBytes is the live buffer bytes charged against WithBufferBudget
	// (0 when no buffer budget is configured).
	BufBytes int64
	Poisoned bool
}

func nsToDuration(ns uint64) time.Duration {
	if ns > uint64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ns)
}

// AllocStats represents memory statistics exported by the Rust allocator.
type AllocStats struct {
	LiveBytes  uint64
	PeakBytes  uint64
	AllocCount uint64
}

// Stats returns the current memory allocation statistics from Rust.
//
// The figures are process-global: they count the Rust allocations of every
// handle in the process, not of one handle.
func Stats() AllocStats {
	raw := ffi.GetAllocStats()
	return AllocStats{
		LiveBytes:  raw.LiveBytes,
		PeakBytes:  raw.PeakBytes,
		AllocCount: raw.AllocCount,
	}
}

// AdviseMemoryLimit adjusts Go's runtime memory limit based on total budget and Rust live memory.
// Calls debug.SetMemoryLimit(max(total - rustLive, floor)).
// If total < 0, queries the current limit non-destructively.
//
// It returns the limit that was in force before the call, as
// debug.SetMemoryLimit does. A total of 0, or any total at or below rustLive,
// makes the target negative or zero, which is raised to the 16 MiB floor: 0
// sets a 16 MiB limit, it does not remove the limit.
//
// rustLive is what Gusset's counting allocator and its buffers report. Memory
// allocated outside that — a Metal heap, an mmap the engine made itself — is
// invisible here. Callers that park GPU or file mappings must subtract those
// themselves; this function does not grow an API to observe them.
func AdviseMemoryLimit(total int64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}

	const floor = int64(16 * 1024 * 1024) // 16 MiB floor
	st := Stats()
	var rustLive int64
	if st.LiveBytes > uint64(math.MaxInt64) {
		rustLive = math.MaxInt64
	} else {
		rustLive = int64(st.LiveBytes)
	}

	target := total - rustLive
	if target < floor {
		target = floor
	}

	return debug.SetMemoryLimit(target)
}
