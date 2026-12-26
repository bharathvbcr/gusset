//go:build unix

package isolate

import (
	"context"
	"encoding/binary"
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

// statsSlack is what a loaded machine may add to statsQueryTimeout. It stays
// far below the stall bounds these tests use, which is where AllocStats waited
// before it had a bound of its own.
const statsSlack = 800 * time.Millisecond

// timedStats calls AllocStats and fails if it outlasts its bound.
func timedStats(t *testing.T, p *Proc) gusset.AllocStats {
	t.Helper()
	start := time.Now()
	st := p.AllocStats()
	if took := time.Since(start); took > statsQueryTimeout+statsSlack {
		t.Fatalf("AllocStats took %v; want at most about %v", took, statsQueryTimeout)
	}
	return st
}

// freeze SIGSTOPs pid and returns the matching SIGCONT.
func freeze(t *testing.T, pid int) (thaw func()) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP(%d): %v", pid, err)
	}
	thaw = func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	t.Cleanup(thaw)
	return thaw
}

// outwaitStats calls AllocStats on a frozen worker until one call runs out its
// bound. SIGSTOP reaches the worker's threads one by one, so the first query
// may still be answered.
func outwaitStats(t *testing.T, p *Proc) gusset.AllocStats {
	t.Helper()
	// A count would not do: a fast machine fits any number of calls in before
	// the signal lands.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		start := time.Now()
		st := timedStats(t, p)
		if time.Since(start) >= statsQueryTimeout {
			return st
		}
	}
	t.Fatal("a stopped worker kept answering AllocStats")
	return gusset.AllocStats{}
}

// holdAndWaitStats allocates n bytes in the worker and waits for AllocStats to
// report them, which only an answered ping can do.
func holdAndWaitStats(t *testing.T, c Caller, stats func() gusset.AllocStats, base gusset.AllocStats, n int) {
	t.Helper()
	req := make([]byte, 5)
	req[0] = faultAllocHold
	binary.LittleEndian.PutUint32(req[1:], uint32(n))
	if _, err := c.Call(bg(t), req); err != nil {
		t.Fatalf("faultAllocHold: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := stats()
		if st.LiveBytes >= base.LiveBytes+uint64(n) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("AllocStats().LiveBytes = %d after the worker resumed; want at least %d", st.LiveBytes, base.LiveBytes+uint64(n))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func liveProc(s *Supervisor) *Proc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live.proc
}

// pingInFlight reports whether a control exchange is under way.
func pingInFlight(p *Proc) bool {
	tr := p.transport.(*pipeTransport)
	if tr.ctrlMu.TryLock() {
		tr.ctrlMu.Unlock()
		return false
	}
	return true
}

func assertSameGeneration(t *testing.T, h *supHarness, p *Proc, pid int) {
	t.Helper()
	if got := h.echo(); got != pid {
		t.Fatalf("pid %d after the pause; want the same worker %d (retire cause %q)", got, pid, p.retireReason())
	}
	if n := h.starts.Load(); n != 1 {
		t.Fatalf("starts = %d; want 1", n)
	}
}

// A worker paused for longer than statsQueryTimeout and less than StallTimeout
// is healthy: the AllocStats call that gave up must not cost it its control
// channel, and with that its life at the next heartbeat.
func TestAllocStats_TimedOutQueryDoesNotRetireThePausedWorker(t *testing.T) {
	const stall = 4 * time.Second
	h := newHarness(t, Policy{MaxRestarts: 2, Window: time.Minute, StallTimeout: stall}, nil)
	pid := h.echo()
	p := liveProc(h.s)
	holdAndWaitStats(t, h.s, h.s.AllocStats, gusset.AllocStats{}, 1<<20) // so the last figures are not zero
	base := timedStats(t, p)

	thaw := freeze(t, pid)
	if got := outwaitStats(t, p); got != base {
		t.Fatalf("AllocStats of a paused worker = %+v; want the last figures %+v", got, base)
	}
	time.Sleep(2 * statsQueryTimeout)
	thaw()

	holdAndWaitStats(t, h.s, h.s.AllocStats, base, 8<<20)
	time.Sleep(2 * heartbeatInterval(stall)) // at least one more heartbeat
	assertSameGeneration(t, h, p, pid)
}

// AllocStats keeps its own bound while a heartbeat is waiting on the pipe.
func TestAllocStats_BoundedWhileAHeartbeatIsBlocked(t *testing.T) {
	const stall = 6 * time.Second
	h := newHarness(t, Policy{MaxRestarts: 2, Window: time.Minute, StallTimeout: stall}, nil)
	pid := h.echo()
	p := liveProc(h.s)
	holdAndWaitStats(t, h.s, h.s.AllocStats, gusset.AllocStats{}, 1<<20)
	base := timedStats(t, p)

	thaw := freeze(t, pid)
	for deadline := time.Now().Add(stall / 2); !pingInFlight(p); {
		if time.Now().After(deadline) {
			t.Fatal("no heartbeat was sent to the paused worker")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := timedStats(t, p); got != base {
		t.Fatalf("AllocStats behind a blocked heartbeat = %+v; want the last figures %+v", got, base)
	}
	thaw()

	holdAndWaitStats(t, h.s, h.s.AllocStats, base, 8<<20)
	assertSameGeneration(t, h, p, pid)
}

// A bare Proc has no stall bound, so its ping waits as long as the worker is
// paused. The query still returns, a resumed worker answers again, and Close
// releases a ping that never got its answer.
func TestAllocStats_BareProcSurvivesAPauseAndCloseReleasesThePing(t *testing.T) {
	p := startWorker(t)
	pid := p.cmd.Process.Pid
	base := timedStats(t, p)

	thaw := freeze(t, pid)
	_ = outwaitStats(t, p)
	thaw()
	holdAndWaitStats(t, p, p.AllocStats, base, 8<<20)

	freeze(t, pid)
	_ = outwaitStats(t, p)
	if !pingInFlight(p) {
		t.Fatal("the unanswered ping ended with its query; the test needs one in flight")
	}
	closed := make(chan error, 1)
	go func() { closed <- p.close(2 * time.Second) }()
	select {
	case <-p.ctrlDone: // well before the close budget kills the worker
	case <-time.After(time.Second):
		t.Fatal("Close did not release the ping in flight")
	}
	if err := <-closed; err == nil {
		t.Fatal("Close of a paused worker = nil; want the kill reported")
	}
	if got := timedStats(t, p); got != (gusset.AllocStats{}) {
		t.Fatalf("AllocStats after Close = %+v; want zero", got)
	}
}

// Only a cancel frame from the host starts the wedge clock. A slow job that
// outlives its own deadline in the worker is not evidence of a wedge when
// nobody cancelled it: its ticket was discarded, or its caller still waits.
func TestHeartbeat_ExpiredJobNobodyCancelledIsNotRetired(t *testing.T) {
	const (
		stall    = 300 * time.Millisecond
		deadline = 100 * time.Millisecond
	)
	for _, tc := range []struct {
		name string
		// giveUp leaves the ticket without cancelling it, and returns a check
		// to run once the worker has outlived StallTimeout.
		giveUp func(t *testing.T, h *supHarness, id uint64) (after func())
	}{
		{"discarded", func(t *testing.T, h *supHarness, id uint64) func() {
			if err := h.s.Discard(id); err != nil {
				t.Fatalf("Discard: %v", err)
			}
			return func() {}
		}},
		{"awaited", func(t *testing.T, h *supHarness, id uint64) func() {
			done := make(chan error, 1)
			ctx := bg(t)
			go func() {
				_, err := h.s.Wait(ctx, id)
				done <- err
			}()
			return func() {
				if err := <-done; errors.Is(err, gusset.ErrPoisoned) {
					t.Errorf("Wait on the slow job = %v; want its own answer", err)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Policy{MaxRestarts: 2, Window: time.Minute, StallTimeout: stall}, nil)
			pid := h.echo()
			p := liveProc(h.s)

			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			id, err := h.s.Submit(ctx, []byte{opSlow, 200}) // 2 s, never polls
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			after := tc.giveUp(t, h, id)

			time.Sleep(deadline + 4*stall)
			if got := len(p.sem); got == 0 {
				t.Fatal("the slow job already finished or its worker is gone; it must outlive StallTimeout")
			}
			assertSameGeneration(t, h, p, pid)
			after()
		})
	}
}

// Heartbeats do not share the data pipes: a worker blocked writing a large
// response for longer than StallTimeout still answers them.
func TestHeartbeat_WorkerBlockedOnALargeResponseIsNotRetired(t *testing.T) {
	const stall = 300 * time.Millisecond
	h := newHarness(t, Policy{MaxRestarts: 2, Window: time.Minute, StallTimeout: stall}, nil)
	pid := h.echo()
	p := liveProc(h.s)

	// Two 1 MiB echoes that each take 500 ms, so neither has answered when the
	// lock below is taken.
	in := make([]byte, 1<<20)
	in[0], in[1], in[2] = opSlow, 50, opSlow
	ctx := bg(t)
	var ids [2]uint64
	for i := range ids {
		id, err := h.s.Submit(ctx, in)
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		ids[i] = id
	}

	// The reader needs p.mu to deliver the first frame, so holding it leaves
	// the second one half-written in a full pipe.
	p.mu.Lock()
	pending := 0
	for _, tk := range p.tickets {
		if tk.res == nil {
			pending++
		}
	}
	time.Sleep(500*time.Millisecond + 4*stall)
	p.mu.Unlock()
	if pending != len(ids) {
		t.Fatalf("%d tickets unanswered when the reader was stalled; want %d", pending, len(ids))
	}
	for _, id := range ids {
		if out, err := h.s.Wait(ctx, id); err != nil || len(out) != len(in) {
			t.Fatalf("Wait = %d bytes, %v; want %d", len(out), err, len(in))
		}
	}
	assertSameGeneration(t, h, p, pid)
}

// The wedge clock starts at the cancel frame, so a cancel that cannot get the
// write lock within one budget is sent when the lock frees. One permit is free
// throughout, so no other rule can see this wedge.
func TestHeartbeat_CancelDelayedByABusyPipeStillRetiresTheWedge(t *testing.T) {
	const stall = 500 * time.Millisecond
	h := newHarness(t, Policy{MaxRestarts: 2, Window: time.Minute, StallTimeout: stall}, nil)
	pid := h.echo()
	p := liveProc(h.s)

	id, err := h.s.Submit(bg(t), []byte{opSlow, 255}) // 2.55 s, never polls
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	writeMu := p.transport.(*pipeTransport).writeMu
	writeMu <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := h.s.Wait(ctx, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait = %v; want DeadlineExceeded", err)
	}
	time.Sleep(cancelSendBudget + 100*time.Millisecond)
	<-writeMu

	sent := func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.retireSent
	}
	for deadline := time.Now().Add(3 * time.Second); !sent(); {
		if time.Now().After(deadline) {
			t.Fatal("the wedged worker was never retired; its cancel frame was lost")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := p.retireReason(); got != "unresponsive" {
		t.Fatalf("retire cause = %q; want unresponsive", got)
	}
	if got := h.echo(); got == pid {
		t.Fatalf("pid %d is still serving; want a replacement", got)
	}
}
