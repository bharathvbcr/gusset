package gusset

import (
	"math"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// Call outcome flags reported in [CallStats.OutcomeFlags].
const (
	// OutcomeOK indicates the job succeeded (bytes or buffer output).
	OutcomeOK uint32 = ffi.OutcomeOK
	// OutcomeErr indicates the job returned an engine or runtime error.
	OutcomeErr uint32 = ffi.OutcomeErr
	// OutcomeCancelled indicates the job was cancelled or exceeded its deadline.
	OutcomeCancelled uint32 = ffi.OutcomeCancelled
	// OutcomePanic indicates the job panicked and was caught by the worker firewall.
	OutcomePanic uint32 = ffi.OutcomePanic
	// OutcomeInline indicates the result payload travelled inline in the completion record.
	OutcomeInline uint32 = ffi.OutcomeInline
	// OutcomeTelemetryUnavailable indicates the completion arrived via the pipe
	// (ring overflow or pipe-only mode), so Rust-side QueueDelay, Exec, and
	// WorkerID were unavailable.
	OutcomeTelemetryUnavailable uint32 = ffi.OutcomeTelemetryUnavailable
)

// CallStats carries per-call stage latency attribution and outcome metadata
// delivered to a [CallObserver] registered via [WithCallObserver].
//
// All durations are relative measurements; absolute monotonic timestamps never
// cross the Go–Rust boundary.
type CallStats struct {
	// Ticket is the unique ticket id assigned to this call.
	Ticket uint64
	// Opcode is the engine dispatch opcode carried in CallHeader.reserved.
	Opcode uint32
	// WorkerID is the Rust worker id that executed the job.
	// Meaningful only when OutcomeFlags&OutcomeTelemetryUnavailable == 0.
	WorkerID uint32
	// OutcomeFlags is a bitmask of Outcome* constants describing the outcome
	// and completion delivery path.
	OutcomeFlags uint32
	// SemWait is the Go-side time spent waiting for a pool semaphore permit
	// (and uncollected-results backpressure, if configured) before submission.
	SemWait time.Duration
	// QueueDelay is the Rust-side time spent waiting in the worker queue from
	// submission until a worker dequeued the job.
	QueueDelay time.Duration
	// Exec is the Rust-side execution duration on the worker thread.
	Exec time.Duration
	// Handoff is the completion handoff duration from Rust execution finish
	// until Go observed the completion. Zero when telemetry is unavailable.
	Handoff time.Duration
	// Total is the Go-side end-to-end duration from submit entry until
	// completion observation.
	Total time.Duration
	// Err is the completion error, if any.
	Err error
}

// HandleStats is a point-in-time value snapshot of a Handle's live gauges and
// monotonic completion counters, read entirely in Go without entering Rust.
type HandleStats struct {
	// InFlight is the number of pool permits currently occupied by running or
	// uncollected-pending jobs.
	InFlight int
	// PoolSize is the configured worker pool size (semaphore capacity).
	PoolSize int
	// Uncollected is the number of completed results buffered in memory
	// waiting for Wait, WaitBuffer, or Discard.
	Uncollected int
	// Abandoned is the number of running jobs whose callers detached on
	// context cancellation/deadline or Discard.
	Abandoned int
	// BufBytes is the current live bytes charged to NewBuffer allocations on
	// this handle.
	BufBytes int64
	// Poisoned reports whether the handle has been poisoned by a caught panic.
	Poisoned bool
	// Closed reports whether Close has been called on the handle.
	Closed bool
	// Completed is the monotonic count of jobs whose completions have been
	// delivered by this handle's reader.
	Completed uint64
	// CompletedOK is the monotonic count of completed jobs that succeeded.
	CompletedOK uint64
	// CompletedErr is the monotonic count of completed jobs that failed with a
	// non-cancellation, non-panic error.
	CompletedErr uint64
	// CompletedCancelled is the monotonic count of completed jobs that ended
	// in cancellation or deadline expiry.
	CompletedCancelled uint64
	// CompletedPanic is the monotonic count of completed jobs that panicked.
	CompletedPanic uint64
}

// Stats returns a point-in-time snapshot of this handle's live gauges and
// monotonic completion counters without calling into Rust.
func (h *Handle) Stats() HandleStats {
	if h == nil || h.state == nil {
		return HandleStats{}
	}
	st := h.state.stats()
	runtime.KeepAlive(h)
	return st
}

func (s *handleState) stats() HandleStats {
	s.mu.Lock()
	st := HandleStats{
		InFlight:           len(s.sem),
		PoolSize:           cap(s.sem),
		Uncollected:        len(s.completed),
		Abandoned:          len(s.abandoned),
		BufBytes:           s.bufBytes.Load(),
		Poisoned:           s.poisoned.Load(),
		Closed:             s.closed.Load(),
		Completed:          s.completedTotal,
		CompletedOK:        s.completedOK,
		CompletedErr:       s.completedErr,
		CompletedCancelled: s.completedCancelled,
		CompletedPanic:     s.completedPanic,
	}
	s.mu.Unlock()
	return st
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

// AdviseMemoryLimitWithExtra adjusts Go's runtime memory limit based on total
// budget, Gusset's Rust live memory, and any caller-supplied extra live byte
// counts (such as heaps from R14 sealed engines whose allocators are invisible
// to Stats).
//
// Calls debug.SetMemoryLimit(max(total - (rustLive + sum(extraLiveBytes)), floor)).
// If total < 0, queries the current limit non-destructively.
//
// Overflow when summing LiveBytes and extraLiveBytes saturates at math.MaxInt64
// so the target clamps safely to the 16 MiB floor instead of wrapping.
func AdviseMemoryLimitWithExtra(total int64, extraLiveBytes ...uint64) int64 {
	if total < 0 {
		return debug.SetMemoryLimit(-1)
	}

	const floor = int64(16 * 1024 * 1024) // 16 MiB floor
	st := Stats()
	live := st.LiveBytes
	saturated := live > uint64(math.MaxInt64)
	for _, extra := range extraLiveBytes {
		if saturated {
			break
		}
		if extra > uint64(math.MaxInt64)-live {
			saturated = true
			break
		}
		live += extra
	}

	var used int64
	if saturated {
		used = math.MaxInt64
	} else {
		used = int64(live)
	}

	target := total - used
	if target < floor {
		target = floor
	}

	return debug.SetMemoryLimit(target)
}
