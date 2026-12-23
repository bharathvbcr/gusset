package ringmodel

import (
	"fmt"
	"strings"
)

// FaultKind classifies a concurrency protocol violation discovered during
// small-step schedule exploration.
type FaultKind string

const (
	// FaultLostWakeup: reader parked on an empty pipe while a published slot
	// was ready at head (fuzz_internal_test.go:L580).
	FaultLostWakeup FaultKind = "LOST_WAKEUP"

	// FaultLostCompletion: all producers finished and the reader parked/exited
	// with fewer completions delivered than expected (fuzz_internal_test.go:L581).
	FaultLostCompletion FaultKind = "LOST_COMPLETION"

	// FaultUnreadOverflow: overflow counter moved ahead of pipe records or
	// remained unread after drain (fuzz_internal_test.go:L582).
	FaultUnreadOverflow FaultKind = "UNREAD_OVERFLOW"

	// FaultTornDelivery: reader observed mismatched payload words from a slot
	// (word1 != ^word0, matching crates/gusset/src/pool/ring.rs:L298).
	FaultTornDelivery FaultKind = "TORN_DELIVERY"

	// FaultDuplicateDelivery: the same ticket was delivered more than once, or
	// ticket 0 (wake token) surfaced as a completion.
	FaultDuplicateDelivery FaultKind = "DUPLICATE_DELIVERY"

	// FaultTokenLeak: wake tokens piled up unread in a bounded pipe because
	// tokensOwed draining was skipped (ticket_reader.go:L146).
	FaultTokenLeak FaultKind = "TOKEN_LEAK"

	// FaultUseAfterClose: a cgo/Rust operation ran after HandleClose cleared
	// the handle pointer (handle.go:L309-L310, drain.go:L105).
	FaultUseAfterClose FaultKind = "USE_AFTER_CLOSE"

	// FaultPermitLeak: semaphore permits leaked, were over-released, or
	// allowed in-flight workers to exceed poolSize (I4).
	FaultPermitLeak FaultKind = "PERMIT_LEAK"

	// FaultOrphanedWaiter: a waiter remained blocked on its pending channel
	// after drainPipe exited or Close completed.
	FaultOrphanedWaiter FaultKind = "ORPHANED_WAITER"

	// FaultTakeBufferLeak: a Rust take() buffer ID was never freed.
	FaultTakeBufferLeak FaultKind = "TAKE_BUFFER_LEAK"

	// FaultDeadlock: no actor is enabled while at least one actor is not done.
	FaultDeadlock FaultKind = "DEADLOCK"
)

// TraceStep records a single atomic micro-op executed in a witness schedule.
type TraceStep struct {
	Step     int
	Actor    string
	Action   string
	Snapshot string
}

// Fault describes a concrete safety or liveness violation together with the
// exact deterministic step-by-step schedule that triggered it.
type Fault struct {
	Kind   FaultKind
	Detail string
	Trace  []TraceStep
}

// FormatWitness renders a deterministic, human-readable, replayable schedule
// trace showing each actor action and shared state snapshot.
func (f Fault) FormatWitness() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "FAULT[%s]: %s\n", f.Kind, f.Detail)
	fmt.Fprintf(&sb, "Schedule (%d steps):\n", len(f.Trace))
	for _, s := range f.Trace {
		fmt.Fprintf(&sb, "  %02d. [%-10s] %-34s | %s\n", s.Step, s.Actor, s.Action, s.Snapshot)
	}
	return sb.String()
}

// ExploreOptions configures small-step DFS schedule exploration.
type ExploreOptions struct {
	// MaxStates caps the number of state transitions explored (default 100000).
	MaxStates int
	// StopOnFirstFault stops DFS as soon as any fault is recorded. Useful for
	// fast fault-conviction witnesses; leave false for exhaustive proofs.
	StopOnFirstFault bool
}

// ExploreResult summarizes a small-step DFS exploration run.
type ExploreResult struct {
	ExploredStates     int
	UniqueStates       int
	CompletedSchedules int
	BudgetExhausted    bool
	Faults             []Fault
}

// HasFault reports whether any discovered fault matches kind.
func (r ExploreResult) HasFault(kind FaultKind) bool {
	for _, f := range r.Faults {
		if f.Kind == kind {
			return true
		}
	}
	return false
}

// FirstFault returns the first fault matching kind, if any.
func (r ExploreResult) FirstFault(kind FaultKind) (Fault, bool) {
	for _, f := range r.Faults {
		if f.Kind == kind {
			return f, true
		}
	}
	return Fault{}, false
}

// Model is the state-transition interface for a concurrent small-step protocol
// explored by Explore.
type Model interface {
	NumActors() int
	ActorName(id int) string
	Clone() Model
	CanonicalKey() string
	Enabled(actor int) bool
	Done(actor int) bool
	Step(actor int, describe bool) (action string, faults []Fault)
	CheckTerminal(allDone bool) []Fault
	Snapshot() string
}

// Explore exhaustively explores all enabled actor interleavings of initial
// using deterministic DFS with exact visited-state deduplication.
func Explore(initial Model, opts ExploreOptions) ExploreResult {
	maxStates := opts.MaxStates
	if maxStates <= 0 {
		maxStates = 100000
	}

	var res ExploreResult
	visited := make(map[string]struct{}, 1024)
	seenFaultKinds := make(map[FaultKind]bool)
	stop := false

	replayTrace := func(sched []int) []TraceStep {
		sim := initial.Clone()
		steps := make([]TraceStep, 0, len(sched))
		for i, actorID := range sched {
			action, _ := sim.Step(actorID, true)
			steps = append(steps, TraceStep{
				Step:     i + 1,
				Actor:    sim.ActorName(actorID),
				Action:   action,
				Snapshot: sim.Snapshot(),
			})
		}
		return steps
	}

	recordFaults := func(faults []Fault, sched []int) {
		for _, f := range faults {
			if seenFaultKinds[f.Kind] {
				continue
			}
			seenFaultKinds[f.Kind] = true
			f.Trace = replayTrace(sched)
			res.Faults = append(res.Faults, f)
			if opts.StopOnFirstFault {
				stop = true
				return
			}
		}
	}

	var sched []int

	var dfs func(st Model)
	dfs = func(st Model) {
		if stop {
			return
		}
		if res.ExploredStates >= maxStates {
			res.BudgetExhausted = true
			return
		}
		key := st.CanonicalKey()
		if _, seen := visited[key]; seen {
			return
		}
		visited[key] = struct{}{}
		res.UniqueStates++
		res.ExploredStates++

		n := st.NumActors()
		allDone := true
		anyEnabled := false
		for id := 0; id < n; id++ {
			if !st.Done(id) {
				allDone = false
			}
			if st.Enabled(id) {
				anyEnabled = true
			}
		}

		if allDone || !anyEnabled {
			if allDone {
				res.CompletedSchedules++
			}
			if faults := st.CheckTerminal(allDone); len(faults) > 0 {
				recordFaults(faults, sched)
			}
			return
		}

		for id := 0; id < n; id++ {
			if stop {
				return
			}
			if !st.Enabled(id) {
				continue
			}
			next := st.Clone()
			_, faults := next.Step(id, false)
			sched = append(sched, id)
			if len(faults) > 0 {
				recordFaults(faults, sched)
				if stop {
					sched = sched[:len(sched)-1]
					return
				}
			}
			dfs(next)
			sched = sched[:len(sched)-1]
		}
	}

	dfs(initial)
	return res
}
