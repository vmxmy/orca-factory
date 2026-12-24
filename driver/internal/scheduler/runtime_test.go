package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

// openRecord projects a fake issue as a managed, open backend record.
func openRecord(issue task.Issue) issues.Task {
	return issues.Task{Issue: issue, URL: "https://tickets.example/" + issue.ID, Complete: true, NativeState: "open", Metadata: issues.Metadata{Complete: true}}
}

type fakeIssues struct {
	issues.Store
	updates       int
	comments      []string
	issueComments []task.Comment
	issues        []task.Issue
	projects      []string
	description   string
}

func (f *fakeIssues) Snapshot(_ context.Context, p []string, _ time.Time) ([]task.Issue, error) {
	f.projects = p
	return f.issues, nil
}
func (f *fakeIssues) ListComments(context.Context, string) ([]task.Comment, error) {
	return f.issueComments, nil
}
func (f *fakeIssues) FreshIssue(_ context.Context, id string) (task.Issue, error) {
	for _, issue := range f.issues {
		if issue.ID == id {
			return issue, nil
		}
	}
	return task.Issue{}, errors.New("issue not found")
}

// Read treats a ticket outside the fixture's issue list as a managed open record.
func (f *fakeIssues) Read(ctx context.Context, id string) (issues.Task, error) {
	issue, err := f.FreshIssue(ctx, id)
	if err != nil {
		issue = task.Issue{ID: id}
	}
	return openRecord(issue), nil
}
func (f *fakeIssues) Description(context.Context, string) (string, error) { return f.description, nil }
func (f *fakeIssues) UpdateIssue(context.Context, string, string, []string, []string) (task.Issue, error) {
	f.updates++
	return task.Issue{ID: "id", Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "auto-impl"}}}}, nil
}
func (f *fakeIssues) CreateComment(_ context.Context, _ string, b string) (task.Comment, error) {
	f.comments = append(f.comments, b)
	c := task.Comment{ID: "comment", Body: b, CreatedAt: time.Now()}
	f.issueComments = append(f.issueComments, c)
	return c, nil
}

func evidenceComments(bodies ...string) []task.Comment {
	comments := make([]task.Comment, 0, len(bodies))
	for i, body := range bodies {
		comments = append(comments, task.Comment{ID: fmt.Sprint("evidence", i), Body: body, CreatedAt: time.Unix(int64(i+1), 0)})
	}
	return comments
}

// fromEvidence derives a ticket from durable comments the way Snapshot does,
// so the fresh backend reread before a decision sees the same evidence.
func fromEvidence(t *testing.T, base Ticket, comments []task.Comment) Ticket {
	t.Helper()
	if err := readOwnership(&base, comments); err != nil {
		t.Fatal(err)
	}
	readMergeHandoff(&base, comments)
	record, err := readResolution(comments)
	if err != nil {
		t.Fatal(err)
	}
	base.Resolution = record
	return base
}

type fakeOrca struct {
	automations orca.Receipt
	pages       []orca.Receipt
	page        int
	launches    []orca.TerminalOptions
	cards       []orca.BoardCard
	folders     map[string]string
}

func (f *fakeOrca) AutomationsList(context.Context) (orca.Receipt, error) { return f.automations, nil }
func (f *fakeOrca) FolderWorkspacePath(_ context.Context, id string) (string, error) {
	path, ok := f.folders[id]
	if !ok {
		return "", errors.New("selector_not_found")
	}
	return path, nil
}
func (f *fakeOrca) WorkerList(context.Context, orca.ListOptions) (orca.Receipt, error) {
	if f.page >= len(f.pages) {
		return nil, errors.New("missing page")
	}
	r := f.pages[f.page]
	f.page++
	return r, nil
}
func (f *fakeOrca) TerminalCreate(_ context.Context, o orca.TerminalOptions) (orca.Receipt, error) {
	f.launches = append(f.launches, o)
	return orca.Receipt{"terminal": json.RawMessage(`{"handle":"term_new"}`)}, nil
}
func (f *fakeOrca) WorkerAbandon(context.Context, string, string) (orca.Receipt, error) {
	return orca.Receipt{}, nil
}
func (f *fakeOrca) WorkerStop(context.Context, string, string) (orca.Receipt, error) {
	return orca.Receipt{}, nil
}
func (f *fakeOrca) TerminalClose(context.Context, string) error { return nil }

func receipt(s string) orca.Receipt { var r orca.Receipt; _ = json.Unmarshal([]byte(s), &r); return r }

type startupOrca struct {
	fakeOrca
	reads    int
	failRead int
}

func (f *startupOrca) AutomationsList(context.Context) (orca.Receipt, error) {
	f.reads++
	if f.reads == f.failRead {
		return nil, errors.New("unavailable")
	}
	return f.automations, nil
}

func TestStartupRefusesOnlyEnabledRepository(t *testing.T) {
	for _, badFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("badFirst=%v", badFirst), func(t *testing.T) {
			base := setup(nil)
			cfg, repos := base.Config, base.Repositories
			repos[0].Path = "/a"
			repos[0].Env = map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p-a"}
			repos[1].Path = "/b"
			repos[1].Env = map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p-b"}
			oc := &startupOrca{fakeOrca: fakeOrca{automations: receipt(`{"automations":[{"enabled":false,"runContext":{"path":"/a"}},{"enabled":true,"runContext":{"path":"/b"}}]}`)}}
			if badFirst {
				repos[0], repos[1] = repos[1], repos[0]
			}
			lc := &fakeIssues{issues: []task.Issue{{ID: "a-ticket", Identifier: "ENG-1", Project: task.NamedID{ID: "p-a"}, State: task.NamedID{Name: "Todo"}, Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "ready-for-agent"}}}}}}
			r := &Runtime{Orca: oc, DriverPath: "/driver"}
			var initialized []string
			err := r.initialize(context.Background(), repos, func(_ context.Context, env map[string]string) (issues.Store, error) {
				initialized = append(initialized, env["AGENT_GH_REPO"])
				return lc, nil
			})
			if err != nil {
				t.Fatalf("startup rejected healthy repository: %v", err)
			}
			if !reflect.DeepEqual(initialized, []string{"p-a"}) {
				t.Fatalf("initialized clients for refused repository: %v", initialized)
			}
			// Even after B's automation is disabled, it needs a restart to
			// acquire its client; A must still be inspected and claimed.
			oc.automations = receipt(`{"automations":[]}`)
			s := &Scheduler{Config: cfg, Repositories: repos, Backend: r}
			err = s.Tick(context.Background())
			if err == nil || !strings.Contains(err.Error(), "repository refused") {
				t.Fatalf("refusal was not reported: %v", err)
			}
			if !reflect.DeepEqual(lc.projects, []string{"p-a"}) || lc.updates != 1 || len(lc.comments) != 1 || len(oc.launches) != 1 || oc.launches[0].Worktree != "path:/a" {
				t.Fatalf("healthy repository not served: projects=%v updates=%d comments=%v launches=%v", lc.projects, lc.updates, lc.comments, oc.launches)
			}
		})
	}
}

func TestTrackRetriesUnverifiableAutomation(t *testing.T) {
	base := setup(nil)
	cfg, repos := base.Config, base.Repositories
	repos[0].Path = "/a"
	repos[0].Env = map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p-a"}
	repos[1].Path = "/b"
	repos[1].Env = map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p-b"}
	oc := &startupOrca{fakeOrca: fakeOrca{automations: receipt(`{"automations":[{"enabled":true,"runContext":{"path":"/a"}},{"enabled":false,"runContext":{"path":"/b"}}]}`)}, failRead: 2}
	lc := &fakeIssues{issues: []task.Issue{{ID: "b-ticket", Identifier: "ENG-2", Project: task.NamedID{ID: "p-b"}, State: task.NamedID{Name: "Todo"}, Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "ready-for-agent"}}}}}}
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	r := &Runtime{Orca: oc, DriverPath: "/driver", Now: func() time.Time {
		now = now.Add(time.Minute)
		return now
	}}
	var initialized []string
	err := r.initialize(context.Background(), repos, func(_ context.Context, env map[string]string) (issues.Store, error) {
		initialized = append(initialized, env["AGENT_GH_REPO"])
		return lc, nil
	})
	if err != nil {
		t.Fatalf("unverifiable automation failed startup: %v", err)
	}
	if len(initialized) != 0 {
		t.Fatalf("initialized clients before automation was verified: %v", initialized)
	}
	// /a stays refused even once its automation is gone; /b is retried.
	oc.automations = receipt(`{"automations":[]}`)
	s := &Scheduler{Config: cfg, Repositories: repos, Backend: r}
	err = s.Tick(context.Background())
	if err == nil || !strings.Contains(err.Error(), "repository refused") {
		t.Fatalf("enabled automation refusal was not reported: %v", err)
	}
	if !reflect.DeepEqual(initialized, []string{"p-b"}) || !reflect.DeepEqual(lc.projects, []string{"p-b"}) || len(oc.launches) != 1 || oc.launches[0].Worktree != "path:/b" {
		t.Fatalf("unverifiable repository not taken over: initialized=%v projects=%v launches=%v", initialized, lc.projects, oc.launches)
	}
}

func TestStartupAllRefusedFailsWithoutInitializingClients(t *testing.T) {
	repos := setup(nil).Repositories
	oc := &fakeOrca{automations: receipt(`{"automations":[{"enabled":true,"runContext":{"path":"a"}},{"enabled":true,"runContext":{"path":"b"}}]}`)}
	r := &Runtime{Orca: oc}
	err := r.initialize(context.Background(), repos, func(context.Context, map[string]string) (issues.Store, error) {
		t.Fatal("initialized client for refused repository")
		return nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), "repository refused: a") || !strings.Contains(err.Error(), "repository refused: b") {
		t.Fatalf("all-repository refusal was not reported: %v", err)
	}
}
func TestClaimOneUpdateOneCommentAndSafeLaunch(t *testing.T) {
	lc := &fakeIssues{issues: []task.Issue{{ID: "id", Identifier: "ENG-1", Project: task.NamedID{ID: "p1"}, State: task.NamedID{Name: "Todo"}, Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "ready-for-agent"}}}}}}
	oc := &fakeOrca{}
	r := &Runtime{Clients: map[string]issues.Store{"/repo": lc}, Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p1"}}}, Orca: oc, DriverPath: "/opt/driver with space"}
	ticket := Ticket{ID: "id", Identifier: "ENG-1", Repo: "/repo"}
	if err := r.Apply(context.Background(), ticket, Action{Kind: Claim, Attempt: 1, Phase: machine.PhaseWorker}); err != nil {
		t.Fatal(err)
	}
	if lc.updates != 1 || len(lc.comments) != 1 || !strings.Contains(lc.comments[0], "scheduler-attempt=1") {
		t.Fatalf("updates=%d comments=%v", lc.updates, lc.comments)
	}
	ticket.Owner, ticket.Phase, ticket.Attempt = machine.OwnerExecutor, machine.PhaseWorker, 1
	if err := r.Launch(context.Background(), ticket); err != nil {
		t.Fatal(err)
	}
	if len(oc.launches) != 1 || oc.launches[0].Command != "exec '/opt/driver with space' exec 'ENG-1' 2>>\"$HOME/.local/state/orca-factory/launch-ENG-1.log\"" {
		t.Fatalf("launch=%v", oc.launches)
	}
	ticket.Identifier = "ENG-1; touch secret"
	if err := r.Launch(context.Background(), ticket); err == nil {
		t.Fatal("accepted invalid ticket")
	}
}
func TestNewRuntimeGHConfigDir(t *testing.T) {
	t.Setenv("AGENT_ORCA_BIN", "/orca")
	for _, tc := range []struct {
		name, value string
		wantError   bool
	}{
		{"absolute", "/srv/gh dir", false},
		{"unset", "", false},
		{"relative", "gh dir", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GH_CONFIG_DIR", tc.value)
			r, err := NewRuntime(context.Background(), config.Config{}, nil)
			if tc.wantError {
				if err == nil || err.Error() != "GH_CONFIG_DIR must be an absolute path" {
					t.Fatalf("expected absolute path error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.GHConfigDir != tc.value {
				t.Fatalf("GHConfigDir=%q, want %q", r.GHConfigDir, tc.value)
			}
		})
	}
}

func TestExecutorTerminalCarriesGHConfigDir(t *testing.T) {
	for _, tc := range []struct {
		name, ghConfigDir, command string
		owner                      machine.Owner
	}{
		{"executor", "/srv/gh dir", `GH_CONFIG_DIR='/srv/gh dir' exec '/opt/driver with space' exec 'ENG-1' 2>>"$HOME/.local/state/orca-factory/launch-ENG-1.log"`, machine.OwnerExecutor},
		{"resolver", "/srv/gh dir", `GH_CONFIG_DIR='/srv/gh dir' exec '/opt/driver with space' resolve 'ENG-1' 2>>"$HOME/.local/state/orca-factory/launch-ENG-1.log"`, machine.OwnerResolver},
		{"unset", "", `exec '/opt/driver with space' exec 'ENG-1' 2>>"$HOME/.local/state/orca-factory/launch-ENG-1.log"`, machine.OwnerExecutor},
		{"quoted", "/srv/gh's dir", `GH_CONFIG_DIR='/srv/gh'"'"'s dir' exec '/opt/driver with space' exec 'ENG-1' 2>>"$HOME/.local/state/orca-factory/launch-ENG-1.log"`, machine.OwnerExecutor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oc := &fakeOrca{}
			lc := &fakeIssues{issues: []task.Issue{{ID: "id", Identifier: "ENG-1", Project: task.NamedID{ID: "p1"}, State: task.NamedID{Name: "Todo"}, Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "ready-for-agent"}}}}}}
			r := &Runtime{Clients: map[string]issues.Store{"/repo": lc}, Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p1"}}}, Orca: oc, DriverPath: "/opt/driver with space", GHConfigDir: tc.ghConfigDir}
			ticket := Ticket{ID: "id", Identifier: "ENG-1", Repo: "/repo"}
			action := Action{Kind: Claim, Phase: machine.PhaseWorker}
			if tc.owner == machine.OwnerResolver {
				action = Action{Kind: Resolve, Phase: machine.PhaseResolver}
			}
			if err := r.Apply(context.Background(), ticket, action); err != nil {
				t.Fatal(err)
			}
			ticket.Owner, ticket.Phase = tc.owner, action.Phase
			if err := r.Launch(context.Background(), ticket); err != nil {
				t.Fatal(err)
			}
			if len(oc.launches) != 1 || oc.launches[0].Command != tc.command {
				t.Fatalf("launch=%v, want command %q", oc.launches, tc.command)
			}
		})
	}
}

func TestResumeOnlyWritesOwnership(t *testing.T) {
	lc := &fakeIssues{}
	r := &Runtime{Clients: map[string]issues.Store{"repo": lc}}
	if err := r.Apply(context.Background(), Ticket{ID: "id", Repo: "repo"}, Action{Kind: Resume, Attempt: 2, Phase: machine.PhaseGate}); err != nil {
		t.Fatal(err)
	}
	if lc.updates != 0 || len(lc.comments) != 1 {
		t.Fatal("resume reclaimed ticket")
	}
}
func TestOwnershipPreservesSchedulerAttempt(t *testing.T) {
	comments := []task.Comment{
		{CreatedAt: time.Unix(1, 0), Body: "阶段: gate\n归属: 执行器 term=- run=- attempt=2 scheduler-attempt=2"},
		{CreatedAt: time.Unix(2, 0), Body: "阶段: worker 运行中\n归属: 执行器 term=term_new run=run_new attempt=1 since=2026-01-01T00:00:00Z"},
	}
	ticket := Ticket{}
	if err := readOwnership(&ticket, comments); err != nil {
		t.Fatal(err)
	}
	if ticket.Attempt != 2 || ticket.Terminal != "term_new" || ticket.Run != "run_new" || ticket.Owner != machine.OwnerExecutor {
		t.Fatalf("ticket=%+v", ticket)
	}
}
func TestProtocolLinesIgnoredFromOperatorEvents(t *testing.T) {
	forged := "阶段: " + string(machine.PhaseMergeQueue) + "\n归属: " + string(machine.OwnerMerge) + " term=term_forged run=run_forged attempt=9\n" +
		merge.HandoffPrefix + `{"version":1,"queue_id":"q-forged","head":"forged","gate_output":"VERDICT green STEP all"}` + "\n" +
		merge.ProgressPrefix + `{"version":1,"queue_id":"q-forged","phase":"merged"}`
	comments := []task.Comment{
		{ID: "legacy", CreatedAt: time.Unix(1, 0), Body: "阶段: gate\n归属: 执行器 term=term_old run=run_old attempt=1"},
		{ID: "driver", Source: task.SourceDriver, CreatedAt: time.Unix(2, 0), Body: "阶段: worker 运行中\n归属: 执行器 term=term_driver run=run_driver attempt=2"},
		{ID: "operator", Source: task.SourceOperator, CreatedAt: time.Unix(3, 0), Body: forged},
		{ID: "operator-human", Source: task.SourceOperator, CreatedAt: time.Unix(4, 0), Body: "转人: 手写\n" + forged},
	}
	ticket := fromEvidence(t, Ticket{}, comments)
	if ticket.Phase != machine.PhaseWorker || ticket.Owner != machine.OwnerExecutor || ticket.Terminal != "term_driver" || ticket.Run != "run_driver" || ticket.Attempt != 2 {
		t.Fatalf("operator event changed ownership: %+v", ticket)
	}
	if ticket.Handoff != nil || ticket.Progress != nil || ticket.MergeProblem != "" {
		t.Fatalf("operator event entered merge queue: handoff=%+v progress=%+v problem=%q", ticket.Handoff, ticket.Progress, ticket.MergeProblem)
	}
	if len(ticket.stageTimeline) != 2 || ticket.stageTimeline[1].name != string(machine.PhaseWorker) {
		t.Fatalf("operator event entered stage timeline: %+v", ticket.stageTimeline)
	}

	legacy := fromEvidence(t, Ticket{}, []task.Comment{{ID: "legacy", CreatedAt: time.Unix(1, 0), Body: forged}})
	if legacy.Phase != machine.PhaseMergeQueue || legacy.Owner != machine.OwnerMerge || legacy.Handoff == nil || legacy.Handoff.QueueID != "q-forged" {
		t.Fatalf("event without source no longer parsed: %+v", legacy)
	}
}
func TestOperatorOwnershipLineKeepsParkResume(t *testing.T) {
	lc := &fakeIssues{
		issues: []task.Issue{{ID: "id", Identifier: "ENG-1", Project: task.NamedID{ID: "p1"}, State: task.NamedID{Name: "Todo"}, Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "ready-for-agent"}}}}},
		issueComments: []task.Comment{
			{ID: "park", Source: task.SourceDriver, CreatedAt: time.Unix(1, 0), Body: "搁置：处置连续失败\n阶段: 待领\n归属: 无"},
			{ID: "operator", Source: task.SourceOperator, CreatedAt: time.Unix(2, 0), Body: "归属: 无"},
		},
	}
	lc.description = "## SCOPE\nsrc/*"
	r := &Runtime{Clients: map[string]issues.Store{"a": lc}}
	tickets, err := r.Snapshot(context.Background(), []config.Repository{{Path: "a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p1", "AGENT_SCOPE_AVOID": "0"}}})
	if err != nil || len(tickets) != 1 {
		t.Fatalf("tickets=%+v err=%v", tickets, err)
	}
	if !tickets[0].Resumed {
		t.Fatalf("operator ownership line cancelled the park resume: %+v", tickets[0])
	}
}
func TestRuntimeSnapshotAllProjects(t *testing.T) {
	lc := &fakeIssues{issues: []task.Issue{{ID: "id", Identifier: "ENG-1", Priority: 2, CreatedAt: time.Unix(1, 0), Project: task.NamedID{ID: "p2"}, State: task.NamedID{Name: "Todo"}, Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "ready-for-agent"}}}}}}
	lc.description = "## SCOPE\nsrc/*"
	r := &Runtime{Clients: map[string]issues.Store{"a": lc, "b": lc}}
	tickets, err := r.Snapshot(context.Background(), []config.Repository{{Path: "a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p1"}}, {Path: "b", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p2"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lc.projects, []string{"p1", "p2"}) || len(tickets) != 1 || tickets[0].Repo != "b" || !tickets[0].Candidate || tickets[0].Priority != 2 || !reflect.DeepEqual(tickets[0].Scope, []string{"src/*"}) {
		t.Fatalf("tickets=%v projects=%v", tickets, lc.projects)
	}
}

func TestHalfClaimAfterOwnerNoneStaysVisible(t *testing.T) {
	lc := &fakeIssues{
		issues: []task.Issue{{
			ID: "id", Identifier: "ENG-1", Project: task.NamedID{ID: "p1"},
			State:  task.NamedID{Name: "In Progress"},
			Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "auto-impl"}}},
		}},
		issueComments: evidenceComments("阶段: 未领取\n归属: 无"),
	}
	r := &Runtime{Clients: map[string]issues.Store{"a": lc}}
	repos := []config.Repository{{Path: "a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p1", "AGENT_SCOPE_AVOID": "0"}}}
	tickets, err := r.Snapshot(context.Background(), repos)
	if err != nil {
		t.Fatal(err)
	}
	if len(tickets) != 1 {
		t.Fatalf("half-claimed ticket disappeared from snapshot: %+v", tickets)
	}
	if tickets[0].ID != "id" || tickets[0].Owner != machine.OwnerNone || !tickets[0].Legacy || tickets[0].Candidate {
		t.Fatalf("half-claimed ticket must remain visible as legacy: %+v", tickets[0])
	}
}

type batchIssues struct {
	fakeIssues
	batches   [][]string
	perTicket int
	fail      string
	histories map[string][]task.Comment
}

func (f *batchIssues) ListComments(context.Context, string) ([]task.Comment, error) {
	f.perTicket++
	return nil, nil
}

func (f *batchIssues) SnapshotComments(_ context.Context, ids []string) (map[string][]task.Comment, error) {
	f.batches = append(f.batches, ids)
	if f.fail != "" {
		return nil, &issues.CommentsError{ID: f.fail, Err: errors.New("feishu event recE evidence conflict: edited after creation")}
	}
	if f.histories != nil {
		comments := map[string][]task.Comment{}
		for _, id := range ids {
			comments[id] = f.histories[id]
		}
		return comments, nil
	}
	return map[string][]task.Comment{"id1": {{CreatedAt: time.Unix(1, 0), Body: "阶段: gate\n归属: 执行器 term=- run=- attempt=1"}}, "id2": {}}, nil
}

// A snapshot reads all of a client's ticket events in one batched call and
// reports a failed read under that ticket's identifier (OF-293).
func TestRuntimeSnapshotBatchesComments(t *testing.T) {
	todo := func(id, identifier string) task.Issue {
		return task.Issue{ID: id, Identifier: identifier, Project: task.NamedID{ID: "p1"}, State: task.NamedID{Name: "Todo"}, Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "ready-for-agent"}}}}
	}
	lc := &batchIssues{fakeIssues: fakeIssues{issues: []task.Issue{todo("id1", "ENG-1"), todo("id2", "ENG-2")}}}
	r := &Runtime{Clients: map[string]issues.Store{"a": lc}}
	repos := []config.Repository{{Path: "a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p1", "AGENT_SCOPE_AVOID": "0"}}}
	tickets, err := r.Snapshot(context.Background(), repos)
	if err != nil || lc.perTicket != 0 || !reflect.DeepEqual(lc.batches, [][]string{{"id1", "id2"}}) || len(tickets) != 2 || tickets[0].Owner != machine.OwnerExecutor || tickets[1].Owner != "" || !tickets[1].Candidate {
		t.Fatalf("tickets=%+v err=%v batches=%v per-ticket=%d", tickets, err, lc.batches, lc.perTicket)
	}
	lc.fail = "id2"
	if _, err = r.Snapshot(context.Background(), repos); err == nil || err.Error() != "ownership snapshot failed: ENG-2 (a): feishu event recE evidence conflict: edited after creation" {
		t.Fatalf("err=%v", err)
	}
}

func TestRuntimeSnapshotReusesSettledClosedHistories(t *testing.T) {
	open := dependencyIssue("open", true, "done", "canceled")
	done, merging, canceled := dependencyIssue("done", true), dependencyIssue("merging", true), dependencyIssue("canceled", false)
	done.State.Name, merging.State.Name, canceled.State.Name = "Done", "Done", "Canceled"
	lc := &batchIssues{
		fakeIssues: fakeIssues{issues: []task.Issue{open, done, merging, canceled}},
		histories: map[string][]task.Comment{
			"open":     evidenceComments("阶段: 未领取\n归属: 无"),
			"done":     evidenceComments("阶段: 未领取\n归属: 无", `ledger {"ticket":"WAW-done","outcome":"merged","started_at":"2026-11-21T01:00:00Z","finished_at":"2026-11-21T01:10:00Z","minutes":10}`),
			"merging":  evidenceComments("阶段: 排队合并\n归属: 合并通道"),
			"canceled": evidenceComments("阶段: Agent处置\n归属: 处置Agent"),
		},
	}
	repos := []config.Repository{{Path: "a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p", "AGENT_SCOPE_AVOID": "0"}}}
	r := &Runtime{Clients: map[string]issues.Store{"a": lc}}
	now := time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC)
	for round, wantIDs := range [][]string{
		{"open", "done", "merging", "canceled"},
		{"open", "merging"},
		{"open", "done", "merging"},
		{"open", "done", "merging", "canceled"},
	} {
		ctx := context.Background()
		if round == 0 || round == 3 {
			ctx = issues.WithFullSync(ctx)
		}
		if round == 2 {
			lc.issues[1].State.Name = "Todo"
		}
		tickets, err := r.Snapshot(ctx, repos)
		if err != nil {
			t.Fatal(err)
		}
		if len(lc.batches) != round+1 || !reflect.DeepEqual(lc.batches[round], wantIDs) || lc.perTicket != 0 {
			t.Errorf("round %d: batches=%v per-ticket=%d, want IDs=%v", round+1, lc.batches, lc.perTicket, wantIDs)
		}
		fullStore := &batchIssues{fakeIssues: fakeIssues{issues: lc.issues}, histories: lc.histories}
		full := &Runtime{Clients: map[string]issues.Store{"a": fullStore}}
		wantTickets, err := full.Snapshot(issues.WithFullSync(context.Background()), repos)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(tickets, wantTickets) || !reflect.DeepEqual(r.closed, full.closed) || !reflect.DeepEqual(r.TodayOutput(now), full.TodayOutput(now)) {
			t.Fatalf("round %d differs from full read: tickets=%+v want=%+v closed=%v want=%v today=%+v want=%+v", round+1, tickets, wantTickets, r.closed, full.closed, r.TodayOutput(now), full.TodayOutput(now))
		}
		if today := r.TodayOutput(now); today == nil || today.Merged != 1 || today.MedianMinutes == nil || *today.MedianMinutes != 10 {
			t.Fatalf("round %d lost closed ticket run: %+v", round+1, today)
		}
		if len(tickets) < 2 || len(tickets[0].Dependencies) != 2 {
			t.Fatalf("round %d missing dependency observations: %+v", round+1, tickets)
		}
	}
}

func TestRuntimeSnapshotRereadsUnsettledClosedHistories(t *testing.T) {
	for _, tc := range []struct {
		name, state, body, wantError string
	}{
		{name: "hidden open", state: "Todo"},
		{name: "merge owner", state: "Done", body: "归属: 合并通道"},
		{name: "resolver owner", state: "Done", body: "归属: 处置Agent"},
		{name: "ownership error", state: "Done", body: "归属: invalid", wantError: "unknown ticket owner"},
		{name: "resolution error", state: "Canceled", body: "resolver-state {}", wantError: "invalid resolver receipt"},
		{name: "done barrier", state: "Done", body: merge.HandoffPrefix + `{"queue_id":"q1"}` + "\n" + merge.ProgressPrefix + "invalid"},
		{name: "canceled barrier", state: "Canceled", body: merge.HandoffPrefix + `{"queue_id":"q1"}` + "\n" + merge.ProgressPrefix + "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := dependencyIssue("id", false)
			issue.State.Name = tc.state
			lc := &batchIssues{fakeIssues: fakeIssues{issues: []task.Issue{issue}}, histories: map[string][]task.Comment{"id": evidenceComments(tc.body)}}
			r := &Runtime{Clients: map[string]issues.Store{"a": lc}}
			repos := []config.Repository{{Path: "a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p", "AGENT_SCOPE_AVOID": "0"}}}
			for range 2 {
				_, err := r.Snapshot(context.Background(), repos)
				if (tc.wantError == "" && err != nil) || (tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError))) {
					t.Fatalf("err=%v, want %q", err, tc.wantError)
				}
				if len(r.closed["a"]) != 0 {
					t.Fatalf("unsettled ticket classified closed: %v", r.closed)
				}
			}
			if !reflect.DeepEqual(lc.batches, [][]string{{"id"}, {"id"}}) {
				t.Fatalf("unsettled history reused: %v", lc.batches)
			}
		})
	}
}

func TestRuntimeSnapshotClosedHistoryInvalidation(t *testing.T) {
	for _, change := range []string{"updated", "state", "absent"} {
		t.Run(change, func(t *testing.T) {
			issue := dependencyIssue("id", false)
			issue.State.Name, issue.UpdatedAt = "Done", time.Unix(1, 0)
			lc := &batchIssues{fakeIssues: fakeIssues{issues: []task.Issue{issue}}, histories: map[string][]task.Comment{}}
			r := &Runtime{Clients: map[string]issues.Store{"a": lc}}
			repos := []config.Repository{{Path: "a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p", "AGENT_SCOPE_AVOID": "0"}}}
			for round := range 3 {
				if round == 2 {
					switch change {
					case "updated":
						lc.issues[0].UpdatedAt = time.Unix(2, 0)
					case "state":
						lc.issues[0].State.Name = "Canceled"
					case "absent":
						lc.issues = nil
						if _, err := r.Snapshot(context.Background(), repos); err != nil {
							t.Fatal(err)
						}
						lc.issues = []task.Issue{issue}
					}
				}
				if _, err := r.Snapshot(context.Background(), repos); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(lc.batches, [][]string{{"id"}, {"id"}}) {
				t.Fatalf("want initial read, reuse, then fresh read: %v", lc.batches)
			}
		})
	}
}

func TestRuntimeSnapshotFailedFullSyncDropsClosedHistories(t *testing.T) {
	done := dependencyIssue("done", false)
	done.State.Name = "Done"
	lc := &batchIssues{
		fakeIssues: fakeIssues{issues: []task.Issue{done}},
		histories:  map[string][]task.Comment{"done": evidenceComments("阶段: 未领取\n归属: 无")},
	}
	r := &Runtime{Clients: map[string]issues.Store{"a": lc}}
	repos := []config.Repository{{Path: "a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "p", "AGENT_SCOPE_AVOID": "0"}}}
	ctx := context.Background()
	full := issues.WithFullSync(ctx)
	if _, err := r.Snapshot(full, repos); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.closed["a"]["WAW-done"]; !ok {
		t.Fatalf("first full sync did not classify WAW-done as closed: %v", r.closed["a"])
	}

	lc.histories["done"] = evidenceComments("阶段: 未领取\n归属: 无", "阶段: 排队合并\n归属: 合并通道")
	lc.fail = "done"
	if _, err := r.Snapshot(full, repos); err == nil {
		t.Fatal("second full sync succeeded despite the failed event read")
	}

	lc.fail = ""
	tickets, err := r.Snapshot(ctx, repos)
	if err != nil {
		t.Fatal(err)
	}
	if len(lc.batches) != 3 || !reflect.DeepEqual(lc.batches[2], []string{"done"}) {
		t.Errorf("expected third snapshot to reread done, got batches %v", lc.batches)
	}
	if len(tickets) != 1 || tickets[0].ID != "done" || tickets[0].Owner != machine.OwnerMerge {
		t.Errorf("expected done with merge ownership, got %+v", tickets)
	}
	if _, ok := r.closed["a"]["WAW-done"]; ok {
		t.Errorf("third snapshot still classifies WAW-done as closed: %v", r.closed["a"])
	}
}

func TestRuntimeAutomationRequiresExplicitDisabled(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{"automations":[{"enabled":true,"runContext":{"path":"/repo"}}]}`, false},
		{`{"automations":[{"enabled":false,"runContext":{"path":"/repo"}}]}`, true},
		{`{"automations":[]}`, true}, {`{}`, false},
		{`{"automations":[{"runContext":{"path":"/repo"}}]}`, false},
	} {
		r := &Runtime{Orca: &fakeOrca{automations: receipt(tc.raw)}}
		ok, _ := r.AutomationDisabled(context.Background(), config.Repository{Path: "/repo"})
		if ok != tc.want {
			t.Errorf("%s: %v", tc.raw, ok)
		}
	}
}
func TestTerminalAbsenceRejectsTruncatedOrFailedRead(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{"ok":true,"result":{"terminals":[],"totalCount":0,"truncated":false,"hostScope":{"omittedHostIds":[]}}}`, true},
		{`{"ok":true,"result":{"terminals":[],"totalCount":3,"truncated":true,"hostScope":{"omittedHostIds":[]}}}`, false},
		{`{"ok":true,"result":{"terminals":[],"totalCount":0,"truncated":false,"hostScope":{"omittedHostIds":["remote"]}}}`, false},
		{`{"ok":false}`, false}, {`{"ok":true,"result":{}}`, false},
	} {
		r := &Runtime{OrcaPath: "/orca", Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
			if s.Path != "/orca" || s.Timeout <= 0 {
				t.Fatal("unbounded orca command")
			}
			return []byte(tc.raw), nil
		}}
		ok, _ := r.TerminalAbsent(context.Background(), Ticket{Terminal: "term_old"})
		if ok != tc.want {
			t.Errorf("%s: %v", tc.raw, ok)
		}
	}
}
func TestNoActiveDispatchChecksEveryPage(t *testing.T) {
	oc := &fakeOrca{pages: []orca.Receipt{
		receipt(`{"workers":[{"dispatchStatus":"completed"}],"scope":{"run":"run_one"},"page":{"hasMore":true,"nextCursor":"two"}}`),
		receipt(`{"workers":[{"dispatchStatus":"dispatched"}],"scope":{"run":"run_one"},"page":{"hasMore":false}}`),
	}}
	r := &Runtime{Orca: oc}
	ok, err := r.NoActiveDispatch(context.Background(), Ticket{Run: "run_one"})
	if err != nil || ok || oc.page != 2 {
		t.Fatalf("absent=%v err=%v pages=%d", ok, err, oc.page)
	}
}

func TestLaunchMergingArgumentOrder(t *testing.T) {
	o := &fakeOrca{}
	comments := evidenceComments("阶段: 写 correction\n归属: 执行器 term=- run=- attempt=0", merge.HandoffPrefix+`{"queue_id":"q1"}`, merge.ProgressPrefix+`{"queue_id":"q1","phase":"correction"}`)
	r := &Runtime{Clients: map[string]issues.Store{"/repo": &fakeIssues{issueComments: comments}}, Orca: o, DriverPath: "/driver path/bin"}
	ticket := fromEvidence(t, Ticket{Identifier: "ENG-1", Repo: "/repo"}, comments)
	if err := r.Launch(context.Background(), ticket); err != nil {
		t.Fatal(err)
	}
	if len(o.launches) != 1 || !strings.HasPrefix(o.launches[0].Command, "exec '/driver path/bin' exec --merging 'ENG-1'") {
		t.Fatalf("wrong launch: %+v", o.launches)
	}
}

func (f *fakeOrca) WorkerRelease(context.Context, string, string) (orca.Receipt, error) {
	return orca.Receipt{}, nil
}
func (f *fakeOrca) WorktreeSet(_ context.Context, card orca.BoardCard) (orca.Receipt, error) {
	f.cards = append(f.cards, card)
	return orca.Receipt{}, nil
}

func TestLaunchOrdinaryCorrectionKeepsRecoveryRoute(t *testing.T) {
	o := &fakeOrca{}
	comments := evidenceComments("阶段: 写 correction\n归属: 执行器 term=- run=- attempt=0")
	r := &Runtime{Clients: map[string]issues.Store{"/repo": &fakeIssues{issueComments: comments}}, Orca: o, DriverPath: "/driver"}
	if err := r.Launch(context.Background(), fromEvidence(t, Ticket{Identifier: "ENG-1", Repo: "/repo"}, comments)); err != nil {
		t.Fatal(err)
	}
	if len(o.launches) != 1 || !strings.HasPrefix(o.launches[0].Command, "exec '/driver' exec 'ENG-1'") {
		t.Fatalf("ordinary correction wrongly requires merge evidence: %+v", o.launches)
	}
}

func mergeCorrectionFixture(t *testing.T, schedulerAttempt int) (*Runtime, Ticket, *fakeIssues, *fakeOrca) {
	t.Helper()
	t.Setenv("AGENT_DRIVER_STATE_ROOT", t.TempDir())
	h := merge.Handoff{Version: 1, TicketID: "id", Identifier: "ENG-1", Repository: "o/r", Unit: "executor", PR: 1, Head: strings.Repeat("a", 40), Baseline: strings.Repeat("b", 40), Run: "original_run", Task: "original_task", Dispatch: "original_dispatch", Attempt: 1, Corrections: 1, Infra: 2, QueueID: "original_queue", EnqueuedAt: time.Unix(1, 0)}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	rows := evidenceComments(fmt.Sprintf("阶段: worker 运行中\n归属: 执行器 term=- run=- attempt=%d scheduler-attempt=%d", schedulerAttempt, schedulerAttempt), "阶段: 排队合并\n归属: 合并通道\n"+merge.HandoffPrefix+string(raw))
	client := &fakeIssues{issueComments: rows}
	oc := &fakeOrca{}
	rt := &Runtime{Clients: map[string]issues.Store{"/repo": client}, Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{}}}, Orca: oc, DriverPath: "/driver"}
	return rt, fromEvidence(t, Ticket{ID: "id", Identifier: "ENG-1", Repo: "/repo"}, rows), client, oc
}

func TestMergeCorrectionReservationPreservesSchedulerAttempt(t *testing.T) {
	for _, tc := range []struct{ scheduler, want int }{{0, 1}, {1, 1}, {2, 2}, {3, 3}} {
		t.Run(fmt.Sprint("scheduler_", tc.scheduler), func(t *testing.T) {
			rt, ticket, client, oc := mergeCorrectionFixture(t, tc.scheduler)
			frozen := *ticket.Handoff
			original := append([]task.Comment(nil), client.issueComments...)
			err := rt.mergeDecision(context.Background(), ticket, strings.Repeat("c", 40), merge.Result{Status: merge.Correction, Corrections: 1, Reason: "merged-result gate failed; return to scheduler"})
			if err != nil {
				t.Fatalf("correction reservation must launch with existing scheduler attempt %d: %v", tc.scheduler, err)
			}
			if len(oc.launches) != 1 || !strings.HasPrefix(oc.launches[0].Command, "exec '/driver' exec --merging 'ENG-1'") {
				t.Fatalf("correction launch count/mode: %+v", oc.launches)
			}
			after := fromEvidence(t, Ticket{ID: "id", Identifier: "ENG-1", Repo: "/repo"}, client.issueComments)
			if after.Run != "original_run" || after.Attempt != tc.want || after.Owner != machine.OwnerExecutor || after.Terminal != "-" || after.Phase != machine.PhaseCorrection {
				t.Fatalf("reservation changed: %+v", after)
			}
			if !reflect.DeepEqual(after.Handoff, &frozen) || !reflect.DeepEqual(*ticket.Handoff, frozen) || !reflect.DeepEqual(client.issueComments[:len(original)], original) {
				t.Fatal("frozen handoff or history mutated")
			}
			if after.Progress == nil || after.Progress.Corrections != 2 || after.Progress.Infra != 2 || after.Progress.Attempt != tc.want {
				t.Fatalf("correction/infra budget or attempt changed: %+v", after.Progress)
			}
			if len(client.comments) != 1 || !strings.Contains(client.comments[0], fmt.Sprintf("归属: 执行器 term=- run=original_run attempt=%d\n", tc.want)) {
				t.Fatalf("durable reservation differs from effective attempt: %v", client.comments)
			}
		})
	}
}

type correctionRaceIssues struct {
	*fakeIssues
	afterReservation func()
}

func (c *correctionRaceIssues) CreateComment(ctx context.Context, id, body string) (task.Comment, error) {
	row, err := c.fakeIssues.CreateComment(ctx, id, body)
	if err == nil {
		c.afterReservation()
	}
	return row, err
}

func TestMergeCorrectionRejectsChangedReservation(t *testing.T) {
	for _, change := range []string{"owner", "terminal", "run", "attempt", "phase", "handoff", "progress", "resolver"} {
		t.Run(change, func(t *testing.T) {
			rt, ticket, client, oc := mergeCorrectionFixture(t, 3)
			raced := false
			rt.Clients[ticket.Repo] = &correctionRaceIssues{fakeIssues: client, afterReservation: func() {
				raced = true
				after := fromEvidence(t, Ticket{ID: ticket.ID, Identifier: ticket.Identifier, Repo: ticket.Repo}, client.issueComments)
				owner, terminal, run, attempt, phase := machine.OwnerExecutor, "-", "original_run", after.Attempt, machine.PhaseCorrection
				var body string
				switch change {
				case "owner":
					owner = machine.OwnerResolver
				case "terminal":
					terminal = "other_terminal"
				case "run":
					run = "other_run"
				case "attempt":
					attempt++
				case "phase":
					phase = machine.PhaseWorker
				case "handoff":
					h := *after.Handoff
					h.Head = strings.Repeat("d", 40)
					raw, err := json.Marshal(h)
					if err != nil {
						t.Fatal(err)
					}
					body = merge.HandoffPrefix + string(raw)
				case "progress":
					p := *after.Progress
					p.Infra++
					raw, err := json.Marshal(p)
					if err != nil {
						t.Fatal(err)
					}
					body = merge.ProgressPrefix + string(raw)
				case "resolver":
					body = `resolver-state {"version":1,"attempt":1,"phase":"waiting"}`
				}
				if body == "" {
					body = fmt.Sprintf("阶段: %s\n归属: %s term=%s run=%s attempt=%d", phase, owner, terminal, run, attempt)
				}
				if _, err := client.CreateComment(context.Background(), ticket.ID, body); err != nil {
					t.Fatal(err)
				}
			}}
			err := rt.mergeDecision(context.Background(), ticket, strings.Repeat("c", 40), merge.Result{Status: merge.Correction, Corrections: 1, Reason: "gate failed"})
			want := errReservationChanged
			wantLaunches := 0
			switch change {
			case "progress":
				want = nil
				wantLaunches = 1
			case "handoff", "resolver":
				want = errLaunchEvidenceChanged
			}
			if !raced || !errors.Is(err, want) || len(oc.launches) != wantLaunches || len(client.comments) != 2 {
				t.Fatalf("reservation race: raced=%v error=%v want=%v launches=%v wantLaunches=%d writes=%v", raced, err, want, oc.launches, wantLaunches, client.comments)
			}
		})
	}
}
