package merge_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/github"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
	"github.com/vmxmy/orca-factory/driver/internal/mergechannel"
)

const (
	propertyMaxCalls      = 12
	propertyCatchupLimit  = 2
	propertyMaxViolations = 10
	propertyRepo          = "owner/repo"
	propertyPR            = 7
	propertyHead          = "head-0"
	propertyDriftedHead   = "head-1"
	propertyMain          = "main-0"
)

type ciState int

const (
	ciGreen ciState = iota
	ciRunning
	ciFailedNoRun
	ciFailedFirst
	ciFailedFirstRerunRefused
	ciFailedRerun
	ciRerunPending
	ciPassedSince
	ciStateCount
)

var ciNames = [...]string{"green", "running", "failed-no-run", "failed-first", "failed-first-rerun-refused", "failed-rerun", "rerun-pending", "passed-since"}

func (c ciState) String() string { return ciNames[c] }

func (c ciState) failed() bool {
	return c == ciFailedNoRun || c == ciFailedFirst || c == ciFailedFirstRerunRefused || c == ciFailedRerun
}

type gateState int

const (
	gateGreen gateState = iota
	gateRed
	gateInfra
	gatePrepareInfra
	gateStateCount
)

var gateNames = [...]string{"green", "red", "infra", "prepare-infra"}

func (g gateState) String() string { return gateNames[g] }

type squashState int

const (
	squashOK squashState = iota
	squashMainAdvanced
	squashUnconfirmed
	squashStateCount
)

var squashNames = [...]string{"ok", "main-advanced", "unconfirmed"}

func (s squashState) String() string { return squashNames[s] }

var identityNames = [...]string{"match", "number", "head-sha", "head-ref", "head-repo", "base-ref", "base-repo"}

const identityCount = len(identityNames)

type world struct {
	identity                   int
	lane                       int
	approved, automerge        bool
	lane2, manual, lane3       bool
	rounds                     int
	ciHead, clean              bool
	ci                         ciState
	behind, external, conflict bool
	gate                       gateState
	mainDrift, headDrift       bool
	squash                     squashState
}

func (w world) String() string {
	return fmt.Sprintf("identity=%s lane=%d approved=%t automerge=%t lane2Glob=%t manualGlob=%t lane3Glob=%t rounds=%d ciHead=%t clean=%t ci=%s behind=%t external=%t conflict=%t gate=%s mainDrift=%t headDrift=%t squash=%s",
		identityNames[w.identity], w.lane, w.approved, w.automerge, w.lane2, w.manual, w.lane3, w.rounds, w.ciHead, w.clean, w.ci, w.behind, w.external, w.conflict, w.gate, w.mainDrift, w.headDrift, w.squash)
}

func (w world) needsReview() bool {
	return !w.approved && ((w.lane == 2 && !w.automerge) || w.manual || (w.lane != 2 && w.lane2))
}

func (w world) gateNeeded() bool { return w.behind || w.external }

func (w world) ready() bool { return w.clean && w.ci == ciGreen && w.ciHead }

func (w world) preSquash() bool {
	return w.rounds < propertyCatchupLimit && w.identity == 0 && !w.lane3 && !w.needsReview() && w.ready() &&
		(!w.gateNeeded() || (!w.conflict && w.gate == gateGreen)) && !w.mainDrift && !w.headDrift
}

// outcomeError is the outcome of a world whose last call returned an error.
const outcomeError merge.Status = "error"

// expected is the decision table: the first matching rule wins.
func (w world) expected() (merge.Status, int) {
	switch {
	case w.rounds >= propertyCatchupLimit:
		return merge.Human, 1
	case w.identity != 0:
		return merge.Waiting, 2
	case w.lane3:
		return merge.HumanDirect, 3
	case w.needsReview():
		return merge.Review, 4
	case w.gateNeeded() && w.conflict:
		if w.rounds+1 >= propertyCatchupLimit {
			return merge.Human, 5
		}
		return merge.Correction, 5
	case !w.ready():
		if !w.ciHead {
			return merge.Waiting, 6
		}
		if w.ci.failed() {
			return merge.Correction, 6
		}
		return merge.Waiting, 6
	case w.gateNeeded() && w.gate == gateRed:
		return merge.Correction, 7
	case w.gateNeeded() && (w.gate == gateInfra || w.gate == gatePrepareInfra):
		return merge.Human, 8
	case w.mainDrift:
		return merge.Human, 9
	case w.headDrift:
		return merge.Waiting, 10
	case w.squash == squashMainAdvanced:
		return merge.Human, 11
	case w.squash == squashUnconfirmed:
		return outcomeError, 12
	}
	return merge.Merged, 13
}

// decisionExempt marks the two known defects excluded from I2 only.
func (w world) decisionExempt(rule int) bool {
	// Known defect: Policy checks lane 2 review before lane 3 globs, so an unapproved lane 2 PR touching lane 3 paths goes to Review.
	if rule == 3 && w.lane == 2 && !w.approved && !w.automerge {
		return true
	}
	// Known defect: a moving main resets the gate infrastructure failure count, so Next returns an error forever.
	return rule == 8 && w.mainDrift
}

func propertyHandoff() *merge.Handoff {
	return &merge.Handoff{Identifier: "OF-1", Unit: "executor", Repository: propertyRepo, PR: propertyPR, Head: propertyHead}
}

func (w world) pullRequest(h *merge.Handoff) github.PullRequest {
	var p github.PullRequest
	p.Number = h.PR
	p.Head.SHA = h.Head
	p.Head.Ref = mergechannel.HandoffBranch(h)
	p.Head.Repo.FullName = h.Repository
	p.Base.Ref = "main"
	p.Base.Repo.FullName = h.Repository
	switch w.identity {
	case 1:
		p.Number++
	case 2:
		p.Head.SHA = "other-head"
	case 3:
		p.Head.Ref = "agent/OF-1/other"
	case 4:
		p.Head.Repo.FullName = "fork/repo"
	case 5:
		p.Base.Ref = "release"
	case 6:
		p.Base.Repo.FullName = "other/repo"
	}
	return p
}

func (w world) env() map[string]string {
	env := map[string]string{
		"AGENT_LANE2_GLOBS":        "lane2/*",
		"AGENT_LANE2_MANUAL_GLOBS": "manual/*",
		"AGENT_LANE3_GLOBS":        "secret/*",
	}
	if w.automerge {
		env["AGENT_LANE2_AUTOMERGE"] = "1"
	}
	return env
}

func (w world) files() []string {
	files := []string{"src/main.go"}
	if w.lane2 {
		files = append(files, "lane2/a.go")
	}
	if w.manual {
		files = append(files, "manual/a.go")
	}
	if w.lane3 {
		files = append(files, "secret/a.go")
	}
	return files
}

var (
	errPropertyInfra       = errors.New("fake infrastructure failure")
	errPropertyUnconfirmed = errors.New("squash read-back failed")
)

// propertyFake implements merge.GitHub, merge.Git and merge.Gate for one world.
type propertyFake struct {
	w             world
	handoff       *merge.Handoff
	reads         int
	readsThisNext int
	reran         bool
	reruns        int
	squashes      int
}

func (f *propertyFake) Snapshot(context.Context, merge.Request) (merge.Snapshot, error) {
	f.reads++
	f.readsThisNext++
	if !mergechannel.PRMatchesHandoff(f.w.pullRequest(f.handoff), f.handoff) {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "pr", Reason: "PR does not match handoff"}
	}
	if err := mergechannel.Policy(f.w.env(), f.w.lane, f.w.approved, f.w.files()); err != nil {
		return merge.Snapshot{}, err
	}
	s := merge.Snapshot{Head: propertyHead, Main: propertyMain, MergeableState: "dirty", Behind: f.w.behind}
	if f.w.mainDrift {
		s.Main = fmt.Sprintf("main-%d", f.reads)
	}
	if f.w.headDrift && f.readsThisNext == 2 {
		s.Head = propertyDriftedHead
	}
	if f.w.clean {
		s.MergeableState = "clean"
	}
	s.CIHead = "stale-ci-head"
	if f.w.ciHead {
		s.CIHead = s.Head
	}
	f.applyCI(&s)
	return s, nil
}

func (f *propertyFake) applyCI(s *merge.Snapshot) {
	failedRun := func(attempt int, state merge.RunState) {
		s.CIFailed = true
		s.FailedChecks = []string{"test"}
		s.FailedRuns = []merge.FailedRun{{ID: 101, Attempt: attempt, State: state, Checks: []string{"test"}}}
	}
	switch f.w.ci {
	case ciGreen:
		s.CIGreen = true
	case ciRunning:
	case ciFailedNoRun:
		s.CIFailed = true
		s.FailedChecks = []string{"lint"}
	case ciFailedFirst:
		attempt := 1
		if f.reran {
			attempt = 2
		}
		failedRun(attempt, merge.RunFailed)
	case ciFailedFirstRerunRefused:
		failedRun(1, merge.RunFailed)
	case ciFailedRerun:
		failedRun(2, merge.RunFailed)
	case ciRerunPending:
		failedRun(2, merge.RunPending)
	case ciPassedSince:
		failedRun(1, merge.RunPassed)
	}
}

func (f *propertyFake) Squash(context.Context, merge.Request, string, string) (string, error) {
	f.squashes++
	switch f.w.squash {
	case squashMainAdvanced:
		return "", merge.ErrMainAdvanced
	case squashUnconfirmed:
		return "", errPropertyUnconfirmed
	}
	return "squash-sha", nil
}

func (f *propertyFake) RerunFailedJobs(context.Context, merge.Request, []int64) error {
	f.reruns++
	if f.w.ci == ciFailedFirstRerunRefused {
		return errors.New("rerun refused")
	}
	f.reran = true
	return nil
}

func (f *propertyFake) MergeTree(context.Context, merge.Request, string, string) (string, bool, error) {
	return "tree-0", f.w.conflict, nil
}

func (f *propertyFake) WithWorktree(ctx context.Context, _ merge.Request, _, _, _ string, check func(context.Context, string) error) error {
	return check(ctx, "/validation/worktree")
}

func (f *propertyFake) Prepare(context.Context, merge.Candidate) (merge.GateRun, error) {
	if f.w.gate == gatePrepareInfra {
		return nil, errPropertyInfra
	}
	gate := f.w.gate
	return func(context.Context, string) error {
		switch gate {
		case gateRed:
			return merge.ErrGateRed
		case gateInfra:
			return errPropertyInfra
		}
		return nil
	}, nil
}

func isDequeued(s merge.Status) bool {
	return s == merge.Merged || s == merge.Correction || s == merge.Review || s == merge.Human || s == merge.HumanDirect
}

// runWorld drives one lane and returns every invariant violation it observes.
func runWorld(t *testing.T, w world) []string {
	t.Helper()
	fake := &propertyFake{w: w, handoff: propertyHandoff()}
	validations := merge.NewValidations()
	defer func() {
		if err := validations.Close(time.Second); err != nil {
			t.Errorf("close validations: %v", err)
		}
	}()
	channel := merge.New(fake, fake, fake, validations, nil)
	request := merge.Request{Repository: propertyRepo, Path: "/checkout", Number: propertyPR, Ticket: "OF-1", QueueID: "queue-1", CatchupRounds: w.rounds, ExternalEvidence: w.external}
	if err := channel.Enqueue(request); err != nil {
		return []string{"enqueue: " + err.Error()}
	}
	idle := merge.Candidate{Request: request, Head: propertyHead}
	var violations []string
	fail := func(format string, args ...any) { violations = append(violations, fmt.Sprintf(format, args...)) }
	preSquash := w.preSquash()
	want, rule := w.expected()
	ctx := context.Background()
	outcome, calls, lastRounds := merge.Status(""), 0, w.rounds
	for calls < propertyMaxCalls {
		calls++
		fake.readsThisNext = 0
		squashesBefore := fake.squashes
		result, err := channel.Next(ctx, propertyRepo)
		squashed := fake.squashes > squashesBefore
		if squashed && !preSquash {
			fail("I4: call %d squashed without preSquash", calls)
		}
		if result.Rounds < w.rounds || result.Rounds > propertyCatchupLimit || result.Rounds < lastRounds {
			fail("I6: call %d rounds %d (initial %d, previous %d)", calls, result.Rounds, w.rounds, lastRounds)
		}
		lastRounds = result.Rounds
		if result.Rounds >= propertyCatchupLimit && (err != nil || !isDequeued(result.Status)) {
			fail("I6: call %d reached %d rounds without dequeue (status %s, err %v)", calls, result.Rounds, result.Status, err)
		}
		if rule == 12 {
			// With a merged-result gate, only call 1 may start validation; every other call must fail on the unconfirmed squash.
			validationStart := calls == 1 && w.gateNeeded() && err == nil && result.Status == merge.Validating && !squashed
			if !validationStart && (!squashed || !errors.Is(err, errPropertyUnconfirmed)) {
				fail("I2 rule 12: call %d returned %s, err %v, squashed %t; want an unconfirmed squash error on every call", calls, result.Status, err, squashed)
			}
		}
		if err != nil {
			outcome = outcomeError
			continue
		}
		outcome = result.Status
		if isDequeued(result.Status) {
			break
		}
		if result.Status == merge.Validating {
			for !validations.Idle(idle) {
				runtime.Gosched()
			}
		}
	}
	if isDequeued(outcome) {
		after, err := channel.Next(ctx, propertyRepo)
		if err != nil || after.Status != merge.Empty {
			fail("I3: Next after %s returned %s, err %v; want empty", outcome, after.Status, err)
		}
	}
	if !preSquash && fake.squashes > 0 {
		fail("I4: %d Squash calls without preSquash", fake.squashes)
	}
	if fake.reruns > 1 {
		fail("I5: RerunFailedJobs called %d times", fake.reruns)
	}
	if (outcome == merge.Merged) != (preSquash && w.squash == squashOK) {
		fail("I1: outcome %s, preSquash %t, squash %s", outcome, preSquash, w.squash)
	}
	if outcome != want && !w.decisionExempt(rule) {
		fail("I2: rule %d after %d calls got %s, want %s", rule, calls, outcome, want)
	}
	return violations
}

func bools() []bool { return []bool{false, true} }

// propertyWorlds enumerates the identity and policy domain (2688 worlds), then
// the CI and validation domain (36864 worlds).
func propertyWorlds() []world {
	var worlds []world
	for identity := 0; identity < identityCount; identity++ {
		for _, lane := range []int{1, 2} {
			for _, approved := range bools() {
				for _, automerge := range bools() {
					for files := 0; files < 8; files++ {
						for rounds := 0; rounds <= propertyCatchupLimit; rounds++ {
							for _, behind := range bools() {
								worlds = append(worlds, world{
									identity: identity, lane: lane, approved: approved, automerge: automerge,
									lane2: files&1 != 0, manual: files&2 != 0, lane3: files&4 != 0,
									rounds: rounds, ciHead: true, clean: true, ci: ciGreen, behind: behind,
									gate: gateGreen, squash: squashOK,
								})
							}
						}
					}
				}
			}
		}
	}
	for flags := 0; flags < 1<<7; flags++ {
		for ci := ciState(0); ci < ciStateCount; ci++ {
			for gate := gateState(0); gate < gateStateCount; gate++ {
				for squash := squashState(0); squash < squashStateCount; squash++ {
					for rounds := 0; rounds <= propertyCatchupLimit; rounds++ {
						worlds = append(worlds, world{
							lane: 1, ciHead: flags&1 != 0, clean: flags&2 != 0, behind: flags&4 != 0,
							external: flags&8 != 0, conflict: flags&16 != 0, mainDrift: flags&32 != 0,
							headDrift: flags&64 != 0, ci: ci, gate: gate, squash: squash, rounds: rounds,
						})
					}
				}
			}
		}
	}
	return worlds
}

func TestMergeLaneDecisionProperty(t *testing.T) {
	worlds := propertyWorlds()
	if len(worlds) != 2688+36864 {
		t.Fatalf("enumerated %d worlds, want %d", len(worlds), 2688+36864)
	}
	violating := 0
	for _, w := range worlds {
		violations := runWorld(t, w)
		if len(violations) == 0 {
			continue
		}
		violating++
		if violating <= propertyMaxViolations {
			t.Errorf("world %s:\n  %s", w, strings.Join(violations, "\n  "))
		}
	}
	if violating > 0 {
		t.Fatalf("%d of %d worlds violate the merge lane decision properties", violating, len(worlds))
	}
}
