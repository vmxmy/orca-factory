package merge

import (
	"bytes"
	"context"
	"errors"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeGitHub struct {
	snapshots     []Snapshot
	snapshotErr   error
	reads, merges int
	mergeErr      error
	order         []int
	reruns        [][]int64
	rerunErr      error
}

func (f *fakeGitHub) Snapshot(context.Context, Request) (Snapshot, error) {
	i := f.reads
	f.reads++
	if i >= len(f.snapshots) {
		i = len(f.snapshots) - 1
	}
	return f.snapshots[i], f.snapshotErr
}
func (f *fakeGitHub) Squash(_ context.Context, r Request, head, main string) (string, error) {
	f.merges++
	f.order = append(f.order, r.Number)
	return "merged", f.mergeErr
}
func (f *fakeGitHub) RerunFailedJobs(_ context.Context, _ Request, runIDs []int64) error {
	f.reruns = append(f.reruns, runIDs)
	return f.rerunErr
}

type fakeGit struct {
	conflict   bool
	trees      int
	head, main string
	worktrees  []string
}

func (f *fakeGit) MergeTree(_ context.Context, _ Request, head, main string) (string, bool, error) {
	f.trees++
	f.head, f.main = head, main
	return "tree", f.conflict, nil
}
func (f *fakeGit) WithWorktree(ctx context.Context, _ Request, tree, head, main string, run func(context.Context, string) error) error {
	f.worktrees = append(f.worktrees, tree)
	return run(ctx, "isolated-result")
}

// fakeGate runs on the validation goroutine. With release set, each run waits
// for its result or for cancellation.
type fakeGate struct {
	mu       sync.Mutex
	prepared []Candidate
	paths    []string
	canceled []bool
	err      error
	release  chan error
}

func (f *fakeGate) Prepare(_ context.Context, c Candidate) (GateRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepared = append(f.prepared, c)
	return func(ctx context.Context, path string) error {
		f.mu.Lock()
		f.paths = append(f.paths, path)
		err, release := f.err, f.release
		f.mu.Unlock()
		if release != nil {
			select {
			case err = <-release:
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		f.mu.Lock()
		f.canceled = append(f.canceled, ctx.Err() != nil)
		f.mu.Unlock()
		return err
	}, nil
}

type fakeDeploy struct {
	state DeploymentState
	calls []string
}

func (f *fakeDeploy) Check(_ context.Context, _ Request, sha string) (DeploymentState, error) {
	f.calls = append(f.calls, sha)
	return f.state, nil
}

// ready is a head behind main, so it needs the merged-result gate.
func ready() Snapshot {
	return Snapshot{Head: "head", Main: "main", CIHead: "head", CIGreen: true, MergeableState: "clean", Behind: true}
}

// current is a head on top of main, squashed without a merged-result gate.
func current() Snapshot {
	s := ready()
	s.Behind = false
	return s
}
func validations(t *testing.T) *Validations {
	t.Helper()
	v := NewValidations()
	t.Cleanup(func() {
		if err := v.Close(5 * time.Second); err != nil {
			t.Error(err)
		}
	})
	return v
}
func fixture(t *testing.T, s Snapshot) (*Channel, *fakeGitHub, *fakeGit, *fakeGate, *fakeDeploy) {
	h := &fakeGitHub{snapshots: []Snapshot{s}}
	g := &fakeGit{}
	gate := &fakeGate{}
	d := &fakeDeploy{state: DeploymentPassed}
	return New(h, g, gate, validations(t), d), h, g, gate, d
}

// settle waits until the gate for c exited, keeping its verdict.
func settle(t *testing.T, c *Channel, candidate Candidate) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !c.validations.Idle(candidate) {
		if time.Now().After(deadline) {
			t.Fatal("merged-result gate still running")
		}
		time.Sleep(time.Millisecond)
	}
}
func candidate(n int) Candidate { return Candidate{Request: req(n), Head: "head"} }
func validating(t *testing.T, c *Channel, repo string) {
	t.Helper()
	if r := next(t, c, repo); r.Status != Validating {
		t.Fatalf("want the merged-result gate running, got %+v", r)
	}
}
func req(n int) Request { return Request{Repository: "owner/repo", Number: n} }
func next(t *testing.T, c *Channel, repo string) Result {
	t.Helper()
	r, e := c.Next(context.Background(), repo)
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func TestHeadCIFailureRerunsOnceBeforeCorrection(t *testing.T) {
	failed := func(checks []string, runs ...FailedRun) Snapshot {
		return Snapshot{Head: "head", Main: "main", CIHead: "head", MergeableState: "clean", CIFailed: true, FailedChecks: checks, FailedRuns: runs}
	}
	lint, vet, both := []string{"Driver lint"}, []string{"Driver vet"}, []string{"Driver lint", "Driver vet"}
	running := Snapshot{Head: "head", Main: "main", CIHead: "head", MergeableState: "clean", FailedRuns: []FailedRun{{ID: 7, Attempt: 1, State: RunFailed, Checks: lint}}}
	for _, tc := range []struct {
		name        string
		snapshot    Snapshot
		rerunErr    error
		status      Status
		reason      string
		reruns      [][]int64
		corrections int
	}{
		{"first attempt reruns and waits", failed(both, FailedRun{ID: 7, Attempt: 1, State: RunFailed, Checks: lint}, FailedRun{ID: 8, Attempt: 2, State: RunFailed, Checks: vet}), nil, Waiting, "head CI failed; rerunning failed jobs once: Driver lint, Driver vet", [][]int64{{7}}, 0},
		{"rerun attempt goes to correction", failed(lint, FailedRun{ID: 7, Attempt: 2, State: RunFailed, Checks: lint}), nil, Correction, "head CI failed: Driver lint", nil, 1},
		{"no run id goes to correction", failed(lint), nil, Correction, "head CI failed: Driver lint", nil, 1},
		{"rerun error goes to correction", failed(lint, FailedRun{ID: 7, Attempt: 1, State: RunFailed, Checks: lint}), errors.New("boom"), Correction, "head CI failed: Driver lint; rerun failed: boom", [][]int64{{7}}, 1},
		{"rerun in progress waits without rerun", failed(both, FailedRun{ID: 7, Attempt: 2, State: RunPending, Checks: lint}, FailedRun{ID: 8, Attempt: 1, State: RunFailed, Checks: vet}), nil, Waiting, "head CI rerun in progress; waiting: Driver lint", nil, 0},
		{"passed run does not block another run's rerun", failed(both, FailedRun{ID: 7, Attempt: 2, State: RunPassed, Checks: lint}, FailedRun{ID: 8, Attempt: 1, State: RunFailed, Checks: vet}), nil, Waiting, "head CI failed; rerunning failed jobs once: Driver vet", [][]int64{{8}}, 0},
		{"passed run leaves non-Actions failure to correction", failed([]string{"Driver lint", "GitGuardian Security Checks"}, FailedRun{ID: 7, Attempt: 2, State: RunPassed, Checks: lint}), nil, Correction, "head CI failed: GitGuardian Security Checks", nil, 1},
		{"every failure passed since read waits", failed(lint, FailedRun{ID: 7, Attempt: 2, State: RunPassed, Checks: lint}), nil, Waiting, "head CI failure unconfirmed; waiting to recheck", nil, 0},
		{"unfinished CI waits without rerun", running, nil, Waiting, "head CI or mergeability not ready", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, h, _, _, _ := fixture(t, tc.snapshot)
			h.rerunErr = tc.rerunErr
			if err := c.Enqueue(req(1)); err != nil {
				t.Fatal(err)
			}
			r := next(t, c, "owner/repo")
			if r.Status != tc.status || r.Reason != tc.reason || r.Corrections != tc.corrections {
				t.Fatalf("got %+v, want status %s reason %q corrections %d", r, tc.status, tc.reason, tc.corrections)
			}
			if !reflect.DeepEqual(h.reruns, tc.reruns) {
				t.Fatalf("reruns = %v, want %v", h.reruns, tc.reruns)
			}
			queued := len(c.lane("owner/repo").queue)
			if want := map[Status]int{Waiting: 1, Correction: 0}[tc.status]; queued != want {
				t.Fatalf("queued = %d, want %d", queued, want)
			}
		})
	}
}

func TestCurrentDirectSquash(t *testing.T) {
	c, h, g, gate, _ := fixture(t, current())
	if err := c.Enqueue(req(1)); err != nil {
		t.Fatal(err)
	}
	r := next(t, c, "owner/repo")
	if r.Status != Merged || r.MergeSHA != "merged" || h.merges != 1 || g.trees != 0 || len(gate.paths) != 0 {
		t.Fatalf("result=%+v merges=%d trees=%d gate=%v", r, h.merges, g.trees, gate.paths)
	}
}

func TestInfrastructureFailuresResetAndReplay(t *testing.T) {
	for _, reset := range []string{"queue", "head", "main", "green", "red"} {
		t.Run(reset, func(t *testing.T) {
			c, h, _, gate, _ := fixture(t, ready())
			r := req(1)
			r.QueueID = "q1"
			attempt := func(want Status) {
				t.Helper()
				c = New(h, c.git, gate, c.validations, nil)
				if err := c.Enqueue(r); err != nil {
					t.Fatal(err)
				}
				validating(t, c, r.Repository)
				settle(t, c, Candidate{Request: r, Head: h.snapshots[0].Head})
				got, err := c.Next(context.Background(), r.Repository)
				if got.Status != want || (want == "" && err == nil) || (want != "" && err != nil) || got.Corrections != 0 && want != Correction {
					t.Fatalf("want %s, result=%+v err=%v", want, got, err)
				}
			}
			gate.err = errors.New("gate launch failed")
			attempt("")
			attempt("")
			switch reset {
			case "queue":
				r.QueueID = "q2"
			case "head":
				h.snapshots[0].Head, h.snapshots[0].CIHead = "new-head", "new-head"
			case "main":
				h.snapshots[0].Main = "new-main"
				c = New(h, c.git, gate, c.validations, nil)
				if err := c.Enqueue(r); err != nil {
					t.Fatal(err)
				}
				if got := next(t, c, r.Repository); got.Status != Waiting || got.Rounds != 1 {
					t.Fatalf("main advance after infrastructure failure charged no catch-up round: %+v", got)
				}
			case "green":
				gate.err = nil
				attempt(Merged)
				c.validations.Forget(Candidate{Request: r, Head: "head"})
			case "red":
				gate.err = ErrGateRed
				attempt(Correction)
				c.validations.Forget(Candidate{Request: r, Head: "head"})
			}
			gate.err = errors.New("gate launch failed")
			attempt("")
			attempt("")
			attempt(Human)
			if got := next(t, c, r.Repository); got.Status != Empty {
				t.Fatalf("exhausted infrastructure retained queue head: %+v", got)
			}
			prepared := len(gate.prepared)
			for i := 0; i < 2; i++ {
				c = New(h, c.git, gate, c.validations, nil)
				if err := c.Enqueue(r); err != nil {
					t.Fatal(err)
				}
				got := next(t, c, r.Repository)
				if got.Status != Human || got.Corrections != 0 || !strings.Contains(got.Reason, "3 consecutive infrastructure failures") || len(gate.prepared) != prepared {
					t.Fatalf("exhausted decision not replayed: %+v gates=%d want=%d", got, len(gate.prepared), prepared)
				}
			}
		})
	}
}

// Disjoint paths can still break together, so any behind head is validated
// as the merged result.
func TestBehindGatesMergedTree(t *testing.T) {
	c, h, g, gate, _ := fixture(t, ready())
	if err := c.Enqueue(req(1)); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	r, err := c.Next(runx.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&log, nil))), "owner/repo")
	if err != nil || r.Status != Validating || h.merges != 0 {
		t.Fatalf("gate did not start beside the caller: result=%+v err=%v merges=%d", r, err, h.merges)
	}
	settle(t, c, candidate(1))
	if !strings.Contains(log.String(), `"msg":"merge gate finished"`) || !strings.Contains(log.String(), `"result":"green"`) || !strings.Contains(log.String(), `"duration_ms":`) {
		t.Fatalf("gate exit not logged: %s", log.String())
	}
	r = next(t, c, "owner/repo")
	if r.Status != Merged || h.merges != 1 || !reflect.DeepEqual(g.worktrees, []string{"tree"}) || !reflect.DeepEqual(gate.paths, []string{"isolated-result"}) || g.head != "head" || g.main != "main" {
		t.Fatalf("result=%+v git=%+v gate=%+v", r, g, gate)
	}
}
func TestConflictReturnsSchedulerCorrection(t *testing.T) {
	s := ready()
	s.MergeableState = "dirty"
	c, h, g, _, _ := fixture(t, s)
	g.conflict = true
	if err := c.Enqueue(req(1)); err != nil {
		t.Fatal(err)
	}
	r := next(t, c, "owner/repo")
	if r.Status != Correction || r.Corrections != 1 || h.merges != 0 {
		t.Fatalf("%+v merges=%d", r, h.merges)
	}
	if next(t, c, "owner/repo").Status != Empty {
		t.Fatal("conflict retained in queue")
	}
}
func TestTwoMovingMainRoundsEscalate(t *testing.T) {
	c, h, _, _, _ := fixture(t, current())
	h.mergeErr = ErrMainAdvanced
	if err := c.Enqueue(req(1)); err != nil {
		t.Fatal(err)
	}
	a := next(t, c, "owner/repo")
	b := next(t, c, "owner/repo")
	if a.Status != Waiting || b.Status != Human || b.Rounds != 2 || h.merges != 2 {
		t.Fatalf("first=%+v second=%+v merges=%d", a, b, h.merges)
	}
}
func TestDeploymentWaitAndSmokeFailurePause(t *testing.T) {
	c, h, _, _, d := fixture(t, current())
	a := req(1)
	a.DeployWorkflow = "deploy.yml"
	a.SmokeCommand = "smoke"
	if err := c.Enqueue(a); err != nil {
		t.Fatal(err)
	}
	if err := c.Enqueue(req(2)); err != nil {
		t.Fatal(err)
	}
	if next(t, c, a.Repository).Status != Merged {
		t.Fatal("first merge")
	}
	d.state = DeploymentPending
	if next(t, c, a.Repository).Status != Waiting || h.merges != 1 {
		t.Fatal("merged before deployment")
	}
	d.state = SmokeFailed
	if next(t, c, a.Repository).Status != Human || next(t, c, a.Repository).Status != Paused || h.merges != 1 {
		t.Fatal("smoke failure did not pause")
	}
	if err := c.Enqueue(Request{Repository: "other/repo", Number: 3}); err != nil {
		t.Fatal(err)
	}
	if next(t, c, "other/repo").Status != Merged {
		t.Fatal("other repository paused")
	}
	if !reflect.DeepEqual(d.calls, []string{"merged", "merged"}) {
		t.Fatal(d.calls)
	}
}
func TestDeploymentPassReleasesFIFO(t *testing.T) {
	c, h, _, _, _ := fixture(t, current())
	a := req(1)
	a.DeployWorkflow = "deploy"
	a.SmokeCommand = "smoke"
	if err := c.Enqueue(a); err != nil {
		t.Fatal(err)
	}
	if err := c.Enqueue(req(2)); err != nil {
		t.Fatal(err)
	}
	next(t, c, a.Repository)
	if next(t, c, a.Repository).Status != Merged || !reflect.DeepEqual(h.order, []int{1, 2}) {
		t.Fatal(h.order)
	}
}
func TestFailClosed(t *testing.T) {
	for _, kind := range []string{"ci-head", "ci-red", "unknown", "gate"} {
		t.Run(kind, func(t *testing.T) {
			s := ready()
			switch kind {
			case "ci-head":
				s.CIHead = "old"
			case "ci-red":
				s.CIGreen = false
			case "unknown":
				s.MergeableState = "unknown"
			case "gate":
			}
			c, h, _, gate, _ := fixture(t, s)
			if kind == "gate" {
				gate.err = ErrGateRed
			}
			if err := c.Enqueue(req(1)); err != nil {
				t.Fatal(err)
			}
			if kind == "gate" {
				validating(t, c, "owner/repo")
				settle(t, c, candidate(1))
			}
			r := next(t, c, "owner/repo")
			wantStatus, wantCorrections := Waiting, 0
			if kind == "gate" {
				wantStatus, wantCorrections = Correction, 1
			}
			if h.merges != 0 || r.Status != wantStatus || r.Corrections != wantCorrections {
				t.Fatalf("%+v merges=%d", r, h.merges)
			}
			if kind == "gate" && next(t, c, "owner/repo").Status != Empty {
				t.Fatal("red gate retained in queue")
			}
		})
	}
}

func TestValidationInfrastructureDoesNotBecomeCorrection(t *testing.T) {
	for _, failure := range []string{"commit", "directory", "worktree-add", "cleanup-green", "cleanup-red"} {
		t.Run(failure, func(t *testing.T) {
			s := ready()
			s.Head, s.Main = strings.Repeat("a", 40), strings.Repeat("b", 40)
			s.CIHead = s.Head
			root := t.TempDir()
			r := req(1)
			r.Path = root
			if failure == "directory" {
				r.Path = filepath.Join(root, "missing")
			}
			h := &fakeGitHub{snapshots: []Snapshot{s}}
			gate := &fakeGate{}
			if failure == "cleanup-red" {
				gate.err = ErrGateRed
			}
			fail := true
			g := CommandGit{Run: func(_ context.Context, spec runx.Spec) ([]byte, error) {
				switch spec.Args[0] {
				case "merge-tree":
					return []byte(strings.Repeat("c", 40)), nil
				case "-c":
					if fail && failure == "commit" {
						return nil, errors.New("commit failed")
					}
					return []byte(strings.Repeat("d", 40)), nil
				case "worktree":
					if fail && ((spec.Args[1] == "add" && failure == "worktree-add") || (spec.Args[1] == "remove" && strings.HasPrefix(failure, "cleanup-"))) {
						return nil, errors.New("worktree command failed")
					}
				}
				return nil, nil
			}}
			c := New(h, g, gate, validations(t), nil)
			if err := c.Enqueue(r); err != nil {
				t.Fatal(err)
			}
			if err := c.Enqueue(req(2)); err != nil {
				t.Fatal(err)
			}
			pinned := Candidate{Request: r, Head: s.Head}
			validating(t, c, r.Repository)
			settle(t, c, pinned)
			got, err := c.Next(context.Background(), r.Repository)
			if strings.HasPrefix(failure, "cleanup-") {
				wantStatus, wantCorrections, wantMerges := Merged, 0, 1
				if failure == "cleanup-red" {
					wantStatus, wantCorrections, wantMerges = Correction, 1, 0
				}
				if got.Status != wantStatus || got.Corrections != wantCorrections || h.merges != wantMerges || len(gate.paths) != 1 || err == nil {
					t.Fatalf("result=%+v merges=%d gate=%v err=%v", got, h.merges, gate.paths, err)
				}
				return
			}
			if got.Corrections != 0 || got.Status == Correction || got.Status == Human || h.merges != 0 || len(gate.paths) != 0 || (err == nil && got.Status != Waiting) {
				t.Fatalf("result=%+v merges=%d gate=%v err=%v", got, h.merges, gate.paths, err)
			}
			fail = false
			if failure == "directory" {
				if err := os.Mkdir(r.Path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			validating(t, c, r.Repository)
			settle(t, c, pinned)
			retry := next(t, c, r.Repository)
			if retry.Status != Merged || retry.Request.Number != 1 || retry.Corrections != 0 || retry.Rounds != 0 || !reflect.DeepEqual(h.order, []int{1}) {
				t.Fatalf("queue head lost after infrastructure failure: %+v order=%v", retry, h.order)
			}
		})
	}
}

func TestCommandGitUsesMergedTreeAndCleansAfterGateFailure(t *testing.T) {
	root := t.TempDir()
	head := strings.Repeat("a", 40)
	main := strings.Repeat("b", 40)
	tree := strings.Repeat("c", 40)
	commit := strings.Repeat("d", 40)
	var calls []runx.Spec
	g := CommandGit{Run: func(ctx context.Context, s runx.Spec) ([]byte, error) {
		if s.Timeout <= 0 || s.Path != "git" || ctx.Err() != nil {
			t.Fatalf("unbounded or canceled command: %+v", s)
		}
		calls = append(calls, s)
		switch s.Args[0] {
		case "merge-tree":
			return []byte(tree + "\n"), nil
		case "-c":
			return []byte(commit + "\n"), nil
		}
		return nil, nil
	}}
	r := Request{Path: root}
	got, conflict, err := g.MergeTree(context.Background(), r, head, main)
	if err != nil || conflict || got != tree {
		t.Fatalf("%s %v %v", got, conflict, err)
	}
	var path string
	err = g.WithWorktree(context.Background(), r, tree, head, main, func(_ context.Context, p string) error { path = p; return errors.New("gate failed") })
	if err == nil || filepath.Dir(filepath.Dir(path)) != root {
		t.Fatalf("path=%s err=%v", path, err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("temporary directory retained: %v", err)
	}
	if len(calls) != 4 || !reflect.DeepEqual(calls[0].Args, []string{"merge-tree", "--write-tree", head, main}) || !strings.Contains(strings.Join(calls[1].Args, " "), "commit-tree "+tree+" -p "+head+" -p "+main) || !reflect.DeepEqual(calls[2].Args, []string{"worktree", "add", "--detach", path, commit}) || !reflect.DeepEqual(calls[3].Args, []string{"worktree", "remove", "--force", path}) {
		t.Fatalf("calls=%+v", calls)
	}
}

type exitFailure int

func TestCommandGitPreservesGateErrorWhenCleanupFails(t *testing.T) {
	gateErr := errors.New("gate red")
	g := CommandGit{Run: func(_ context.Context, spec runx.Spec) ([]byte, error) {
		if spec.Args[0] == "-c" {
			return []byte(strings.Repeat("d", 40)), nil
		}
		if spec.Args[1] == "remove" {
			return nil, errors.New("cleanup failed")
		}
		return nil, nil
	}}
	err := g.WithWorktree(context.Background(), Request{Path: t.TempDir()}, strings.Repeat("c", 40), strings.Repeat("a", 40), strings.Repeat("b", 40), func(context.Context, string) error { return gateErr })
	if !errors.Is(err, gateErr) || !strings.Contains(err.Error(), "cleanup failed") {
		t.Fatalf("gate error or cleanup error lost: %v", err)
	}
}

func (e exitFailure) Error() string { return "git failed" }
func (e exitFailure) ExitCode() int { return int(e) }
func TestCommandGitDistinguishesConflictFromInfrastructure(t *testing.T) {
	for _, code := range []int{1, 128} {
		g := CommandGit{Run: func(context.Context, runx.Spec) ([]byte, error) { return nil, exitFailure(code) }}
		_, conflict, err := g.MergeTree(context.Background(), Request{}, strings.Repeat("a", 40), strings.Repeat("b", 40))
		if conflict != (code == 1) || (err != nil) != (code == 128) {
			t.Fatalf("code=%d conflict=%v err=%v", code, conflict, err)
		}
	}
}
func TestMainMovesDuringGateNeverMergesStaleTree(t *testing.T) {
	c, h, _, gate, _ := fixture(t, ready())
	gate.release = make(chan error, 1)
	if err := c.Enqueue(req(1)); err != nil {
		t.Fatal(err)
	}
	moveMain := func(main string) {
		s := ready()
		s.Main = main
		h.snapshots = []Snapshot{s}
	}
	validating(t, c, "owner/repo")
	moveMain("main-2")
	validating(t, c, "owner/repo")
	gate.release <- nil
	settle(t, c, candidate(1))
	if r := next(t, c, "owner/repo"); r.Status != Waiting || r.Rounds != 1 || r.Reason != "main advanced; validate again" {
		t.Fatalf("stale green must count one catch-up round: %+v", r)
	}
	validating(t, c, "owner/repo")
	moveMain("main-3")
	gate.release <- nil
	settle(t, c, candidate(1))
	r := next(t, c, "owner/repo")
	var mains []string
	for _, p := range gate.prepared {
		mains = append(mains, p.Main)
	}
	if r.Status != Human || r.Rounds != 2 || h.merges != 0 || !reflect.DeepEqual(mains, []string{"main", "main-2"}) {
		t.Fatalf("result=%+v merges=%d gate mains=%v", r, h.merges, mains)
	}
}

// A green verdict whose squash recheck finds main moved counts one catch-up
// round and is dropped, so the next round validates the new main instead of
// counting the same move again.
func TestMainMovesAfterGreenRerunsGateOnce(t *testing.T) {
	moved := ready()
	moved.Main = "main-2"
	for name, tc := range map[string]struct {
		recheck     func(h *fakeGitHub)
		squashCalls int
	}{
		"recheck snapshot": {func(h *fakeGitHub) { h.snapshots, h.reads = []Snapshot{ready(), moved}, 0 }, 0},
		"squash refused":   {func(h *fakeGitHub) { h.mergeErr = ErrMainAdvanced }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			c, h, _, gate, _ := fixture(t, ready())
			gate.release = make(chan error, 2)
			if err := c.Enqueue(req(1)); err != nil {
				t.Fatal(err)
			}
			validating(t, c, "owner/repo")
			gate.release <- nil
			settle(t, c, candidate(1))
			tc.recheck(h)
			if r := next(t, c, "owner/repo"); r.Status != Waiting || r.Rounds != 1 || r.Reason != "main advanced; validate again" {
				t.Fatalf("main moved after green must count one catch-up round: %+v", r)
			}
			h.snapshots, h.reads, h.mergeErr = []Snapshot{moved}, 0, nil
			validating(t, c, "owner/repo")
			var mains []string
			for _, p := range gate.prepared {
				mains = append(mains, p.Main)
			}
			if h.merges != tc.squashCalls || !reflect.DeepEqual(mains, []string{"main", "main-2"}) {
				t.Fatalf("squash calls=%d gate mains=%v", h.merges, mains)
			}
		})
	}
}

// A new queue head waits for the old head's gate, which is never canceled,
// and that gate's verdict is not kept for the old head's return.
func TestQueueHeadChangeWaitsForOldGate(t *testing.T) {
	c, h, g, gate, _ := fixture(t, ready())
	gate.release = make(chan error, 1)
	old := req(1)
	old.QueueID = "q1"
	if err := c.Enqueue(old); err != nil {
		t.Fatal(err)
	}
	validating(t, c, "owner/repo")
	newer := req(3)
	newer.QueueID = "q3"
	lane := New(h, g, gate, c.validations, nil)
	if err := lane.Enqueue(newer); err != nil {
		t.Fatal(err)
	}
	behind := ready()
	behind.Head, behind.CIHead = "head-3", "head-3"
	h.snapshots = []Snapshot{behind}
	validating(t, lane, "owner/repo")
	h.snapshots = []Snapshot{current()}
	validating(t, lane, "owner/repo")
	if h.merges != 0 || len(gate.prepared) != 1 {
		t.Fatalf("new head overlapped the old gate: merges=%d gates=%d", h.merges, len(gate.prepared))
	}
	gate.release <- nil
	settle(t, c, Candidate{Request: old, Head: "head"})
	if r := next(t, lane, "owner/repo"); r.Status != Merged || r.Request.Number != 3 || h.merges != 1 || !reflect.DeepEqual(gate.canceled, []bool{false}) {
		t.Fatalf("result=%+v merges=%d canceled=%v", r, h.merges, gate.canceled)
	}
	returned := New(h, g, gate, c.validations, nil)
	if err := returned.Enqueue(old); err != nil {
		t.Fatal(err)
	}
	h.snapshots = []Snapshot{ready()}
	validating(t, returned, "owner/repo")
	if len(gate.prepared) != 2 {
		t.Fatalf("old head reused a discarded verdict: gates=%d", len(gate.prepared))
	}
}

func TestCloseCancelsGateAndRefusesValidation(t *testing.T) {
	c, h, _, gate, _ := fixture(t, ready())
	gate.release = make(chan error)
	if err := c.Enqueue(req(1)); err != nil {
		t.Fatal(err)
	}
	validating(t, c, "owner/repo")
	if err := c.validations.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	r, err := c.Next(context.Background(), "owner/repo")
	if !errors.Is(err, ErrValidationsClosed) || r.Corrections != 0 || h.merges != 0 || !reflect.DeepEqual(gate.canceled, []bool{true}) {
		t.Fatalf("result=%+v err=%v merges=%d canceled=%v", r, err, h.merges, gate.canceled)
	}
}

func TestDeploymentPolicyBelongsToRepository(t *testing.T) {
	c, h, _, _, d := fixture(t, current())
	first := req(1)
	first.DeployWorkflow = "deploy"
	first.SmokeCommand = "smoke"
	if err := c.Enqueue(first); err != nil {
		t.Fatal(err)
	}
	if err := c.Enqueue(req(2)); err != nil {
		t.Fatal(err)
	}
	if err := c.Enqueue(req(3)); err != nil {
		t.Fatal(err)
	}
	next(t, c, first.Repository)
	next(t, c, first.Repository)
	d.state = DeploymentPending
	r := next(t, c, first.Repository)
	if r.Status != Waiting || h.merges != 2 {
		t.Fatalf("repository deployment barrier lost: %+v merges=%d", r, h.merges)
	}
}

// A Snapshot failure keeps the ticket Waiting (status judgment unchanged) but
// the reason must name which step failed, distinguishably per step, and must
// never surface a raw external error an implementation did not sanitize.
func TestSnapshotFailureReasonNamesStepAndStaysSafe(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"pr", &SnapshotError{Step: "pr", Reason: "PR not explicitly mergeable"}, "merge snapshot unavailable: pr: PR not explicitly mergeable"},
		{"duplicate-pr", &SnapshotError{Step: "duplicate-pr", Reason: "multiple ticket PRs"}, "merge snapshot unavailable: duplicate-pr: multiple ticket PRs"},
		{"main", &SnapshotError{Step: "main", Reason: "main unavailable"}, "merge snapshot unavailable: main: main unavailable"},
		{"fetch", &SnapshotError{Step: "fetch", Reason: "fixed commits unavailable"}, "merge snapshot unavailable: fetch: fixed commits unavailable"},
		{"merge-base", &SnapshotError{Step: "merge-base", Reason: "merge base unavailable"}, "merge snapshot unavailable: merge-base: merge base unavailable"},
		{"policy", &SnapshotError{Step: "policy", Reason: "changed path requires manual approval or new lane validation"}, "merge snapshot unavailable: policy: changed path requires manual approval or new lane validation"},
		{"checks", &SnapshotError{Step: "checks", Reason: "GitHub request failed"}, "merge snapshot unavailable: checks: GitHub request failed"},
		{"unsanitized fallback", errors.New("raw external failure TEST-PLACEHOLDER-CRED"), "merge snapshot unavailable: unspecified"},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, h, _, _, _ := fixture(t, ready())
			h.snapshotErr = tc.err
			if err := c.Enqueue(req(1)); err != nil {
				t.Fatal(err)
			}
			r := next(t, c, "owner/repo")
			if r.Status != Waiting || r.Reason != tc.want {
				t.Fatalf("status=%v reason=%q want=%q", r.Status, r.Reason, tc.want)
			}
			if strings.Contains(r.Reason, "TEST-PLACEHOLDER-CRED") {
				t.Fatalf("credential leaked into reason: %q", r.Reason)
			}
			if seen[r.Reason] {
				t.Fatalf("reason not distinguishable from an earlier step: %q", r.Reason)
			}
			seen[r.Reason] = true
		})
	}
}

func TestReviewRequiredLeavesQueue(t *testing.T) {
	c, h, _, _, _ := fixture(t, current())
	h.snapshotErr = ErrReviewRequired
	for _, n := range []int{1, 2} {
		if err := c.Enqueue(req(n)); err != nil {
			t.Fatal(err)
		}
	}
	r := next(t, c, "owner/repo")
	if r.Status != Review || r.Request.Number != 1 || r.Reason != "lane 2 requires resolver review" {
		t.Fatalf("review result=%+v", r)
	}
	h.snapshotErr = nil
	r = next(t, c, "owner/repo")
	if r.Status != Merged || r.Request.Number != 2 {
		t.Fatalf("later PR blocked by review: %+v", r)
	}
}
