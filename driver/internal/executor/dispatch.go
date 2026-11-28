package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/maintenance"
	"github.com/vmxmy/orca-factory/driver/internal/modelhealth"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
)

// startDispatch is the write boundary for both first workers and corrections.
// Persist intent before I/O, then preserve every usable association even when
// the command returns an error. Completion belongs only to this dispatch.
func (e *Executor) startDispatch(ctx context.Context, c Config, t Ticket, cp *checkpoint, opts orca.StartOptions) error {
	return e.startDispatchWithRequest(ctx, c, t, cp, opts, workerRequest(t, c, cp, "worker"))
}

// workerRequest scopes a dispatch mutation to its correction round and, after
// an unstarted worker was redone in the same round, to that restart.
func workerRequest(t Ticket, c Config, cp *checkpoint, step string) string {
	if cp.Restarts > 0 {
		step = fmt.Sprintf("%s-restart%d", step, cp.Restarts)
	}
	return scopedRequest(t, c, step, cp.Corrections+1)
}

func (e *Executor) startDispatchWithRequest(ctx context.Context, c Config, t Ticket, cp *checkpoint, opts orca.StartOptions, request string) error {
	release, err := maintenance.Admission()
	if err != nil {
		return err
	}
	defer release()
	if err = e.freshExecution(ctx, t); err != nil {
		return err
	}
	prior, err := readCheckpoint(c, t)
	if err != nil {
		return err
	}
	cp.Task, cp.Dispatch = opts.Task, ""
	cp.PendingParent = ""
	cp.Pending, cp.Completed, cp.Settled = true, false, false
	cp.UnobservedSince, cp.DispatchStartedAt = time.Time{}, time.Time{}
	if cp.StartedAt == "" {
		cp.StartedAt = e.Now().UTC().Format(time.RFC3339)
	}
	if opts.Agent != "" {
		// Until a receipt confirms the started agent, no terminal of this
		// dispatch counts as running a known model.
		cp.Launch = launchUnconfirmed
	}
	if err := saveCheckpoint(c, t, *cp); err != nil {
		return err
	}
	receipt, callErr := e.workerStart(ctx, request, opts)
	if errors.Is(callErr, maintenance.ErrRefused) {
		// Refused before reaching Orca: drop the uncertain intent so a later
		// executor replays from the prior state instead of awaiting evidence.
		return errors.Join(callErr, restoreCheckpoint(c, t, prior))
	}
	if task := receiptID(receipt, "task"); task != "" {
		cp.Task = task
	}
	if opts.Agent != "" && receipt != nil {
		launched, ok := effectiveLaunch(receipt)
		if !ok {
			launched = modelhealth.Ref{Agent: opts.Agent, Model: opts.Model, Effort: opts.Effort}
		}
		cp.Launch = launched.String()
	}
	cp.Dispatch = receiptID(receipt, "dispatch")
	if path := orca.ReceiptWorktree(receipt); path != "" {
		cp.Worktree = path
	}
	cp.Pending = (callErr != nil && !orca.IsInvalidArgument(callErr)) || (callErr == nil && (cp.Task == "" || cp.Dispatch == ""))
	if err := saveCheckpoint(c, t, *cp); err != nil {
		if callErr != nil {
			return errors.Join(err, &unconfirmedDispatchError{cause: callErr})
		}
		return err
	}
	if callErr != nil {
		// A terminal-reuse rejection (stale handle or no agent) or a rejected
		// agent/model/effort is a definite outcome, not an uncertain one: pass
		// it through so the caller can fall back to another start.
		if orca.IsTerminalStale(callErr) || orca.IsInvalidArgument(callErr) {
			return callErr
		}
		return fmt.Errorf("worker start uncertain; reconcile dispatch before retry: %w", safeDependencyError(callErr))
	}
	if cp.Pending {
		return errors.New("worker receipt missing task or dispatch")
	}
	return nil
}

// startCandidates starts with each candidate in order until Orca accepts one.
// Only an invalid_argument rejection, which creates no dispatch, moves on.
func (e *Executor) startCandidates(candidates []modelhealth.Ref, start func(ref modelhealth.Ref, attempt int) error) error {
	var err error
	for i, ref := range candidates {
		if err = start(ref, i); !orca.IsInvalidArgument(err) {
			return err
		}
		e.logger().Warn("worker start rejected; trying next candidate", "rejected", ref.String(), "remaining", len(candidates)-i-1)
	}
	return err
}

// candidateRequest scopes each later candidate's start apart from the first.
func candidateRequest(t Ticket, c Config, cp *checkpoint, step string, attempt int) string {
	if attempt > 0 {
		step = fmt.Sprintf("%s-candidate%d", step, attempt)
	}
	return workerRequest(t, c, cp, step)
}

func restoreCheckpoint(c Config, t Ticket, prior *checkpoint) error {
	if prior != nil {
		return saveCheckpoint(c, t, *prior)
	}
	if err := os.Remove(checkpointPath(c, t)); err != nil {
		return errors.New("cannot remove recovery state")
	}
	return nil
}

func receiptID(receipt orca.Receipt, entity string) string {
	if id := receiptString(receipt, entity+"Id"); id != "" {
		return id
	}
	return nestedString(receipt, entity, "id")
}

// recoverDispatch uses task evidence, never replays a mutation bound to an old
// terminal. The same matching and report rules apply to every dispatch.
func recoverDispatch(tasks []orca.Task, cp *checkpoint, branch string) (*checkpoint, error) {
	cp.Completed, cp.Settled = false, false
	var match *orca.Task
	for i := range tasks {
		task := &tasks[i]
		if task.RunID != "" && task.RunID != cp.Run {
			continue
		}
		switch {
		case cp.PendingParent != "":
			if task.ParentID != cp.PendingParent {
				continue
			}
		case cp.Task != "":
			if task.ID != cp.Task {
				continue
			}
		default:
			if !strings.Contains(task.Spec, branch) {
				continue
			}
		}
		if cp.Dispatch != "" && task.DispatchID != "" && task.DispatchID != cp.Dispatch {
			continue
		}
		if match != nil || task.ID == "" {
			return nil, errors.New("ambiguous recovery tasks; reconcile active dispatch")
		}
		match = task
	}
	if match == nil {
		if cp.Pending || cp.PendingParent != "" {
			return nil, errors.New("unresolved worker start; no task evidence")
		}
		if cp.Task == "" {
			return nil, nil
		}
		return cp, nil
	}
	report, err := match.WorkerReport()
	if err != nil {
		return nil, errors.New("resume task result invalid")
	}
	// PendingParent was persisted before child creation and is cleared durably
	// before WorkerStart. Only that boundary can prove we never started a worker.
	if cp.PendingParent != "" && report == nil {
		if cp.Run == "" || match.RunID != cp.Run || (cp.Task != "" && cp.Task != match.ID) || match.Status != "ready" || cp.Dispatch != "" || match.DispatchID != "" || !filepath.IsAbs(cp.Worktree) || (strings.TrimSpace(string(match.Result)) != "" && strings.TrimSpace(string(match.Result)) != "null") {
			return nil, errUnconfirmedChild
		}
		cp.Pending = false
	}
	cp.Task = match.ID
	if match.DispatchID != "" {
		cp.Dispatch = match.DispatchID
	}
	if report != nil {
		if report.Outcome != "succeeded" && report.Outcome != "failed" {
			return nil, errors.New("invalid worker outcome")
		}
		cp.Completed = report.Outcome == "succeeded"
		cp.Settled, cp.Pending = true, false
		cp.PendingParent = ""
	}
	return cp, nil
}

var errUnconfirmedChild = errors.New("unconfirmed correction child; reconcile active dispatch")

// confirmUnstartedChild completes the PendingParent proof for a child that
// recoverDispatch adopted. A dispatch queued on a busy terminal leaves its task
// ready, so only a complete worker-list without a dispatch on the child proves
// no worker runs it (maintenance-refused-child.json).
func (e *Executor) confirmUnstartedChild(ctx context.Context, cp *checkpoint) error {
	workers, err := e.Orca.Workers(ctx, orca.ListOptions{Run: cp.Run, IncludeRemote: true})
	if err != nil {
		return fmt.Errorf("%w: worker list unconfirmed: %v", errUnconfirmedChild, safeDependencyError(err))
	}
	for _, worker := range workers {
		if worker.TaskID == "" || worker.TaskID == cp.Task {
			return errUnconfirmedChild
		}
	}
	return nil
}

// Child creation is itself an uncertain mutation. Checkpoint its parent before
// the request so a restart cannot mistake the old successful task for this one.
func (e *Executor) startCorrectionDispatch(ctx context.Context, c Config, t Ticket, cp *checkpoint, spec string, opts orca.StartOptions) error {
	parent := cp.Task
	cp.MergeCause = ""
	cp.PendingParent = parent
	cp.Task, cp.Dispatch = "", ""
	cp.Pending, cp.Completed, cp.Settled = true, false, false
	if err := saveCheckpoint(c, t, *cp); err != nil {
		return err
	}
	child, err := e.recovery().ChildTask(ctx, cp.Run, parent, spec, workerRequest(t, c, cp, "child"))
	if err != nil {
		return fmt.Errorf("child task creation uncertain; reconcile request before retry: %w", safeDependencyError(err))
	}
	opts.Task = child
	return e.startDispatch(ctx, c, t, cp, opts)
}

// runRequest scopes Run mutations to the executor terminal: Orca rejects a reused
// request ID whose input differs (request_mismatch), and the caller is part of
// that input, so each executor terminal needs its own request while a retry in
// the same terminal stays an idempotent replay.
func runRequest(t Ticket, c Config, step string) string { return scopedRequest(t, c, step, 1) }

// scopedRequest applies the same terminal scope to every Orca mutation.
func scopedRequest(t Ticket, c Config, step string, n int) string {
	return orca.RequestID(t.Identifier, c.Unit, step+"-"+c.Terminal, n)
}

// Keep the original error reachable by Is/As without displaying adapter output
// when checkpoint persistence and worker-start fail together.
type unconfirmedDispatchError struct{ cause error }

func (*unconfirmedDispatchError) Error() string {
	return "worker start uncertain; reconcile dispatch before retry"
}
func (e *unconfirmedDispatchError) Unwrap() error { return e.cause }

// launchUnconfirmed marks a fresh-agent start whose receipt was not saved.
const launchUnconfirmed = "unconfirmed"

// effectiveLaunch reads the agent tier Orca reports it started, which can
// differ from the requested one.
func effectiveLaunch(receipt orca.Receipt) (modelhealth.Ref, bool) {
	var launch struct {
		Effective struct{ Agent, Model, Effort string }
	}
	if json.Unmarshal(receipt["launch"], &launch) != nil || launch.Effective.Agent == "" {
		return modelhealth.Ref{}, false
	}
	return modelhealth.Ref{Agent: launch.Effective.Agent, Model: launch.Effective.Model, Effort: launch.Effective.Effort}, true
}
