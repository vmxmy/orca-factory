package machine

import (
	"errors"
	"reflect"
	"testing"
)

func TestScenarios(t *testing.T) {
	// Sequences and UI toggles come from prototype 186bcd9 demo.html.
	tests := []struct {
		name                                      string
		events                                    []Event
		phase                                     Phase
		owner                                     Owner
		attempt, corrections, infra, execFailures int
	}{
		{"budget", []Event{EvClaim, EvWorkerOK, EvBranchOK, EvGateGreen, EvReviewEmpty, EvReviewEmpty, EvReviewEmpty}, "Agent处置", "处置Agent", 1, 0, 3, 0},
		{"scope extended", []Event{EvClaim, EvWorkerScopeExtended}, "写 correction", "执行器", 1, 0, 0, 0},
		{"scope extension does not consume corrections", []Event{EvClaim, EvWorkerScopeExtended, EvSessionOK, EvWorkerScopeExtended, EvSessionOK, EvWorkerScopeExtended, EvSessionOK, EvWorkerScopeExtended}, "写 correction", "执行器", 1, 0, 0, 0},
		{"scope blocked", []Event{EvClaim, EvWorkerScopeBlocked}, "Agent处置", "处置Agent", 1, 0, 0, 0},
		{"fake", []Event{"toggleManual", EvClaim, EvWorkerOK, EvBranchOK, EvGateGreen, EvReviewGreen, EvOpenPR, EvTick}, "Agent处置", "处置Agent", 1, 0, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := Initial()
			for i, event := range tt.events {
				// The Go prototype exposes UI configuration through State, not events.
				if event == "toggleManual" {
					state.ManualGlob = !state.ManualGlob
					continue
				}
				next, _, err := Step(state, event, DefaultLimits)
				if err != nil {
					t.Fatalf("step %d (%s): %v", i, event, err)
				}
				state = next
			}
			if state.Phase != tt.phase || state.Owner != tt.owner || state.Attempt != tt.attempt || state.Corrections != tt.corrections || state.Infra != tt.infra || state.ExecFailures != tt.execFailures {
				t.Fatalf("got phase=%q owner=%q attempt=%d corrections=%d infra=%d execFailures=%d; want %q %q %d %d %d %d", state.Phase, state.Owner, state.Attempt, state.Corrections, state.Infra, state.ExecFailures, tt.phase, tt.owner, tt.attempt, tt.corrections, tt.infra, tt.execFailures)
			}
		})
	}
	// Keep rejection coverage inside CHECK's TestScenarios selection.
	for _, event := range []Event{EvWorkerOK, Event("unknown")} {
		before := Initial()
		next, effects, err := Step(before, event, DefaultLimits)
		assertRejected(t, before, next, effects, err)
	}
}

func assertRejected(t *testing.T, before, after State, effects []Effect, err error) {
	t.Helper()
	var rejected Rejected
	if !errors.As(err, &rejected) {
		t.Fatalf("got error %v, want Rejected", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("rejected event changed state: before=%+v after=%+v", before, after)
	}
	if len(effects) != 0 {
		t.Fatalf("rejected event emitted effects: %v", effects)
	}
}

// Each driver phase owns one Orca board column; the historical 转人 receipt
// shares 等人批 because new tickets never enter it.
func TestBoardColumnPerPhase(t *testing.T) {
	want := map[Phase]string{
		PhaseUnclaimed:   "driver-unclaimed",
		PhaseWorker:      "driver-worker",
		PhaseBranchCheck: "driver-branch-check",
		PhaseGate:        "driver-gate",
		PhaseReview:      "driver-review",
		PhaseCorrection:  "driver-correction",
		PhaseOpenPR:      "driver-open-pr",
		PhaseMergeQueue:  "driver-merge-queue",
		PhaseResolver:    "driver-resolver",
		PhaseAwaitHuman:  "driver-await-human",
		PhaseHuman:       "driver-await-human",
		PhaseMerged:      "completed",
	}
	for phase, column := range want {
		if got := BoardColumn(phase); got != column {
			t.Errorf("BoardColumn(%q) = %q, want %q", phase, got, column)
		}
	}
}

// A stall verdict hands off to the resolver from the first correction.
func TestCorrectionStalledHandsOffFromFirstCorrection(t *testing.T) {
	run := func(events ...Event) State {
		t.Helper()
		state := Initial()
		for _, ev := range events {
			next, _, err := Step(state, ev, DefaultLimits)
			if err != nil {
				t.Fatalf("%s: %v", ev, err)
			}
			state = next
		}
		return state
	}
	early := run(EvClaim, EvWorkerFail, EvCorrectionStalled)
	if early.Phase != PhaseResolver || early.Owner != OwnerResolver || early.Corrections != 1 || early.Infra != 0 || early.HumanReason != "correction stalled: no progress across failures" {
		t.Fatalf("early verdict: %+v", early)
	}
	late := run(EvClaim, EvWorkerFail, EvSessionOK, EvWorkerFail, EvCorrectionStalled)
	if late.Phase != PhaseResolver || late.Owner != OwnerResolver || late.Corrections != 2 || late.Infra != 0 || late.HumanReason != "correction stalled: no progress across failures" {
		t.Fatalf("late verdict: %+v", late)
	}
}

// An overrun hands a live worker to the resolver without charging either
// budget.
func TestWorkerWatchdogOverrunEvent(t *testing.T) {
	claimed, _, err := Step(Initial(), EvClaim, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	next, _, err := Step(claimed, EvWorkerOverrun, DefaultLimits)
	if err != nil || next.Phase != PhaseResolver || next.Owner != OwnerResolver || next.ExecAlive || next.Infra != 0 || next.Corrections != 0 || next.HumanReason != "worker overran: no worker_done within run limit" {
		t.Fatalf("overrun: %+v err=%v", next, err)
	}
	reported, _, _ := Step(claimed, EvWorkerOK, DefaultLimits)
	for name, state := range map[string]State{"unclaimed": Initial(), "branch check": reported} {
		var rejected Rejected
		if _, _, err := Step(state, EvWorkerOverrun, DefaultLimits); !errors.As(err, &rejected) {
			t.Fatalf("%s accepted overrun: err=%v", name, err)
		}
	}
}

func TestScopeExtendedDoesNotChargeCorrection(t *testing.T) {
	for _, prior := range []int{0, 1} {
		state := Initial()
		state, _, err := Step(state, EvClaim, DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		state.Corrections = prior
		for i := range 3 {
			next, effects, err := Step(state, EvWorkerScopeExtended, DefaultLimits)
			if err != nil {
				t.Fatalf("prior %d extension %d: %v", prior, i, err)
			}
			if next.Corrections != prior || next.Phase != PhaseCorrection || !HasEffect(effects, EffectStartCorrectionSession) || HasEffect(effects, EffectEscalateTier) {
				t.Fatalf("prior %d extension %d: corrections=%d phase=%q effects=%v", prior, i, next.Corrections, next.Phase, effects)
			}
			if state, _, err = Step(next, EvSessionOK, DefaultLimits); err != nil {
				t.Fatal(err)
			}
		}
	}
}
