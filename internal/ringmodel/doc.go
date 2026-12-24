// Package ringmodel provides a pure-Go small-step DFS interleaving explorer
// for Gusset's completion ring, wake-up pipe handshake, and Handle lifecycle.
//
// The explorer is modeled on GoSree's ExploreSchedules
// (internal/formal/featherweight_gosree.go): concurrent actor programs are
// lowered into atomic micro-ops, per-actor program counters and shared state
// are tracked explicitly, and all enabled interleavings are explored up to a
// configurable state budget with exact visited-state deduplication.
//
// # Model Parity
//
// Every micro-op in this package cross-references the production lines it
// models so reviewers can keep the model in sync whenever the protocol changes:
//   - Vyukov MPSC ring: crates/gusset/src/pool/ring.rs (try_publish,
//     take_waiter, note_overflow) and fuzz_internal_test.go (fzFakeRing).
//   - Completion overflow and wake token ordering:
//     crates/gusset/src/pool/completion.rs (complete).
//   - Reader loop, Dekker park handshake, overflowSeen, and tokensOwed:
//     ticket_reader.go (next, popRing, overflowPending, waitRing).
//   - Concurrent Handle lifecycle: handle.go (close, enterCgo), submit.go
//     (submitInput), wait.go (wait, claimLocked, discard, waitInternal),
//     tickets.go (collectLocked, takeUnclaimedLocked, releaseSemLocked), and
//     drain.go (drainPipe, deliver).
//
// # Memory Model Scope
//
// By default, the explorer uses sequential-consistency (SC) interleaving:
// every atomic micro-op becomes globally visible immediately. SC interleaving
// verifies atomic step orderings, CAS contention, overflow accounting, wake
// token draining, and handle lifecycle synchronization, and does NOT replace
// Miri weak-memory checks (crates/gusset/src/pool/ring.rs:L240-L242).
//
// To prove the Dekker fence in Ring::take_waiter (ring.rs:L159) and
// ticketReader.waitRing (ticket_reader.go:L226), RingConfig.StoreBuffer enables
// a 1-entry TSO store buffer per actor: release/plain stores remain buffered
// until flushed nondeterministically or forced by a SeqCst fence/swap.
package ringmodel
