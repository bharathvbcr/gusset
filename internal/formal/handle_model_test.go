package formal_test

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/internal/formal"
)

func TestModelPoolSizeValidation(t *testing.T) {
	for _, bad := range []int{-1, 0, formal.MaxPoolSize + 1} {
		if m, cls := formal.NewModel(bad); cls != formal.ErrBadArg || m != nil {
			t.Fatalf("NewModel(%d) = (%v, %s), want (nil, ErrBadArg)", bad, m, cls)
		}
	}
	m, cls := formal.NewModel(4)
	if cls != formal.ErrOK || m == nil {
		t.Fatalf("NewModel(4) = (%v, %s), want OK", m, cls)
	}
	if err := m.CheckInvariants(); err != nil {
		t.Fatalf("CheckInvariants: %v", err)
	}
}

func TestModelPermitBoundsAndDiscardCancel(t *testing.T) {
	m, _ := formal.NewModel(2)

	t1, cls := m.Submit(8, formal.Outcome{Class: formal.ErrOK, Data: []byte("a")}, false)
	if cls != formal.ErrOK {
		t.Fatalf("Submit 1: %s", cls)
	}
	t2, cls := m.Submit(8, formal.Outcome{Class: formal.ErrOK, Data: []byte("b")}, false)
	if cls != formal.ErrOK {
		t.Fatalf("Submit 2: %s", cls)
	}
	if m.HeldPermits != 2 {
		t.Fatalf("HeldPermits = %d, want 2", m.HeldPermits)
	}

	// Discard on a running ticket retires it immediately, but permit stays held until Complete (I4).
	if cls := m.Discard(t1); cls != formal.ErrOK {
		t.Fatalf("Discard(t1) = %s, want OK", cls)
	}
	if m.HeldPermits != 2 {
		t.Fatalf("HeldPermits after Discard of running ticket = %d, want 2", m.HeldPermits)
	}
	if _, cls := m.Wait(t1); cls != formal.ErrUnknownTicket {
		t.Fatalf("Wait(discarded t1) = %s, want ErrUnknownTicket", cls)
	}

	// Cancel on a running ticket also retires it and holds permit until Complete.
	if _, cls := m.Cancel(t2, false); cls != formal.ErrCanceled {
		t.Fatalf("Cancel(t2) = %s, want ErrCanceled", cls)
	}
	if m.HeldPermits != 2 {
		t.Fatalf("HeldPermits after Cancel of running ticket = %d, want 2", m.HeldPermits)
	}

	// Worker finishes both abandoned tickets -> permits return to 0.
	m.DrainAbandoned()
	if m.HeldPermits != 0 {
		t.Fatalf("HeldPermits after DrainAbandoned = %d, want 0", m.HeldPermits)
	}
	if err := m.CheckInvariants(); err != nil {
		t.Fatalf("CheckInvariants: %v", err)
	}
}

func TestModelPanicPoisoningAndClosedPrecedence(t *testing.T) {
	m, _ := formal.NewModel(2)

	// Submit one normal job and complete it before poison.
	tOK, cls := m.Submit(4, formal.Outcome{Class: formal.ErrOK, Data: []byte("ok")}, false)
	if cls != formal.ErrOK {
		t.Fatalf("Submit ok: %s", cls)
	}
	if err := m.Complete(tOK); err != nil {
		t.Fatalf("Complete(tOK): %v", err)
	}
	if m.HeldPermits != 0 {
		t.Fatalf("completed uncollected ticket should release permit, got %d", m.HeldPermits)
	}

	// Submit a panicking job and Wait for it -> latches Poisoned (I2).
	tPanic, cls := m.Submit(1, formal.Outcome{Class: formal.ErrPanic}, false)
	if cls != formal.ErrOK {
		t.Fatalf("Submit panic: %s", cls)
	}
	if _, cls := m.Wait(tPanic); cls != formal.ErrPanic {
		t.Fatalf("Wait(tPanic) = %s, want ErrPanic", cls)
	}
	if !m.Poisoned {
		t.Fatal("handle must be poisoned after ErrPanic")
	}

	// Poisoned handle refuses Submit and NewBuffer with ErrPoisoned.
	if _, cls := m.Submit(4, formal.Outcome{Class: formal.ErrOK}, false); cls != formal.ErrPoisoned {
		t.Fatalf("Submit after poison = %s, want ErrPoisoned", cls)
	}
	if _, cls := m.NewBuffer(64); cls != formal.ErrPoisoned {
		t.Fatalf("NewBuffer after poison = %s, want ErrPoisoned", cls)
	}

	// Already-completed result is still collectible on a poisoned handle.
	out, cls := m.Wait(tOK)
	if cls != formal.ErrOK || string(out.Data) != "ok" {
		t.Fatalf("Wait(tOK) after poison = (%q, %s), want (\"ok\", OK)", out.Data, cls)
	}

	// Close transitions Poisoned -> Closed, and Closed takes precedence over Poisoned.
	if cls := m.Close(); cls != formal.ErrOK {
		t.Fatalf("Close = %s, want OK", cls)
	}
	if _, cls := m.Submit(4, formal.Outcome{Class: formal.ErrOK}, false); cls != formal.ErrClosed {
		t.Fatalf("Submit after Close = %s, want ErrClosed", cls)
	}
	if _, cls := m.NewBuffer(64); cls != formal.ErrClosed {
		t.Fatalf("NewBuffer after Close = %s, want ErrClosed", cls)
	}
	if err := m.CheckInvariants(); err != nil {
		t.Fatalf("CheckInvariants: %v", err)
	}
}

func TestModelBufferOwnershipAndBounds(t *testing.T) {
	m, _ := formal.NewModel(2)

	if _, cls := m.NewBuffer(0); cls != formal.ErrBadArg {
		t.Fatalf("NewBuffer(0) = %s, want ErrBadArg", cls)
	}
	if _, cls := m.NewBuffer(formal.MaxBufferBytes + 1); cls != formal.ErrBadArg {
		t.Fatalf("NewBuffer(Max+1) = %s, want ErrBadArg", cls)
	}

	b1, cls := m.NewBuffer(1024)
	if cls != formal.ErrOK {
		t.Fatalf("NewBuffer(1024) = %s", cls)
	}
	_, cls = m.NewBuffer(2048)
	if cls != formal.ErrOK {
		t.Fatalf("NewBuffer(2048) = %s", cls)
	}
	if m.LiveBytes != 3072 {
		t.Fatalf("LiveBytes = %d, want 3072", m.LiveBytes)
	}

	// Idempotent free.
	if cls := m.FreeBuffer(b1); cls != formal.ErrOK {
		t.Fatalf("FreeBuffer(b1) = %s", cls)
	}
	if cls := m.FreeBuffer(b1); cls != formal.ErrOK {
		t.Fatalf("second FreeBuffer(b1) = %s", cls)
	}
	if m.LiveBytes != 2048 {
		t.Fatalf("LiveBytes = %d, want 2048", m.LiveBytes)
	}

	// Close reclaims remaining buffers.
	m.Close()
	if m.LiveBytes != 0 {
		t.Fatalf("LiveBytes after Close = %d, want 0", m.LiveBytes)
	}
	if err := m.CheckInvariants(); err != nil {
		t.Fatalf("CheckInvariants: %v", err)
	}
}

func TestModelWorkerGenerationRetirement(t *testing.T) {
	m, _ := formal.NewModel(2)

	tDone, _ := m.Submit(4, formal.Outcome{Class: formal.ErrOK, Data: []byte("saved")}, false)
	if err := m.Complete(tDone); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	tInFlight, _ := m.Submit(4, formal.Outcome{Class: formal.ErrOK, Data: []byte("lost")}, false)

	// Worker dies (specs/002): generation retires, in-flight ticket fails with ErrPoisoned,
	// completed result stays collectible.
	m.RetireGeneration()
	if !m.WorkerDead || !m.Poisoned || m.Generation != 2 || m.HeldPermits != 0 {
		t.Fatalf("unexpected post-retire state: dead=%v poisoned=%v gen=%d permits=%d",
			m.WorkerDead, m.Poisoned, m.Generation, m.HeldPermits)
	}
	if _, cls := m.Wait(tInFlight); cls != formal.ErrPoisoned {
		t.Fatalf("Wait(in-flight after retire) = %s, want ErrPoisoned", cls)
	}
	out, cls := m.Wait(tDone)
	if cls != formal.ErrOK || string(out.Data) != "saved" {
		t.Fatalf("Wait(completed after retire) = (%q, %s), want (\"saved\", OK)", out.Data, cls)
	}
	if err := m.CheckInvariants(); err != nil {
		t.Fatalf("CheckInvariants: %v", err)
	}
}

func TestModelDetectsPlantedInvariantViolations(t *testing.T) {
	t.Run("permit leak", func(t *testing.T) {
		m, _ := formal.NewModel(2)
		m.HeldPermits = 3
		err := m.CheckInvariants()
		if err == nil || !strings.Contains(err.Error(), "I4") {
			t.Fatalf("expected I4 violation, got %v", err)
		}
	})

	t.Run("live bytes drift", func(t *testing.T) {
		m, _ := formal.NewModel(2)
		m.LiveBytes = 128
		err := m.CheckInvariants()
		if err == nil || !strings.Contains(err.Error(), "I1") {
			t.Fatalf("expected I1 violation, got %v", err)
		}
	})

	t.Run("dead worker not poisoned", func(t *testing.T) {
		m, _ := formal.NewModel(2)
		m.WorkerDead = true
		err := m.CheckInvariants()
		if err == nil || !strings.Contains(err.Error(), "I2") {
			t.Fatalf("expected I2 violation, got %v", err)
		}
	})
}
