package scheduler

import (
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
)

func TestDecideDeployQueue(t *testing.T) {
	selfEnv := map[string]string{
		"AGENT_SELF_DEPLOY": "1",
		"AGENT_SMOKE_CMD":   "make smoke",
	}
	otherSmokeEnv := map[string]string{
		"AGENT_SELF_DEPLOY": "1",
		"AGENT_SMOKE_CMD":   "make smoke-v2",
	}
	envLookup := func(envs map[string]map[string]string) func(string) map[string]string {
		return func(repo string) map[string]string { return envs[repo] }
	}
	mkTicket := func(id, ident, repo string) Ticket {
		return Ticket{
			ID:         id,
			Identifier: ident,
			Repo:       repo,
			Owner:      machine.OwnerMerge,
			Handoff:    &merge.Handoff{QueueID: "q-" + id},
		}
	}

	t.Run("non-self repo uses single merge path", func(t *testing.T) {
		rows := []Ticket{mkTicket("1", "OF-1", "r1")}
		got := decideDeployQueue(rows, envLookup(map[string]map[string]string{"r1": {}}))
		if got.Action != deployQueueSingle {
			t.Fatalf("Action=%v want deployQueueSingle", got.Action)
		}
	})

	t.Run("recovers partial batch binding from later member", func(t *testing.T) {
		head := mkTicket("1", "OF-1", "r1")
		second := mkTicket("2", "OF-2", "r1")
		batch := &merge.DeploymentBatch{
			SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Members: []merge.DeploymentMember{
				{TicketID: "1", QueueID: "q-1", MergeSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
				{TicketID: "2", QueueID: "q-2", MergeSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			},
		}
		second.Progress = &merge.Progress{
			TicketID: "2",
			QueueID:  "q-2",
			Phase:    "merged",
			Deployment: &merge.DeploymentProgress{
				Self:  true,
				State: "pending",
				Batch: batch,
			},
		}
		got := decideDeployQueue([]Ticket{head, second}, envLookup(map[string]map[string]string{"r1": selfEnv}))
		if got.Action != deployQueueResumeBatch || got.ResumeBatch != batch {
			t.Fatalf("got=%+v want resume batch", got)
		}
	})

	t.Run("holds behind paused merged squash", func(t *testing.T) {
		head := mkTicket("1", "OF-1", "r1")
		paused := mkTicket("2", "OF-2", "r1")
		paused.Progress = &merge.Progress{
			TicketID: "2",
			QueueID:  "q-2",
			Phase:    "merged",
			Deployment: &merge.DeploymentProgress{
				Self:  true,
				State: "paused",
			},
		}
		got := decideDeployQueue([]Ticket{head, paused}, envLookup(map[string]map[string]string{"r1": selfEnv}))
		if got.Action != deployQueueHold || got.HeldBy != "OF-2" {
			t.Fatalf("got=%+v want hold by OF-2", got)
		}
	})

	t.Run("collects compatible prefix up to batch limit and stops on smoke mismatch or non-merge owner", func(t *testing.T) {
		t1 := mkTicket("1", "OF-1", "r1")
		t2 := mkTicket("2", "OF-2", "r1")
		t3 := mkTicket("3", "OF-3", "r2") // different smoke
		t4 := mkTicket("4", "OF-4", "r1")
		got := decideDeployQueue([]Ticket{t1, t2, t3, t4}, envLookup(map[string]map[string]string{
			"r1": selfEnv,
			"r2": otherSmokeEnv,
		}))
		if got.Action != deployQueueCollectBatch || len(got.Candidates) != 2 || got.Candidates[0].ID != "1" || got.Candidates[1].ID != "2" {
			t.Fatalf("got=%+v want 2 candidates [1,2]", got)
		}
	})

	t.Run("already-started head falls back to single path", func(t *testing.T) {
		head := mkTicket("1", "OF-1", "r1")
		head.Progress = &merge.Progress{
			TicketID: "1",
			QueueID:  "q-1",
			Phase:    "merged",
			Deployment: &merge.DeploymentProgress{
				Self:      true,
				State:     "pending",
				StartedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			},
		}
		got := decideDeployQueue([]Ticket{head}, envLookup(map[string]map[string]string{"r1": selfEnv}))
		if got.Action != deployQueueSingle {
			t.Fatalf("Action=%v want deployQueueSingle", got.Action)
		}
	})
}
