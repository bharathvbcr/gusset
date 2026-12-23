package ringmodel_test

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ringmodel"
)

// TestRingFaultConviction proves that broken protocol orderings in the Vyukov
// MPSC completion ring and ticketReader wake-up handshake are deterministically
// convicted with concrete, replayable witness traces.
func TestRingFaultConviction(t *testing.T) {
	cases := []struct {
		name      string
		cfg       ringmodel.RingConfig
		wantKinds []ringmodel.FaultKind
	}{
		{
			name: "missing_waiting_recheck",
			cfg: ringmodel.RingConfig{
				Capacity:           2,
				ProducerTickets:    [][]uint64{{1}},
				PipeCap:            2,
				SkipWaitingRecheck: true,
			},
			wantKinds: []ringmodel.FaultKind{ringmodel.FaultLostWakeup},
		},
		{
			name: "omitted_dekker_fence_store_buffer",
			cfg: ringmodel.RingConfig{
				Capacity:        2,
				ProducerTickets: [][]uint64{{1}},
				PipeCap:         2,
				StoreBuffer:     true,
				OmitDekkerFence: true,
			},
			wantKinds: []ringmodel.FaultKind{ringmodel.FaultLostWakeup},
		},
		{
			name: "reordered_publish_and_waiting_load",
			cfg: ringmodel.RingConfig{
				Capacity:                     2,
				ProducerTickets:              [][]uint64{{1}},
				PipeCap:                      2,
				ReorderPublishAndWaitingLoad: true,
			},
			wantKinds: []ringmodel.FaultKind{ringmodel.FaultLostWakeup},
		},
		{
			name: "overflow_increment_before_pipe_write",
			cfg: ringmodel.RingConfig{
				Capacity:                2,
				ProducerTickets:         [][]uint64{{1}, {2}, {3}},
				PipeCap:                 3,
				OverflowBeforePipeWrite: true,
			},
			wantKinds: []ringmodel.FaultKind{ringmodel.FaultUnreadOverflow},
		},
		{
			name: "missing_tokens_owed_drain",
			cfg: ringmodel.RingConfig{
				Capacity:        2,
				ProducerTickets: [][]uint64{{1, 2, 3}},
				PipeCap:         2,
				SkipTokensOwed:  true,
			},
			wantKinds: []ringmodel.FaultKind{ringmodel.FaultTokenLeak},
		},
		{
			name: "publish_seq_before_payload",
			cfg: ringmodel.RingConfig{
				Capacity:                2,
				ProducerTickets:         [][]uint64{{1}},
				PipeCap:                 2,
				PublishSeqBeforePayload: true,
			},
			wantKinds: []ringmodel.FaultKind{ringmodel.FaultTornDelivery},
		},
		{
			name: "skip_tail_cas_multi_producer",
			cfg: ringmodel.RingConfig{
				Capacity:        2,
				ProducerTickets: [][]uint64{{1}, {2}},
				PipeCap:         2,
				SkipTailCAS:     true,
			},
			wantKinds: []ringmodel.FaultKind{
				ringmodel.FaultDuplicateDelivery,
				ringmodel.FaultLostCompletion,
				ringmodel.FaultTornDelivery,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ringmodel.Explore(ringmodel.NewRingModel(tc.cfg), ringmodel.ExploreOptions{
				MaxStates:        200000,
				StopOnFirstFault: true,
			})
			var matched *ringmodel.Fault
			for _, want := range tc.wantKinds {
				if f, ok := res.FirstFault(want); ok {
					matched = &f
					break
				}
			}
			if matched == nil {
				t.Fatalf("%s: expected one of %v, got faults=%+v (unique=%d completed=%d exhausted=%v)",
					tc.name, tc.wantKinds, res.Faults, res.UniqueStates, res.CompletedSchedules, res.BudgetExhausted)
			}
			witness := matched.FormatWitness()
			if len(matched.Trace) == 0 || !strings.Contains(witness, string(matched.Kind)) {
				t.Fatalf("%s: invalid witness:\n%s", tc.name, witness)
			}
			t.Logf("convicted %s in %d unique states:\n%s", matched.Kind, res.UniqueStates, witness)
		})
	}
}

// TestRingContractedProtocolZeroFaults exhaustively proves zero safety or
// liveness faults across 100% of reachable interleavings for the contracted
// production ring and wake-up protocol.
func TestRingContractedProtocolZeroFaults(t *testing.T) {
	cases := []struct {
		name      string
		cfg       ringmodel.RingConfig
		maxStates int
	}{
		{
			name: "multi_producer_cap2",
			cfg: ringmodel.RingConfig{
				Capacity:        2,
				ProducerTickets: [][]uint64{{1}, {2}},
				PipeCap:         2,
			},
			maxStates: 200000,
		},
		{
			name: "multi_producer_cap4",
			cfg: ringmodel.RingConfig{
				Capacity:        4,
				ProducerTickets: [][]uint64{{1, 3}, {2}},
				PipeCap:         4,
			},
			maxStates: 300000,
		},
		{
			name: "overflow_spill_3_producers_cap2",
			cfg: ringmodel.RingConfig{
				Capacity:        2,
				ProducerTickets: [][]uint64{{1}, {2}, {3}},
				PipeCap:         6,
			},
			maxStates: 500000,
		},
		{
			name: "tokens_owed_bounded_pipe_cap2",
			cfg: ringmodel.RingConfig{
				Capacity:        2,
				ProducerTickets: [][]uint64{{1, 2, 3}},
				PipeCap:         2,
			},
			maxStates: 100000,
		},
		{
			name: "dekker_fence_store_buffer_proof",
			cfg: ringmodel.RingConfig{
				Capacity:        2,
				ProducerTickets: [][]uint64{{1}, {2}},
				PipeCap:         2,
				StoreBuffer:     true,
			},
			maxStates: 300000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ringmodel.Explore(ringmodel.NewRingModel(tc.cfg), ringmodel.ExploreOptions{
				MaxStates: tc.maxStates,
			})
			if res.BudgetExhausted {
				t.Fatalf("%s: state budget exhausted at %d unique states (increase MaxStates or bound scenario)",
					tc.name, res.UniqueStates)
			}
			if res.CompletedSchedules == 0 {
				t.Fatalf("%s: vacuous exploration (0 completed schedules)", tc.name)
			}
			if len(res.Faults) != 0 {
				t.Fatalf("%s: contracted protocol exhibited fault:\n%s", tc.name, res.Faults[0].FormatWitness())
			}
			t.Logf("%s: 0 faults across %d unique states (%d completed schedules)",
				tc.name, res.UniqueStates, res.CompletedSchedules)
		})
	}
}

// TestHandleFaultConviction proves that broken Handle lifecycle orderings
// (premature Close, missing drain wake, submit/Close permit race, early
// abandon permit release, and missing drain-exit waiter wakeup) are
// deterministically convicted.
func TestHandleFaultConviction(t *testing.T) {
	cases := []struct {
		name     string
		cfg      ringmodel.HandleConfig
		wantKind ringmodel.FaultKind
	}{
		{
			name: "premature_close_before_cgo_mu",
			cfg: ringmodel.HandleConfig{
				PoolSize:                  1,
				Callers:                   []ringmodel.CallerAction{ringmodel.ActionSubmitAndWait},
				NeedsTake:                 true,
				RunClose:                  true,
				PrematureCloseBeforeCgoMu: true,
			},
			wantKind: ringmodel.FaultUseAfterClose,
		},
		{
			name: "close_skip_drain_wake",
			cfg: ringmodel.HandleConfig{
				PoolSize:           1,
				Callers:            []ringmodel.CallerAction{ringmodel.ActionSubmitAndWait},
				RunClose:           true,
				CloseSkipDrainWake: true,
			},
			wantKind: ringmodel.FaultDeadlock,
		},
		{
			name: "submit_unlock_cgo_before_sem_tickets",
			cfg: ringmodel.HandleConfig{
				PoolSize:                        1,
				Callers:                         []ringmodel.CallerAction{ringmodel.ActionSubmitOnly},
				RunClose:                        true,
				SubmitUnlockCgoBeforeSemTickets: true,
			},
			wantKind: ringmodel.FaultPermitLeak,
		},
		{
			name: "abandon_release_permit_early",
			cfg: ringmodel.HandleConfig{
				PoolSize:                  1,
				Callers:                   []ringmodel.CallerAction{ringmodel.ActionSubmitAndCancel},
				RunClose:                  false,
				AbandonReleasePermitEarly: true,
			},
			wantKind: ringmodel.FaultPermitLeak,
		},
		{
			name: "drain_exit_skip_pending_wake",
			cfg: ringmodel.HandleConfig{
				PoolSize:                 1,
				Callers:                  []ringmodel.CallerAction{ringmodel.ActionSubmitAndWait},
				RunClose:                 true,
				DrainExitSkipPendingWake: true,
			},
			wantKind: ringmodel.FaultOrphanedWaiter,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ringmodel.Explore(ringmodel.NewHandleModel(tc.cfg), ringmodel.ExploreOptions{
				MaxStates:        200000,
				StopOnFirstFault: true,
			})
			f, ok := res.FirstFault(tc.wantKind)
			if !ok {
				t.Fatalf("%s: expected fault %s, got faults=%+v (unique=%d completed=%d exhausted=%v)",
					tc.name, tc.wantKind, res.Faults, res.UniqueStates, res.CompletedSchedules, res.BudgetExhausted)
			}
			witness := f.FormatWitness()
			t.Logf("convicted %s in %d unique states:\n%s", f.Kind, res.UniqueStates, witness)
		})
	}
}

// TestHandleContractedLifecycleZeroFaults exhaustively proves zero faults
// across 100% of reachable interleavings for concurrent Submit, Wait,
// cancel/abandon, Discard, Close, and drainPipe exit.
func TestHandleContractedLifecycleZeroFaults(t *testing.T) {
	cases := []struct {
		name      string
		cfg       ringmodel.HandleConfig
		maxStates int
	}{
		{
			name: "submit_wait_and_close",
			cfg: ringmodel.HandleConfig{
				PoolSize: 1,
				Callers:  []ringmodel.CallerAction{ringmodel.ActionSubmitAndWait},
				RunClose: true,
			},
			maxStates: 100000,
		},
		{
			name: "submit_wait_take_buffer_and_close",
			cfg: ringmodel.HandleConfig{
				PoolSize:  1,
				Callers:   []ringmodel.CallerAction{ringmodel.ActionSubmitAndWait},
				NeedsTake: true,
				RunClose:  true,
			},
			maxStates: 100000,
		},
		{
			name: "submit_cancel_abandon_and_close",
			cfg: ringmodel.HandleConfig{
				PoolSize:  1,
				Callers:   []ringmodel.CallerAction{ringmodel.ActionSubmitAndCancel},
				NeedsTake: true,
				RunClose:  true,
			},
			maxStates: 100000,
		},
		{
			name: "submit_discard_and_close",
			cfg: ringmodel.HandleConfig{
				PoolSize:  1,
				Callers:   []ringmodel.CallerAction{ringmodel.ActionSubmitAndDiscard},
				NeedsTake: true,
				RunClose:  true,
			},
			maxStates: 100000,
		},
		{
			name: "two_callers_pool1_cancel_wait_and_close",
			cfg: ringmodel.HandleConfig{
				PoolSize: 1,
				Callers: []ringmodel.CallerAction{
					ringmodel.ActionSubmitAndCancel,
					ringmodel.ActionSubmitAndWait,
				},
				RunClose: true,
			},
			maxStates: 300000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ringmodel.Explore(ringmodel.NewHandleModel(tc.cfg), ringmodel.ExploreOptions{
				MaxStates: tc.maxStates,
			})
			if res.BudgetExhausted {
				t.Fatalf("%s: state budget exhausted at %d unique states", tc.name, res.UniqueStates)
			}
			if res.CompletedSchedules == 0 {
				t.Fatalf("%s: vacuous exploration (0 completed schedules)", tc.name)
			}
			if len(res.Faults) != 0 {
				t.Fatalf("%s: contracted handle lifecycle exhibited fault:\n%s",
					tc.name, res.Faults[0].FormatWitness())
			}
			t.Logf("%s: 0 faults across %d unique states (%d completed schedules)",
				tc.name, res.UniqueStates, res.CompletedSchedules)
		})
	}
}

// TestWitnessDeterminismAndFormat verifies that failing witnesses reproduce
// byte-identically across repeated runs and include actor actions, slot
// sequences, waiting flag, and pipe state.
func TestWitnessDeterminismAndFormat(t *testing.T) {
	ringCfg := ringmodel.RingConfig{
		Capacity:           2,
		ProducerTickets:    [][]uint64{{1}},
		PipeCap:            2,
		SkipWaitingRecheck: true,
	}
	r1 := ringmodel.Explore(ringmodel.NewRingModel(ringCfg), ringmodel.ExploreOptions{StopOnFirstFault: true})
	r2 := ringmodel.Explore(ringmodel.NewRingModel(ringCfg), ringmodel.ExploreOptions{StopOnFirstFault: true})
	if len(r1.Faults) == 0 || len(r2.Faults) == 0 {
		t.Fatalf("expected deterministic fault, got %d and %d faults", len(r1.Faults), len(r2.Faults))
	}
	w1 := r1.Faults[0].FormatWitness()
	w2 := r2.Faults[0].FormatWitness()
	if w1 != w2 {
		t.Fatalf("witness trace is not deterministic:\n--- run 1 ---\n%s\n--- run 2 ---\n%s", w1, w2)
	}
	for _, needle := range []string{"FAULT[LOST_WAKEUP]", "slots=[", "wait=", "pipe=", "[P0", "[Reader"} {
		if !strings.Contains(w1, needle) {
			t.Fatalf("witness missing expected field %q:\n%s", needle, w1)
		}
	}

	handleCfg := ringmodel.HandleConfig{
		PoolSize:                  1,
		Callers:                   []ringmodel.CallerAction{ringmodel.ActionSubmitAndWait},
		NeedsTake:                 true,
		RunClose:                  true,
		PrematureCloseBeforeCgoMu: true,
	}
	h1 := ringmodel.Explore(ringmodel.NewHandleModel(handleCfg), ringmodel.ExploreOptions{StopOnFirstFault: true})
	h2 := ringmodel.Explore(ringmodel.NewHandleModel(handleCfg), ringmodel.ExploreOptions{StopOnFirstFault: true})
	if len(h1.Faults) == 0 || len(h2.Faults) == 0 {
		t.Fatalf("expected deterministic handle fault, got %d and %d faults", len(h1.Faults), len(h2.Faults))
	}
	if h1.Faults[0].FormatWitness() != h2.Faults[0].FormatWitness() {
		t.Fatalf("handle witness trace is not deterministic")
	}
}
