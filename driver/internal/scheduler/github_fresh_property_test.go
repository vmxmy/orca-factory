package scheduler

import (
	"errors"
	"reflect"
	"testing"

	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
	"github.com/vmxmy/orca-factory/driver/internal/resolver"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

type freshSnapshot struct {
	name   string
	ticket Ticket
	task   issues.Task
	action ActionKind
	launch bool
}

type freshField struct {
	name     string
	variants []func(*Ticket)
	launch   error
}

func freshTask(state string, labels ...string) issues.Task {
	nodes := make([]task.NamedID, 0, len(labels))
	for _, l := range labels {
		nodes = append(nodes, task.NamedID{Name: l})
	}
	tk := issues.Task{NativeState: "open", Complete: true}
	tk.Metadata.Complete = true
	tk.State.Name = state
	tk.Labels.Nodes = nodes
	return tk
}

func freshBase(owner machine.Owner, phase machine.Phase, run string) Ticket {
	return Ticket{
		ID: "id", Identifier: "ENG-1", Repo: "/repo",
		Owner: owner, Phase: phase, Terminal: "-", Run: run, Attempt: 1,
		Handoff:    &merge.Handoff{QueueID: "q1", Head: "head-a"},
		Progress:   &merge.Progress{QueueID: "q1", Phase: "waiting", Infra: 1},
		Resolution: &resolver.Record{Version: 1, Attempt: 1, Phase: "waiting"},
	}
}

func freshSnapshots() []freshSnapshot {
	running := freshTask("In Progress")
	return []freshSnapshot{
		{name: "claim", ticket: freshBase(machine.OwnerNone, machine.PhaseUnclaimed, ""), task: freshTask("Todo", "ready-for-agent"), action: Claim},
		{name: "resume", ticket: freshBase(machine.OwnerExecutor, machine.PhaseWorker, ""), task: running, action: Resume},
		{name: "merge", ticket: freshBase(machine.OwnerMerge, machine.PhaseMergeQueue, ""), task: running, action: Merge},
		{name: "squash", ticket: freshBase(machine.OwnerMerge, machine.PhaseMergeQueue, ""), task: running, action: githubSquash},
		{name: "resolve", ticket: freshBase(machine.OwnerResolver, machine.PhaseResolver, "run-r"), task: running, action: Resolve},
		{name: "release", ticket: freshBase(machine.OwnerExecutor, machine.PhaseGate, ""), task: running, action: Release},
		{name: "unnamed", ticket: freshBase(machine.OwnerExecutor, machine.PhaseReview, ""), task: running, action: ""},
		{name: "launch executor", ticket: freshBase(machine.OwnerExecutor, machine.PhaseWorker, ""), launch: true},
		{name: "launch merge correction", ticket: freshBase(machine.OwnerExecutor, machine.PhaseCorrection, "run-c"), launch: true},
		{name: "launch resolver", ticket: freshBase(machine.OwnerResolver, machine.PhaseResolver, "run-r"), launch: true},
	}
}

func freshFields() []freshField {
	owners := []machine.Owner{machine.OwnerNone, machine.OwnerExecutor, machine.OwnerMerge, machine.OwnerResolver}
	phases := []machine.Phase{machine.PhaseWorker, machine.PhaseGate, machine.PhaseCorrection, machine.PhaseResolver, machine.PhaseMergeQueue}
	var f []freshField
	add := func(name string, launch error, variants ...func(*Ticket)) {
		f = append(f, freshField{name: name, variants: variants, launch: launch})
	}
	var owner, phase []func(*Ticket)
	for _, o := range owners {
		owner = append(owner, func(t *Ticket) { t.Owner = o })
	}
	for _, p := range phases {
		phase = append(phase, func(t *Ticket) { t.Phase = p })
	}
	add("Owner", errReservationChanged, owner...)
	add("Phase", errReservationChanged, phase...)
	add("Terminal", errReservationChanged, func(t *Ticket) { t.Terminal = "-" }, func(t *Ticket) { t.Terminal = "term-1" })
	add("Run", errReservationChanged, func(t *Ticket) { t.Run = "" }, func(t *Ticket) { t.Run = "run-c" }, func(t *Ticket) { t.Run = "run-x" })
	add("Attempt", errReservationChanged, func(t *Ticket) { t.Attempt = 1 }, func(t *Ticket) { t.Attempt = 2 })
	add("MaintenanceRefused", nil, func(t *Ticket) { t.MaintenanceRefused = false }, func(t *Ticket) { t.MaintenanceRefused = true })
	add("GateSpecRefresh", nil, func(t *Ticket) { t.GateSpecRefresh = false }, func(t *Ticket) { t.GateSpecRefresh = true })
	add("MergeProblem", errLaunchEvidenceChanged, func(t *Ticket) { t.MergeProblem = "" }, func(t *Ticket) { t.MergeProblem = "conflict" })
	add("Handoff", errLaunchEvidenceChanged,
		func(t *Ticket) { t.Handoff = nil },
		func(t *Ticket) { t.Handoff = &merge.Handoff{QueueID: "q1", Head: "head-a"} },
		func(t *Ticket) { t.Handoff = &merge.Handoff{QueueID: "q1", Head: "head-b"} })
	add("Progress", nil,
		func(t *Ticket) { t.Progress = nil },
		func(t *Ticket) { t.Progress = &merge.Progress{QueueID: "q1", Phase: "waiting", Infra: 1} },
		func(t *Ticket) { t.Progress = &merge.Progress{QueueID: "q1", Phase: "waiting", Infra: 2} })
	add("Resolution", errLaunchEvidenceChanged,
		func(t *Ticket) { t.Resolution = nil },
		func(t *Ticket) { t.Resolution = &resolver.Record{Version: 1, Attempt: 1, Phase: "waiting"} },
		func(t *Ticket) { t.Resolution = &resolver.Record{Version: 1, Attempt: 2, Phase: "waiting"} })
	return f
}

func (s freshSnapshot) check(fresh Ticket, tk issues.Task) error {
	if s.launch {
		return freshLaunch(s.ticket, fresh)
	}
	return freshDecision(s.ticket, fresh, tk, s.action)
}

func TestFreshEvidenceComparisonProperty(t *testing.T) {
	cases := 0
	for _, s := range freshSnapshots() {
		cases++
		if err := s.check(s.ticket, s.task); err != nil {
			t.Errorf("%s: unchanged reread = %v, want nil", s.name, err)
			continue
		}
		for _, f := range freshFields() {
			want := f.launch
			if !s.launch {
				want = errResnapshot
			}
			for i, set := range f.variants {
				fresh := s.ticket
				set(&fresh)
				if reflect.DeepEqual(fresh, s.ticket) {
					continue
				}
				cases++
				err := s.check(fresh, s.task)
				if want == nil && err != nil || want != nil && (!errors.Is(err, want) || outcome(err) != "deferred") {
					t.Errorf("%s: fresh %s variant %d = %v (outcome %s), want %v", s.name, f.name, i, err, outcome(err), want)
				}
			}
		}
		if !s.launch && s.ticket.Owner == machine.OwnerExecutor {
			cases++
			failed := s.task
			failed.Labels.Nodes = append(append([]task.NamedID(nil), s.task.Labels.Nodes...), task.NamedID{Name: "auto-failed"})
			if err := s.check(s.ticket, failed); !errors.Is(err, errResnapshot) || outcome(err) != "deferred" {
				t.Errorf("%s: auto-failed label added = %v (outcome %s), want %v", s.name, err, outcome(err), errResnapshot)
			}
		}
	}
	t.Logf("%d cases", cases)
}
