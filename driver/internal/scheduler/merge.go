package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/github"
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
	"github.com/vmxmy/orca-factory/driver/internal/mergechannel"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
	"github.com/vmxmy/orca-factory/driver/internal/task"
	"github.com/vmxmy/orca-factory/driver/internal/usage"
)

func readMergeHandoff(t *Ticket, comments []task.Comment) {
	rows := append([]task.Comment(nil), comments...)
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].ID < rows[j].ID
		}
		return rows[i].CreatedAt.Before(rows[j].CreatedAt)
	})
	seen := map[string]string{}
	for _, c := range rows {
		if !c.CarriesProtocol() {
			continue
		}
		for _, line := range strings.Split(c.Body, "\n") {
			if strings.HasPrefix(line, merge.ProgressPrefix) {
				var p merge.Progress
				if json.Unmarshal([]byte(strings.TrimPrefix(line, merge.ProgressPrefix)), &p) != nil {
					t.MergeProblem = "invalid merge progress"
				} else {
					if !deploymentTransition(t.Progress, &p) || (t.deploymentReservedQueue == p.QueueID && t.Progress != nil && t.Progress.Deployment == nil && p.Deployment != nil) {
						t.MergeProblem = "conflicting deployment progress"
					}
					if p.Phase == "merge-intent" || p.Phase == "merged" {
						t.deploymentReservedQueue = p.QueueID
					}
					t.Progress = &p
				}
			}
			if strings.HasPrefix(line, merge.HandoffPrefix) {
				raw := strings.TrimPrefix(line, merge.HandoffPrefix)
				var h merge.Handoff
				if json.Unmarshal([]byte(raw), &h) != nil {
					t.MergeProblem = "invalid handoff"
					continue
				}
				if old, ok := seen[h.QueueID]; ok && old != raw {
					t.MergeProblem = "conflicting handoff"
				}
				seen[h.QueueID] = raw
				if old := t.Progress; old != nil && old.QueueID != h.QueueID && (old.Phase == "correction" || old.Phase == "human") && unmergedDeploymentDecision(old) && deploymentIdentity(*t) == nil {
					// The new validated handoff supersedes an unmerged correction, not a deployment.
					t.Progress = nil
				}
				t.Handoff = &h
			}
		}
	}
	if t.Progress != nil && t.Progress.Deployment != nil {
		if err := deploymentIdentity(*t); err != nil {
			t.Progress = nil
			t.MergeProblem = ""
			if t.Handoff != nil {
				t.MergeProblem = err.Error()
			}
		}
	}
}

// AdvanceMerges reconstructs FIFO from external frozen evidence each tick. It
// attempts only the oldest ticket per canonical repository, retaining ownership
// until both the merged receipt and Done write are confirmed.
func (r *Runtime) AdvanceMerges(ctx context.Context, tickets []Ticket) error {
	groups := map[string][]Ticket{}
	for _, t := range tickets {
		repo := r.Repositories[t.Repo].Env["AGENT_GH_REPO"]
		groups[repo] = append(groups[repo], t)
	}
	var problems []error
	names := make([]string, 0, len(groups))
	for repo := range groups {
		names = append(names, repo)
	}
	sort.Strings(names)
	for _, repo := range names {
		rows := groups[repo]
		blocked := false
		for _, t := range rows {
			if t.Handoff == nil || t.MergeProblem != "" || t.Handoff.QueueID == "" || t.Handoff.EnqueuedAt.IsZero() {
				problems = append(problems, fmt.Errorf("merge waiting %s: missing or conflicting durable handoff", t.Identifier))
				blocked = true
			}
		}
		if blocked {
			continue
		}
		sort.Slice(rows, func(i, j int) bool {
			a, b := rows[i].Handoff, rows[j].Handoff
			if a.EnqueuedAt.Equal(b.EnqueuedAt) {
				return a.QueueID < b.QueueID
			}
			return a.EnqueuedAt.Before(b.EnqueuedAt)
		})
		// A parked or just resumed head awaits a person or the resolver: no
		// automatic recovery may rewrite its ownership.
		head := rows[0]
		waiting := head.Parked != "" || head.Resumed
		if waiting || head.Owner == machine.OwnerResolver || head.Owner == machine.OwnerHuman {
			if p := head.Progress; !waiting && p != nil && deploymentBatchBinding(p.Deployment) != nil {
				rolled, err := fileExists(r.selfMarker(deploymentSHA(p), markerRolledBack))
				if err != nil {
					problems = append(problems, err)
				}
				drained, drainErr := fileExists(r.selfMarker(deploymentSHA(p), markerDrained))
				if drainErr != nil {
					problems = append(problems, drainErr)
				}
				if rolled && r.Version != deploymentSHA(p) || !rolled && drained {
					problems = append(problems, r.resumeDeployBatch(ctx, rows, p.Deployment.Batch))
				}
			}
			reason := string(head.Owner)
			if head.Parked != "" {
				reason = "parked: " + head.Parked
			}
			if p := head.Progress; p != nil && p.Deployment != nil && p.Deployment.Reason != "" {
				reason = p.Deployment.Reason
			}
			runx.LoggerFrom(ctx).Info("merge lane paused: head ticket awaits recovery", "ticket", head.Identifier, "repo", repo, "owner", head.Owner, "reason", reason, "queued", len(rows)-1)
			continue
		}
		if err := r.advanceMergeQueue(ctx, rows); err != nil {
			problems = append(problems, fmt.Errorf("merge waiting %s: %w", rows[0].Identifier, err))
		}
	}
	return errors.Join(problems...)
}
func (r *Runtime) advanceMerge(ctx context.Context, t Ticket) error {
	return r.mergeTicket(ctx, t, nil)
}

func (r *Runtime) mergeTicket(ctx context.Context, t Ticket, merged func(*merge.Progress) error) (resultErr error) {
	if err := r.verifyFreshDecision(ctx, t, ""); err != nil {
		return err
	}
	var cleanupErr error
	defer func() { resultErr = errors.Join(resultErr, cleanupErr) }()
	h := t.Handoff
	env := r.Repositories[t.Repo].Env
	if h.Version != 1 || h.TicketID != t.ID || h.Identifier != t.Identifier || h.Repository != env["AGENT_GH_REPO"] || !identifier.MatchString(h.Unit) || h.PR <= 0 || !commitID(h.Head) || !commitID(h.Baseline) || h.GateSpec == "" || h.GateOutput == "" || h.ReviewOutput == "" || h.Run == "" || h.Task == "" || !filepath.IsAbs(h.Worktree) || h.Attempt < 1 || h.Corrections < 0 || h.Infra < 0 || h.CatchupRounds < 0 {
		return errors.New("incomplete validation identity")
	}
	if err := h.Validated(); err != nil {
		return err
	}
	if err := deploymentConfig(env); err != nil {
		return err
	}
	if _, err := r.githubClient(); err != nil {
		return err
	}
	owner, repo, ok := strings.Cut(h.Repository, "/")
	if !ok || owner == "" || repo == "" {
		return errors.New("invalid repository")
	}
	a := &mergeAdapter{runtime: r, ticket: t, owner: owner, repo: repo}
	if p := t.Progress; p != nil && p.QueueID == h.QueueID && p.Phase != "merge-intent" && p.Phase != "merged" && p.Phase != "waiting" && p.Phase != "correction" && p.Phase != "human" {
		return errors.New("unknown merge progress")
	}
	rounds, progressErr := mergeRounds(t)
	if progressErr != nil {
		return progressErr
	}
	pr, err := a.readPR(ctx)
	if errors.Is(err, errHeadRef) || errors.Is(err, errPRIdentity) || errors.Is(err, errPRClosed) {
		return r.mergeDecision(ctx, t, "", merge.Result{Status: merge.Review, Reason: err.Error(), Rounds: rounds})
	}
	if err != nil {
		return err
	}
	sha, receipted := "", false
	if pr.Merged {
		sha = pr.MergeSHA
		if p := t.Progress; p != nil && p.QueueID == h.QueueID {
			if (p.Phase != "merge-intent" && p.Phase != "merged") || p.Version != 1 || p.TicketID != t.ID || p.Repository != h.Repository || p.Head != h.Head || p.PR != h.PR || (!commitID(p.Main) && (!p.MainUnknown || p.Main != "" || p.Phase != "merged")) || (p.MainUnknown && p.Main != "") || (p.MergeSHA != "" && p.MergeSHA != sha) {
				return errors.New("conflicting merge progress")
			}
			a.main = p.Main
			receipted = p.Phase == "merged"
		}
	} else {
		if err = r.verifyFreshDecision(ctx, t, githubSquash); err != nil {
			return err
		}
		held, precheckErr := r.mergePrecheck(ctx, t)
		if precheckErr != nil {
			return precheckErr
		}
		if held {
			return r.mergeDecision(ctx, t, "", merge.Result{Status: merge.HumanDirect, Reason: "merge precheck failed at PR head; resolve it and push a new head", Rounds: rounds})
		}
		channel := merge.New(a, merge.CommandGit{Run: r.Run}, a, r.mergeValidations(), nil)
		req := merge.Request{Repository: h.Repository, Path: t.Repo, Number: h.PR, Ticket: t.Identifier, QueueID: h.QueueID, CatchupRounds: rounds, ExternalEvidence: resolverApproved(t)}
		if err = channel.Enqueue(req); err != nil {
			return err
		}
		result, err := channel.Next(ctx, h.Repository)
		if errors.Is(err, merge.ErrWorktreeCleanup) {
			cleanupErr = merge.ErrWorktreeCleanup
		}
		if err != nil && (!errors.Is(err, merge.ErrWorktreeCleanup) || (result.Status != merge.Merged && result.Status != merge.Correction && result.Status != merge.Human && result.Status != merge.Waiting)) {
			return err
		}
		if result.Status == merge.Validating {
			r.board(ctx, t, machine.PhaseMergeQueue, result.Reason)
			return nil
		}
		if result.Status != merge.Merged {
			main := a.main
			if result.Main != "" {
				main = result.Main
			}
			return r.mergeDecision(ctx, a.ticket, main, result)
		}
		sha = result.MergeSHA
	}
	if err := r.GitHub.UniqueTicketPR(ctx, owner, repo, t.Identifier, h.PR, true); err != nil {
		return err
	}
	if !commitID(sha) {
		return errors.New("merged SHA missing")
	}
	// GitHub's merge API cannot pin base: a merge outside the lane after the last
	// main read lands this head on a main no gate validated. A merged receipt
	// either passed this comparison, holds its failure as a paused deployment, or
	// came from driver release, whose main is historical and answered for by the
	// person who released.
	moved := ""
	if a.main != "" && !receipted {
		parents, err := r.GitHub.CommitParents(ctx, owner, repo, sha)
		if err != nil {
			return fmt.Errorf("squash parent unavailable: %w", err)
		}
		if len(parents) != 1 || parents[0] != a.main {
			moved = fmt.Sprintf("squash %s landed on parent %s, not pinned main %s", sha, strings.Join(parents, ","), a.main)
		}
	}
	progress := merge.Progress{Version: 1, QueueID: h.QueueID, TicketID: t.ID, Repository: h.Repository, PR: h.PR, Head: h.Head, Main: a.main, MainUnknown: a.main == "", MergeSHA: sha, Phase: "merged", CatchupRounds: rounds, Corrections: h.Corrections, Infra: h.Infra, Attempt: h.Attempt}
	if a.ticket.Progress != nil && a.ticket.Progress.QueueID == h.QueueID {
		mergechannel.RetainMergeProgress(&progress, a.ticket.Progress)
	}
	progress.Deployment = deploymentFor(a.ticket, env)
	if moved != "" {
		if progress.Deployment == nil {
			return r.mergeDecision(ctx, a.ticket, a.main, merge.Result{Status: merge.Human, Reason: moved, Rounds: rounds})
		}
		// The paused deployment keeps this squash a barrier at the head of the
		// repository's queue until the resolver reconciles the unvalidated main.
		held := *progress.Deployment
		progress.Deployment = &held
		return r.pauseDeployment(ctx, a.ticket, &progress, moved)
	}
	if merged != nil {
		return merged(&progress)
	}
	if progress.Deployment != nil {
		if err := r.advanceDeployment(ctx, t, &progress); err != nil {
			return err
		}
	}
	// Persist the result while retaining merge ownership. A failed Done write
	// leaves the same FIFO head to reconcile from GitHub on the next tick.
	b, _ := json.Marshal(progress)
	if err = r.mergeComment(ctx, t, merge.ProgressPrefix+string(b)); err != nil {
		return err
	}
	if err = r.markDone(ctx, t); err != nil {
		return err
	}
	r.writeMergeLedger(ctx, t, *h, sha)
	// A failed final comment must not suppress cleanup after confirmed Done.
	defer r.cleanupMerged(ctx, t)
	return r.mergeComment(ctx, t, fmt.Sprintf("已合并: PR #%d squash %s\n阶段: %s\n归属: %s\n%s%s", h.PR, sha, machine.PhaseMerged, machine.OwnerNone, merge.ProgressPrefix, b))
}

// mergePrecheck runs AGENT_MERGE_PRECHECK_CMD against the frozen head from the
// checkout, so a held ticket costs no worktree. Exit 1 holds this ticket and
// lets the rest of the queue pass; anything else keeps the ticket waiting,
// because a broken command says nothing about the PR.
func (r *Runtime) mergePrecheck(ctx context.Context, t Ticket) (bool, error) {
	cmd := r.Repositories[t.Repo].Env["AGENT_MERGE_PRECHECK_CMD"]
	if cmd == "" {
		return false, nil
	}
	if _, err := r.command(ctx, t.Repo, "git", "fetch", "--no-tags", "origin", t.Handoff.Head); err != nil {
		return false, errors.New("merge precheck unavailable: head fetch failed")
	}
	run := r.Run
	if run == nil {
		run = runx.Run
	}
	_, err := run(ctx, runx.Spec{Path: "bash", Args: []string{"-c", cmd}, Dir: t.Repo, Env: append(os.Environ(), "AGENT_MERGE_HEAD="+t.Handoff.Head), Timeout: time.Minute})
	if err == nil {
		return false, nil
	}
	var code interface{ ExitCode() int }
	if ctx.Err() == nil && errors.As(err, &code) && code.ExitCode() == 1 {
		return true, nil
	}
	return false, errors.New("merge precheck unavailable: command did not report a verdict")
}

func (r *Runtime) mergeComment(ctx context.Context, t Ticket, body string) error {
	client := r.Clients[t.Repo]
	rows, err := client.ListComments(ctx, t.ID)
	if err != nil {
		return errors.New("merge receipt read failed")
	}
	for _, c := range rows {
		if c.Body == body {
			return nil
		}
	}
	if _, err = client.CreateComment(ctx, t.ID, body); err == nil {
		return nil
	}
	rows, readErr := client.ListComments(ctx, t.ID)
	if readErr == nil {
		for _, c := range rows {
			if c.Body == body {
				return nil
			}
		}
	}
	return errors.New("merge receipt write unconfirmed")
}

// errHeadRef marks a frozen PR whose head is not the sole agent push target;
// only the resolver can move the head, so the queue hands it over for review.
var errHeadRef = errors.New("head ref 复核")

var errPRIdentity = errors.New("PR identity changed")
var errPRClosed = errors.New("PR closed without merge")

type mergeAdapter struct {
	runtime           *Runtime
	ticket            Ticket
	owner, repo, main string
}

func (a *mergeAdapter) Prepare(ctx context.Context, c merge.Candidate) (merge.GateRun, error) {
	gate := mergechannel.Gate{
		Handoff: *a.ticket.Handoff,
		Env:     a.runtime.Repositories[a.ticket.Repo].Env,
		Command: a.runtime.command,
		Run:     a.runtime.Run,
	}
	return gate.Prepare(ctx, c)
}

// mergeValidations is created on first use by the inspection goroutine and
// lives as long as the serve process.
func (r *Runtime) mergeValidations() *merge.Validations {
	if r.merges == nil {
		r.merges = merge.NewValidations()
	}
	return r.merges
}

// Close stops this process's merged-result gates and waits up to wait for
// their worktree cleanup. A later serve reruns them rather than trusting them.
func (r *Runtime) Close(wait time.Duration) error {
	var problems []error
	if r.reviews != nil {
		problems = append(problems, r.reviews.close(wait))
	}
	if r.merges != nil {
		problems = append(problems, r.merges.Close(wait))
	}
	return errors.Join(problems...)
}

func (a *mergeAdapter) readPR(ctx context.Context) (github.PullRequest, error) {
	h := a.ticket.Handoff
	p, err := a.runtime.GitHub.GetPR(ctx, a.owner, a.repo, h.PR)
	if err != nil {
		return p, err
	}
	if p.Number != h.PR || p.Head.SHA != h.Head || p.Head.Repo.FullName != h.Repository || p.Base.Ref != "main" || p.Base.Repo.FullName != h.Repository {
		return p, errPRIdentity
	}
	if want := mergechannel.HandoffBranch(h); p.Head.Ref != want {
		return p, fmt.Errorf("%w: head ref %s, want %s", errHeadRef, p.Head.Ref, want)
	}
	if !p.Merged && p.State == "closed" {
		return p, errPRClosed
	}
	return p, nil
}

func (a *mergeAdapter) Snapshot(ctx context.Context, _ merge.Request) (merge.Snapshot, error) {
	p, err := a.readPR(ctx)
	if err != nil {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "pr", Reason: err.Error()}
	}
	if p.Merged || p.State != "open" || p.Draft == nil || *p.Draft || p.Mergeable == nil {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "pr", Reason: "PR not explicitly mergeable"}
	}
	if err := a.runtime.GitHub.UniqueTicketPR(ctx, a.owner, a.repo, a.ticket.Identifier, a.ticket.Handoff.PR, false); err != nil {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "duplicate-pr", Reason: err.Error()}
	}
	main, err := a.runtime.GitHub.MainSHA(ctx, a.owner, a.repo)
	if err != nil || !commitID(main) {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "main", Reason: "main unavailable"}
	}
	a.main = main
	run := func(args ...string) ([]byte, error) { return a.runtime.command(ctx, a.ticket.Repo, "git", args...) }
	if _, err = run("fetch", "--no-tags", "origin", p.Head.SHA, main); err != nil {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "fetch", Reason: "fixed commits unavailable"}
	}
	raw, err := run("merge-base", p.Head.SHA, main)
	base := strings.TrimSpace(string(raw))
	if err != nil || !commitID(base) {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "merge-base", Reason: "merge base unavailable"}
	}
	paths := func(head string) ([]string, error) {
		b, e := run("diff", "--name-only", "--no-renames", "-z", base, head, "--")
		if e != nil {
			return nil, &merge.SnapshotError{Step: "diff", Reason: "changed paths unavailable"}
		}
		if len(b) > 0 && b[len(b)-1] != 0 {
			return nil, &merge.SnapshotError{Step: "diff", Reason: "incomplete paths"}
		}
		return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), nil
	}
	prFiles, err := paths(p.Head.SHA)
	if err != nil {
		return merge.Snapshot{}, err
	}
	if err := a.policy(prFiles); errors.Is(err, merge.ErrReviewRequired) || errors.Is(err, merge.ErrHumanRequired) {
		return merge.Snapshot{}, err
	} else if err != nil {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "policy", Reason: err.Error()}
	}
	checks, err := a.runtime.GitHub.MergeChecks(ctx, a.owner, a.repo, p.Head.SHA)
	if err != nil {
		return merge.Snapshot{}, &merge.SnapshotError{Step: "checks", Reason: err.Error()}
	}
	failedRuns, err := readFailedRuns(ctx, a.runtime.GitHub, a.owner, a.repo, checks)
	if err != nil {
		return merge.Snapshot{}, err
	}
	if !*p.Mergeable {
		p.MergeableState = "dirty"
	}
	return merge.Snapshot{Head: p.Head.SHA, Main: main, CIHead: p.Head.SHA, CIGreen: checks.Green, CIFailed: checks.Failed, FailedChecks: checks.FailedNames, FailedRuns: failedRuns, MergeableState: p.MergeableState, Behind: base != main}, nil
}

// readFailedRuns reads back every workflow run behind a finished CI failure,
// so the merge channel decides on GitHub's own run_attempt and conclusion.
func readFailedRuns(ctx context.Context, gh *github.Client, owner, repo string, checks github.CheckResult) ([]merge.FailedRun, error) {
	if !checks.Failed || len(checks.FailedRuns) == 0 {
		return nil, nil
	}
	runs := make([]merge.FailedRun, 0, len(checks.FailedRuns))
	for _, run := range checks.FailedRuns {
		attempt, completed, failed, err := gh.RunAttempt(ctx, owner, repo, run.ID)
		if err != nil {
			return nil, &merge.SnapshotError{Step: "run-attempt", Reason: err.Error()}
		}
		state := merge.RunPassed
		if !completed {
			state = merge.RunPending
		} else if failed {
			state = merge.RunFailed
		}
		runs = append(runs, merge.FailedRun{ID: run.ID, Attempt: attempt, State: state, Checks: run.Checks})
	}
	return runs, nil
}

func (a *mergeAdapter) RerunFailedJobs(ctx context.Context, _ merge.Request, runIDs []int64) error {
	var msgs []string
	for _, id := range runIDs {
		if err := a.runtime.GitHub.RerunFailedJobs(ctx, a.owner, a.repo, id); err != nil {
			msgs = append(msgs, fmt.Sprintf("run %d: %v", id, err))
		}
	}
	if len(msgs) > 0 {
		return errors.New(strings.Join(msgs, "; "))
	}
	return nil
}
func (a *mergeAdapter) Squash(ctx context.Context, req merge.Request, head, main string) (string, error) {
	if err := a.runtime.verifyFreshDecision(ctx, a.ticket, githubSquash); err != nil {
		return "", err
	}
	fresh, err := a.Snapshot(ctx, req)
	if err != nil {
		return "", err
	}
	if fresh.Main != main {
		return "", merge.ErrMainAdvanced
	}
	if fresh.Head != head || !fresh.CIGreen || fresh.MergeableState != "clean" {
		return "", errors.New("validation changed")
	}
	h := a.ticket.Handoff
	intent := merge.Progress{Version: 1, QueueID: h.QueueID, TicketID: h.TicketID, Repository: h.Repository, PR: h.PR, Head: head, Main: main, Phase: "merge-intent", CatchupRounds: req.CatchupRounds, Corrections: h.Corrections, Infra: h.Infra, Attempt: h.Attempt}
	if a.ticket.Progress != nil && a.ticket.Progress.QueueID == h.QueueID {
		mergechannel.RetainMergeProgress(&intent, a.ticket.Progress)
	}
	intent.Deployment = deploymentFor(a.ticket, a.runtime.Repositories[a.ticket.Repo].Env)
	raw, _ := json.Marshal(intent)
	if err := a.runtime.mergeComment(ctx, a.ticket, merge.ProgressPrefix+string(raw)); err != nil {
		return "", err
	}
	a.ticket.Progress = &intent
	if err := a.runtime.verifyFreshDecision(ctx, a.ticket, githubSquash); err != nil {
		return "", err
	}
	// The durable write can take time; reread all pinned evidence afterwards.
	fresh, err = a.Snapshot(ctx, req)
	if err != nil {
		return "", err
	}
	if fresh.Main != main {
		return "", merge.ErrMainAdvanced
	}
	if fresh.Head != head || !fresh.CIGreen || fresh.MergeableState != "clean" {
		return "", errors.New("validation changed after intent")
	}
	p, err := a.runtime.GitHub.MergePR(ctx, a.owner, a.repo, req.Number, head)
	if err != nil {
		return "", err
	}
	if p.Head.SHA != head {
		return "", errors.New("merged head changed")
	}
	return p.MergeSHA, nil
}

func (a *mergeAdapter) policy(files []string) error {
	return mergechannel.Policy(a.runtime.Repositories[a.ticket.Repo].Env, a.ticket.Handoff.Lane, resolverApproved(a.ticket), files)
}

// writeMergeLedger appends one deduped ledger row for a confirmed merge without
// blocking cleanup. Usage collection failure only omits the usage field.
func (r *Runtime) writeMergeLedger(ctx context.Context, t Ticket, h merge.Handoff, sha string) {
	_ = sha
	client := r.Clients[t.Repo]
	merge.FinishRunLedger(ctx, merge.LedgerRow{
		Ticket: t.Identifier, Lane: h.Lane, Outcome: "merged",
		Corrections: h.Corrections, PR: h.PR,
		Minutes:   time.Since(h.EnqueuedAt).Minutes(),
		StartedAt: h.EnqueuedAt, FinishedAt: time.Now().UTC(),
	}, func(ctx context.Context) ([]string, error) {
		rows, err := client.ListComments(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		bodies := make([]string, 0, len(rows))
		for _, c := range rows {
			bodies = append(bodies, c.Body)
		}
		return bodies, nil
	}, func(ctx context.Context, body string) error {
		_, err := client.CreateComment(ctx, t.ID, body)
		return err
	}, func(ctx context.Context, ticket string) (*usage.TicketUsage, error) {
		usageCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		u, err := usage.Collect(usageCtx, ticket, []string{h.Worktree})
		if err != nil {
			return nil, err
		}
		return &u, nil
	}, func(msg string, err error) { slog.Warn(msg, "err", err) })
}
