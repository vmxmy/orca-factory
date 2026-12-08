package machine

import (
	"fmt"
	"strings"
	"testing"
)

var invariantEvents = []Event{
	EvInfraFailure, EvClaim, EvWorkerOK, EvWorkerFail, EvWorkerStall,
	EvBranchOK, EvBranchNo, EvGateGreen, EvGateRed,
	EvReviewGreen, EvReviewRed, EvReviewEmpty, EvSessionOK, EvOpenPR, EvTick,
	EvWorkerUnstarted, EvWorkerModelUnavailable, EvWorkerScopeBlocked,
	EvWorkerScopeExtended, EvCorrectionStalled, EvWorkerOverrun,
}

var executorPhases = []Phase{PhaseWorker, PhaseBranchCheck, PhaseGate, PhaseReview, PhaseCorrection, PhaseOpenPR}

var phaseOwner = map[Phase]Owner{
	PhaseUnclaimed:  OwnerNone,
	PhaseMergeQueue: OwnerMerge,
	PhaseResolver:   OwnerResolver,
}

func init() {
	for _, p := range executorPhases {
		phaseOwner[p] = OwnerExecutor
	}
}

type invariantEdge struct {
	parent string
	ev     Event
}

func stateKey(s State) string { return fmt.Sprintf("%v", s) }

func invariantEntries() []State {
	manual := Initial()
	manual.ManualGlob = true
	entries := []State{Initial(), manual}
	for _, p := range executorPhases {
		for a := 1; a <= 3; a++ {
			entries = append(entries, State{Owner: OwnerExecutor, Phase: p, Attempt: a, ExecFailures: max(0, a-1)})
		}
	}
	return entries
}

func countEffect(fx []Effect, kind EffectKind, owner Owner) int {
	n := 0
	for _, f := range fx {
		if f.Kind == kind && f.Owner == owner {
			n++
		}
	}
	return n
}

// stepViolation returns the number and text of the first invariant the
// transition s --ev--> out breaks, or 0.
func stepViolation(s, out State, fx []Effect, err error, before string) (int, string) {
	lim := DefaultLimits
	if stateKey(s) != before {
		return 1, "input state was modified"
	}
	if err != nil {
		if stateKey(out) != before || fx != nil {
			return 2, fmt.Sprintf("rejected step changed state or emitted %v", fx)
		}
		return 0, ""
	}
	if want, ok := phaseOwner[out.Phase]; !ok || out.Owner != want {
		return 3, fmt.Sprintf("phase %q has owner %q", out.Phase, out.Owner)
	}
	if out.ExecAlive && out.Owner != OwnerExecutor {
		return 4, fmt.Sprintf("ExecAlive with owner %q", out.Owner)
	}
	if s.Phase == PhaseResolver && (stateKey(out) != before || len(fx) != 0) {
		return 5, fmt.Sprintf("resolver state moved to %v with %v", out, fx)
	}
	if out.Phase != PhaseResolver && (s.Corrections <= lim.Corrections && out.Corrections > lim.Corrections ||
		s.Infra < lim.Infra && out.Infra >= lim.Infra ||
		s.ExecFailures < lim.ExecFailures && out.ExecFailures >= lim.ExecFailures) {
		return 6, fmt.Sprintf("budget exhausted outside resolver: %v", out)
	}
	created := HasEffect(fx, EffectCreateExecutorTerminal)
	if out.Attempt < s.Attempt || out.Attempt > s.Attempt+1 || (out.Attempt == s.Attempt+1) != created {
		return 7, fmt.Sprintf("attempt %d -> %d, executor terminal created=%v", s.Attempt, out.Attempt, created)
	}
	writes := 0
	for _, f := range fx {
		if f.Kind == EffectWriteOwnership {
			writes++
		}
	}
	if writes != countEffect(fx, EffectWriteOwnership, out.Owner) ||
		out.Owner != s.Owner && countEffect(fx, EffectWriteOwnership, out.Owner) != 1 {
		return 8, fmt.Sprintf("owner %q -> %q with %v", s.Owner, out.Owner, fx)
	}
	if HasEffect(fx, EffectOpenPR) && s.Phase != PhaseOpenPR {
		return 9, fmt.Sprintf("open PR from phase %q", s.Phase)
	}
	return 0, ""
}

func TestStepInvariantsExhaustive(t *testing.T) {
	states := map[string]State{}
	parents := map[string]invariantEdge{}
	preds := map[string][]string{}
	var queue []string
	for _, e := range invariantEntries() {
		k := stateKey(e)
		if _, seen := states[k]; !seen {
			states[k] = e
			queue = append(queue, k)
		}
	}
	trace := func(k string) string {
		var evs []string
		for edge, ok := parents[k]; ok; edge, ok = parents[k] {
			evs = append([]string{string(edge.ev)}, evs...)
			k = edge.parent
		}
		return fmt.Sprintf("entry %s then [%s]", k, strings.Join(evs, " "))
	}
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		s := states[k]
		for _, ev := range invariantEvents {
			out, fx, err := Step(s, ev, DefaultLimits)
			if n, msg := stepViolation(s, out, fx, err, k); n != 0 {
				t.Fatalf("invariant %d violated on %s: %s\npath: %s", n, ev, msg, trace(k))
			}
			if err != nil {
				continue
			}
			ok := stateKey(out)
			preds[ok] = append(preds[ok], k)
			if _, seen := states[ok]; !seen {
				states[ok] = out
				parents[ok] = invariantEdge{k, ev}
				queue = append(queue, ok)
			}
		}
	}

	done := map[string]bool{}
	for k, s := range states {
		if s.Phase == PhaseResolver || s.Phase == PhaseMergeQueue {
			done[k] = true
			queue = append(queue, k)
		}
	}
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		for _, p := range preds[k] {
			if !done[p] {
				done[p] = true
				queue = append(queue, p)
			}
		}
	}
	byPhase := map[Phase]int{}
	for k, s := range states {
		byPhase[s.Phase]++
		if !done[k] {
			t.Fatalf("invariant 10 violated: %v cannot reach resolver or merge queue\npath: %s", s, trace(k))
		}
	}
	t.Logf("reachable states=%d by phase=%v", len(states), byPhase)
	if len(states) != 755 {
		t.Fatalf("invariant 11 violated: reachable states=%d, want 755", len(states))
	}
}
