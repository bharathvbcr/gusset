// Package remotestats aggregates Rust AllocStats snapshots reported by
// out-of-process isolated workers so gusset.Stats and gusset.AdviseMemoryLimit
// account for both local and remote live Rust allocations without adding new
// public entry points to package gusset.
package remotestats

import (
	"math"
	"sync"
	"sync/atomic"
)

// Stats mirrors gusset.AllocStats without importing package gusset.
type Stats struct {
	LiveBytes  uint64
	PeakBytes  uint64
	AllocCount uint64
}

// Source holds the latest AllocStats snapshot reported by one isolated worker.
type Source struct {
	live  atomic.Uint64
	peak  atomic.Uint64
	count atomic.Uint64
}

var (
	mu      sync.Mutex
	sources = make(map[*Source]struct{})
)

// Register adds a new worker stats source to the process-wide registry.
func Register() *Source {
	s := &Source{}
	mu.Lock()
	sources[s] = struct{}{}
	mu.Unlock()
	return s
}

// Update replaces this worker's latest AllocStats snapshot.
func (s *Source) Update(live, peak, count uint64) {
	if s == nil {
		return
	}
	s.live.Store(live)
	s.peak.Store(peak)
	s.count.Store(count)
}

// Unregister removes this worker from the registry and zeroes its counters.
func (s *Source) Unregister() {
	if s == nil {
		return
	}
	s.live.Store(0)
	s.peak.Store(0)
	s.count.Store(0)
	mu.Lock()
	delete(sources, s)
	mu.Unlock()
}

// Aggregate sums all active remote worker AllocStats snapshots using
// saturating arithmetic.
func Aggregate() Stats {
	mu.Lock()
	defer mu.Unlock()
	var out Stats
	for s := range sources {
		out.LiveBytes = AddSat(out.LiveBytes, s.live.Load())
		out.PeakBytes = AddSat(out.PeakBytes, s.peak.Load())
		out.AllocCount = AddSat(out.AllocCount, s.count.Load())
	}
	return out
}

// AddSat returns a + b, saturating at math.MaxUint64 on overflow.
func AddSat(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}
