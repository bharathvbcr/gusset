-------------------------- MODULE SubmitBackpressure --------------------------
(*
 * Formal model of Gusset's submitInput semaphore and maxUncollected
 * backpressure protocol (submit.go, handle.go, tickets.go).
 *
 * Invariants verified:
 *   - PermitsBounded: 0 <= permitsHeld <= POOL_SIZE.
 *   - NoPermitHeldWhileBlockedOnUncollected: a submitter parked at the
 *     maxUncollected ceiling never holds a s.sem permit.
 *
 * Liveness verified:
 *   - StopWakesAllSubmitters: handle close or poison wakes every submitter
 *     (whether waiting on s.sem or blocked on maxUncollected).
 *   - BlockedSubmitterEventuallyWakes: under fair Wait/Discard or stop,
 *     no submitter stays permanently blocked on maxUncollected.
 *)

EXTENDS Naturals, FiniteSets

CONSTANTS Submitters, POOL_SIZE, MAX_UNCOLLECTED

VARIABLES
    permitsHeld,
    completed,
    closed,
    poisoned,
    stopSignaled,
    uncollectedNotified,
    pc

vars == <<permitsHeld, completed, closed, poisoned, stopSignaled,
          uncollectedNotified, pc>>

PCStates == {"Start", "HasPermit", "BlockedUncollected", "Submitted",
             "ReturnedClosed", "ReturnedPoisoned"}

Init ==
    /\ permitsHeld = 0
    /\ completed = 0
    /\ closed = FALSE
    /\ poisoned = FALSE
    /\ stopSignaled = FALSE
    /\ uncollectedNotified = FALSE
    /\ pc = [s \in Submitters |-> "Start"]

(* Submitter acquires a s.sem permit while handle is open and healthy. *)
AcquirePermit(s) ==
    /\ pc[s] = "Start"
    /\ ~stopSignaled
    /\ permitsHeld < POOL_SIZE
    /\ permitsHeld' = permitsHeld + 1
    /\ pc' = [pc EXCEPT ![s] = "HasPermit"]
    /\ UNCHANGED <<completed, closed, poisoned, stopSignaled, uncollectedNotified>>

(* Submitter at Start wakes immediately on stopCh (close or poison). *)
AbortAtStart(s) ==
    /\ pc[s] = "Start"
    /\ stopSignaled
    /\ pc' = [pc EXCEPT ![s] = IF closed THEN "ReturnedClosed" ELSE "ReturnedPoisoned"]
    /\ UNCHANGED <<permitsHeld, completed, closed, poisoned, stopSignaled, uncollectedNotified>>

(* Submitter holding a permit checks stop state and maxUncollected ceiling.
   If at ceiling, it RELEASES s.sem before entering BlockedUncollected. *)
CheckCeiling(s) ==
    /\ pc[s] = "HasPermit"
    /\ IF closed
       THEN /\ permitsHeld' = permitsHeld - 1
            /\ pc' = [pc EXCEPT ![s] = "ReturnedClosed"]
            /\ UNCHANGED <<completed, closed, poisoned, stopSignaled, uncollectedNotified>>
       ELSE IF poisoned
       THEN /\ permitsHeld' = permitsHeld - 1
            /\ pc' = [pc EXCEPT ![s] = "ReturnedPoisoned"]
            /\ UNCHANGED <<completed, closed, poisoned, stopSignaled, uncollectedNotified>>
       ELSE IF completed < MAX_UNCOLLECTED
       THEN /\ pc' = [pc EXCEPT ![s] = "Submitted"]
            /\ uncollectedNotified' = (uncollectedNotified \/ (completed + 1 < MAX_UNCOLLECTED))
            /\ UNCHANGED <<permitsHeld, completed, closed, poisoned, stopSignaled>>
       ELSE /\ permitsHeld' = permitsHeld - 1
            /\ pc' = [pc EXCEPT ![s] = "BlockedUncollected"]
            /\ UNCHANGED <<completed, closed, poisoned, stopSignaled, uncollectedNotified>>

(* Worker finishes a submitted job without a waiter: releases permit and stores result. *)
CompleteUncollected(s) ==
    /\ pc[s] = "Submitted"
    /\ permitsHeld' = permitsHeld - 1
    /\ completed' = completed + 1
    /\ pc' = [pc EXCEPT ![s] = "Start"]
    /\ UNCHANGED <<closed, poisoned, stopSignaled, uncollectedNotified>>

(* Submitter blocked on maxUncollected wakes on stopCh or uncollectedCh. *)
WakeUncollected(s) ==
    /\ pc[s] = "BlockedUncollected"
    /\ IF closed
       THEN /\ pc' = [pc EXCEPT ![s] = "ReturnedClosed"]
            /\ UNCHANGED <<permitsHeld, completed, closed, poisoned, stopSignaled, uncollectedNotified>>
       ELSE IF poisoned
       THEN /\ pc' = [pc EXCEPT ![s] = "ReturnedPoisoned"]
            /\ UNCHANGED <<permitsHeld, completed, closed, poisoned, stopSignaled, uncollectedNotified>>
       ELSE /\ (uncollectedNotified \/ completed < MAX_UNCOLLECTED)
            /\ uncollectedNotified' = FALSE
            /\ pc' = [pc EXCEPT ![s] = "Start"]
            /\ UNCHANGED <<permitsHeld, completed, closed, poisoned, stopSignaled>>

(* Wait or Discard consumes one completed result and notifies uncollectedCh. *)
CollectOne ==
    /\ completed > 0
    /\ completed' = completed - 1
    /\ uncollectedNotified' = TRUE
    /\ UNCHANGED <<permitsHeld, closed, poisoned, stopSignaled, pc>>

PoisonHandle ==
    /\ ~poisoned
    /\ ~closed
    /\ poisoned' = TRUE
    /\ stopSignaled' = TRUE
    /\ UNCHANGED <<permitsHeld, completed, closed, uncollectedNotified, pc>>

CloseHandle ==
    /\ ~closed
    /\ closed' = TRUE
    /\ stopSignaled' = TRUE
    /\ UNCHANGED <<permitsHeld, completed, poisoned, uncollectedNotified, pc>>

Next ==
    \/ CollectOne
    \/ PoisonHandle
    \/ CloseHandle
    \/ \E s \in Submitters :
        \/ AcquirePermit(s)
        \/ AbortAtStart(s)
        \/ CheckCeiling(s)
        \/ CompleteUncollected(s)
        \/ WakeUncollected(s)

Spec ==
    /\ Init
    /\ [][Next]_vars
    /\ WF_vars(CollectOne)
    /\ \A s \in Submitters :
        /\ WF_vars(AbortAtStart(s))
        /\ WF_vars(CheckCeiling(s))
        /\ WF_vars(CompleteUncollected(s))
        /\ SF_vars(WakeUncollected(s))

(* --- Safety Invariants --- *)

TypeOK ==
    /\ permitsHeld \in 0..POOL_SIZE
    /\ completed \in 0..(MAX_UNCOLLECTED + POOL_SIZE)
    /\ closed \in BOOLEAN
    /\ poisoned \in BOOLEAN
    /\ stopSignaled \in BOOLEAN
    /\ uncollectedNotified \in BOOLEAN
    /\ pc \in [Submitters -> PCStates]

PermitsBounded == permitsHeld >= 0 /\ permitsHeld <= POOL_SIZE

PermitHolders == {s \in Submitters : pc[s] \in {"HasPermit", "Submitted"}}

NoPermitHeldWhileBlockedOnUncollected ==
    /\ permitsHeld = Cardinality(PermitHolders)
    /\ \A s \in Submitters : pc[s] = "BlockedUncollected" => s \notin PermitHolders

(* --- Liveness Properties --- *)

StopWakesAllSubmitters ==
    (closed \/ poisoned) ~>
        (\A s \in Submitters : pc[s] \in {"ReturnedClosed", "ReturnedPoisoned"})

BlockedSubmitterEventuallyWakes ==
    \A s \in Submitters : (pc[s] = "BlockedUncollected") ~> (pc[s] # "BlockedUncollected")

=============================================================================
