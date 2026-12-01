package machine

import (
	"encoding/json"
	"testing"
)

func TestEffectTypedFieldsAndSerialization(t *testing.T) {
	t.Run("claim emits typed ownership and worker start", func(t *testing.T) {
		next, fx, err := Step(Initial(), EvClaim, DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		if next.Phase != PhaseWorker || !HasEffect(fx, EffectWorkerStart) || !HasEffect(fx, EffectLabelAutoImplAndReadBack) {
			t.Fatalf("next=%+v fx=%+v", next, fx)
		}
		own, ok := FindEffect(fx, EffectWriteOwnership)
		if !ok || own.Owner != OwnerExecutor || own.Attempt != 1 || own.Note != "claim" {
			t.Fatalf("ownership effect=%+v ok=%v", own, ok)
		}
		raw, err := json.Marshal(fx)
		if err != nil {
			t.Fatal(err)
		}
		want := `["label-auto-impl-then-read-back","orca-terminal-create-executor","write-ownership owner=执行器 attempt=1 note=claim","worker-start-with-request-id"]`
		if string(raw) != want {
			t.Fatalf("json=%s want=%s", raw, want)
		}
	})

	t.Run("infra retry carries RetryAttempt without resolver handoff", func(t *testing.T) {
		_, fx, err := Step(State{Phase: PhaseGate, Owner: OwnerExecutor, ExecAlive: true, Infra: 1}, EvInfraFailure, DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		retry, ok := FindEffect(fx, EffectRetryAfterBackoff)
		if !ok || retry.RetryAttempt != 2 || retry.String() != "retry-step-after-backoff n=2" {
			t.Fatalf("retry=%+v ok=%v", retry, ok)
		}
		if HasEffect(fx, EffectEnqueueResolver) {
			t.Fatalf("unexpected resolver effect: %+v", fx)
		}
	})

	t.Run("resolver handoff flag distinguishes hard escalation from soft transition", func(t *testing.T) {
		cases := []struct {
			name        string
			state       State
			event       Event
			wantHandoff bool
		}{
			{"infra exhausted", State{Phase: PhaseReview, Owner: OwnerExecutor, ExecAlive: true, Infra: 2}, EvReviewEmpty, true},
			{"correction exhausted", State{Phase: PhaseGate, Owner: OwnerExecutor, ExecAlive: true, Corrections: 3}, EvGateRed, true},
			{"scope blocked", State{Phase: PhaseWorker, Owner: OwnerExecutor, ExecAlive: true}, EvWorkerScopeBlocked, true},
			{"correction stalled", State{Phase: PhaseCorrection, Owner: OwnerExecutor, ExecAlive: true, Corrections: 2}, EvCorrectionStalled, true},
			{"worker overrun", State{Phase: PhaseWorker, Owner: OwnerExecutor, ExecAlive: true}, EvWorkerOverrun, true},
			{"executor failed twice", State{Phase: PhaseWorker, Owner: OwnerExecutor, ExecFailures: 1}, EvTick, true},
			{"unchanged branch", State{Phase: PhaseBranchCheck, Owner: OwnerExecutor, ExecAlive: true}, EvBranchNo, false},
			{"manual glob approval", State{Phase: PhaseOpenPR, Owner: OwnerExecutor, ExecAlive: true, ManualGlob: true}, EvOpenPR, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, fx, err := Step(tc.state, tc.event, DefaultLimits)
				if err != nil {
					t.Fatal(err)
				}
				eff, ok := FindEffect(fx, EffectEnqueueResolver)
				if !ok {
					t.Fatalf("missing EffectEnqueueResolver in %+v", fx)
				}
				if eff.Handoff != tc.wantHandoff {
					t.Fatalf("Handoff=%v want=%v", eff.Handoff, tc.wantHandoff)
				}
			})
		}
	})
}
