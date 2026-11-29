package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
	"github.com/vmxmy/orca-factory/driver/internal/resolver"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

func TestExitedBeatIsDeadBeforeTimeout(t *testing.T) {
	now := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	for _, owner := range []machine.Owner{machine.OwnerExecutor, machine.OwnerResolver} {
		for _, tc := range []struct {
			name     string
			exited   string
			pidAlive bool
			want     orca.Liveness
		}{
			{"exited and pid gone", `,"exited":true`, false, orca.LivenessDead},
			{"exited and pid exists", `,"exited":true`, true, orca.LivenessAlive},
			{"legacy and pid gone", "", false, orca.LivenessUncertain},
		} {
			t.Run(string(owner)+"/"+tc.name, func(t *testing.T) {
				r := &Runtime{StateRoot: t.TempDir(), Now: func() time.Time { return now }, PIDAlive: func(int) bool { return tc.pidAlive }}
				ticket := Ticket{Identifier: "OF-626", Repo: "/repo", Owner: owner, Terminal: "term_exec"}
				path, err := r.beatPath(ticket)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				raw := `{"pid":7,"terminal":"term_exec","at":"2026-11-20T23:59:00Z"` + tc.exited + `}`
				if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
				got, err := r.Liveness(context.Background(), ticket)
				if err != nil || got != tc.want {
					t.Fatalf("liveness=%q err=%v, want %q", got, err, tc.want)
				}
			})
		}
	}
}

type livenessBackend struct {
	fakeBackend
	verdict   orca.Liveness
	reapErr   error
	reaped    []string
	notifyErr error
	notified  []string
	recovered map[string]bool
}

func (f *livenessBackend) NotifyReapFailure(_ context.Context, t Ticket, since time.Time, err error) error {
	f.notified = append(f.notified, t.Repo+"/"+t.Identifier+"@"+since.Format(time.TimeOnly)+": "+err.Error())
	return f.notifyErr
}

func (f *livenessBackend) Liveness(context.Context, Ticket) (orca.Liveness, error) {
	return f.verdict, nil
}
func (f *livenessBackend) ReapDead(_ context.Context, t Ticket) error {
	f.reaped = append(f.reaped, t.Identifier)
	if f.recovered[t.Identifier] {
		return nil
	}
	return f.reapErr
}

func TestReapFailuresHoldClaims(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	start := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	now := start
	b := &livenessBackend{verdict: orca.LivenessDead, reapErr: errors.New("abandon 超时"), recovered: map[string]bool{}}
	s := setup(&b.fakeBackend)
	s.Backend = b
	s.Now = func() time.Time { return now }
	candidate := Ticket{ID: "candidate", Identifier: "OF-9", Repo: "b", Candidate: true, CreatedAt: start}
	first := Ticket{ID: "first", Identifier: "OF-1", Repo: "a", Owner: machine.OwnerExecutor, Attempt: 1, Terminal: "term-1", UpdatedAt: start}
	second := Ticket{ID: "second", Identifier: "OF-2", Repo: "b", Owner: machine.OwnerExecutor, Attempt: 1, Terminal: "term-2", UpdatedAt: start}
	round := func(at time.Duration, wantHeld bool, wantLog string, tickets ...Ticket) {
		t.Helper()
		now = start.Add(at)
		b.tickets = tickets
		b.actions, b.reaped = nil, nil
		claimed, held := false, false
		logs := []string{}
		var out bytes.Buffer
		s.Logger = slog.New(slog.NewJSONHandler(&out, nil))
		if err := s.Tick(context.Background()); err == nil || !strings.Contains(err.Error(), "dead process reap failed") {
			t.Fatalf("at %v: tick err=%v, want the reap failure", at, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			var row map[string]any
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatal(err)
			}
			if row["event"] == "skip" && row["reason"] == "reap" && row["ticket_id"] == "candidate" {
				held = true
			}
			if msg, _ := row["msg"].(string); strings.HasPrefix(msg, "claims ") {
				line := fmt.Sprint(row["level"], " ", msg)
				if tickets, ok := row["tickets"]; ok {
					line += fmt.Sprint(" ", tickets)
				}
				logs = append(logs, line)
			}
		}
		for _, a := range b.actions {
			claimed = claimed || a.Kind == Claim
		}
		if held != wantHeld || claimed == wantHeld {
			t.Fatalf("at %v: held=%v claimed=%v actions=%v, want held=%v", at, held, claimed, b.actions, wantHeld)
		}
		if len(b.reaped) != len(tickets)-1 {
			t.Fatalf("at %v: reaped=%v, want every owned ticket retried", at, b.reaped)
		}
		if got := strings.Join(logs, "; "); got != wantLog {
			t.Fatalf("at %v: logs=%q, want %q", at, got, wantLog)
		}
	}

	round(0, false, "", candidate, first, second)
	round(15*time.Minute-time.Second, false, "", candidate, first, second)
	round(15*time.Minute, true, "WARN claims held: dead process reaps keep failing [OF-1 OF-2]", candidate, first, second)
	round(16*time.Minute, true, "", candidate, first, second)
	round(17*time.Minute, false, "INFO claims resumed: dead process reaps recovered", candidate, first)
	round(18*time.Minute, false, "", candidate, first, second)
	round(33*time.Minute, true, "WARN claims held: dead process reaps keep failing [OF-1 OF-2]", candidate, first, second)
	notified := []string{"a/OF-1@08:00:00: abandon 超时", "b/OF-2@08:00:00: abandon 超时"}
	if !slices.Equal(b.notified, notified) {
		t.Fatalf("notified=%q, want %q", b.notified, notified)
	}
	b.recovered["OF-2"] = true
	round(34*time.Minute, false, "INFO claims resumed: dead process reaps recovered", candidate, first, second)
	delete(b.recovered, "OF-2")
	round(35*time.Minute, false, "", candidate, first, second)
	s.orcaRuntime.Paused = true
	now = start.Add(36 * time.Minute)
	b.tickets = []Ticket{candidate, first}
	if err := s.Tick(context.Background()); !errors.Is(err, errOrcaRuntimePaused) {
		t.Fatalf("paused tick err=%v, want %v", err, errOrcaRuntimePaused)
	}
	s.clearOrcaRuntime()
	round(52*time.Minute, false, "", candidate, first, second)
	round(67*time.Minute, true, "WARN claims held: dead process reaps keep failing [OF-1 OF-2]", candidate, first, second)
	notified = append(notified, "b/OF-2@08:35:00: abandon 超时")
	if !slices.Equal(b.notified, notified) {
		t.Fatalf("notified=%q, want %q", b.notified, notified)
	}
}

func TestReapFailureKeepsUnderlyingError(t *testing.T) {
	reapErr := errors.New("worker abandon 回执不符")
	b := &livenessBackend{verdict: orca.LivenessDead, reapErr: reapErr}
	s := setup(&b.fakeBackend)
	s.Backend = b
	var problems []error
	if got := s.heartbeat(context.Background(), Ticket{Identifier: "OF-671"}, &problems); got != beatSkip {
		t.Fatalf("heartbeat=%v, want beatSkip", got)
	}
	if len(problems) != 1 {
		t.Fatalf("problems=%v, want one error", problems)
	}
	if !strings.Contains(problems[0].Error(), "dead process reap failed: OF-671: worker abandon 回执不符") {
		t.Errorf("reap error lost context: %v", problems[0])
	}
	if !errors.Is(problems[0], reapErr) {
		t.Errorf("reap error does not wrap underlying error: %v", problems[0])
	}
}

func TestReapFailureStreakNotifies(t *testing.T) {
	start := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	now := start
	b := &livenessBackend{verdict: orca.LivenessDead, reapErr: errors.New("abandon 超时")}
	s := setup(&b.fakeBackend)
	s.Backend = b
	s.Now = func() time.Time { return now }
	first := Ticket{Identifier: "OF-1", Repo: "a"}
	second := Ticket{Identifier: "OF-1", Repo: "b"}
	round := func(at time.Duration, tickets ...Ticket) {
		t.Helper()
		now = start.Add(at)
		for _, ticket := range tickets {
			var problems []error
			if got := s.heartbeat(context.Background(), ticket, &problems); b.verdict == orca.LivenessDead && b.reapErr != nil && (got != beatSkip || len(problems) != 1) {
				t.Fatalf("at %v: heartbeat=%v problems=%v, want beatSkip with one problem", at, got, problems)
			}
		}
	}
	expect := func(want ...string) {
		t.Helper()
		if !slices.Equal(b.notified, want) {
			t.Fatalf("notified=%q, want %q", b.notified, want)
		}
	}

	round(0, first)
	round(5*time.Minute, first, second)
	round(15*time.Minute-time.Second, first, second)
	expect()
	round(15*time.Minute, first, second)
	expect("a/OF-1@08:00:00: abandon 超时")
	round(20*time.Minute, first, second)
	expect("a/OF-1@08:00:00: abandon 超时", "b/OF-1@08:05:00: abandon 超时")
	round(40*time.Minute, first, second)
	expect("a/OF-1@08:00:00: abandon 超时", "b/OF-1@08:05:00: abandon 超时")

	b.notified = nil
	b.reapErr = nil
	round(41*time.Minute, first)
	b.verdict = orca.LivenessAlive
	round(41*time.Minute, second)
	b.verdict, b.reapErr = orca.LivenessDead, errors.New("close 失败")
	b.notifyErr = errors.New("飞书 500")
	round(42*time.Minute, first, second)
	round(57*time.Minute-time.Second, first, second)
	expect()
	round(57*time.Minute, first, second)
	expect("a/OF-1@08:42:00: close 失败", "b/OF-1@08:42:00: close 失败")
	b.notifyErr = nil
	round(58*time.Minute, first, second)
	round(59*time.Minute, first, second)
	expect("a/OF-1@08:42:00: close 失败", "b/OF-1@08:42:00: close 失败", "a/OF-1@08:42:00: close 失败", "b/OF-1@08:42:00: close 失败")

	b.notified = nil
	round(60*time.Minute, first)
	expect()
	b.verdict = orca.LivenessNone
	round(61*time.Minute, first)
	b.verdict = orca.LivenessDead
	round(62*time.Minute, first)
	round(77*time.Minute-time.Second, first)
	expect()
	round(77*time.Minute, first)
	expect("a/OF-1@09:02:00: close 失败")
}

func TestReapFailureNoticeRedactsCredentials(t *testing.T) {
	var mu sync.Mutex
	var texts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = w.Write([]byte(feishuTokenIssued))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/open-apis/im/v1/messages" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		var body struct {
			Content string `json:"content"`
		}
		var content struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(body.Content), &content); err != nil {
			t.Error(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		texts = append(texts, content.Text)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_1"}}`))
	}))
	t.Cleanup(server.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_DRIVER_STATE_ROOT", t.TempDir())
	t.Setenv("AGENT_FEISHU_ENDPOINT", server.URL)
	t.Setenv("AGENT_FEISHU_APP_ID", "app")
	t.Setenv("AGENT_FEISHU_APP_SECRET", "secret")
	t.Setenv("AGENT_FEISHU_NOTIFY_CHAT", "oc_chat")

	now := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	rt := &Runtime{Now: func() time.Time { return now }}
	ticket := Ticket{Identifier: "OF-695", Repo: "/repo"}
	leaks := []struct{ reapErr, secret string }{
		{"orca terminal close: clone https://bot:hiddenvalue@git.example/r failed", "hiddenvalue"},
		{"orca terminal close: GET https://example.invalid/api?access_token=queryvalue&x=1", "queryvalue"},
		{`orca terminal close: body {"app_secret":"jsonvalue"}`, "jsonvalue"},
		{"orca terminal close: password=assignedvalue", "assignedvalue"},
		{"orca terminal close: Cookie: theme=dark; sid=cookievalue", "cookievalue"},
		{"orca terminal close: passphrase hunterword", "hunterword"},
		{"orca terminal close: Bearer bearervalue", "bearervalue"},
		{"orca terminal close: ghp_prefixedvalue", "prefixedvalue"},
		{"orca terminal close: t-g1044opaquevalueabcdefghijkl", "opaquevalue"},
	}
	for _, leak := range leaks {
		if err := rt.NotifyReapFailure(context.Background(), ticket, now.Add(-16*time.Minute), errors.New(leak.reapErr)); err != nil {
			t.Fatalf("NotifyReapFailure(%q): %v", leak.reapErr, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(texts) != len(leaks) {
		t.Fatalf("sent %q, want one message per error", texts)
	}
	for i, leak := range leaks {
		for _, want := range []string{"OF-695", "16 分钟", "[REDACTED]", "dead process reap failed", "orca terminal close"} {
			if !strings.Contains(texts[i], want) {
				t.Errorf("notice %q lacks %q", texts[i], want)
			}
		}
		if strings.Contains(texts[i], leak.secret) {
			t.Errorf("notice %q leaks %q", texts[i], leak.secret)
		}
	}
}

type reapOrca struct {
	fakeOrca
	abandoned []string
	closed    []string
	closeErr  error
	abandon   orca.Receipt
}

func (f *reapOrca) WorkerAbandon(_ context.Context, request, dispatch string) (orca.Receipt, error) {
	if request != orca.RequestID("OF-1", "scheduler", "abandon-"+dispatch, 1) {
		panic("wrong abandon request")
	}
	f.abandoned = append(f.abandoned, dispatch)
	return f.abandon, nil
}
func (f *reapOrca) TerminalClose(_ context.Context, terminal string) error {
	f.closed = append(f.closed, terminal)
	return f.closeErr
}

// abandonReceipt is the result object WorkerAbandon returns for a recorded
// abandon sample: Orca keeps the worker's agent terminal open.
func abandonReceipt(t *testing.T, sample string) orca.Receipt {
	t.Helper()
	var envelope struct{ Result orca.Receipt }
	if err := json.Unmarshal(recorded(t, sample), &envelope); err != nil || envelope.Result == nil {
		t.Fatalf("abandon sample: %v", err)
	}
	return envelope.Result
}

// reapLedger is the ledger the reap rereads before its first write: the ticket
// is parsed from the same comments, so an unchanged ledger matches it exactly.
func reapLedger(t *testing.T, comments ...string) (Ticket, map[string]issues.Store) {
	t.Helper()
	rows := make([]task.Comment, len(comments))
	for i, body := range comments {
		rows[i] = task.Comment{Body: body, CreatedAt: time.Unix(int64(i), 0)}
	}
	ticket := Ticket{ID: "id", Identifier: "OF-1", Repo: "/repo"}
	if err := readOwnership(&ticket, rows); err != nil {
		t.Fatal(err)
	}
	resolution, err := readResolution(rows)
	if err != nil {
		t.Fatal(err)
	}
	ticket.Resolution = resolution
	return ticket, map[string]issues.Store{"/repo": &fakeIssues{issueComments: rows}}
}

const residualTerminal = "term_78b5d1c8-4cc9-470b-ab4a-7d48cc31622d"

const terminalListWithExecutor = `{"ok":true,"result":{"terminals":[{"handle":"term_exec"}],"totalCount":1,"truncated":false,"hostScope":{"omittedHostIds":[]}}}`

func TestAutoFailedDeadExecutorReachesResolver(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		beatAge    time.Duration
		pidAlive   bool
		noBeat     bool
		absent     bool
		wantLaunch bool
	}{
		{name: "dead executor with live dispatch", beatAge: time.Hour, wantLaunch: true},
		{name: "alive executor", beatAge: time.Minute, pidAlive: true},
		{name: "uncertain executor", beatAge: time.Hour, pidAlive: true},
		{name: "legacy executor gone", noBeat: true, absent: true, wantLaunch: true},
		{name: "legacy executor still present", noBeat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := orca.HeartbeatPath(root, "proj", "OF-1", "executor")
			if !tc.noBeat {
				if err := orca.WriteBeat(path, orca.Beat{PID: 7, Terminal: "term_exec", Run: "run_1", At: now.Add(-tc.beatAge)}); err != nil {
					t.Fatal(err)
				}
			}
			_, clients := reapLedger(t, "阶段: worker 运行中\n归属: 执行器 term=term_exec run=run_1 attempt=1")
			ledger := clients["/repo"].(*fakeIssues)
			ledger.issues = []task.Issue{{ID: "id", Identifier: "OF-1", Project: task.NamedID{ID: "o/proj"}, State: task.NamedID{Name: "In Progress"}, UpdatedAt: now.Add(-10 * time.Minute), Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "auto-impl"}, {Name: "auto-failed"}}}}}
			workers := receipt(`{"scope":{"run":"run_1"},"page":{"hasMore":false},"workers":[{"dispatchId":"ctx_live","dispatchStatus":"running"}]}`)
			if tc.noBeat {
				workers = receipt(`{"scope":{"run":"run_1"},"page":{"hasMore":false},"workers":[]}`)
			}
			o := &reapOrca{fakeOrca: fakeOrca{automations: receipt(`{"automations":[]}`), pages: []orca.Receipt{workers}}, abandon: abandonReceipt(t, "orca-worker-abandon.json")}
			repo := config.Repository{Path: "/repo", MaxInFlight: 1, StaleHours: 8, Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "o/proj", "AGENT_SCOPE_AVOID": "0"}}
			r := &Runtime{Clients: clients, Repositories: map[string]config.Repository{"/repo": repo}, Orca: o, OrcaPath: "/orca", DriverPath: "/driver", StateRoot: root, Now: func() time.Time { return now }, PIDAlive: func(int) bool { return tc.pidAlive },
				Run: func(_ context.Context, spec runx.Spec) ([]byte, error) {
					if strings.Join(spec.Args, " ") != "terminal list --limit 10000 --json" {
						t.Fatalf("unexpected command %v", spec.Args)
					}
					if tc.absent {
						return []byte(`{"ok":true,"result":{"terminals":[],"totalCount":0,"truncated":false,"hostScope":{"omittedHostIds":[]}}}`), nil
					}
					return []byte(terminalListWithExecutor), nil
				}}
			s := setup(nil)
			s.Backend, s.Repositories = r, []config.Repository{repo}
			if err := s.Tick(context.Background()); err != nil {
				t.Fatalf("auto-failed executor did not reach resolution: %v", err)
			}
			if !tc.wantLaunch {
				if len(o.launches) != 0 || ledger.updates != 0 || len(ledger.comments) != 0 || len(o.abandoned) != 0 || len(o.closed) != 0 {
					t.Fatalf("executor without death evidence was changed: launches=%v updates=%d comments=%v abandoned=%v closed=%v", o.launches, ledger.updates, ledger.comments, o.abandoned, o.closed)
				}
				return
			}
			if len(o.launches) != 1 || !strings.Contains(o.launches[0].Command, " resolve 'OF-1'") {
				t.Fatalf("expected one resolver launch, got %v", o.launches)
			}
			if len(ledger.comments) != 1 || !strings.Contains(ledger.comments[0], "阶段: Agent处置\n归属: 处置Agent term=- run=run_1 attempt=1 scheduler-attempt=1") {
				t.Fatalf("expected resolver ownership with preserved run and attempt, got %v", ledger.comments)
			}
			if !tc.noBeat {
				if strings.Join(o.abandoned, ",") != "ctx_live" || strings.Join(o.closed, ",") != "term_exec,"+residualTerminal {
					t.Fatalf("abandoned=%v closed=%v", o.abandoned, o.closed)
				}
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("dead heartbeat kept: %v", err)
				}
			}
		})
	}
	t.Run("failed label removed before reap", func(t *testing.T) {
		root := t.TempDir()
		path := orca.HeartbeatPath(root, "proj", "OF-1", "executor")
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Terminal: "term_exec", Run: "run_1", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		_, clients := reapLedger(t, "阶段: worker 运行中\n归属: 执行器 term=term_exec run=run_1 attempt=1")
		ledger := clients["/repo"].(*fakeIssues)
		ledger.issues = []task.Issue{{ID: "id", Identifier: "OF-1", Project: task.NamedID{ID: "o/proj"}, State: task.NamedID{Name: "In Progress"}, Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "auto-failed"}}}}}
		repo := config.Repository{Path: "/repo", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "o/proj", "AGENT_SCOPE_AVOID": "0"}}
		o := &reapOrca{}
		r := &Runtime{Clients: clients, Repositories: map[string]config.Repository{"/repo": repo}, Orca: o, OrcaPath: "/orca", StateRoot: root, Now: func() time.Time { return now }, PIDAlive: func(int) bool { return false },
			Run: func(context.Context, runx.Spec) ([]byte, error) {
				t.Fatal("stale failed label must stop reap before reading terminals")
				return nil, nil
			}}
		tickets, err := r.Snapshot(context.Background(), []config.Repository{repo})
		if err != nil || len(tickets) != 1 {
			t.Fatalf("snapshot=%v err=%v", tickets, err)
		}
		ledger.issues[0].Labels.Nodes = nil
		if err := r.ReapDead(context.Background(), tickets[0]); !errors.Is(err, errResnapshot) {
			t.Fatalf("reap with removed failed label: %v", err)
		}
		if err := r.Apply(context.Background(), tickets[0], Action{Kind: Resolve, Attempt: 1, Phase: machine.PhaseResolver}); !errors.Is(err, errResnapshot) {
			t.Fatalf("resolution with removed failed label: %v", err)
		}
		if _, err := os.Stat(path); err != nil || len(o.abandoned) != 0 || len(o.closed) != 0 || ledger.updates != 0 || len(ledger.comments) != 0 {
			t.Fatalf("stale snapshot changed state: heartbeat=%v abandoned=%v closed=%v updates=%d comments=%v", err, o.abandoned, o.closed, ledger.updates, ledger.comments)
		}
	})
}

func TestExecutorHeartbeatLiveness(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	t.Run("tick decisions", func(t *testing.T) {
		executor := Ticket{ID: "e", Identifier: "OF-1", Repo: "a", Owner: machine.OwnerExecutor, Phase: machine.PhaseWorker, Attempt: 1, Terminal: "term_exec", Run: "run_1", UpdatedAt: now}
		resolverTicket := Ticket{ID: "r", Identifier: "OF-2", Repo: "a", Owner: machine.OwnerResolver, Phase: machine.PhaseResolver, Attempt: 1, Terminal: "term_res", UpdatedAt: now}
		// A claim past the unregistered grace whose executor has not yet registered its terminal.
		unregisteredTicket := Ticket{ID: "u", Identifier: "OF-3", Repo: "a", Owner: machine.OwnerExecutor, Phase: machine.PhaseWorker, Attempt: 1, Terminal: "-", UpdatedAt: now.Add(-time.Hour)}
		unregisteredResolver := Ticket{ID: "ur", Identifier: "OF-4", Repo: "a", Owner: machine.OwnerResolver, Phase: machine.PhaseResolver, Attempt: 1, Terminal: "-", UpdatedAt: now.Add(-time.Hour)}
		for _, tc := range []struct {
			name     string
			ticket   Ticket
			verdict  orca.Liveness
			reapErr  error
			terminal bool // legacy evidence: terminal and dispatch both gone
			actions  int
			reaps    int
		}{
			{"alive heartbeat beats missing terminal", executor, orca.LivenessAlive, nil, true, 0, 0},
			{"uncertain heartbeat never redispatches", executor, orca.LivenessUncertain, nil, true, 0, 0},
			{"dead heartbeat beats live terminal and dispatch", executor, orca.LivenessDead, nil, false, 1, 1},
			{"failed reap keeps the ticket", executor, orca.LivenessDead, errors.New("orca"), false, 0, 1},
			{"no heartbeat falls back to terminal and dispatch evidence", executor, orca.LivenessNone, nil, true, 1, 0},
			{"no heartbeat and live terminal stays", executor, orca.LivenessNone, nil, false, 0, 0},
			{"dead resolver is resolved again", resolverTicket, orca.LivenessDead, nil, false, 1, 1},
			{"alive resolver stays", resolverTicket, orca.LivenessAlive, nil, true, 0, 0},
			{"alive heartbeat keeps an unregistered claim", unregisteredTicket, orca.LivenessAlive, nil, true, 0, 0},
			{"uncertain heartbeat keeps an unregistered claim", unregisteredTicket, orca.LivenessUncertain, nil, true, 0, 0},
			{"dead heartbeat recovers an unregistered claim", unregisteredTicket, orca.LivenessDead, nil, true, 1, 1},
			{"no heartbeat recovers an unregistered claim after grace", unregisteredTicket, orca.LivenessNone, nil, true, 1, 0},
			{"alive heartbeat keeps an unregistered resolver", unregisteredResolver, orca.LivenessAlive, nil, true, 0, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := &livenessBackend{fakeBackend: fakeBackend{tickets: []Ticket{tc.ticket}, absent: tc.terminal, inactive: tc.terminal}, verdict: tc.verdict, reapErr: tc.reapErr}
				s := setup(&b.fakeBackend)
				s.Backend = b
				err := s.Tick(context.Background())
				if (tc.reapErr != nil) != (err != nil) {
					t.Fatalf("tick err=%v, reap err=%v", err, tc.reapErr)
				}
				if len(b.actions) != tc.actions || len(b.reaped) != tc.reaps {
					t.Fatalf("actions=%v reaped=%v, want %d actions %d reaps", b.actions, b.reaped, tc.actions, tc.reaps)
				}
			})
		}
	})

	t.Run("heartbeat verdict", func(t *testing.T) {
		root := t.TempDir()
		r := &Runtime{StateRoot: root, HeartbeatTimeout: 5 * time.Minute, Now: func() time.Time { return now }, Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{"AGENT_GH_REPO": "o/proj"}}}}
		ticket := Ticket{Identifier: "OF-1", Repo: "/repo", Owner: machine.OwnerExecutor, Terminal: "term_exec"}
		path := orca.HeartbeatPath(root, "proj", "OF-1", "executor")
		for _, tc := range []struct {
			name      string
			beat      *orca.Beat
			pidExists bool
			want      orca.Liveness
		}{
			{"no file", nil, false, orca.LivenessNone},
			{"fresh and pid exists", &orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-time.Minute)}, true, orca.LivenessAlive},
			{"stale and pid gone", &orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-6 * time.Minute)}, false, orca.LivenessDead},
			{"fresh but pid gone", &orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-time.Minute)}, false, orca.LivenessUncertain},
			{"stale but pid exists", &orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-6 * time.Minute)}, true, orca.LivenessUncertain},
			{"beat from another terminal", &orca.Beat{PID: 7, Terminal: "term_old", At: now.Add(-6 * time.Minute)}, false, orca.LivenessNone},
			{"unregistered claim with fresh beat", &orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-time.Minute)}, true, orca.LivenessAlive},
			{"unregistered claim with stale beat", &orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-6 * time.Minute)}, false, orca.LivenessDead},
			// A clean exit leaves its last beat behind; it never speaks for the next claim.
			{"unregistered claim with a beat older than the claim", &orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-20 * time.Minute)}, false, orca.LivenessNone},
		} {
			_ = os.Remove(path)
			if tc.beat != nil {
				if err := orca.WriteBeat(path, *tc.beat); err != nil {
					t.Fatal(err)
				}
			}
			r.PIDAlive = func(int) bool { return tc.pidExists }
			subject := ticket
			if strings.HasPrefix(tc.name, "unregistered") {
				subject.Terminal, subject.UpdatedAt = "-", now.Add(-10*time.Minute)
			}
			got, err := r.Liveness(context.Background(), subject)
			if err != nil || got != tc.want {
				t.Fatalf("%s: got %q err=%v, want %q", tc.name, got, err, tc.want)
			}
		}
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := r.Liveness(context.Background(), ticket); err == nil || got != orca.LivenessUncertain {
			t.Fatalf("corrupt heartbeat: got %q err=%v, want uncertain with error", got, err)
		}
	})

	t.Run("reap fences dispatches and closes the terminal", func(t *testing.T) {
		root := t.TempDir()
		path := orca.HeartbeatPath(root, "proj", "OF-1", "executor")
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		o := &reapOrca{fakeOrca: fakeOrca{pages: []orca.Receipt{receipt(`{"scope":{"run":"run_1"},"page":{"hasMore":false},"workers":[{"dispatchId":"ctx_live","dispatchStatus":"running"},{"dispatchId":"ctx_done","dispatchStatus":"completed"}]}`)}}, abandon: abandonReceipt(t, "orca-worker-abandon.json")}
		r := &Runtime{Orca: o, StateRoot: root, OrcaPath: "/orca", Now: func() time.Time { return now }, PIDAlive: func(int) bool { return false },
			Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{"AGENT_GH_REPO": "o/proj"}}},
			Run: func(_ context.Context, spec runx.Spec) ([]byte, error) {
				if strings.Join(spec.Args, " ") != "terminal list --limit 10000 --json" {
					t.Fatalf("unexpected command %v", spec.Args)
				}
				return []byte(terminalListWithExecutor), nil
			}}
		ticket, ledger := reapLedger(t, "阶段: worker 运行中\n归属: 执行器 term=term_exec run=run_1 attempt=1")
		r.Clients = ledger
		if err := r.ReapDead(context.Background(), ticket); err != nil {
			t.Fatal(err)
		}
		if strings.Join(o.abandoned, ",") != "ctx_live" || strings.Join(o.closed, ",") != "term_exec,"+residualTerminal {
			t.Fatalf("abandoned=%v closed=%v", o.abandoned, o.closed)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale heartbeat kept: %v", err)
		}
		// Orca refuses a handle it no longer knows (orca-terminal-close-stale.json): already closed.
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		o.page, o.closeErr = 0, &orca.RejectedError{Code: "terminal_handle_stale"}
		if err := r.ReapDead(context.Background(), ticket); err != nil {
			t.Fatalf("stale handle close err=%v", err)
		}
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		o.page, o.closeErr = 0, &orca.RejectedError{Code: "runtime_error"}
		if err := r.ReapDead(context.Background(), ticket); err == nil {
			t.Fatal("failed terminal close accepted")
		}
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Terminal: "term_exec", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		o.abandon = maps.Clone(o.abandon)
		o.abandon["state"] = json.RawMessage(`"running"`)
		o.page, o.closeErr, o.closed = 0, nil, nil
		if err := r.ReapDead(context.Background(), ticket); err == nil {
			t.Fatal("abandon receipt without state abandoned accepted")
		}
		if _, err := os.Stat(path); err != nil || len(o.closed) != 0 {
			t.Fatalf("unconfirmed abandon reaped: heartbeat err=%v closed=%v", err, o.closed)
		}
	})
	t.Run("reap retries the terminal close of a dispatch it already abandoned", func(t *testing.T) {
		root := t.TempDir()
		path := orca.HeartbeatPath(root, "proj", "OF-1", "executor")
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Run: "run_1", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		o := &reapOrca{fakeOrca: fakeOrca{pages: []orca.Receipt{
			receipt(`{"scope":{"run":"run_1"},"page":{"hasMore":false},"workers":[{"dispatchId":"ctx_live","dispatchStatus":"running"}]}`),
			receipt(`{"scope":{"run":"run_1"},"page":{"hasMore":false},"workers":[{"dispatchId":"ctx_live","dispatchStatus":"failed","workerState":"abandoned"}]}`),
		}}, abandon: abandonReceipt(t, "orca-worker-abandon.json"), closeErr: &orca.RejectedError{Code: "runtime_error"}}
		r := &Runtime{Orca: o, StateRoot: root, Now: func() time.Time { return now }, PIDAlive: func(int) bool { return false },
			Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{"AGENT_GH_REPO": "o/proj"}}},
			Run: func(context.Context, runx.Spec) ([]byte, error) {
				t.Fatal("unregistered executor has no terminal to list")
				return nil, nil
			}}
		ticket, ledger := reapLedger(t, "阶段: worker 运行中\n归属: 执行器 term=- run=- attempt=1")
		r.Clients = ledger
		if err := r.ReapDead(context.Background(), ticket); err == nil {
			t.Fatal("failed terminal close accepted")
		}
		// The next round sees the dispatch abandoned; the repeat abandon (orca-worker-abandon-settled.json) still names its terminal.
		o.abandon, o.closeErr, o.abandoned, o.closed = abandonReceipt(t, "orca-worker-abandon-settled.json"), nil, nil, nil
		if err := r.ReapDead(context.Background(), ticket); err != nil {
			t.Fatal(err)
		}
		if strings.Join(o.abandoned, ",") != "ctx_live" || strings.Join(o.closed, ",") != residualTerminal {
			t.Fatalf("abandoned=%v closed=%v", o.abandoned, o.closed)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale heartbeat kept: %v", err)
		}
	})
	t.Run("reap fences the run the dead process last beat", func(t *testing.T) {
		root := t.TempDir()
		path := orca.HeartbeatPath(root, "proj", "OF-1", "executor")
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Run: "run_beat", Terminal: "term_beat", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		o := &reapOrca{fakeOrca: fakeOrca{pages: []orca.Receipt{receipt(`{"scope":{"run":"run_beat"},"page":{"hasMore":false},"workers":[{"dispatchId":"ctx_beat","dispatchStatus":"running"}]}`)}}, abandon: abandonReceipt(t, "orca-worker-abandon.json")}
		r := &Runtime{Orca: o, StateRoot: root, Now: func() time.Time { return now }, PIDAlive: func(int) bool { return false },
			Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{"AGENT_GH_REPO": "o/proj"}}},
			Run: func(context.Context, runx.Spec) ([]byte, error) {
				t.Fatal("unregistered executor has no terminal to list")
				return nil, nil
			}}
		ticket, ledger := reapLedger(t, "阶段: worker 运行中\n归属: 执行器 term=- run=- attempt=1")
		r.Clients = ledger
		if got, err := r.Liveness(context.Background(), ticket); err != nil || got != orca.LivenessDead {
			t.Fatalf("liveness got %q err=%v, want dead", got, err)
		}
		if err := r.ReapDead(context.Background(), ticket); err != nil {
			t.Fatal(err)
		}
		// Killed before registering its terminal: the beat alone names it.
		if strings.Join(o.abandoned, ",") != "ctx_beat" || strings.Join(o.closed, ",") != "term_beat,"+residualTerminal {
			t.Fatalf("abandoned=%v closed=%v", o.abandoned, o.closed)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale heartbeat kept: %v", err)
		}
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Run: "run_beat", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if got, err := r.Liveness(context.Background(), ticket); err != nil || got != orca.LivenessDead {
			t.Fatalf("liveness got %q err=%v, want dead", got, err)
		}
		// The ledger moved after the dead verdict (a human took the ticket): nothing is fenced.
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Run: "run_beat", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		_, r.Clients = reapLedger(t, "阶段: worker 运行中\n归属: 执行器 term=- run=- attempt=1", "阶段: 人工处理\n归属: 人 term=- run=- attempt=1")
		o.page, o.abandoned, o.closed = 0, nil, nil
		if err := r.ReapDead(context.Background(), ticket); err == nil {
			t.Fatal("reap after the ledger moved succeeded")
		}
		if _, err := os.Stat(path); err != nil || len(o.abandoned) != 0 || len(o.closed) != 0 || o.page != 0 {
			t.Fatalf("moved ledger reaped: heartbeat err=%v abandoned=%v closed=%v pages=%d", err, o.abandoned, o.closed, o.page)
		}
		_, r.Clients = reapLedger(t, "阶段: worker 运行中\n归属: 执行器 term=- run=- attempt=1")
		// A relaunched process replaced the beat after the dead verdict: its Run is not reaped.
		if err := orca.WriteBeat(path, orca.Beat{PID: 8, Run: "run_new", At: now}); err != nil {
			t.Fatal(err)
		}
		o.page, o.abandoned, o.closed = 0, nil, nil
		if err := r.ReapDead(context.Background(), ticket); err == nil {
			t.Fatal("reap of a heartbeat no longer dead succeeded")
		}
		if beat, found, err := orca.ReadBeat(path); err != nil || !found || beat.Run != "run_new" || len(o.abandoned) != 0 || len(o.closed) != 0 || o.page != 0 {
			t.Fatalf("replaced heartbeat reaped: beat=%+v found=%v err=%v abandoned=%v closed=%v pages=%d", beat, found, err, o.abandoned, o.closed, o.page)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := r.ReapDead(context.Background(), ticket); err == nil {
			t.Fatal("reap after the heartbeat vanished succeeded")
		}
		if len(o.abandoned) != 0 || len(o.closed) != 0 {
			t.Fatalf("vanished heartbeat reaped: abandoned=%v closed=%v", o.abandoned, o.closed)
		}
	})
	t.Run("resolver reap fences only its own run", func(t *testing.T) {
		root := t.TempDir()
		path := orca.HeartbeatPath(root, "proj", "OF-1", "resolver")
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Run: "run_res", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		o := &reapOrca{fakeOrca: fakeOrca{pages: []orca.Receipt{receipt(`{"scope":{"run":"run_res"},"page":{"hasMore":false},"workers":[{"dispatchId":"ctx_res","dispatchStatus":"running"}]}`)}}, abandon: abandonReceipt(t, "orca-worker-abandon.json")}
		r := &Runtime{Orca: o, StateRoot: root, Now: func() time.Time { return now }, PIDAlive: func(int) bool { return false },
			Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{"AGENT_GH_REPO": "o/proj"}}},
			Run: func(context.Context, runx.Spec) ([]byte, error) {
				t.Fatal("unregistered resolver has no terminal to list")
				return nil, nil
			}}
		ownership := "阶段: Agent处置\n归属: 处置Agent term=- run=run_src attempt=1"
		ticket, ledger := reapLedger(t, ownership, resolver.Prefix+`{"version":1,"attempt":1,"phase":"running","run":"run_res"}`)
		r.Clients = ledger
		if ticket.Owner != machine.OwnerResolver || ticket.Run != "run_src" || ticket.Resolution == nil || ticket.Resolution.Run != "run_res" {
			t.Fatalf("resolver ledger ticket=%+v", ticket)
		}
		if err := r.ReapDead(context.Background(), ticket); err != nil {
			t.Fatal(err)
		}
		if strings.Join(o.abandoned, ",") != "ctx_res" || strings.Join(o.closed, ",") != residualTerminal {
			t.Fatalf("abandoned=%v closed=%v", o.abandoned, o.closed)
		}
		// Killed before its first Resolution save: the beat alone names its Run.
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Run: "run_res", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		ticket, r.Clients = reapLedger(t, ownership)
		o.page, o.abandoned, o.closed = 0, nil, nil
		if err := r.ReapDead(context.Background(), ticket); err != nil {
			t.Fatalf("resolver reap before its first resolution record: %v", err)
		}
		if strings.Join(o.abandoned, ",") != "ctx_res" {
			t.Fatalf("abandoned=%v", o.abandoned)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale heartbeat kept: %v", err)
		}
		// A held ticket stops the resolver before any write, as Resolve would.
		if err := orca.WriteBeat(path, orca.Beat{PID: 7, Run: "run_res", At: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		ticket, ledger = reapLedger(t, ownership)
		r.Clients = map[string]issues.Store{"/repo": heldIssues{ledger["/repo"].(*fakeIssues)}}
		o.page, o.abandoned, o.closed = 0, nil, nil
		if err := r.ReapDead(context.Background(), ticket); err == nil {
			t.Fatal("reap of a held resolver ticket succeeded")
		}
		if _, err := os.Stat(path); err != nil || len(o.abandoned) != 0 || len(o.closed) != 0 || o.page != 0 {
			t.Fatalf("held ticket reaped: heartbeat err=%v abandoned=%v closed=%v pages=%d", err, o.abandoned, o.closed, o.page)
		}
	})
}

type heldIssues struct{ *fakeIssues }

func (f heldIssues) Read(ctx context.Context, id string) (issues.Task, error) {
	record, err := f.fakeIssues.Read(ctx, id)
	record.Metadata.ImportHold = true
	return record, err
}
