package scheduler

import (
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
)

type deployQueueAction int

const (
	deployQueueSingle deployQueueAction = iota
	deployQueueResumeBatch
	deployQueueHold
	deployQueueCollectBatch
)

type deployQueueDecision struct {
	Action      deployQueueAction
	ResumeBatch *merge.DeploymentBatch
	HeldBy      string
	Candidates  []Ticket
}

func deploymentSHA(p *merge.Progress) string {
	if p.Deployment != nil && p.Deployment.Batch != nil {
		return p.Deployment.Batch.SHA
	}
	return p.MergeSHA
}

func deploymentBatchBinding(d *merge.DeploymentProgress) *merge.DeploymentBatch {
	if d == nil {
		return nil
	}
	return d.Batch
}

func validDeploymentBatch(p *merge.Progress) bool {
	d := p.Deployment
	if d == nil || d.Batch == nil {
		return true
	}
	b := d.Batch
	if !d.Self || p.Phase != "merged" || !commitID(b.SHA) || len(b.Members) < 2 || len(b.Members) > selfDeployBatchLimit || b.Members[len(b.Members)-1].MergeSHA != b.SHA {
		return false
	}
	seen := map[string]bool{}
	queues := map[string]bool{}
	found := false
	for _, m := range b.Members {
		if m.TicketID == "" || m.QueueID == "" || !commitID(m.MergeSHA) || seen[m.TicketID] || queues[m.QueueID] {
			return false
		}
		seen[m.TicketID] = true
		queues[m.QueueID] = true
		if m.TicketID == p.TicketID {
			found = m.QueueID == p.QueueID && m.MergeSHA == p.MergeSHA
		}
	}
	return found
}

// decideDeployQueue is the pure decision kernel for self-deployment merge queue
// admission, batch recovery, paused-squash holdback, and candidate prefix selection.
func decideDeployQueue(rows []Ticket, envForRepo func(string) map[string]string) deployQueueDecision {
	head := rows[0]
	policy := deploymentFor(head, envForRepo(head.Repo))
	if policy == nil || !policy.Self || (policy.State != "pending" && policy.Batch == nil) {
		return deployQueueDecision{Action: deployQueueSingle}
	}
	// A partial batch binding is recovered from any member before more merges.
	for _, t := range rows {
		if t.Progress != nil && deploymentBatchBinding(t.Progress.Deployment) != nil {
			for _, member := range t.Progress.Deployment.Batch.Members {
				if member.TicketID == head.ID {
					return deployQueueDecision{
						Action:      deployQueueResumeBatch,
						ResumeBatch: t.Progress.Deployment.Batch,
					}
				}
			}
		}
	}
	if head.Owner != machine.OwnerMerge || policy.State != "pending" || policy.Recovery != nil || policy.Reruns != 0 || !policy.StartedAt.IsZero() {
		return deployQueueDecision{Action: deployQueueSingle}
	}
	// A later squash already merged but paused awaits recovery; installing the
	// prefix now would deploy an older main before that decision.
	for _, t := range rows[1:] {
		if p := t.Progress; p != nil && t.Handoff != nil && p.QueueID == t.Handoff.QueueID && p.Phase == "merged" && p.Deployment != nil && p.Deployment.State == "paused" && p.Deployment.Batch == nil {
			return deployQueueDecision{Action: deployQueueHold, HeldBy: t.Identifier}
		}
	}
	limit := min(len(rows), selfDeployBatchLimit)
	candidates := make([]Ticket, 0, limit)
	for _, t := range rows[:limit] {
		d := deploymentFor(t, envForRepo(t.Repo))
		if t.Owner != machine.OwnerMerge || d == nil || !d.Self || d.State != "pending" || d.Batch != nil || d.Recovery != nil || d.Reruns != 0 || !d.StartedAt.IsZero() || d.Smoke != policy.Smoke {
			break
		}
		candidates = append(candidates, t)
	}
	return deployQueueDecision{Action: deployQueueCollectBatch, Candidates: candidates}
}
