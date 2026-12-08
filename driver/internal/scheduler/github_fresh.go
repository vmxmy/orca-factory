package scheduler

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

const githubSquash ActionKind = "github-squash"

func GitHubCleanupAllowed(task issues.Task, comments []task.Comment) bool {
	if !task.Complete || task.Metadata.ImportHold || task.NativeState != "closed" {
		return false
	}
	ticket := Ticket{ID: task.ID, Identifier: task.Identifier}
	if readOwnership(&ticket, comments) != nil {
		return false
	}
	readMergeHandoff(&ticket, comments)
	if ticket.MergeProblem != "" || DeploymentBarrier(ticket) || (ticket.Owner != "" && ticket.Owner != machine.OwnerNone) {
		return false
	}
	return ticket.Handoff == nil || ticket.Progress != nil && ticket.Progress.Phase == "merged" && ticket.Progress.QueueID == ticket.Handoff.QueueID && ticket.Progress.TicketID == task.ID
}

// readFreshTicket rebuilds the durable evidence both fresh checks compare.
func readFreshTicket(t Ticket, comments []task.Comment) (Ticket, error) {
	fresh := Ticket{ID: t.ID, Identifier: t.Identifier, Repo: t.Repo}
	err := readOwnership(&fresh, comments)
	if err != nil {
		return Ticket{}, err
	}
	readMergeHandoff(&fresh, comments)
	if fresh.Resolution, err = readResolution(comments); err != nil {
		return Ticket{}, err
	}
	return fresh, nil
}

// errResnapshot marks a decision withheld before any write because the ticket's
// durable evidence moved since the snapshot.
var errResnapshot = errors.New("resnapshot required")

// Revalidate the selected ticket immediately before a decision can mutate it.
// Comments may change independently of the issue timestamp, including human
// cancellation and edited merge receipts.
func (r *Runtime) verifyFreshDecision(ctx context.Context, t Ticket, action ActionKind) error {
	c := r.Clients[t.Repo]
	task, err := c.Read(ctx, t.ID)
	if err != nil {
		return err
	}
	if action == Resume {
		for _, label := range task.Labels.Nodes {
			if label.Name == parkedLabel {
				return fmt.Errorf("task is parked: %w", errResnapshot)
			}
		}
	}
	comments, err := c.ListComments(ctx, t.ID)
	if err != nil {
		return err
	}
	fresh, err := readFreshTicket(t, comments)
	if err != nil {
		return err
	}
	return freshDecision(t, fresh, task, action)
}

// freshDecision compares a reread ticket with the decision snapshot.
func freshDecision(t, fresh Ticket, task issues.Task, action ActionKind) error {
	if !reflect.DeepEqual(fresh.Resolution, t.Resolution) {
		return fmt.Errorf("resolver evidence changed: %w", errResnapshot)
	}
	if fresh.Owner != t.Owner || fresh.Phase != t.Phase || fresh.Terminal != t.Terminal || fresh.Run != t.Run || fresh.Attempt != t.Attempt || fresh.MaintenanceRefused != t.MaintenanceRefused || fresh.GateSpecRefresh != t.GateSpecRefresh || !reflect.DeepEqual(fresh.Handoff, t.Handoff) || !reflect.DeepEqual(fresh.Progress, t.Progress) || fresh.MergeProblem != t.MergeProblem {
		return fmt.Errorf("task ownership or recovery evidence changed: %w", errResnapshot)
	}
	_, _, failed := issueEligibility(task.Issue)
	if t.Owner == machine.OwnerExecutor && t.AutoFailed != failed {
		return fmt.Errorf("task failure label changed: %w", errResnapshot)
	}
	closed := task.State.Name == "Canceled" || task.State.Name == "Cancelled" || task.State.Name == "Duplicate" || (task.State.Name == "Done" && fresh.Owner != machine.OwnerMerge)
	releasing := action == Resolve && task.State.Name == "Done" && landedDonePending(fresh)
	if closed && !releasing && !DeploymentBarrier(fresh) {
		return errors.New("task was closed before decision")
	}
	if action == Resolve && (!task.Metadata.Complete || task.Metadata.ImportHold || task.NativeState != "open" && !DeploymentBarrier(fresh) && !releasing) {
		return errors.New("resolver requires managed open task or historical deployment barrier")
	}
	if action == Claim || action == Resume || action == Merge || action == githubSquash {
		if action == Resume && t.Owner == machine.OwnerResolver {
			return nil
		}
		if err := githubExecutionAllowed(task); err != nil {
			return err
		}
	}
	if action == githubSquash {
		// Existing deployment evidence remains reconcilable, but never grants
		// permission to squash a closed or human-owned ticket.
		if task.NativeState != "open" || fresh.Owner != machine.OwnerMerge {
			return errors.New("task no longer authorizes squash")
		}
	}
	if action == Claim {
		if !task.Complete || task.Blocked() || (task.State.Name != "Todo" && task.State.Name != "Backlog") {
			return errors.New("task no longer claimable")
		}
		ready := false
		for _, l := range task.Labels.Nodes {
			switch l.Name {
			case "ready-for-agent":
				ready = true
			case "auto-impl", "auto-failed":
				return errors.New("task already claimed or failed")
			case parkedLabel:
				return errors.New("task is parked")
			}
		}
		if !ready {
			return errors.New("task is no longer ready")
		}
	}
	return nil
}

// Labels can be committed before the human handoff comment. They independently
// stop new work, while observation of an already-merged deployment stays allowed.
func githubExecutionAllowed(task issues.Task) error {
	if !task.Complete || task.Metadata.ImportHold || task.NativeState != "open" {
		return errors.New("task is held or closed")
	}
	for _, label := range task.Labels.Nodes {
		if label.Name == "auto-failed" {
			return errors.New("failed task requires human recovery")
		}
	}
	return nil
}

// errLaunchEvidenceChanged marks a launch withheld because the ticket's durable
// evidence moved since the snapshot; the next round decides from fresh evidence.
var errLaunchEvidenceChanged = errors.New("recovery evidence changed before launch")

// errReservationChanged marks a launch withheld because the ownership
// reservation moved since the snapshot; the next round decides afresh.
var errReservationChanged = errors.New("executor reservation changed before launch")

func (r *Runtime) verifyFreshLaunch(ctx context.Context, t Ticket) error {
	client := r.Clients[t.Repo]
	task, err := client.Read(ctx, t.ID)
	if err != nil {
		return err
	}
	if t.Owner != machine.OwnerResolver {
		if err = githubExecutionAllowed(task); err != nil {
			return err
		}
	} else if !task.Metadata.Complete || task.Metadata.ImportHold || task.NativeState != "open" && !DeploymentBarrier(t) {
		return errors.New("resolver task is held or closed without deployment barrier")
	}
	comments, err := client.ListComments(ctx, t.ID)
	if err != nil {
		return err
	}
	fresh, err := readFreshTicket(t, comments)
	if err != nil {
		return err
	}
	return freshLaunch(t, fresh)
}

// freshLaunch compares a reread ticket with the launch reservation snapshot.
func freshLaunch(t, fresh Ticket) error {
	if fresh.MergeProblem != t.MergeProblem || !reflect.DeepEqual(fresh.Handoff, t.Handoff) || !reflect.DeepEqual(fresh.Resolution, t.Resolution) {
		return errLaunchEvidenceChanged
	}
	expected := machine.OwnerExecutor
	expectedRun := ""
	if t.Owner == machine.OwnerResolver {
		expected = machine.OwnerResolver
	}
	// A merge correction reservation keeps the frozen handoff run.
	if t.Owner == machine.OwnerResolver || t.Phase == machine.PhaseCorrection {
		expectedRun = t.Run
	}
	if fresh.Owner != expected || fresh.Terminal != "-" || fresh.Run != expectedRun || fresh.Phase != t.Phase || fresh.Attempt != t.Attempt {
		return errReservationChanged
	}
	return nil
}
