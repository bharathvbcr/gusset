package formal_test

import (
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/formal"
)

func hasViolation(vs []formal.InvariantViolation, want formal.InvariantKind) bool {
	for _, v := range vs {
		if v.Invariant == want {
			return true
		}
	}
	return false
}

// TestUncheckedRegimeConvictedAndContractedRegimeRestoresInvariants mirrors
// GoSree's dual-regime witness pattern: each witness demonstrates that
// omitting a documented boundary guard yields a concrete InvariantViolation
// under RegimeUnchecked, while RegimeContracted rejects the unsafe operation
// and maintains zero invariant violations.
func TestUncheckedRegimeConvictedAndContractedRegimeRestoresInvariants(t *testing.T) {
	t.Run("I2_panic_poisoning_refuses_subsequent_submit_and_alloc", func(t *testing.T) {
		// Unchecked regime: panic does not poison handle -> bypass violation.
		unchecked, _, err := formal.NewHandleModel(2, 0, formal.RegimeUnchecked)
		if err != nil {
			t.Fatal(err)
		}
		tk, _, _ := unchecked.SubmitInline(64)
		_ = unchecked.Complete(tk, formal.FFIPanic)
		if !hasViolation(unchecked.CheckInvariants(), formal.InvI2PoisonBypassed) {
			t.Fatalf("expected unchecked regime to record %s, got %+v", formal.InvI2PoisonBypassed, unchecked.CheckInvariants())
		}

		// Contracted regime: panic transitions Open -> Poisoned; Submit and AllocBuffer
		// return FFIPoisoned without entering Rust; Close transitions Poisoned -> Closed.
		m, code, err := formal.NewHandleModel(2, 0, formal.RegimeContracted)
		if err != nil || code != formal.FFIOK {
			t.Fatalf("NewHandleModel failed: code=%s err=%v", code, err)
		}
		tk, code, err = m.SubmitInline(64)
		if err != nil || code != formal.FFIOK {
			t.Fatalf("SubmitInline failed: code=%s err=%v", code, err)
		}
		if err := m.Complete(tk, formal.FFIPanic); err != nil {
			t.Fatal(err)
		}
		if m.State != formal.HandlePoisoned {
			t.Fatalf("handle state = %s, want Poisoned", m.State)
		}
		if _, code, err := m.SubmitInline(16); err == nil || code != formal.FFIPoisoned {
			t.Fatalf("SubmitInline on poisoned handle = (%s, %v), want FFIPoisoned", code, err)
		}
		if _, code, err := m.AllocBuffer(1024); err == nil || code != formal.FFIPoisoned {
			t.Fatalf("AllocBuffer on poisoned handle = (%s, %v), want FFIPoisoned", code, err)
		}
		resCode, err := m.Wait(tk)
		if err != nil || resCode != formal.FFIPanic {
			t.Fatalf("Wait on panicked ticket = (%s, %v), want (FFI_PANIC, nil)", resCode, err)
		}
		m.Close()
		if m.State != formal.HandleClosed {
			t.Fatalf("handle state after Close = %s, want Closed", m.State)
		}
		if vs := m.CheckInvariants(); len(vs) != 0 {
			t.Fatalf("contracted model had invariant violations: %+v", vs)
		}
	})

	t.Run("I4_pool_permit_bounds_and_double_wait", func(t *testing.T) {
		// Unchecked regime: submitting past pool size overflows permits; double Wait
		// releases the owner's permit.
		unchecked, _, _ := formal.NewHandleModel(1, 0, formal.RegimeUnchecked)
		t1, _, _ := unchecked.SubmitInline(8)
		_, _, _ = unchecked.SubmitInline(8)
		if !hasViolation(unchecked.CheckInvariants(), formal.InvI4PermitOverflow) {
			t.Fatalf("expected %s, got %+v", formal.InvI4PermitOverflow, unchecked.CheckInvariants())
		}
		_ = unchecked.AttachWaiter(t1)
		_ = unchecked.AttachWaiter(t1) // double wait
		if !hasViolation(unchecked.CheckInvariants(), formal.InvI4PermitUnderflow) {
			t.Fatalf("expected %s, got %+v", formal.InvI4PermitUnderflow, unchecked.CheckInvariants())
		}

		// Contracted regime: pool size strictly enforced, double Wait returns
		// ErrTicketBusy without touching the semaphore permit.
		m, _, _ := formal.NewHandleModel(2, 0, formal.RegimeContracted)
		tk1, code, err := m.SubmitInline(16)
		if err != nil || code != formal.FFIOK {
			t.Fatalf("submit 1 failed: %s %v", code, err)
		}
		tk2, code, err := m.SubmitInline(16)
		if err != nil || code != formal.FFIOK {
			t.Fatalf("submit 2 failed: %s %v", code, err)
		}
		// Third concurrent submit must be refused (poolSize = 2).
		if _, _, err := m.SubmitInline(16); err == nil {
			t.Fatal("expected 3rd concurrent submit to be refused at pool limit 2")
		}
		// Double Wait on tk1 must fail without releasing tk1's permit.
		if err := m.AttachWaiter(tk1); err != nil {
			t.Fatalf("first AttachWaiter failed: %v", err)
		}
		if err := m.AttachWaiter(tk1); err == nil {
			t.Fatal("expected second AttachWaiter to fail with ErrTicketBusy")
		}
		if m.InFlight != 2 {
			t.Fatalf("InFlight = %d after double Wait, want 2", m.InFlight)
		}
		// Complete and Wait releases permits so a new submit succeeds.
		if err := m.Complete(tk1, formal.FFIOK); err != nil {
			t.Fatal(err)
		}
		if code, err := m.Wait(tk1); err != nil || code != formal.FFIOK {
			t.Fatalf("Wait(tk1) = (%s, %v), want (FFI_OK, nil)", code, err)
		}
		if m.InFlight != 1 {
			t.Fatalf("InFlight = %d after Wait(tk1), want 1", m.InFlight)
		}
		tk3, code, err := m.SubmitInline(16)
		if err != nil || code != formal.FFIOK {
			t.Fatalf("submit 3 after permit release failed: %s %v", code, err)
		}
		_ = m.Complete(tk2, formal.FFIOK)
		_ = m.Complete(tk3, formal.FFIOK)
		_, _ = m.Wait(tk2)
		_, _ = m.Wait(tk3)
		if m.InFlight != 0 {
			t.Fatalf("InFlight = %d after draining all tickets, want 0", m.InFlight)
		}
		if vs := m.CheckInvariants(); len(vs) != 0 {
			t.Fatalf("contracted model had invariant violations: %+v", vs)
		}
	})

	t.Run("I1_buffer_ownership_cross_free_uaf_aliasing_and_budget", func(t *testing.T) {
		// Unchecked regime: cross-allocator free, UAF after Close, caller-held aliasing.
		unchecked, _, _ := formal.NewHandleModel(2, 8192, formal.RegimeUnchecked)
		b1, _, _ := unchecked.AllocBuffer(4096)
		_, _ = unchecked.EngineReturnBuffer(b1)
		if !hasViolation(unchecked.CheckInvariants(), formal.InvI1BufferAliasing) {
			t.Fatalf("expected %s, got %+v", formal.InvI1BufferAliasing, unchecked.CheckInvariants())
		}
		_, _ = unchecked.FreeBuffer(b1, formal.AllocGo)
		if !hasViolation(unchecked.CheckInvariants(), formal.InvI1CrossAllocatorFree) {
			t.Fatalf("expected %s, got %+v", formal.InvI1CrossAllocatorFree, unchecked.CheckInvariants())
		}
		_, _ = unchecked.BufferBytes(b1)
		if !hasViolation(unchecked.CheckInvariants(), formal.InvI1UseAfterFree) {
			t.Fatalf("expected %s, got %+v", formal.InvI1UseAfterFree, unchecked.CheckInvariants())
		}

		// Contracted regime: enforces allocator ownership, budget, aliasing, and UAF refusal.
		m, _, _ := formal.NewHandleModel(2, 8192, formal.RegimeContracted)
		// Invalid buffer sizes refused with FFIBadArg.
		if _, code, err := m.AllocBuffer(0); err == nil || code != formal.FFIBadArg {
			t.Fatalf("AllocBuffer(0) = (%s, %v), want FFIBadArg", code, err)
		}
		if _, code, err := m.AllocBuffer(formal.MaxBufferBytes + 1); err == nil || code != formal.FFIBadArg {
			t.Fatalf("AllocBuffer(>Max) = (%s, %v), want FFIBadArg", code, err)
		}
		// Inline input over 4 KiB refused with FFIBadArg (R16).
		if _, code, err := m.SubmitInline(formal.MaxInlineInput + 1); err == nil || code != formal.FFIBadArg {
			t.Fatalf("SubmitInline(>4096) = (%s, %v), want FFIBadArg", code, err)
		}
		b1, code, err := m.AllocBuffer(4096)
		if err != nil || code != formal.FFIOK {
			t.Fatalf("AllocBuffer(4096) failed: %s %v", code, err)
		}
		// Exceeding budget is refused.
		if _, _, err := m.AllocBuffer(4097); err == nil {
			t.Fatal("expected AllocBuffer over budget to be refused")
		}
		// Engine returning a caller-held buffer is refused.
		if _, err := m.EngineReturnBuffer(b1); err == nil {
			t.Fatal("expected EngineReturnBuffer on caller-held buffer to be refused")
		}
		// Cross-allocator free (Go freeing Rust memory) is refused.
		if code, err := m.FreeBuffer(b1, formal.AllocGo); err == nil || code != formal.FFIBadArg {
			t.Fatalf("cross-allocator FreeBuffer = (%s, %v), want FFIBadArg", code, err)
		}
		// BufferBytes succeeds while live.
		if ok, err := m.BufferBytes(b1); err != nil || !ok {
			t.Fatalf("BufferBytes on live buffer failed: %v", err)
		}
		// Matching allocator free succeeds and is idempotent.
		if code, err := m.FreeBuffer(b1, formal.AllocRust); err != nil || code != formal.FFIOK {
			t.Fatalf("FreeBuffer(AllocRust) failed: %s %v", code, err)
		}
		if code, err := m.FreeBuffer(b1, formal.AllocRust); err != nil || code != formal.FFIOK {
			t.Fatalf("idempotent second FreeBuffer failed: %s %v", code, err)
		}
		// BufferBytes after Free is refused (no UAF).
		if ok, err := m.BufferBytes(b1); err == nil || ok {
			t.Fatal("expected BufferBytes after Free to be refused")
		}
		// Buffer allocated then Handle.Close frees it and refuses BufferBytes.
		b2, _, err := m.AllocBuffer(4096)
		if err != nil {
			t.Fatal(err)
		}
		m.Close()
		if m.LiveBufBytes != 0 {
			t.Fatalf("LiveBufBytes after Close = %d, want 0", m.LiveBufBytes)
		}
		if ok, err := m.BufferBytes(b2); err == nil || ok {
			t.Fatal("expected BufferBytes after Close to be refused")
		}
		if vs := m.CheckInvariants(); len(vs) != 0 {
			t.Fatalf("contracted model had invariant violations: %+v", vs)
		}
	})

	t.Run("closed_handle_refuses_all_operations_and_close_is_idempotent", func(t *testing.T) {
		m, _, _ := formal.NewHandleModel(2, 0, formal.RegimeContracted)
		m.Close()
		m.Close() // idempotent
		if m.State != formal.HandleClosed {
			t.Fatalf("state = %s, want Closed", m.State)
		}
		if _, _, err := m.SubmitInline(8); err == nil {
			t.Fatal("SubmitInline on closed handle must fail")
		}
		if _, _, err := m.AllocBuffer(64); err == nil {
			t.Fatal("AllocBuffer on closed handle must fail")
		}
		if _, err := m.Wait(1); err == nil {
			t.Fatal("Wait on closed handle must fail")
		}
		if vs := m.CheckInvariants(); len(vs) != 0 {
			t.Fatalf("contracted model had invariant violations: %+v", vs)
		}
	})
}

// TestIsolatedWorkerGenerationRetirementAndPolicyWitnesses verifies the
// specs/002-out-of-process-isolation state machine: handshake version check,
// frame bounds, bad policy refusal, poison-on-death, stored-result survival,
// and restart budget enforcement.
func TestIsolatedWorkerGenerationRetirementAndPolicyWitnesses(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	t.Run("policy_and_frame_bounds_validation", func(t *testing.T) {
		badPolicies := []formal.IsolatePolicy{
			{},
			{MaxRestarts: -1, Window: time.Minute},
			{MaxRestarts: 3, Window: 0},
			{MaxRestarts: 3, Window: -time.Second},
			{MaxRestarts: 3, Window: time.Minute, StartTimeout: -time.Second},
			{MaxRestarts: 3, Window: time.Minute, StallTimeout: -time.Second},
		}
		for i, p := range badPolicies {
			if err := formal.ValidatePolicy(p); err == nil {
				t.Errorf("bad policy[%d] %+v was accepted", i, p)
			}
		}
		if err := formal.ValidateRequestFrame(formal.MaxRequestFrame, formal.MaxInlineInput); err != nil {
			t.Fatalf("boundary request frame rejected: %v", err)
		}
		if err := formal.ValidateRequestFrame(formal.MaxRequestFrame+1, 16); err == nil {
			t.Fatal("oversized request frame was accepted")
		}
		if err := formal.ValidateRequestFrame(1024, formal.MaxInlineInput+1); err == nil {
			t.Fatal("oversized inline input was accepted")
		}
		if err := formal.ValidateResponseFrame(formal.MaxResponseFrame); err != nil {
			t.Fatalf("boundary response frame rejected: %v", err)
		}
		if err := formal.ValidateResponseFrame(formal.MaxResponseFrame + 1); err == nil {
			t.Fatal("oversized response frame was accepted")
		}
	})

	t.Run("handshake_mismatch_and_stored_result_survival_across_death", func(t *testing.T) {
		policy := formal.IsolatePolicy{MaxRestarts: 2, Window: time.Minute}

		// Unchecked regime: accepts wrong protocol version and loses stored result on death.
		unchecked, err := formal.NewSupervisorModel(policy, t0, formal.RegimeUnchecked)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := unchecked.StartWorker(99, 2); err != nil {
			t.Fatal(err)
		}
		if !hasViolation(unchecked.CheckInvariants(), formal.InvIsolateProtocol) {
			t.Fatalf("expected %s, got %+v", formal.InvIsolateProtocol, unchecked.CheckInvariants())
		}
		storedTk, _ := unchecked.Submit(32)
		_ = unchecked.StoreResult(storedTk, formal.FFIOK)
		_, _ = unchecked.RetireOnDeath()
		_, _ = unchecked.Wait(storedTk)
		if !hasViolation(unchecked.CheckInvariants(), formal.InvIsolateStoredLost) {
			t.Fatalf("expected %s, got %+v", formal.InvIsolateStoredLost, unchecked.CheckInvariants())
		}

		// Contracted regime: refuses wrong protocol version, preserves stored results
		// across death, poisons in-flight tickets, and enforces restart budget.
		sup, err := formal.NewSupervisorModel(policy, t0, formal.RegimeContracted)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sup.StartWorker(formal.ProtocolVersion+1, 2); err == nil {
			t.Fatal("expected mismatched protocol version handshake to be refused")
		}
		gen1, err := sup.StartWorker(formal.ProtocolVersion, 2)
		if err != nil {
			t.Fatalf("StartWorker gen1 failed: %v", err)
		}

		tkStored, err := sup.Submit(64)
		if err != nil {
			t.Fatal(err)
		}
		tkInFlight, err := sup.Submit(64)
		if err != nil {
			t.Fatal(err)
		}
		// Reader stores tkStored before worker crashes.
		if err := sup.StoreResult(tkStored, formal.FFIOK); err != nil {
			t.Fatal(err)
		}

		// Worker crashes (SIGKILL/SIGABRT): gen1 retires, restart 1/2 charged.
		canReplace, err := sup.RetireOnDeath()
		if err != nil || !canReplace {
			t.Fatalf("RetireOnDeath #1 = (%v, %v), want (true, nil)", canReplace, err)
		}
		if gen1.State != formal.GenRetired {
			t.Fatalf("gen1 state = %v, want GenRetired", gen1.State)
		}

		// Pre-stored result MUST still be delivered by Wait!
		if code, err := sup.Wait(tkStored); err != nil || code != formal.FFIOK {
			t.Fatalf("Wait(tkStored) after worker death = (%s, %v), want (FFI_OK, nil)", code, err)
		}
		// In-flight ticket on retired gen1 MUST fail with FFIPoisoned!
		if code, err := sup.Wait(tkInFlight); err == nil || code != formal.FFIPoisoned {
			t.Fatalf("Wait(tkInFlight) after worker death = (%s, %v), want (FFI_POISONED, err)", code, err)
		}

		// Spawn gen2 and crash it: restart 2/2 charged.
		sup.AdvanceClock(10 * time.Second)
		if _, err := sup.StartWorker(formal.ProtocolVersion, 2); err != nil {
			t.Fatal(err)
		}
		if canReplace, err := sup.RetireOnDeath(); err != nil || !canReplace {
			t.Fatalf("RetireOnDeath #2 = (%v, %v), want (true, nil)", canReplace, err)
		}

		// Spawn gen3 and crash it inside the 1-minute window: budget (2) exhausted!
		sup.AdvanceClock(10 * time.Second)
		if _, err := sup.StartWorker(formal.ProtocolVersion, 2); err != nil {
			t.Fatal(err)
		}
		if canReplace, err := sup.RetireOnDeath(); err == nil || canReplace {
			t.Fatalf("RetireOnDeath #3 = (%v, %v), want budget exhausted error", canReplace, err)
		}

		if vs := sup.CheckInvariants(); len(vs) != 0 {
			t.Fatalf("contracted supervisor had invariant violations: %+v", vs)
		}
	})
}
