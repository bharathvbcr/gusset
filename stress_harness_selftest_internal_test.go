package gusset

import (
	"fmt"
	"strings"
	"testing"
)

func cleanHandleState() *handleState {
	return &handleState{
		sem:        make(chan struct{}, 4),
		semTickets: make(map[uint64]struct{}),
		pending:    make(map[uint64]chan callResult),
		completed:  make(map[uint64]callResult),
		abandoned:  make(map[uint64]struct{}),
		takeIDs:    make(map[uint64]uint64),
	}
}

func cleanPostChaosSnapshot() postChaosSnapshot {
	return postChaosSnapshot{
		states:         []*handleState{cleanHandleState()},
		goroutines:     12,
		baseGoroutines: 12,
		liveBytes:      1024,
		baseLiveBytes:  1024,
		liveSlack:      512 << 10,
		maxThreads:     8,
		threadBound:    32,
	}
}

// TestStressHarness_PostChaosInvariantsRejectPlantedFaults feeds synthetic
// invariant violations into checkPostChaosInvariants and requires a diagnostic
// for every fault class. Without this self-test, a broken oracle could pass
// every Hammer run silently.
func TestStressHarness_PostChaosInvariantsRejectPlantedFaults(t *testing.T) {
	t.Run("clean snapshot passes", func(t *testing.T) {
		if problems := checkPostChaosInvariants(cleanPostChaosSnapshot()); len(problems) != 0 {
			t.Fatalf("want no problems on clean snapshot, got %q", problems)
		}
	})

	cases := []struct {
		name   string
		mutate func(*postChaosSnapshot)
		want   string
	}{
		{
			name: "held pool permit in sem",
			mutate: func(s *postChaosSnapshot) {
				s.states[0].sem <- struct{}{}
			},
			want: "pool permits still held",
		},
		{
			name: "non-empty semTickets map",
			mutate: func(s *postChaosSnapshot) {
				s.states[0].semTickets[42] = struct{}{}
			},
			want: "semTickets 1",
		},
		{
			name: "non-empty pending map",
			mutate: func(s *postChaosSnapshot) {
				s.states[0].pending[7] = make(chan callResult, 1)
			},
			want: "pending 1",
		},
		{
			name: "non-empty completed map",
			mutate: func(s *postChaosSnapshot) {
				s.states[0].completed[9] = callResult{data: []byte{1}}
			},
			want: "completed 1",
		},
		{
			name: "non-empty abandoned map",
			mutate: func(s *postChaosSnapshot) {
				s.states[0].abandoned[11] = struct{}{}
			},
			want: "abandoned 1",
		},
		{
			name: "non-empty takeIDs map",
			mutate: func(s *postChaosSnapshot) {
				s.states[0].takeIDs[13] = 99
			},
			want: "takeIDs 1",
		},
		{
			name: "non-zero bufBytes",
			mutate: func(s *postChaosSnapshot) {
				s.states[0].bufBytes.Store(4096)
			},
			want: "buffer budget charge 4096",
		},
		{
			name: "goroutine leak",
			mutate: func(s *postChaosSnapshot) {
				s.goroutines = s.baseGoroutines + 1
			},
			want: "goroutines:",
		},
		{
			name: "Rust LiveBytes leak",
			mutate: func(s *postChaosSnapshot) {
				s.liveBytes = s.baseLiveBytes + s.liveSlack + 1
			},
			want: "Rust live bytes",
		},
		{
			name: "exceeded Threads() bound",
			mutate: func(s *postChaosSnapshot) {
				s.maxThreads = s.threadBound + 1
			},
			want: "peak Go threads",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := cleanPostChaosSnapshot()
			tc.mutate(&snap)
			problems := checkPostChaosInvariants(snap)
			var matched bool
			for _, p := range problems {
				if strings.Contains(p, tc.want) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("want problem containing %q, got %q", tc.want, problems)
			}
		})
	}
}

// TestStressHarness_EchoVerifyRejectsCorruptedPayload proves that the hammer's
// echo verifier catches single-byte corruption, truncation, and trailing bytes.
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

type recordingHoleReporter struct {
	logs []string
	errs []string
}

func (r *recordingHoleReporter) Helper() {}
func (r *recordingHoleReporter) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}
func (r *recordingHoleReporter) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// TestStressHarness_KnownHoleLedger verifies bidirectional known-hole tracking:
// holes without an explicit reason are rejected, active holes with a reason log
// cleanly, and a tracked hole that disappears fails with Errorf.
func TestStressHarness_KnownHoleLedger(t *testing.T) {
	t.Run("active hole with reason logs without error", func(t *testing.T) {
		var rep recordingHoleReporter
		stressKnownHole(&rep, "HOLE-1", "worker thread still parks on slow drain", true)
		if len(rep.errs) != 0 {
			t.Fatalf("want no errors for active hole with reason, got %q", rep.errs)
		}
		if len(rep.logs) != 1 || !strings.Contains(rep.logs[0], "HOLE-1") {
			t.Fatalf("want 1 log naming HOLE-1, got %q", rep.logs)
		}
	})

	t.Run("hole without reason is rejected", func(t *testing.T) {
		for _, badReason := range []string{"", "   ", "\t\n"} {
			var rep recordingHoleReporter
			stressKnownHole(&rep, "HOLE-2", badReason, true)
			if len(rep.errs) == 0 || !strings.Contains(rep.errs[0], "without a reason") {
				t.Fatalf("reason=%q: want error rejecting missing reason, got errs=%q logs=%q", badReason, rep.errs, rep.logs)
			}
		}
	})

	t.Run("hole without id is rejected", func(t *testing.T) {
		var rep recordingHoleReporter
		stressKnownHole(&rep, "   ", "valid reason", true)
		if len(rep.errs) == 0 || !strings.Contains(rep.errs[0], "empty id") {
			t.Fatalf("want error rejecting empty id, got errs=%q logs=%q", rep.errs, rep.logs)
		}
	})

	t.Run("disappeared hole fails with Errorf", func(t *testing.T) {
		var rep recordingHoleReporter
		stressKnownHole(&rep, "HOLE-3", "old allocator spike", false)
		if len(rep.errs) != 1 || !strings.Contains(rep.errs[0], "appears fixed") {
			t.Fatalf("want Errorf noting HOLE-3 appears fixed, got errs=%q logs=%q", rep.errs, rep.logs)
		}
	})
}
