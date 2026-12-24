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
	// TelemetryOutcomeDeadline indicates the engine saw the deadline expire. A
	// waiting caller also cancels the job when its context expires; if that
	// arrives first, only TelemetryOutcomeCancelled is set.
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
	// WorkerID is the ID of the Rust worker that ran the job. A respawned
	// worker gets a new one (valid when TelemetryAvailable is true).
	WorkerID uint32
	// OutcomeFlags is the bitmask of TelemetryOutcome* flags written by the
	// Rust worker into the ring slot (valid when TelemetryAvailable is true).
	OutcomeFlags uint32

	// SemWait is the time the submitter waited to be admitted: for a free
	// worker, and under WithMaxUncollected for results to be collected.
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

// AllocStats is the process's memory outside the Go heap, as Rust reports it.
type AllocStats struct {
	// LiveBytes is allocated now on the Rust heap, Gusset buffers included.
	LiveBytes uint64
	// PeakBytes is the highest LiveBytes since the process started.
	PeakBytes uint64
	// AllocCount is the number of allocations made.
	AllocCount uint64
	// DeviceLiveBytes is live in device memory, which no allocator sees. It is
	// what the engine's set_external_memory_hook reports, and 0 without one.
	DeviceLiveBytes uint64
	// UnifiedDeviceBytes is the part of DeviceLiveBytes that shares physical
	// RAM with the host (Apple Silicon, integrated GPUs).
	UnifiedDeviceBytes uint64
}

// Stats returns the current memory statistics from Rust.
//
// The figures are process-global: they count the memory of every handle in the
// process, not of one handle.
func Stats() AllocStats {
	return AllocStats(ffi.GetAllocStats())
}

func clampUint64ToInt64(v uint64) int64 {
	if v > uint64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(v)
}

// memoryLimitFor is total less the RAM in use outside the Go heap: the Rust
// heap, unified device memory and extra. Discrete device memory takes no host
// RAM. The sum saturates, and the result is never below 16 MiB.
func memoryLimitFor(total int64, st AllocStats, extra ...uint64) int64 {
	const floor = 16 * 1024 * 1024
	left := total
	for _, used := range append([]uint64{st.LiveBytes, st.UnifiedDeviceBytes}, extra...) {
		if left < floor || used > uint64(left-floor) {
			return floor
		}
		left -= int64(used)
	}
	return max(left, floor)
}

// AdviseMemoryLimit sets Go's runtime memory limit to what is left of total
// once the RAM Rust and its engines hold is taken off:
// debug.SetMemoryLimit(max(total - (rustLive + unifiedDevice), floor)).
// If total < 0, queries the current limit non-destructively.
//
// It returns the limit that was in force before the call, as
// debug.SetMemoryLimit does. A total of 0, or any total at or below what is
// held, is raised to the 16 MiB floor: 0 sets a 16 MiB limit, it does not
// remove the limit.
//
// rustLive is what Gusset's counting allocator and its buffers report.
// unifiedDevice is AllocStats.UnifiedDeviceBytes, which is 0 unless an engine
// installed set_external_memory_hook. Any other memory, such as an mmap the
// engine made itself, is invisible here: subtract it from total, or pass it to
// [AdviseMemoryLimitWithExtra].
func AdviseMemoryLimit(total int64) int64 {
	return AdviseMemoryLimitWithExtra(total)
}

// AdviseMemoryLimitWithExtra is [AdviseMemoryLimit] with further live byte
// counts taken off total, such as the heaps of R14 sealed engines, whose
// allocators Stats does not see. Do not pass bytes the external memory hook
// already reports as unified.
//
// The sum saturates, so an oversized count gives the 16 MiB floor.
func AdviseMemoryLimitWithExtra(total int64, extraLiveBytes ...uint64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}
	return debug.SetMemoryLimit(memoryLimitFor(total, Stats(), extraLiveBytes...))
}
