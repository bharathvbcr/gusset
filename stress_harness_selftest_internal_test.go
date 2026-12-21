package gusset

import (
	"fmt"
	"strings"
	"testing"
)

func newCleanHandleState() *handleState {
	const poolSize = 4
	freeSlots := make(chan int, poolSize)
	for i := range poolSize {
		freeSlots <- i
	}
	return &handleState{
		slots:     make([]callSlot, poolSize),
		freeSlots: freeSlots,
		completed: make(map[uint64]callResult),
		takeIDs:   make(map[uint64]uint64),
	}
}

func newCleanHammerSnapshot() hammerPostSnapshot {
	return hammerPostSnapshot{
		handles:        []*handleState{newCleanHandleState()},
		goroutines:     12,
		baseGoroutines: 12,
		liveBytes:      1024,
		baseLiveBytes:  1024,
		liveSlack:      512 << 10,
		peakThreads:    16,
		threadBound:    32,
		unexpected:     0,
	}
}

// TestStressHarness_PostChaosInvariantsRejectPlantedFaults feeds clean and
// fault-injected post-chaos snapshots into verifyHammerPostInvariants and
// requires a specific problem for every injected invariant violation.
func TestStressHarness_PostChaosInvariantsRejectPlantedFaults(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*hammerPostSnapshot)
		want   []string // required substrings in returned problems; empty means 0 problems
	}{
		{
			name:   "clean snapshot passes",
			mutate: func(*hammerPostSnapshot) {},
		},
		{
			name: "leaked pool permit",
			mutate: func(s *hammerPostSnapshot) {
				<-s.handles[0].freeSlots
			},
			want: []string{"pool permits still held after Close (I4)"},
		},
		{
			name: "leaked active slot (submitted)",
			mutate: func(s *hammerPostSnapshot) {
				s.handles[0].slots[0].stateGen.Store(makeStateGen(1, slotSubmitted))
			},
			want: []string{"bookkeeping left behind", "activeSlots 1"},
		},
		{
			name: "leaked active slot (waiting)",
			mutate: func(s *hammerPostSnapshot) {
				s.handles[0].slots[1].stateGen.Store(makeStateGen(1, slotWaiting))
			},
			want: []string{"bookkeeping left behind", "activeSlots 1"},
		},
		{
			name: "leaked completed result",
			mutate: func(s *hammerPostSnapshot) {
				s.handles[0].completed[3] = callResult{data: []byte("ok")}
			},
			want: []string{"bookkeeping left behind", "completed 1"},
		},
		{
			name: "leaked active slot (abandoned)",
			mutate: func(s *hammerPostSnapshot) {
				s.handles[0].slots[2].stateGen.Store(makeStateGen(1, slotAbandoned))
			},
			want: []string{"bookkeeping left behind", "activeSlots 1"},
		},
		{
			name: "leaked takeIDs buffer",
			mutate: func(s *hammerPostSnapshot) {
				s.handles[0].takeIDs[5] = 99
			},
			want: []string{"bookkeeping left behind", "takeIDs 1"},
		},
		{
			name: "leaked buffer budget charge",
			mutate: func(s *hammerPostSnapshot) {
				s.handles[0].bufBytes.Store(4096)
			},
			want: []string{"buffer budget charge 4096"},
		},
		{
			name: "goroutine leak",
			mutate: func(s *hammerPostSnapshot) {
				s.goroutines = s.baseGoroutines + 2
			},
			want: []string{"goroutines: 14 after, 12 before"},
		},
		{
			name: "Rust live bytes leak",
			mutate: func(s *hammerPostSnapshot) {
				s.liveBytes = s.baseLiveBytes + s.liveSlack + 1
			},
			want: []string{"Rust live bytes", "leaked"},
		},
		{
			name: "peak Go threads exceeds bound",
			mutate: func(s *hammerPostSnapshot) {
				s.peakThreads = s.threadBound + 1
			},
			want: []string{"peak Go threads", "exceeds bound", "R11"},
		},
		{
			name: "unexpected outcomes",
			mutate: func(s *hammerPostSnapshot) {
				s.unexpected = 3
			},
			want: []string{"3 unexpected outcomes"},
		},
		{
			name: "multiple simultaneous faults are all reported",
			mutate: func(s *hammerPostSnapshot) {
				<-s.handles[0].freeSlots
				s.handles[0].bufBytes.Store(64)
				s.goroutines = s.baseGoroutines + 1
				s.unexpected = 1
			},
			want: []string{
				"pool permits still held after Close (I4)",
				"buffer budget charge 64",
				"goroutines:",
				"1 unexpected outcomes",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := newCleanHammerSnapshot()
			tc.mutate(&snap)
			problems := verifyHammerPostInvariants(snap)
			if len(tc.want) == 0 {
				if len(problems) != 0 {
					t.Fatalf("want no problems, got %q", problems)
				}
				return
			}
			joined := strings.Join(problems, "\n")
			for _, sub := range tc.want {
				if !strings.Contains(joined, sub) {
					t.Errorf("want problem containing %q, got %q", sub, problems)
				}
			}
		})
	}
}

type fakeStressReporter struct {
	helpers int
	logs    []string
	errs    []string
}

func (r *fakeStressReporter) Helper() { r.helpers++ }

func (r *fakeStressReporter) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

func (r *fakeStressReporter) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// Compile-time check that *testing.T satisfies stressReporter.
var _ stressReporter = (*testing.T)(nil)

// TestStressHarness_EchoVerifyRejectsCorruptedPayload proves that the hammer's
// echo verifier catches single-byte corruption, truncation, and trailing
// bytes (from #153).
func TestStressHarness_EchoVerifyRejectsCorruptedPayload(t *testing.T) {
	want := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	cases := []struct {
		name    string
		got     []byte
		wantErr string
	}{
		{"identical payload", []byte{0, 1, 2, 3, 4, 5, 6, 7}, ""},
		{"flipped byte", []byte{0, 1, 2, 0xff, 4, 5, 6, 7}, "first diff at 3"},
		{"truncated payload", []byte{0, 1, 2, 3}, "got 4 bytes, want 8"},
		{"extra trailing byte", []byte{0, 1, 2, 3, 4, 5, 6, 7, 8}, "got 9 bytes, want 8"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := checkEchoPayload(opEcho, tc.got, want)
			if tc.wantErr == "" {
				if msg != "" {
					t.Fatalf("want no error, got %q", msg)
				}
				return
			}
			if !strings.Contains(msg, tc.wantErr) {
				t.Fatalf("checkEchoPayload = %q, want substring %q", msg, tc.wantErr)
			}
		})
	}
}

// TestStressHarness_KnownHoleLedger verifies bidirectional known-hole tracking:
// active holes log with no error, stale holes fail once fixed, and every hole
// record must carry both a non-empty id and a non-empty reason.
func TestStressHarness_KnownHoleLedger(t *testing.T) {
	cases := []struct {
		name       string
		id         string
		reason     string
		present    bool
		wantLogSub string
		wantErrSub string
	}{
		{
			name:       "active hole with reason logs without error",
			id:         "HOLE-001",
			reason:     "ring overflow retry spikes under GOGC=1",
			present:    true,
			wantLogSub: "KNOWN HOLE HOLE-001 (still present): ring overflow retry spikes under GOGC=1",
		},
		{
			name:       "fixed hole fails with Errorf so stale record is removed",
			id:         "HOLE-001",
			reason:     "ring overflow retry spikes under GOGC=1",
			present:    false,
			wantErrSub: "KNOWN HOLE HOLE-001 appears fixed",
		},
		{
			name:       "active hole with empty reason is rejected",
			id:         "HOLE-002",
			reason:     "",
			present:    true,
			wantErrSub: "requires a non-empty reason",
		},
		{
			name:       "active hole with whitespace reason is rejected",
			id:         "HOLE-002",
			reason:     "   \t\n ",
			present:    true,
			wantErrSub: "requires a non-empty reason",
		},
		{
			name:       "fixed hole with empty reason is rejected",
			id:         "HOLE-003",
			reason:     "",
			present:    false,
			wantErrSub: "requires a non-empty reason",
		},
		{
			name:       "missing hole id is rejected",
			id:         "   ",
			reason:     "some explanation",
			present:    true,
			wantErrSub: "requires a non-empty id",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := &fakeStressReporter{}
			stressKnownHole(rep, tc.id, tc.reason, tc.present)
			if rep.helpers == 0 {
				t.Errorf("stressKnownHole did not call t.Helper()")
			}
			if tc.wantErrSub == "" {
				if len(rep.errs) != 0 {
					t.Fatalf("want no errors, got %q", rep.errs)
				}
			} else {
				if len(rep.errs) == 0 || !strings.Contains(strings.Join(rep.errs, "\n"), tc.wantErrSub) {
					t.Fatalf("want error containing %q, got %q", tc.wantErrSub, rep.errs)
				}
			}
			if tc.wantLogSub != "" {
				if len(rep.logs) == 0 || !strings.Contains(strings.Join(rep.logs, "\n"), tc.wantLogSub) {
					t.Fatalf("want log containing %q, got %q", tc.wantLogSub, rep.logs)
				}
			}
		})
	}
}
