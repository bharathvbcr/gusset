--------------------------- MODULE RingWakeTokens ---------------------------
(*
 * Formal model of Gusset's completion-ring wake-token handshake between
 * Handle::complete_tracked (completion.rs), Ring::{take_waiter, note_failed_wake}
 * (ring.rs), and ticketReader::{next, waitRing, reconcileFailedWakes}
 * (ticket_reader.go).
 *
 * RingShared.waiting is modeled as:
 *   - waitingBit (bit 0): 1 while reader is announcing/parked, 0 otherwise
 *   - failedWakes (bits 1..31): count of failed wake-token pipe writes
 *
 * Invariants verified:
 *   - NoLostWake (Dekker property): if the reader is parked while a ring
 *     completion is ready, a wake token is in the pipe, a worker wake write
 *     is in flight, or the pipe is broken.
 *   - TokensOwedNonNegative: tokensOwed never goes negative.
 *
 * Liveness verified:
 *   - TokensOwedEventuallyBalanced: once all jobs and wake writes settle,
 *     tokensOwed returns to 0 (no permanent drift or readNow spin).
 *)

EXTENDS Naturals

CONSTANTS CAPACITY, MAX_JOBS

VARIABLES
    jobsRemaining,
    ringCount,
    waitingBit,
    failedWakes,
    inFlightWakes,
    pipeTokens,
    bufTokens,
    tokensOwed,
    pipeBroken,
    readerState

vars == <<jobsRemaining, ringCount, waitingBit, failedWakes, inFlightWakes,
          pipeTokens, bufTokens, tokensOwed, pipeBroken, readerState>>

ReaderStates == {"Loop", "Announced", "Parked", "AfterPark", "Exited"}

MaxTokens == MAX_JOBS + 2

Init ==
    /\ jobsRemaining = MAX_JOBS
    /\ ringCount = 0
    /\ waitingBit = 0
    /\ failedWakes = 0
    /\ inFlightWakes = 0
    /\ pipeTokens = 0
    /\ bufTokens = 0
    /\ tokensOwed = 0
    /\ pipeBroken = FALSE
    /\ readerState = "Loop"

(* Worker publishes a completion into the ring and checks Ring::take_waiter(). *)
WorkerPublish ==
    /\ jobsRemaining > 0
    /\ ringCount < CAPACITY
    /\ jobsRemaining' = jobsRemaining - 1
    /\ ringCount' = ringCount + 1
    /\ IF waitingBit = 1
       THEN /\ waitingBit' = 0
            /\ inFlightWakes' = inFlightWakes + 1
       ELSE UNCHANGED <<waitingBit, inFlightWakes>>
    /\ UNCHANGED <<failedWakes, pipeTokens, bufTokens, tokensOwed, pipeBroken, readerState>>

(* Worker's publish_completion(0) succeeds: wake token lands in the pipe. *)
WorkerWakeSucceed ==
    /\ inFlightWakes > 0
    /\ ~pipeBroken
    /\ inFlightWakes' = inFlightWakes - 1
    /\ pipeTokens' = pipeTokens + 1
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   bufTokens, tokensOwed, pipeBroken, readerState>>

(* Worker's publish_completion(0) fails (closed/EPIPE): calls Ring::note_failed_wake(). *)
WorkerWakeFail ==
    /\ inFlightWakes > 0
    /\ inFlightWakes' = inFlightWakes - 1
    /\ failedWakes' = failedWakes + 1
    /\ pipeBroken' = TRUE
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, pipeTokens,
                   bufTokens, tokensOwed, readerState>>

(* Pipe closes externally while idle or active. *)
BreakPipe ==
    /\ ~pipeBroken
    /\ pipeBroken' = TRUE
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, bufTokens, tokensOwed, readerState>>

(* Reader pops a ready ring slot in next(). *)
ReaderPopRing ==
    /\ readerState = "Loop"
    /\ ringCount > 0
    /\ ringCount' = ringCount - 1
    /\ UNCHANGED <<jobsRemaining, waitingBit, failedWakes, inFlightWakes,
                   pipeTokens, bufTokens, tokensOwed, pipeBroken, readerState>>

(* Reader parses a buffered wake token (ticket 0) in next(). *)
ReaderParseBufferedToken ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens > 0
    /\ bufTokens' = bufTokens - 1
    /\ tokensOwed' = IF tokensOwed > 0 THEN tokensOwed - 1 ELSE 0
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, pipeBroken, readerState>>

(* Reader reconciles failed wake writes from bits 1..31 in next(). *)
ReaderReconcileFailedWakes ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ tokensOwed > 0
    /\ failedWakes > 0
    /\ tokensOwed' = IF tokensOwed > failedWakes THEN tokensOwed - failedWakes ELSE 0
    /\ failedWakes' = 0
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, inFlightWakes,
                   pipeTokens, bufTokens, pipeBroken, readerState>>

(* Reader performs non-blocking fillMode(readNow) when tokensOwed > 0. *)
ReaderReadNowToken ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ tokensOwed > 0
    /\ failedWakes = 0
    /\ pipeTokens > 0
    /\ pipeTokens' = pipeTokens - 1
    /\ bufTokens' = bufTokens + 1
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, tokensOwed, pipeBroken, readerState>>

(* fillMode(readNow) sees EOF/error on a broken empty pipe and resets tokensOwed. *)
ReaderReadNowError ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ tokensOwed > 0
    /\ failedWakes = 0
    /\ pipeTokens = 0
    /\ pipeBroken
    /\ tokensOwed' = 0
    /\ readerState' = "Exited"
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, bufTokens, pipeBroken>>

(* Reader enters waitRing(): atomic.OrUint32(waiting, 1). *)
ReaderAnnounceWait ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ (tokensOwed = 0 \/ (pipeTokens = 0 /\ failedWakes = 0 /\ ~pipeBroken))
    /\ waitingBit' = 1
    /\ readerState' = "Announced"
    /\ UNCHANGED <<jobsRemaining, ringCount, failedWakes, inFlightWakes,
                   pipeTokens, bufTokens, tokensOwed, pipeBroken>>

(* Reader re-checks ringReady() before parking in fillMode(readPark). *)
ReaderCheckRingBeforePark ==
    /\ readerState = "Announced"
    /\ IF ringCount > 0
       THEN readerState' = "AfterPark"
       ELSE readerState' = "Parked"
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, bufTokens, tokensOwed, pipeBroken>>

(* Parked reader wakes from fillMode(readPark) on a wake token in the pipe. *)
ReaderWakeFromParkToken ==
    /\ readerState = "Parked"
    /\ pipeTokens > 0
    /\ pipeTokens' = pipeTokens - 1
    /\ bufTokens' = bufTokens + 1
    /\ readerState' = "AfterPark"
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, tokensOwed, pipeBroken>>

(* Parked reader wakes from fillMode(readPark) with EOF/error: clears waiting and tokensOwed. *)
ReaderWakeFromParkError ==
    /\ readerState = "Parked"
    /\ pipeTokens = 0
    /\ pipeBroken
    /\ waitingBit' = 0
    /\ failedWakes' = 0
    /\ tokensOwed' = 0
    /\ readerState' = "Exited"
    /\ UNCHANGED <<jobsRemaining, ringCount, inFlightWakes,
                   pipeTokens, bufTokens, pipeBroken>>

(* Reader finishes waitRing(): atomic.SwapUint32(waiting, 0) and reconciles tokensOwed. *)
ReaderFinishWaitRing ==
    /\ readerState = "AfterPark"
    /\ LET added == IF waitingBit = 0 THEN 1 ELSE 0
           nextOwed == tokensOwed + added
       IN tokensOwed' = IF nextOwed > failedWakes THEN nextOwed - failedWakes ELSE 0
    /\ waitingBit' = 0
    /\ failedWakes' = 0
    /\ readerState' = "Loop"
    /\ UNCHANGED <<jobsRemaining, ringCount, inFlightWakes,
                   pipeTokens, bufTokens, pipeBroken>>

Next ==
    \/ WorkerPublish
    \/ WorkerWakeSucceed
    \/ WorkerWakeFail
    \/ BreakPipe
    \/ ReaderPopRing
    \/ ReaderParseBufferedToken
    \/ ReaderReconcileFailedWakes
    \/ ReaderReadNowToken
    \/ ReaderReadNowError
    \/ ReaderAnnounceWait
    \/ ReaderCheckRingBeforePark
    \/ ReaderWakeFromParkToken
    \/ ReaderWakeFromParkError
    \/ ReaderFinishWaitRing

Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

(* --- Safety Invariants --- *)

TypeOK ==
    /\ jobsRemaining \in 0..MAX_JOBS
    /\ ringCount \in 0..CAPACITY
    /\ waitingBit \in 0..1
    /\ failedWakes \in 0..MaxTokens
    /\ inFlightWakes \in 0..MaxTokens
    /\ pipeTokens \in 0..MaxTokens
    /\ bufTokens \in 0..MaxTokens
    /\ tokensOwed \in 0..MaxTokens
    /\ pipeBroken \in BOOLEAN
    /\ readerState \in ReaderStates

NoLostWake ==
    (readerState = "Parked" /\ ringCount > 0) =>
        (pipeTokens > 0 \/ inFlightWakes > 0 \/ pipeBroken)

TokensOwedNonNegative == tokensOwed >= 0

(* --- Liveness Properties --- *)

TokensOwedEventuallyBalanced ==
    (jobsRemaining = 0 /\ ringCount = 0 /\ inFlightWakes = 0) ~> (tokensOwed = 0)

=============================================================================
