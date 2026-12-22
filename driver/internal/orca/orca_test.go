package orca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/infra"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
)

const firstID = "5e1dde31-cd0d-59a8-8358-5caf59d9e87f"
const secondID = "4a07ab07-4616-5d22-80ea-f8d9c5109195"

func fake(t *testing.T) (*Client, string) {
	t.Helper()
	t.Setenv("AGENT_DRIVER_STATE_ROOT", filepath.Join(t.TempDir(), "state"))
	path, err := filepath.Abs("testdata/orca")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "argv")
	t.Setenv("AGENT_ORCA_BIN", path)
	t.Setenv("ORCA_TEST_LOG", log)
	t.Setenv("ORCA_TEST_SCENARIO", "")
	return &Client{Timeout: time.Second}, log
}
func argv(t *testing.T, log string, want []string) {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
}
func TestRequestID(t *testing.T) {
	for i := 0; i < 2; i++ {
		if got := RequestID("ZII-858", "impl", "start", 0); got != firstID {
			t.Fatalf("UUID %s", got)
		}
	}
	if got := RequestID("ZII-858", "impl", "start", 1); got != secondID {
		t.Fatalf("UUID %s", got)
	}
}
func TestCommands(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		call func(*Client) (any, error)
		args []string
		want string
	}{
		{"run", func(c *Client) (any, error) { return c.RunCreate(ctx, firstID, "build it") }, []string{"orchestration", "run-create", "--objective", "build it", "--retry-request", firstID, "--json", "--full"}, `{"run":{"id":"run_one","objective":"build it"}}`},
		{"start", func(c *Client) (any, error) {
			return c.WorkerStart(ctx, firstID, StartOptions{Run: "run_one", Spec: "do work", Worktree: "new-top-level", Agent: "codex", Model: "m", Effort: "high", Setup: "skip", Name: "impl", Repo: "path:/repo", BaseBranch: "origin/main"})
		}, []string{"orchestration", "worker-start", "--run", "run_one", "--spec", "do work", "--worktree", "new-top-level", "--agent", "codex", "--model", "m", "--effort", "high", "--setup", "skip", "--name", "impl", "--repo", "path:/repo", "--base-branch", "origin/main", "--timeout-ms", "300000", "--retry-request", firstID, "--json", "--full"}, `{"taskId":"task_one","dispatchId":"ctx_one","status":"ready","terminalHandle":"term_one"}`},
		{"read", func(c *Client) (any, error) {
			return c.WorkerRead(ctx, ReadOptions{Dispatch: "ctx_one", Source: "transcript", Cursor: "old", Limit: 5})
		}, []string{"orchestration", "worker-read", "--dispatch", "ctx_one", "--source", "transcript", "--cursor", "old", "--limit", "5", "--json", "--full"}, `{"dispatchId":"ctx_one","source":"transcript","cursor":"next","transcript":{"messages":[{"role":"assistant"}]}}`},
		{"list", func(c *Client) (any, error) {
			return c.WorkerList(ctx, ListOptions{Run: "run_one", TerminalState: "reclaimable", Cursor: "old", Limit: 5, IncludeRemote: true})
		}, []string{"orchestration", "worker-list", "--run", "run_one", "--terminal-state", "reclaimable", "--cursor", "old", "--limit", "5", "--include-remote", "--json", "--full"}, `{"workers":[{"dispatchId":"ctx_one","taskId":"task_one","terminalState":"reclaimable"}],"page":{"hasMore":true,"nextCursor":"page2"}}`},
		{"workers-two-pages", func(c *Client) (any, error) {
			workers, err := c.Workers(ctx, ListOptions{Run: "run_one", IncludeRemote: true})
			if err != nil {
				return nil, err
			}
			var dispatches []string
			for _, worker := range workers {
				dispatches = append(dispatches, worker.DispatchID)
			}
			return dispatches, nil
		}, nil, `["ctx_one","ctx_two"]`},
		{"release", func(c *Client) (any, error) { return c.WorkerRelease(ctx, firstID, "ctx_one") }, []string{"orchestration", "worker-release", "--dispatch", "ctx_one", "--retry-request", firstID, "--json", "--full"}, `{"dispatchId":"ctx_one","status":"released"}`},
		{"stop", func(c *Client) (any, error) { return c.WorkerStop(ctx, firstID, "ctx_one") }, []string{"orchestration", "worker-stop", "--dispatch", "ctx_one", "--retry-request", firstID, "--json", "--full"}, `{"dispatchId":"ctx_one","state":"stopped"}`},
		{"terminal-create", func(c *Client) (any, error) {
			return c.TerminalCreate(ctx, TerminalOptions{Worktree: "current", Title: "runner", Command: "codex"})
		}, []string{"terminal", "create", "--worktree", "current", "--title", "runner", "--command", "codex", "--json"}, `{"terminal":{"handle":"term_one"}}`},
		{"terminal-show", func(c *Client) (any, error) { return c.TerminalShow(ctx, "term_one") }, []string{"terminal", "show", "--terminal", "term_one", "--json"}, `{"terminal":{"handle":"term_one","preview":"hello"}}`},
		{"automations", func(c *Client) (any, error) { return c.AutomationsList(ctx) }, []string{"automations", "list", "--json"}, `{"automations":[{"id":"auto_one","name":"nightly","enabled":true}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, log := fake(t)
			got, err := tc.call(c)
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var actual, want any
			if err = json.Unmarshal(b, &actual); err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(actual, want) {
				t.Fatalf("result %s, want %s", b, tc.want)
			}
			if tc.args != nil {
				argv(t, log, append(tc.args, "END"))
			}
		})
	}
}
func TestTaskListWorkerReport(t *testing.T) {
	c, log := fake(t)
	tasks, err := c.TaskList(context.Background(), "run_one")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != "task_one" || tasks[0].RunID != "run_one" || tasks[0].DispatchID != "ctx_one" || tasks[0].Status != "completed" {
		t.Fatalf("tasks %#v", tasks)
	}
	report, err := tasks[0].WorkerReport()
	if err != nil {
		t.Fatal(err)
	}
	want := &WorkerReport{Provenance: "worker_report", Outcome: "succeeded", Body: "done", FilesModified: []string{"a.go"}}
	if !reflect.DeepEqual(report, want) {
		t.Fatalf("report %#v", report)
	}
	argv(t, log, []string{"orchestration", "task-list", "--run", "run_one", "--json", "--full", "END"})
}

// Legacy or uncounted task lists stay readable for every caller; only the
// resolver's empty-run judgement treats them as incomplete evidence.
func TestTaskListAcceptsLegacyOutput(t *testing.T) {
	for _, scenario := range []string{"legacy", "uncounted"} {
		t.Run(scenario, func(t *testing.T) {
			c, _ := fake(t)
			t.Setenv("ORCA_TEST_SCENARIO", scenario)
			if _, err := c.TaskList(context.Background(), "run_one"); err != nil {
				t.Fatalf("legacy output rejected: %v", err)
			}
			listing, err := c.TaskListing(context.Background(), "run_one")
			if err != nil || listing.LegacyReadOnly != (scenario == "legacy") || listing.Counted != (scenario == "legacy") {
				t.Fatalf("listing %+v err=%v", listing, err)
			}
		})
	}
}
func TestReconcile(t *testing.T) {
	for _, state := range []string{"completed", "pending", "absent"} {
		t.Run(state, func(t *testing.T) {
			c, log := fake(t)
			t.Setenv("ORCA_TEST_SCENARIO", state)
			got, err := c.Reconcile(context.Background(), "request_one", "run_one")
			if err != nil {
				t.Fatal(err)
			}
			if got.State != state {
				t.Fatalf("state %s", got.State)
			}
			want := []string{"orchestration", "request-show", "--request", "request_one", "--json", "--full", "END"}
			if state == "completed" {
				if string(got.Receipt) != `{"taskId":"task_one","dispatchId":"ctx_one","status":"ready"}` || len(got.Tasks) != 0 {
					t.Fatalf("receipt %s", got.Receipt)
				}
			} else {
				if len(got.Tasks) != 1 || got.Tasks[0].ID != "task_one" || len(got.Receipt) != 0 {
					t.Fatalf("reconciliation %#v", got)
				}
				want = append(want, "orchestration", "task-list", "--run", "run_one", "--json", "--full", "END")
			}
			argv(t, log, want)
		})
	}
}
func TestFailedStartRetry(t *testing.T) {
	c, log := fake(t)
	ctx := context.Background()
	opts := StartOptions{Task: "task_one", Worktree: "current", Agent: "codex"}
	t.Setenv("ORCA_TEST_SCENARIO", "failed")
	receipt, err := c.WorkerStart(ctx, firstID, opts)
	var ticket *infra.Ticket
	if !errors.As(err, &ticket) || string(receipt["dispatchId"]) != `"ctx_failed"` || string(receipt["failedStage"]) != `"launch"` {
		t.Fatalf("failed receipt %#v, %v", receipt, err)
	}
	t.Setenv("ORCA_TEST_SCENARIO", "")
	opts.RetryOf = "ctx_failed"
	_, err = c.WorkerStart(ctx, secondID, opts)
	if err != nil {
		t.Fatal(err)
	}
	argv(t, log, []string{"orchestration", "worker-start", "--task", "task_one", "--worktree", "current", "--agent", "codex", "--timeout-ms", "300000", "--retry-request", firstID, "--json", "--full", "END", "orchestration", "worker-start", "--task", "task_one", "--worktree", "current", "--agent", "codex", "--retry-of", "ctx_failed", "--timeout-ms", "300000", "--retry-request", secondID, "--json", "--full", "END"})
}
func TestErrorsAndBounds(t *testing.T) {
	for _, scenario := range []string{"malformed", "failure", "unavailable", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			c, _ := fake(t)
			t.Setenv("ORCA_TEST_SCENARIO", scenario)
			if scenario == "timeout" {
				c.Timeout = 30 * time.Millisecond
			}
			_, err := c.AutomationsList(context.Background())
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), "private-value") {
				t.Fatal("unsafe error")
			}
			var global *infra.Global
			var transient *infra.Transient
			var ticket *infra.Ticket
			switch scenario {
			case "unavailable":
				if !errors.As(err, &global) || global.Dep != infra.Orca {
					t.Fatalf("class %T", err)
				}
			case "timeout":
				if !errors.As(err, &transient) {
					t.Fatalf("class %T", err)
				}
			default:
				if !errors.As(err, &ticket) {
					t.Fatalf("class %T", err)
				}
			}
		})
	}
	for _, state := range []string{"unknown", "empty"} {
		t.Run(state, func(t *testing.T) {
			c, _ := fake(t)
			t.Setenv("ORCA_TEST_SCENARIO", state)
			if _, err := c.Reconcile(context.Background(), "r", "run"); err == nil {
				t.Fatal("unsafe reconciliation")
			}
		})
	}
	t.Run("absolute-path", func(t *testing.T) {
		c, log := fake(t)
		c.Path = "relative"
		if _, err := c.AutomationsList(context.Background()); err == nil {
			t.Fatal("relative accepted")
		}
		if _, err := os.Stat(log); !os.IsNotExist(err) {
			t.Fatal("command ran")
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		c, _ := fake(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.AutomationsList(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel %v", err)
		}
	})
}
func TestWorkerReportShapes(t *testing.T) {
	for _, raw := range []string{`null`, `{"provenance":"coordinator","outcome":"succeeded"}`} {
		r, err := (Task{Result: json.RawMessage(raw)}).WorkerReport()
		if err != nil || r != nil {
			t.Fatalf("non-worker report %#v %v", r, err)
		}
	}
	r, err := (Task{Result: json.RawMessage(`{"provenance":"worker_report","outcome":"failed","body":"reason","filesModified":[]}`)}).WorkerReport()
	if err != nil || r.Outcome != "failed" || r.Body != "reason" {
		t.Fatalf("object report %#v %v", r, err)
	}
	if _, err := (Task{Result: json.RawMessage(`"invalid"`)}).WorkerReport(); err == nil {
		t.Fatal("invalid result accepted")
	}
}

func TestIdleDetectionTerminalList(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		invalid      bool
	}{
		{"valid", `{"terminals":[{"handle":"old","worktreePath":"/worker","lastOutputAt":1000},{"handle":"new","worktreeId":"repo::/worker","worktreePath":"","lastOutputAt":2000},{"handle":"other","worktreePath":"/worker-other","lastOutputAt":3000}]}`, false},
		{"empty", `{"terminals":[]}`, false},
		{"truncated", `{"terminals":[],"truncated":true}`, true},
		{"object", `{"terminals":{}}`, true},
		{"null", `{"terminals":null}`, true},
		{"missing", `{}`, true},
		{"string timestamp", `{"terminals":[{"lastOutputAt":"private-value"}]}`, true},
		{"null timestamp", `{"terminals":[{"handle":"unknown","worktreePath":"/worker","lastOutputAt":null}]}`, false},
		{"missing timestamp", `{"terminals":[{}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, log := fake(t)
			path := filepath.Join(t.TempDir(), "orca")
			script := "#!/bin/sh\nprintf '%s\\n' \"$@\" END > \"$ORCA_TEST_LOG\"\nprintf '%s\\n' '{\"ok\":true,\"result\":" + tc.result + "}'\n"
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			c.Path = path
			terminals, err := c.TerminalList(context.Background())
			if tc.invalid {
				var ticket *infra.Ticket
				if !errors.As(err, &ticket) || strings.Contains(err.Error(), "private-value") {
					t.Fatalf("error=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			argv(t, log, []string{"terminal", "list", "--json", "END"})
			got, ok := TerminalForWorktree(terminals, "/worker")
			if tc.name == "valid" && (!ok || got.Handle != "new" || got.LastOutputAt != 2000) {
				t.Fatalf("match=%+v found=%v", got, ok)
			}
			if (tc.name == "empty" || tc.name == "null timestamp") && ok {
				t.Fatal("matched empty terminals")
			}
			for _, path := range []string{"", "worker", "/work"} {
				if _, ok := TerminalForWorktree(terminals, path); ok {
					t.Fatalf("matched %q", path)
				}
			}
		})
	}
}

func TestTerminalListAgentIdentity(t *testing.T) {
	for _, tc := range []struct{ identity, want string }{
		{`"claude"`, "claude"},
		{`"codex"`, "codex"},
		{`null`, ""},
	} {
		t.Run(tc.identity, func(t *testing.T) {
			client, _ := fake(t)
			path := filepath.Join(t.TempDir(), "orca")
			response := `{"ok":true,"result":{"terminals":[{"handle":"term_test","worktreePath":"/worker","lastOutputAt":1000,"agentIdentity":` + tc.identity + `}]}}`
			if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' '"+response+"'\n"), 0700); err != nil {
				t.Fatal(err)
			}
			client.Path = path
			terminals, err := client.TerminalList(context.Background())
			if err != nil || len(terminals) != 1 {
				t.Fatalf("terminals=%+v err=%v", terminals, err)
			}
			if terminals[0].AgentIdentity != tc.want {
				t.Fatalf("identity=%q want %q", terminals[0].AgentIdentity, tc.want)
			}
		})
	}
}

func TestTerminalSend(t *testing.T) {
	c, log := fake(t)
	receipt, err := c.TerminalSend(context.Background(), "term_one", "continue work")
	if err != nil || string(receipt["sent"]) != "true" {
		t.Fatalf("receipt=%v err=%v", receipt, err)
	}
	argv(t, log, []string{"terminal", "send", "--terminal", "term_one", "--text", "continue work", "--enter", "--wait-submit", "30", "--json", "END"})
	for _, args := range [][2]string{{"", "text"}, {"term_one", ""}} {
		c := &Client{Path: "must-not-run"}
		_, err := c.TerminalSend(context.Background(), args[0], args[1])
		var ticket *infra.Ticket
		if !errors.As(err, &ticket) || ticket.Err.Error() != "terminal send requires handle and text" {
			t.Fatalf("invalid arguments error=%v", err)
		}
	}
}

func TestTerminalForWorktreeUnknownOutput(t *testing.T) {
	for _, rows := range [][]Terminal{
		{{Handle: "unknown", WorktreePath: "/worker"}},
		{{Handle: "known", WorktreePath: "/worker", LastOutputAt: 1000}, {Handle: "unknown", WorktreePath: "/worker"}},
		{{Handle: "unknown", WorktreePath: "/worker"}, {Handle: "known", WorktreePath: "/worker", LastOutputAt: 1000}},
	} {
		if got, ok := TerminalForWorktree(rows, "/worker"); ok {
			t.Fatalf("unknown output selected for idle detection: %+v", got)
		}
	}
}

func TestRecordedTerminalUnknownOutput(t *testing.T) {
	path, err := filepath.Abs("../../testdata/recorded/orca-terminal-null-output.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORCA_RECORDED_RESPONSE", path)
	cli := filepath.Join(t.TempDir(), "orca")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\ncat \"$ORCA_RECORDED_RESPONSE\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &Client{Path: cli}
	rows, err := c.TerminalList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	unknown := 0
	for _, row := range rows {
		if row.LastOutputAt == 0 {
			unknown++
			if _, ok := TerminalForWorktree(rows, row.WorktreePath); ok {
				t.Fatal("recorded unknown timestamp authorized idle detection")
			}
		} else if got, ok := TerminalForWorktree(rows, row.WorktreePath); !ok || got.Handle != row.Handle {
			t.Fatal("unrelated unknown timestamp blocked a recorded known terminal")
		}
	}
	if unknown != 4 || len(rows) != 15 {
		t.Fatalf("recorded mixed timestamps not exercised: unknown=%d rows=%d", unknown, len(rows))
	}
}

func pollingReplayClient(t *testing.T, mode, sample string) (*Client, string, string) {
	t.Helper()
	t.Setenv("AGENT_DRIVER_STATE_ROOT", filepath.Join(t.TempDir(), "state"))
	dir := t.TempDir()
	response, err := filepath.Abs("../../testdata/recorded/" + sample)
	if err != nil {
		t.Fatal(err)
	}
	count := filepath.Join(dir, "count")
	argsLog := filepath.Join(dir, "args")
	t.Setenv("ORCA_REPLAY_COUNT", count)
	t.Setenv("ORCA_REPLAY_ARGS", argsLog)
	t.Setenv("ORCA_REPLAY_RESPONSE", response)
	t.Setenv("ORCA_REPLAY_MODE", mode)
	cli := filepath.Join(dir, "orca")
	script := `#!/bin/sh
echo x >> "$ORCA_REPLAY_COUNT"
printf '%s\n' "$*" >> "$ORCA_REPLAY_ARGS"
n=$(wc -l < "$ORCA_REPLAY_COUNT")
case "$ORCA_REPLAY_MODE" in
kill)
	if [ "$n" -eq 1 ]; then kill -KILL $$; fi
	;;
term)
	if [ "$n" -eq 1 ]; then kill -TERM $$; fi
	;;
kill-always)
	kill -KILL $$
	;;
wait-delay)
	if [ "$n" -eq 1 ]; then sleep 3 & exit 0; fi
	;;
exit1)
	if [ "$n" -eq 1 ]; then exit 1; fi
	;;
timeout)
	sleep 5
	;;
error-envelope-exit1)
	if [ "$n" -eq 1 ]; then
		printf '%s\n' '{"ok":false,"error":{"code":"runtime_unavailable"}}'
		exit 1
	fi
	;;
error-envelope-kill)
	if [ "$n" -eq 1 ]; then
		printf '%s\n' '{"ok":false,"error":{"code":"runtime_unavailable"}}'
		kill -KILL $$
	fi
	;;
rejected-envelope)
	if [ "$n" -eq 1 ]; then
		printf '%s\n' '{"ok":false,"error":{"code":"invalid_argument"}}'
		exit 1
	fi
	;;
esac
cat "$ORCA_REPLAY_RESPONSE"
`
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return &Client{Path: cli, Timeout: 5 * time.Second}, count, argsLog
}

func pollingReplayCalls(t *testing.T, count string) int {
	t.Helper()
	b, err := os.ReadFile(count)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "x")
}

func pollingReplayArgLines(t *testing.T, argsLog string) []string {
	t.Helper()
	b, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestPollingReadsReplayProcessWithoutExitStatus(t *testing.T) {
	reads := []struct {
		name, sample string
		call         func(context.Context, *Client) error
	}{
		{
			name:   "task-list",
			sample: "orca-task-list.json",
			call: func(ctx context.Context, c *Client) error {
				tasks, err := c.TaskList(ctx, "run_polling")
				if err != nil {
					return err
				}
				if len(tasks) == 0 {
					return errors.New("expected recorded tasks")
				}
				return nil
			},
		},
		{
			name:   "task-listing",
			sample: "orca-task-list.json",
			call: func(ctx context.Context, c *Client) error {
				listing, err := c.TaskListing(ctx, "run_polling")
				if err != nil {
					return err
				}
				if len(listing.Tasks) == 0 {
					return errors.New("expected recorded task listing")
				}
				return nil
			},
		},
		{
			name:   "workers",
			sample: "orca-worker-list-liveness.json",
			call: func(ctx context.Context, c *Client) error {
				workers, err := c.Workers(ctx, ListOptions{Run: "run_9714ea9b8576", IncludeRemote: true})
				if err != nil {
					return err
				}
				if len(workers) == 0 {
					return errors.New("expected recorded workers")
				}
				return nil
			},
		},
		{
			name:   "worker-list",
			sample: "orca-worker-list-liveness.json",
			call: func(ctx context.Context, c *Client) error {
				receipt, err := c.WorkerList(ctx, ListOptions{Run: "run_9714ea9b8576", IncludeRemote: true})
				if err != nil {
					return err
				}
				if len(receipt["workers"]) == 0 {
					return errors.New("expected recorded worker-list receipt")
				}
				return nil
			},
		},
		{
			name:   "terminal-list",
			sample: "orca-terminal-list.json",
			call: func(ctx context.Context, c *Client) error {
				terminals, err := c.TerminalList(ctx)
				if err != nil {
					return err
				}
				if len(terminals) == 0 {
					return errors.New("expected recorded terminals")
				}
				return nil
			},
		},
	}

	for _, r := range reads {
		for _, mode := range []string{"kill", "term", "wait-delay"} {
			t.Run(r.name+"/"+mode+" replays once", func(t *testing.T) {
				c, count, argsLog := pollingReplayClient(t, mode, r.sample)
				if err := r.call(context.Background(), c); err != nil {
					t.Fatalf("unexpected error after replay: %v", err)
				}
				if calls := pollingReplayCalls(t, count); calls != 2 {
					t.Fatalf("calls = %d, want 2", calls)
				}
				lines := pollingReplayArgLines(t, argsLog)
				if len(lines) != 2 || lines[0] != lines[1] {
					t.Fatalf("args across replay = %q, want two identical invocations", lines)
				}
			})
		}

		t.Run(r.name+"/killed twice stops after replay", func(t *testing.T) {
			c, count, _ := pollingReplayClient(t, "kill-always", r.sample)
			err := r.call(context.Background(), c)
			var ticket *infra.Ticket
			if !errors.As(err, &ticket) || ticket.Err.Error() != "invalid orca response" {
				t.Fatalf("err = %v, want Ticket(invalid orca response)", err)
			}
			if calls := pollingReplayCalls(t, count); calls != 2 {
				t.Fatalf("calls = %d, want 2", calls)
			}
		})

		t.Run(r.name+"/start_failed replays once and keeps global class", func(t *testing.T) {
			var buf bytes.Buffer
			ctx := runx.WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&buf, nil)))
			c := &Client{Path: filepath.Join(t.TempDir(), "missing-orca"), Timeout: time.Second}
			err := r.call(ctx, c)
			var global *infra.Global
			if !errors.As(err, &global) || global.Dep != infra.Orca || global.Reason != infra.ExecutableMissing {
				t.Fatalf("err = %v, want Global(Orca, ExecutableMissing)", err)
			}
			if got := strings.Count(buf.String(), `"exit_reason":"start_failed"`); got != 2 {
				t.Fatalf("start_failed runs = %d, want 2 (log: %s)", got, buf.String())
			}
		})

		t.Run(r.name+"/exit 1 not replayed", func(t *testing.T) {
			c, count, _ := pollingReplayClient(t, "exit1", r.sample)
			err := r.call(context.Background(), c)
			var ticket *infra.Ticket
			if !errors.As(err, &ticket) {
				t.Fatalf("err = %v, want Ticket", err)
			}
			if calls := pollingReplayCalls(t, count); calls != 1 {
				t.Fatalf("calls = %d, want 1", calls)
			}
		})

		t.Run(r.name+"/timeout not replayed", func(t *testing.T) {
			c, count, _ := pollingReplayClient(t, "timeout", r.sample)
			c.Timeout = time.Second
			err := r.call(context.Background(), c)
			var transient *infra.Transient
			if !errors.As(err, &transient) {
				t.Fatalf("err = %v, want Transient", err)
			}
			if calls := pollingReplayCalls(t, count); calls != 1 {
				t.Fatalf("calls = %d, want 1", calls)
			}
		})

		t.Run(r.name+"/canceled not replayed", func(t *testing.T) {
			c, count, _ := pollingReplayClient(t, "timeout", r.sample)
			ctx, cancel := context.WithCancel(context.Background())
			canceled := make(chan struct{})
			go func() {
				defer close(canceled)
				defer cancel()
				tick := time.NewTicker(5 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-tick.C:
						if b, err := os.ReadFile(count); err == nil && strings.Count(string(b), "x") >= 1 {
							return
						}
					}
				}
			}()
			err := r.call(ctx, c)
			cancel()
			<-canceled
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if calls := pollingReplayCalls(t, count); calls != 1 {
				t.Fatalf("calls = %d, want 1", calls)
			}
		})

		for _, mode := range []string{"error-envelope-exit1", "error-envelope-kill"} {
			t.Run(r.name+"/"+mode+" not replayed", func(t *testing.T) {
				c, count, _ := pollingReplayClient(t, mode, r.sample)
				err := r.call(context.Background(), c)
				var global *infra.Global
				if !errors.As(err, &global) || global.Dep != infra.Orca || global.Reason != infra.RuntimeUnavailable {
					t.Fatalf("err = %v, want Global(Orca, RuntimeUnavailable)", err)
				}
				if calls := pollingReplayCalls(t, count); calls != 1 {
					t.Fatalf("calls = %d, want 1", calls)
				}
			})
		}

		t.Run(r.name+"/rejected envelope not replayed", func(t *testing.T) {
			c, count, _ := pollingReplayClient(t, "rejected-envelope", r.sample)
			err := r.call(context.Background(), c)
			var rejected *RejectedError
			if !errors.As(err, &rejected) || rejected.Code != "invalid_argument" {
				t.Fatalf("err = %v, want RejectedError(invalid_argument)", err)
			}
			if calls := pollingReplayCalls(t, count); calls != 1 {
				t.Fatalf("calls = %d, want 1", calls)
			}
		})
	}

	nonPolling := []struct {
		name, sample string
		call         func(*Client) error
	}{
		{"worker-start", "orca-task-list.json", func(c *Client) error {
			_, err := c.WorkerStart(context.Background(), firstID, StartOptions{Task: "task_one", Worktree: "current", Agent: "codex"})
			return err
		}},
		{"worker-read", "orca-task-list.json", func(c *Client) error {
			_, err := c.WorkerRead(context.Background(), ReadOptions{Dispatch: "ctx_one"})
			return err
		}},
		{"terminal-create", "orca-terminal-send-wait-submit-shell.json", func(c *Client) error {
			_, err := c.TerminalCreate(context.Background(), TerminalOptions{Worktree: "current", Title: "runner", Command: "codex"})
			return err
		}},
		{"terminal-send", "orca-terminal-send-wait-submit-shell.json", func(c *Client) error {
			_, err := c.TerminalSend(context.Background(), "term_polling", "hello")
			return err
		}},
		{"terminal-close", "orca-terminal-send-wait-submit-shell.json", func(c *Client) error {
			return c.TerminalClose(context.Background(), "term_polling")
		}},
		{"worktree-set", "orca-terminal-send-wait-submit-shell.json", func(c *Client) error {
			_, err := c.WorktreeSet(context.Background(), BoardCard{Path: "/tmp/wt", Status: "driver-worker"})
			return err
		}},
		{"worktree-rm", "orca-terminal-send-wait-submit-shell.json", func(c *Client) error {
			return c.WorktreeRemove(context.Background(), "/tmp/wt")
		}},
		{"repo-list", "orca-task-list.json", func(c *Client) error {
			_, err := c.RepoList(context.Background())
			return err
		}},
		{"automations-list", "orca-task-list.json", func(c *Client) error {
			_, err := c.AutomationsList(context.Background())
			return err
		}},
		{"worker-stop", "orca-task-list.json", func(c *Client) error {
			_, err := c.WorkerStop(context.Background(), firstID, "ctx_one")
			return err
		}},
	}

	for _, tc := range nonPolling {
		t.Run("non-polling/"+tc.name+" killed not replayed", func(t *testing.T) {
			c, count, _ := pollingReplayClient(t, "kill", tc.sample)
			err := tc.call(c)
			var ticket *infra.Ticket
			if !errors.As(err, &ticket) {
				t.Fatalf("err = %v, want Ticket", err)
			}
			if calls := pollingReplayCalls(t, count); calls != 1 {
				t.Fatalf("calls = %d, want 1", calls)
			}
		})
	}
}
