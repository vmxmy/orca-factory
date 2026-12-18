package executor

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/agentcli"
	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/modelhealth"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
)

type reviewerTools struct {
	*fakeTools
	commands *Commands
}

func (r *reviewerTools) Review(ctx context.Context, repo, base, head string, estimate *float64) (string, string, error) {
	return r.commands.Review(ctx, repo, base, head, estimate)
}

func TestReviewerByEstimate(t *testing.T) {
	two, three, zero := 2.0, 3.0, 0.0
	for _, tc := range []struct {
		name                 string
		estimate             *float64
		maximum              *float64
		small, command, tier string
	}{
		{"at default threshold", &two, nil, "small-review", `small-review`, "small"},
		{"above threshold", &three, nil, "small-review", `main-review`, "default"},
		{"empty small low", &zero, nil, "", `main-review`, "default"},
		{"empty small high", &three, nil, "", `main-review`, "default"},
		{"missing estimate", nil, nil, "small-review", `main-review`, "default"},
		{"custom threshold", &three, &three, "small-review", `small-review`, "small"},
		{"zero threshold", &two, &zero, "small-review", `main-review`, "default"},
		{"zero estimate", &zero, &zero, "small-review", `small-review`, "small"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, comments, _, baseTools, ticket := fixture(t, "new-sha")
			ticket.Estimate = tc.estimate
			calls := 0
			commands := &Commands{ReviewerCommand: "main-review", ReviewerSmallCommand: tc.small, ReviewerSmallMaxEstimate: tc.maximum}
			commands.Run = func(_ context.Context, spec runx.Spec) ([]byte, error) {
				if spec.Path == "git" {
					return []byte("diff"), nil
				}
				calls++
				if spec.Path != "/bin/sh" || len(spec.Args) != 5 || spec.Args[3] != tc.command {
					t.Fatalf("review command = %+v; want %q", spec, tc.command)
				}
				return []byte(`{"verdict":"green","step":"review"}`), nil
			}
			commands.Run = withReviewerRole(t, commands.Run)
			e.Tools = &reviewerTools{fakeTools: baseTools, commands: commands}
			if _, err := e.Execute(context.Background(), ticket); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatalf("review calls = %d; want 1", calls)
			}
			if len(comments.comments) != 6 {
				t.Fatalf("comment count = %d; want 6", len(comments.comments))
			}
			if got := comments.comments[4]; got != "阶段: 开 PR\n审查命令档位: "+tc.tier {
				t.Fatalf("review completion comment = %q", got)
			}
			for i, body := range comments.comments {
				if i != 4 && strings.Contains(body, "审查命令档位:") {
					t.Fatalf("tier on unrelated transition: %q", body)
				}
			}
		})
	}
	t.Run("empty review exhausts budget", func(t *testing.T) {
		e, _, comments, _, baseTools, ticket := fixture(t, "new-sha")
		e.Sleep = func(context.Context, time.Duration) error { return nil }
		ticket.Estimate = &two
		commands := &Commands{ReviewerCommand: "main-review", ReviewerSmallCommand: "small-review"}
		commands.Run = withReviewerRole(t, func(context.Context, runx.Spec) ([]byte, error) { return nil, nil })
		e.Tools = &reviewerTools{fakeTools: baseTools, commands: commands}
		if _, err := e.Execute(context.Background(), ticket); err != nil {
			t.Fatal(err)
		}
		commands.Run = withReviewerRole(t, commands.Run)
		last := comments.comments[len(comments.comments)-1]
		if !strings.Contains(last, "审查命令档位: small") {
			t.Fatalf("review handoff lost actual tier: %q", last)
		}
	})

}

func TestReviewerRetriesNextCandidateOnModelError(t *testing.T) {
	limit, err := os.ReadFile("../../testdata/recorded/claude-model-limit.txt")
	if err != nil {
		t.Fatal(err)
	}
	primary := modelhealth.Ref{Agent: "claude", Model: "claude-opus-5-5", Effort: "high"}
	fallback := modelhealth.Ref{Agent: "codex", Model: "gpt-6-astra", Effort: "high"}
	want, err := config.GenerateReviewerCommand(fallback.String())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		output []byte
		runs   int
	}{
		{"model limit", limit, 2},
		{"other failure", []byte("reviewer crashed"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			var commands []string
			c := &Commands{ReviewerCommand: "claude -p --model claude-opus-5-5", ReviewerCandidates: []modelhealth.Ref{primary, fallback}, StateRoot: state, Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
				if s.Path != "/bin/sh" {
					return nil, nil
				}
				commands = append(commands, s.Args[3])
				if len(commands) == 1 {
					return tc.output, errors.New("exit status 1")
				}
				return []byte(`{"verdict":"green","step":"review"}`), nil
			}}
			c.Run = withReviewerRole(t, c.Run)
			_, _, err := c.Review(context.Background(), t.TempDir(), "origin/main", "HEAD", nil)
			if len(commands) != tc.runs || (tc.runs == 1) != (err != nil) {
				t.Fatalf("runs=%d err=%v commands=%q", len(commands), err, commands)
			}
			if tc.runs == 2 && commands[1] != want {
				t.Fatalf("retry command=%q want %q", commands[1], want)
			}
		})
	}
}

// Every candidate whose run shows a model error is recorded: a lone candidate
// and a fallback that fails the retry too.
func TestReviewerRecordsEveryModelErrorRun(t *testing.T) {
	limit, err := os.ReadFile("../../testdata/recorded/claude-model-limit.txt")
	if err != nil {
		t.Fatal(err)
	}
	primary := modelhealth.Ref{Agent: "claude", Model: "claude-opus-5-5", Effort: "high"}
	fallback := modelhealth.Ref{Agent: "claude", Model: "claude-sonnet-5-5", Effort: "high"}
	for _, tc := range []struct {
		name       string
		candidates []modelhealth.Ref
		runs       int
	}{
		{"lone candidate", []modelhealth.Ref{primary}, 1},
		{"fallback limited too", []modelhealth.Ref{primary, fallback}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			runs := 0
			c := &Commands{ReviewerCommand: "claude -p --model claude-opus-5-5", ReviewerCandidates: tc.candidates, StateRoot: state, Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
				if s.Path != "/bin/sh" {
					return nil, nil
				}
				runs++
				return limit, errors.New("exit status 1")
			}}
			c.Run = withReviewerRole(t, c.Run)
			if _, _, err := c.Review(context.Background(), t.TempDir(), "origin/main", "HEAD", nil); err == nil || runs != tc.runs {
				t.Fatalf("runs=%d err=%v", runs, err)
			}
			registry, err := modelhealth.Open(state)
			if err != nil {
				t.Fatal(err)
			}
			for _, ref := range tc.candidates {
				if s := registry.Status(ref, time.Now()); s.State != modelhealth.Unavailable {
					t.Fatalf("%s not recorded: %+v", ref, s)
				}
			}
		})
	}
}

// A structured reviewer role without fallback records its model error; a
// hand-written command names no model to record.
func TestReviewerWithoutFallbackRecordsModelError(t *testing.T) {
	limit, err := os.ReadFile("../../testdata/recorded/claude-model-limit.txt")
	if err != nil {
		t.Fatal(err)
	}
	primary := modelhealth.Ref{Agent: "claude", Model: "claude-opus-5-5", Effort: "high"}
	structured, err := config.GenerateReviewerCommand(primary.String())
	if err != nil {
		t.Fatal(err)
	}
	quoted := strings.Replace(structured, "claude-opus-5-5", "'claude-opus-5-5'", 1)
	for _, tc := range []struct {
		command  string
		recorded bool
	}{{structured, true}, {"claude -p --model claude-opus-5-5 --effort high", false}, {quoted, false}} {
		state := t.TempDir()
		c := &Commands{ReviewerCommand: tc.command, StateRoot: state, Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
			if s.Path != "/bin/sh" {
				return nil, nil
			}
			return limit, errors.New("exit status 1")
		}}
		c.Run = withReviewerRole(t, c.Run)
		if _, _, err := c.Review(context.Background(), t.TempDir(), "origin/main", "HEAD", nil); err == nil {
			t.Fatal("failed review reported success")
		}
		registry, err := modelhealth.Open(state)
		if err != nil {
			t.Fatal(err)
		}
		if got := registry.Status(primary, time.Now()).State == modelhealth.Unavailable; got != tc.recorded {
			t.Fatalf("command %q recorded=%v", tc.command, got)
		}
		// A record under any other key, such as the quoted model, is a record too.
		if _, err := os.Stat(filepath.Join(state, "model-health.json")); !tc.recorded && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("command %q wrote the registry: %v", tc.command, err)
		}
	}
}

// A caller without a state root, as the live self-test, records nothing and
// writes no registry into its working directory.
func TestReviewerWithoutStateRootRecordsNothing(t *testing.T) {
	limit, err := os.ReadFile("../../testdata/recorded/claude-model-limit.txt")
	if err != nil {
		t.Fatal(err)
	}
	command, err := config.GenerateReviewerCommand("claude:claude-opus-5-5:high")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	c := &Commands{ReviewerCommand: command, Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
		if s.Path != "/bin/sh" {
			return nil, nil
		}
		return limit, errors.New("exit status 1")
	}}
	c.Run = withReviewerRole(t, c.Run)
	if _, _, err := c.Review(context.Background(), t.TempDir(), "origin/main", "HEAD", nil); err == nil {
		t.Fatal("failed review reported success")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("working directory written: %v err=%v", entries, err)
	}
}

func TestReviewerTimeoutFollowsAgent(t *testing.T) {
	agentcli.Configure(map[string]agentcli.Profile{
		"slow": {Binary: "slow", ReviewArgs: []string{"--model", "{model}"}, ReviewTimeout: agentcli.ReviewTimeout(30 * time.Minute)},
	})
	t.Cleanup(func() { agentcli.Configure(nil) })
	slow := modelhealth.Ref{Agent: "slow", Model: "m", Effort: "high"}
	claude := modelhealth.Ref{Agent: "claude", Model: "claude-opus-5-5", Effort: "high"}
	for _, tc := range []struct {
		name       string
		candidates []modelhealth.Ref
		cooled     *modelhealth.Ref
		want       time.Duration
	}{
		{"configured agent", []modelhealth.Ref{slow}, nil, 30 * time.Minute},
		{"unconfigured agent", []modelhealth.Ref{claude}, nil, 10 * time.Minute},
		{"fallback agent", []modelhealth.Ref{claude, slow}, &claude, 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			if tc.cooled != nil {
				registry, err := modelhealth.Open(state)
				if err != nil {
					t.Fatal(err)
				}
				if err := registry.Record(modelhealth.Status{Ref: *tc.cooled, State: modelhealth.Unavailable, Reason: "usage_limit", Until: time.Now().Add(time.Hour), CheckedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			command, err := config.GenerateReviewerCommand(tc.candidates[0].String())
			if err != nil {
				t.Fatal(err)
			}
			var timeouts []time.Duration
			c := &Commands{ReviewerCommand: command, ReviewerCandidates: tc.candidates, StateRoot: state, Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
				if s.Path == "/bin/sh" {
					timeouts = append(timeouts, s.Timeout)
				}
				return []byte(`{"verdict":"green","step":"review"}`), nil
			}}
			c.Run = withReviewerRole(t, c.Run)
			if _, _, err := c.Review(context.Background(), t.TempDir(), "origin/main", "HEAD", nil); err != nil {
				t.Fatal(err)
			}
			if len(timeouts) != 1 || timeouts[0] != tc.want {
				t.Fatalf("reviewer timeouts = %v; want [%v]", timeouts, tc.want)
			}
		})
	}
}

func TestReviewerSkipsArgvPromptCandidateOverLimit(t *testing.T) {
	limit, err := os.ReadFile("../../testdata/recorded/claude-model-limit.txt")
	if err != nil {
		t.Fatal(err)
	}
	agentcli.Configure(map[string]agentcli.Profile{
		"inline": {Binary: "inline", ReviewArgs: []string{"--print={prompt}", "--model", "{model}"}},
	})
	t.Cleanup(func() { agentcli.Configure(nil) })

	inline := modelhealth.Ref{Agent: "inline", Model: "m", Effort: "high"}
	claude := modelhealth.Ref{Agent: "claude", Model: "claude-opus-5-5", Effort: "high"}
	codex := modelhealth.Ref{Agent: "codex", Model: "gpt-6-astra", Effort: "high"}
	cmdFor := func(ref modelhealth.Ref) string {
		cmd, err := config.GenerateReviewerCommand(ref.String())
		if err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	inlineCmd := cmdFor(inline)
	claudeCmd := cmdFor(claude)
	codexCmd := cmdFor(codex)
	one := 1.0

	for _, tc := range []struct {
		name           string
		candidates     []modelhealth.Ref
		smallTier      bool
		cooled         *modelhealth.Ref
		overLimit      bool
		firstModelErr  bool
		wantCmds       []string
		wantTier       string
		wantSkipLog    bool
		wantLogSubstrs []string
	}{
		{
			name:           "argv_over_limit_uses_next",
			candidates:     []modelhealth.Ref{inline, claude},
			overLimit:      true,
			wantCmds:       []string{claudeCmd},
			wantTier:       "default",
			wantSkipLog:    true,
			wantLogSubstrs: []string{"reviewer candidate skipped: prompt exceeds argv limit", "skipped=inline:", "input_bytes=", "limit=120000"},
		},
		{
			name:           "small_tier_over_limit_uses_next",
			candidates:     []modelhealth.Ref{inline, claude},
			smallTier:      true,
			overLimit:      true,
			wantCmds:       []string{claudeCmd},
			wantTier:       "small",
			wantSkipLog:    true,
			wantLogSubstrs: []string{"reviewer candidate skipped: prompt exceeds argv limit", "tier=small", "skipped=inline:", "input_bytes=", "limit=120000"},
		},
		{
			name:       "argv_under_limit_runs",
			candidates: []modelhealth.Ref{inline, claude},
			overLimit:  false,
			wantCmds:   []string{inlineCmd},
			wantTier:   "default",
		},
		{
			name:       "stdin_over_limit_runs",
			candidates: []modelhealth.Ref{claude, inline},
			overLimit:  true,
			wantCmds:   []string{claudeCmd},
			wantTier:   "default",
		},
		{
			name:       "no_usable_stdin_candidate_keeps_current",
			candidates: []modelhealth.Ref{inline, claude},
			cooled:     &claude,
			overLimit:  true,
			wantCmds:   []string{inlineCmd},
			wantTier:   "default",
		},
		{
			name:          "model_error_retry_skips_argv_candidate",
			candidates:    []modelhealth.Ref{codex, inline, claude},
			overLimit:     true,
			firstModelErr: true,
			wantCmds:      []string{codexCmd, claudeCmd},
			wantTier:      "default",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			if tc.cooled != nil {
				registry, err := modelhealth.Open(state)
				if err != nil {
					t.Fatal(err)
				}
				if err := registry.Record(modelhealth.Status{
					Ref:       *tc.cooled,
					State:     modelhealth.Unavailable,
					Reason:    "usage_limit",
					Until:     time.Now().Add(time.Hour),
					CheckedAt: time.Now(),
				}); err != nil {
					t.Fatal(err)
				}
			}
			var logBuf bytes.Buffer
			ctx := runx.WithLogger(context.Background(), slog.New(slog.NewTextHandler(&logBuf, nil)))

			var launched []string
			c := &Commands{StateRoot: state}
			var estimate *float64
			if tc.smallTier {
				estimate = &one
				c.ReviewerCommand = codexCmd
				c.ReviewerSmallCommand = cmdFor(tc.candidates[0])
				c.ReviewerSmallCandidates = tc.candidates
			} else {
				c.ReviewerCommand = cmdFor(tc.candidates[0])
				c.ReviewerCandidates = tc.candidates
			}
			c.Run = func(_ context.Context, s runx.Spec) ([]byte, error) {
				if s.Path == "git" {
					if len(s.Args) > 0 && s.Args[0] == "diff" {
						if tc.overLimit {
							return bytes.Repeat([]byte("a"), 130000), nil
						}
						return []byte("diff"), nil
					}
					return nil, nil
				}
				if s.Path != "/bin/sh" {
					t.Fatalf("unexpected command: %+v", s)
				}
				launched = append(launched, s.Args[3])
				if tc.firstModelErr && len(launched) == 1 {
					return limit, errors.New("exit status 1")
				}
				return []byte(`{"verdict":"green","step":"review"}`), nil
			}
			c.Run = withReviewerRole(t, c.Run)

			_, tier, err := c.Review(ctx, t.TempDir(), "origin/main", "HEAD", estimate)
			if err != nil {
				t.Fatalf("Review() error = %v", err)
			}
			if tier != tc.wantTier {
				t.Fatalf("tier = %q; want %q", tier, tc.wantTier)
			}
			if !slices.Equal(launched, tc.wantCmds) {
				t.Fatalf("launched = %q; want %q", launched, tc.wantCmds)
			}
			logs := logBuf.String()
			if tc.wantSkipLog {
				for _, sub := range tc.wantLogSubstrs {
					if !strings.Contains(logs, sub) {
						t.Errorf("logs missing %q:\n%s", sub, logs)
					}
				}
			} else if strings.Contains(logs, "reviewer candidate skipped: prompt exceeds argv limit") {
				t.Errorf("unexpected skip log:\n%s", logs)
			}
		})
	}
}

func TestReviewerArgvSkipStateRootFallback(t *testing.T) {
	agentcli.Configure(map[string]agentcli.Profile{
		"inline": {Binary: "inline", ReviewArgs: []string{"--print={prompt}", "--model", "{model}"}},
	})
	t.Cleanup(func() { agentcli.Configure(nil) })

	inline := modelhealth.Ref{Agent: "inline", Model: "m", Effort: "high"}
	claude := modelhealth.Ref{Agent: "claude", Model: "claude-opus-5-5", Effort: "high"}
	inlineCmd, err := config.GenerateReviewerCommand(inline.String())
	if err != nil {
		t.Fatal(err)
	}
	claudeCmd, err := config.GenerateReviewerCommand(claude.String())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		corrupt  bool
		wantWarn bool
	}{
		{"empty_state_root", false, false},
		{"corrupt_registry_warns_and_uses_first", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := ""
			if tc.corrupt {
				state = t.TempDir()
				if err := os.WriteFile(filepath.Join(state, "model-health.json"), []byte("{not-json"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var logBuf bytes.Buffer
			ctx := runx.WithLogger(context.Background(), slog.New(slog.NewTextHandler(&logBuf, nil)))
			var launched []string
			c := &Commands{
				ReviewerCommand:    inlineCmd,
				ReviewerCandidates: []modelhealth.Ref{inline, claude},
				StateRoot:          state,
				Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
					if s.Path == "git" {
						if len(s.Args) > 0 && s.Args[0] == "diff" {
							return bytes.Repeat([]byte("a"), 130000), nil
						}
						return nil, nil
					}
					launched = append(launched, s.Args[3])
					return []byte(`{"verdict":"green","step":"review"}`), nil
				},
			}
			c.Run = withReviewerRole(t, c.Run)
			if _, _, err := c.Review(ctx, t.TempDir(), "origin/main", "HEAD", nil); err != nil {
				t.Fatalf("Review() error = %v", err)
			}
			if !slices.Equal(launched, []string{claudeCmd}) {
				t.Fatalf("launched = %q; want [%q]", launched, claudeCmd)
			}
			logs := logBuf.String()
			if !strings.Contains(logs, "reviewer candidate skipped: prompt exceeds argv limit") {
				t.Errorf("logs missing skip line:\n%s", logs)
			}
			if tc.wantWarn && !strings.Contains(logs, "level=WARN") {
				t.Errorf("logs missing WARN on corrupt registry:\n%s", logs)
			}
		})
	}
}

func TestReviewTimeoutUsesNextCandidate(t *testing.T) {
	limit, err := os.ReadFile("../../testdata/recorded/claude-model-limit.txt")
	if err != nil {
		t.Fatal(err)
	}
	primary := modelhealth.Ref{Agent: "codex", Model: "gpt-6.3-astra", Effort: "high"}
	fallback := modelhealth.Ref{Agent: "claude", Model: "claude-opus-5-5", Effort: "high"}
	third := modelhealth.Ref{Agent: "claude", Model: "claude-sonnet-5-5", Effort: "high"}
	cmdFor := func(ref modelhealth.Ref) string {
		cmd, err := config.GenerateReviewerCommand(ref.String())
		if err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	firstCmd := cmdFor(primary)
	fallbackCmd := cmdFor(fallback)
	thirdCmd := cmdFor(third)

	t.Run("timeout without and with output", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			output []byte
			runs   int
		}{
			{"timeout without output", nil, 2},
			{"timeout with whitespace output", []byte(" \n\t "), 2},
			{"timeout with output", []byte("partial review"), 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := t.TempDir()
				var logBuf bytes.Buffer
				ctx := runx.WithLogger(context.Background(), slog.New(slog.NewTextHandler(&logBuf, nil)))
				var commands []string
				c := &Commands{
					ReviewerCommand:    firstCmd,
					ReviewerCandidates: []modelhealth.Ref{primary, fallback},
					StateRoot:          state,
					Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
						if s.Path != "/bin/sh" {
							return nil, nil
						}
						commands = append(commands, s.Args[3])
						if len(commands) == 1 {
							return tc.output, context.DeadlineExceeded
						}
						return []byte(`{"verdict":"green","step":"review"}`), nil
					},
				}
				c.Run = withReviewerRole(t, c.Run)
				_, _, err := c.Review(ctx, t.TempDir(), "origin/main", "HEAD", nil)
				if len(commands) != tc.runs || (tc.runs == 1) != (err != nil) {
					t.Fatalf("runs=%d want %d err=%v", len(commands), tc.runs, err)
				}
				if tc.runs == 2 && commands[1] != fallbackCmd {
					t.Fatalf("retry command=%q want %q", commands[1], fallbackCmd)
				}
				registry, err := modelhealth.Open(state)
				if err != nil {
					t.Fatal(err)
				}
				if s := registry.Status(primary, time.Now()); s.State == modelhealth.Unavailable {
					t.Fatalf("timeout recorded in model registry: %+v", s)
				}
				logs := logBuf.String()
				wantLog := tc.runs == 2
				if gotLog := strings.Contains(logs, "reviewer timed out without output; retrying with next candidate"); gotLog != wantLog {
					t.Fatalf("timeout retry log=%v want %v:\n%s", gotLog, wantLog, logs)
				}
			})
		}
	})

	t.Run("caller context expired does not retry", func(t *testing.T) {
		state := t.TempDir()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		runs := 0
		c := &Commands{
			ReviewerCommand:    firstCmd,
			ReviewerCandidates: []modelhealth.Ref{primary, fallback},
			StateRoot:          state,
			Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
				if s.Path != "/bin/sh" {
					return nil, nil
				}
				runs++
				return nil, context.DeadlineExceeded
			},
		}
		c.Run = withReviewerRole(t, c.Run)
		if _, _, err := c.Review(ctx, t.TempDir(), "origin/main", "HEAD", nil); !errors.Is(err, context.DeadlineExceeded) || runs != 1 {
			t.Fatalf("runs=%d err=%v; want 1, DeadlineExceeded", runs, err)
		}
	})

	t.Run("skips cooling candidate and handles none available", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			candidates []modelhealth.Ref
			wantCmds   []string
			wantErr    bool
		}{
			{"skips cooling fallback", []modelhealth.Ref{primary, fallback, third}, []string{firstCmd, thirdCmd}, false},
			{"all remaining cooling", []modelhealth.Ref{primary, fallback}, []string{firstCmd}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := t.TempDir()
				registry, err := modelhealth.Open(state)
				if err != nil {
					t.Fatal(err)
				}
				if err := registry.Record(modelhealth.Status{
					Ref:       fallback,
					State:     modelhealth.Unavailable,
					Reason:    "usage_limit",
					Until:     time.Now().Add(time.Hour),
					CheckedAt: time.Now(),
				}); err != nil {
					t.Fatal(err)
				}
				var commands []string
				c := &Commands{
					ReviewerCommand:    firstCmd,
					ReviewerCandidates: tc.candidates,
					StateRoot:          state,
					Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
						if s.Path != "/bin/sh" {
							return nil, nil
						}
						commands = append(commands, s.Args[3])
						if len(commands) == 1 {
							return nil, context.DeadlineExceeded
						}
						return []byte(`{"verdict":"green","step":"review"}`), nil
					},
				}
				c.Run = withReviewerRole(t, c.Run)
				_, _, err = c.Review(context.Background(), t.TempDir(), "origin/main", "HEAD", nil)
				if (err != nil) != tc.wantErr {
					t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
				}
				if !slices.Equal(commands, tc.wantCmds) {
					t.Fatalf("commands=%q want %q", commands, tc.wantCmds)
				}
			})
		}
	})

	t.Run("empty state root uses first remaining candidate", func(t *testing.T) {
		var commands []string
		c := &Commands{
			ReviewerCommand:    firstCmd,
			ReviewerCandidates: []modelhealth.Ref{primary, fallback},
			Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
				if s.Path != "/bin/sh" {
					return nil, nil
				}
				commands = append(commands, s.Args[3])
				if len(commands) == 1 {
					return nil, context.DeadlineExceeded
				}
				return []byte(`{"verdict":"green","step":"review"}`), nil
			},
		}
		c.Run = withReviewerRole(t, c.Run)
		if _, _, err := c.Review(context.Background(), t.TempDir(), "origin/main", "HEAD", nil); err != nil {
			t.Fatalf("Review() error = %v", err)
		}
		if !slices.Equal(commands, []string{firstCmd, fallbackCmd}) {
			t.Fatalf("commands=%q want [%q %q]", commands, firstCmd, fallbackCmd)
		}
	})

	t.Run("retry failures behave as configured", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			secondOutput     []byte
			secondErr        error
			fallbackRecorded bool
		}{
			{"retry model error recorded", limit, errors.New("exit status 1"), true},
			{"retry timeout stops after second run", nil, context.DeadlineExceeded, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := t.TempDir()
				runs := 0
				c := &Commands{
					ReviewerCommand:    firstCmd,
					ReviewerCandidates: []modelhealth.Ref{primary, fallback},
					StateRoot:          state,
					Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
						if s.Path != "/bin/sh" {
							return nil, nil
						}
						runs++
						if runs == 1 {
							return nil, context.DeadlineExceeded
						}
						return tc.secondOutput, tc.secondErr
					},
				}
				c.Run = withReviewerRole(t, c.Run)
				if _, _, err := c.Review(context.Background(), t.TempDir(), "origin/main", "HEAD", nil); err == nil || runs != 2 {
					t.Fatalf("runs=%d err=%v; want 2, non-nil error", runs, err)
				}
				registry, err := modelhealth.Open(state)
				if err != nil {
					t.Fatal(err)
				}
				if s := registry.Status(primary, time.Now()); s.State == modelhealth.Unavailable {
					t.Fatalf("primary timeout recorded: %+v", s)
				}
				if got := registry.Status(fallback, time.Now()).State == modelhealth.Unavailable; got != tc.fallbackRecorded {
					t.Fatalf("fallback recorded=%v want %v", got, tc.fallbackRecorded)
				}
			})
		}
	})
}
