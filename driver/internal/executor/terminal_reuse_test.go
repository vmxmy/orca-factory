package executor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
)

// The recorded reuse receipts (see CONTRACTS.md): a reused terminal accepts the
// dispatch; a stale handle is rejected with terminal_handle_stale and a released
// terminal with agent_unconfigured.
func TestRecordedWorkerStartReuseTerminal(t *testing.T) {
	for name, wantCode := range map[string]string{
		"orca-worker-start-reuse-terminal.json":           "",
		"orca-worker-start-reuse-busy-queued.json":        "",
		"orca-worker-start-reuse-rejected.json":           "terminal_handle_stale",
		"orca-worker-start-reuse-agent-unconfigured.json": "agent_unconfigured",
	} {
		wantOK := wantCode == ""
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "recorded", name))
			if err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				OK     *bool `json:"ok"`
				Result struct {
					RunID      string `json:"runId"`
					TaskID     string `json:"taskId"`
					DispatchID string `json:"dispatchId"`
					State      string `json:"state"`
					Stage      string `json:"stage"`
				} `json:"result"`
				Error *struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if json.Unmarshal(data, &envelope) != nil || envelope.OK == nil {
				t.Fatalf("invalid envelope: %s", data)
			}
			if *envelope.OK != wantOK {
				t.Fatalf("ok=%v want %v: %s", *envelope.OK, wantOK, data)
			}
			if wantOK {
				if envelope.Result.DispatchID == "" || envelope.Result.Stage != "input_accepted" {
					t.Fatalf("reuse receipt missing dispatch/stage: %s", data)
				}
			} else if envelope.Error == nil || envelope.Error.Code != wantCode || !orca.IsTerminalStale(&orca.RejectedError{Code: envelope.Error.Code}) {
				t.Fatalf("expected reuse rejection %s: %s", wantCode, data)
			}
		})
	}
}

type reuseOrca struct {
	*recoveryOrca
	started    []orca.StartOptions
	requests   []string
	releases   int
	sequence   int
	rejectCode string
	handles    map[string]string
	// startErrs fails a fresh-agent start whose model it names.
	startErrs    map[string]error
	lastDispatch string
}

func (o *reuseOrca) WorkerStart(ctx context.Context, request string, opts orca.StartOptions) (orca.Receipt, error) {
	o.requests = append(o.requests, request)
	o.started = append(o.started, opts)
	if o.rejectCode != "" && opts.Terminal != "" {
		return nil, &orca.RejectedError{Code: o.rejectCode}
	}
	if err := o.startErrs[opts.Model]; err != nil && opts.Terminal == "" {
		return nil, err
	}
	receipt, err := o.recoveryOrca.WorkerStart(ctx, request, opts)
	if err == nil {
		o.lastDispatch = receiptID(receipt, "dispatch")
		o.sequence++
		// Distinct dispatch per start (matching TaskList's ctx_N) keeps polling
		// unambiguous; taskId stays whatever the base fixture echoed.
		if o.sequence > 1 {
			receipt["dispatchId"], _ = json.Marshal("ctx_" + strconv.Itoa(o.sequence))
		}
	}
	return receipt, err
}

func (o *reuseOrca) WorkerRelease(ctx context.Context, id, dispatch string) (orca.Receipt, error) {
	o.releases++
	return o.recoveryOrca.WorkerRelease(ctx, id, dispatch)
}

func (o *reuseOrca) Workers(context.Context, orca.ListOptions) ([]orca.Worker, error) {
	// One live worker per started dispatch keeps liveness polling satisfied;
	// the reused terminal stays visible under its latest dispatch.
	workers := make([]orca.Worker, 0, o.sequence)
	for i := 1; i <= o.sequence; i++ {
		dispatch := "ctx_" + strconv.Itoa(i)
		if i == 1 {
			dispatch = "ctx_one"
		}
		w := orca.Worker{DispatchID: dispatch}
		w.AgentTerminalHandle = "term_reuse"
		w.DispatchStatus = "succeeded"
		workers = append(workers, w)
	}
	return workers, nil
}

// Same tier with a live terminal reuses it: Terminal set, no agent flags, no release.
func TestCorrectionReusesWorkerTerminal(t *testing.T) {
	e, o, tools, _, _, ticket := recoveryFixture(t)
	tools.gateReds = 1
	ro := &reuseOrca{recoveryOrca: o, handles: map[string]string{"ctx_one": "term_reuse"}}
	e.Orca = ro
	result, err := e.Execute(context.Background(), ticket)
	if err != nil || result.State.Owner != machine.OwnerMerge {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	var correction *orca.StartOptions
	for i := range ro.started {
		if i > 0 {
			correction = &ro.started[i]
		}
	}
	if correction == nil {
		t.Fatalf("no correction dispatch: %+v", ro.started)
	}
	if correction.Terminal != "term_reuse" || correction.Agent != "" || correction.Model != "" || correction.Effort != "" {
		t.Fatalf("correction start should reuse the terminal without agent flags: %+v", *correction)
	}
	// Dispatch-layer settlement releases stay unchanged; terminal reuse is
	// independent of them (busy-queued sample: reuse queues, not conflicts).
	if ro.releases > len(ro.started) {
		t.Fatalf("unexpected release count: %d", ro.releases)
	}
}

// Escalated tier starts a fresh agent instead of reusing the terminal.
func TestCorrectionEscalationStartsFreshAgent(t *testing.T) {
	e, o, tools, _, l, ticket := recoveryFixture(t)
	tools.gateReds = 1
	ro := &reuseOrca{recoveryOrca: o, handles: map[string]string{"ctx_one": "term_reuse"}}
	e.Orca = ro
	e.Config.Escalate = "1"
	e.Config.Tier = "default"
	e.Config.Agent, e.Config.Model, e.Config.Effort = "codex", "gpt-6-astra", "low"
	e.Config.TierSettings = map[string]string{"strong": "codex:gpt-6-astra:medium"}
	result, err := e.Execute(context.Background(), ticket)
	if err != nil || result.State.Owner != machine.OwnerMerge {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if want := "correction 1 → 升至 strong（codex:gpt-6-astra:low → codex:gpt-6-astra:medium）"; !slices.Contains(l.comments, want) {
		t.Fatalf("comments=%q, want %q", l.comments, want)
	}
	if len(ro.started) < 2 {
		t.Fatalf("no correction dispatch: %+v", ro.started)
	}
	last := ro.started[len(ro.started)-1]
	if last.Terminal != "" || last.Agent == "" {
		t.Fatalf("escalation must start a fresh agent: %+v", last)
	}
}

// A chain that returns to an earlier model must not reuse the previous tier's terminal.
func TestCorrectionChainReturnToEntryModelStartsFreshAgent(t *testing.T) {
	e, o, tools, _, _, ticket := recoveryFixture(t)
	tools.gateReds = 2
	ro := &reuseOrca{recoveryOrca: o, handles: map[string]string{"ctx_one": "term_reuse"}}
	e.Orca = ro
	e.Config.Escalate = "1"
	e.Config.Tier = "default"
	e.Config.Agent, e.Config.Model, e.Config.Effort = "codex", "gpt-6-astra", "low"
	e.Config.TierChain = []string{"default", "strong", "max"}
	e.Config.TierSettings = map[string]string{"default": "codex:gpt-6-astra:low", "strong": "claude:claude-opus-5-5:high", "max": "codex:gpt-6-astra:low"}
	result, err := e.Execute(context.Background(), ticket)
	if err != nil || result.State.Owner != machine.OwnerMerge {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(ro.started) != 3 {
		t.Fatalf("want initial and two correction dispatches: %+v", ro.started)
	}
	last := ro.started[2]
	if last.Terminal != "" || last.Agent != "codex" || last.Model != "gpt-6-astra" || last.Effort != "low" {
		t.Fatalf("second correction must start the max tier fresh: %+v", last)
	}
}

// A stale-terminal rejection falls back to a fresh agent without failing the run.
func TestCorrectionReuseRejectedFallsBack(t *testing.T) {
	e, o, tools, service, _, ticket := recoveryFixture(t)
	tools.gateReds = 1
	ro := &reuseOrca{recoveryOrca: o, handles: map[string]string{"ctx_one": "term_reuse"}, rejectCode: "terminal_handle_stale"}
	e.Orca = ro
	result, err := e.Execute(context.Background(), ticket)
	if err != nil || result.State.Owner != machine.OwnerMerge {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	var reuseAttempt, fresh *orca.StartOptions
	for i := range ro.started {
		if i == 1 && ro.started[i].Terminal != "" {
			reuseAttempt = &ro.started[i]
		}
		if ro.started[i].Terminal == "" && ro.started[i].Agent != "" {
			fresh = &ro.started[i]
		}
	}
	if fresh == nil {
		t.Fatalf("no fresh-agent fallback: %+v", ro.started)
	}
	if reuseAttempt == nil {
		t.Fatalf("no reuse attempt recorded before fallback: %+v", ro.started)
	}
	if service.children != 1 {
		t.Fatalf("fallback must reuse the child task created before terminal rejection: child calls=%d", service.children)
	}
	if len(ro.requests) < 3 || ro.requests[1] == ro.requests[2] {
		t.Fatalf("fallback must use a distinct request scope after terminal rejection: requests=%v", ro.requests)
	}
}

// A released worker terminal no longer runs an agent: Orca refuses the reuse
// with agent_unconfigured (recorded sample), so the same correction starts a
// fresh agent instead of reporting an uncertain dispatch.
func TestCorrectionStartsFreshTerminalWhenAgentUnconfigured(t *testing.T) {
	e, o, tools, _, _, ticket := recoveryFixture(t)
	tools.gateReds = 1
	ro := &reuseOrca{recoveryOrca: o, handles: map[string]string{"ctx_one": "term_reuse"}, rejectCode: "agent_unconfigured"}
	e.Orca = ro
	result, err := e.Execute(context.Background(), ticket)
	if err != nil || result.State.Owner != machine.OwnerMerge || result.State.Corrections != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	last := ro.started[len(ro.started)-1]
	if len(ro.started) != 3 || ro.started[1].Terminal != "term_reuse" || last.Terminal != "" || last.Agent == "" || last.Task != ro.started[1].Task {
		t.Fatalf("correction must fall back to a fresh agent terminal: %+v", ro.started)
	}
}

// recordedInvalidArgument replays the recorded invalid_argument worker-start
// rejection (exit 1, see CONTRACTS.md) through the Orca client's envelope parsing.
func recordedInvalidArgument(t *testing.T) error {
	t.Helper()
	t.Setenv("AGENT_DRIVER_STATE_ROOT", t.TempDir())
	sample, err := filepath.Abs("../../testdata/recorded/orca-worker-start-invalid-argument.json")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "orca")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat '"+sample+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = (&orca.Client{Path: script}).WorkerStart(context.Background(), orca.RequestID("OF-692", "executor", "probe", 1),
		orca.StartOptions{Run: "run_probe", Task: "task_probe", Worktree: "new-top-level", Agent: "antigravity", Model: "gemini-4-neon-xhigh", Effort: "xhigh"})
	return err
}

// Orca rejects a worker start with invalid_argument when it cannot launch the
// requested agent/model/effort; that is a definite outcome, so the same
// execution tries the next fallback candidate once each under its own request.
func TestWorkerStartInvalidArgumentTriesNextCandidate(t *testing.T) {
	invalid := recordedInvalidArgument(t)
	if invalid == nil || !orca.IsInvalidArgument(invalid) || orca.IsTerminalStale(invalid) {
		t.Fatalf("recorded rejection = %v, want invalid_argument only", invalid)
	}
	primary, first := "codex:gpt-6-astra:low", "claude:claude-opus-5-5:high"
	setup := func(t *testing.T, startErrs map[string]error) (*Executor, *reuseOrca, Ticket) {
		e, o, _, _, _, ticket := recoveryFixture(t)
		ro := &reuseOrca{recoveryOrca: o, startErrs: startErrs}
		e.Orca = ro
		e.Config.Tier = "default"
		e.Config.Agent, e.Config.Model, e.Config.Effort = "codex", "gpt-6-astra", "low"
		e.Config.TierSettings = map[string]string{"AGENT_TIER_DEFAULT_FALLBACK": first + " " + primary}
		return e, ro, ticket
	}
	refs := func(ro *reuseOrca) []string {
		var got []string
		for _, s := range ro.started {
			got = append(got, s.Agent+":"+s.Model+":"+s.Effort)
		}
		return got
	}

	t.Run("fallback accepted", func(t *testing.T) {
		e, ro, ticket := setup(t, map[string]error{"gpt-6-astra": invalid})
		result, err := e.Execute(context.Background(), ticket)
		if err != nil || result.State.Owner != machine.OwnerMerge {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if got := refs(ro); !slices.Equal(got, []string{primary, first}) {
			t.Fatalf("worker starts = %v", got)
		}
		if ro.requests[0] == ro.requests[1] {
			t.Fatalf("fallback must use a distinct request scope: %v", ro.requests)
		}
		cp, err := readCheckpoint(e.Config, ticket)
		if err != nil || cp.Dispatch == "" || cp.Dispatch != ro.lastDispatch {
			t.Fatalf("checkpoint dispatch = %+v (%v), want %q", cp, err, ro.lastDispatch)
		}
	})

	t.Run("all rejected", func(t *testing.T) {
		e, ro, ticket := setup(t, map[string]error{"gpt-6-astra": invalid, "claude-opus-5-5": invalid})
		_, err := e.Execute(context.Background(), ticket)
		if err == nil || !strings.Contains(err.Error(), "invalid_argument") || strings.Contains(err.Error(), "uncertain") {
			t.Fatalf("err = %v", err)
		}
		if got := refs(ro); !slices.Equal(got, []string{primary, first}) {
			t.Fatalf("each candidate must be tried once: %v", got)
		}
		cp, err := readCheckpoint(e.Config, ticket)
		if err != nil || cp == nil || cp.Pending {
			t.Fatalf("checkpoint = %+v (%v), want not pending", cp, err)
		}
	})

	t.Run("other error stays uncertain", func(t *testing.T) {
		e, ro, ticket := setup(t, map[string]error{"gpt-6-astra": errors.New("orca unreachable")})
		_, err := e.Execute(context.Background(), ticket)
		if err == nil || !strings.Contains(err.Error(), "worker start uncertain") {
			t.Fatalf("err = %v", err)
		}
		if len(ro.started) != 1 {
			t.Fatalf("uncertain start must not try another candidate: %v", refs(ro))
		}
	})
}
