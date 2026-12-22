package modelhealth_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/modelhealth"
)

func TestClassifyModelOutputs(t *testing.T) {
	now, err := time.Parse(time.RFC3339, "2026-11-19T10:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, fixture, output string
		err                   error
		state, reason, until  string
	}{
		{name: "claude quota", fixture: "claude-model-limit.txt", state: "unavailable", reason: "usage_limit", until: "2026-11-21T01:00:00+08:00"},
		{name: "claude quota then timeout", fixture: "claude-model-limit.txt", err: context.DeadlineExceeded, state: "unavailable", reason: "usage_limit", until: "2026-11-21T01:00:00+08:00"},
		{name: "codex unsupported then timeout", fixture: "codex-model-unsupported.txt", err: context.DeadlineExceeded, state: "unavailable", reason: "model_not_supported", until: "2026-11-19T10:30:00+08:00"},
		{name: "codex unsupported", fixture: "codex-model-unsupported.txt", err: errors.New("exit 1"), state: "unavailable", reason: "model_not_supported", until: "2026-11-19T10:30:00+08:00"},
		{name: "claude login expired probe", fixture: "claude-login-session-expired.txt", err: errors.New("exit 1"), state: "unavailable", reason: "login_required", until: "2026-11-19T10:30:00+08:00"},
		{name: "claude token rejected probe", fixture: "claude-login-token-invalid.txt", err: errors.New("exit 1"), state: "unavailable", reason: "login_required", until: "2026-11-19T10:30:00+08:00"},
		{name: "claude login expired screen", fixture: "claude-login-expired-screen.txt", state: "unavailable", reason: "login_required", until: "2026-11-19T10:30:00+08:00"},
		{name: "claude login expired screen then timeout", fixture: "claude-login-expired-screen.txt", err: context.DeadlineExceeded, state: "unavailable", reason: "login_required", until: "2026-11-19T10:30:00+08:00"},
		{name: "program output naming authentication", output: "Failed to authenticate user alice: bad password\n", err: errors.New("exit 1"), state: "unknown", reason: "probe_failed"},
		{name: "quoted login notice", output: "原文：Login expired · Please run /login\n", state: "unknown", reason: "unexpected_output"},
		{name: "normal", output: "ok\n", state: "ok", reason: "probe_ok"},
		{name: "timeout", err: context.DeadlineExceeded, state: "unknown", reason: "timeout"},
		{name: "timeout naming another limit", output: "You've hit your time limit waiting for the proxy", err: context.DeadlineExceeded, state: "unknown", reason: "timeout"},
		{name: "timeout ending in limit", output: "You've hit your time limit", err: context.DeadlineExceeded, state: "unknown", reason: "timeout"},
		{name: "network error", err: errors.New("network"), state: "unknown", reason: "probe_failed"},
		{name: "bare error code", output: "model_not_found", err: errors.New("exit 1"), state: "unknown", reason: "probe_failed"},
		{name: "unexpected", output: "hello", state: "unknown", reason: "unexpected_output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := tc.output
			if tc.fixture != "" {
				b, e := os.ReadFile(filepath.Join("../../testdata/recorded", tc.fixture))
				if e != nil {
					t.Fatal(e)
				}
				output = string(b)
			}
			ref := modelhealth.Ref{Agent: "claude", Model: "fable", Effort: "high"}
			got := modelhealth.Classify(ref, output, tc.err, now)
			if got.State != tc.state || got.Reason != tc.reason || got.Ref != ref || !got.CheckedAt.Equal(now) {
				t.Fatalf("status = %+v", got)
			}
			if tc.until == "" {
				if !got.Until.IsZero() {
					t.Fatalf("unexpected until %v", got.Until)
				}
			} else if got.Until.Format(time.RFC3339) != tc.until {
				t.Fatalf("until = %s, want %s", got.Until.Format(time.RFC3339), tc.until)
			}
		})
	}
}

func TestRegistrySelectSkipsUnavailable(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 19, 2, 0, 0, 0, time.UTC)
	primary := modelhealth.Ref{Agent: "claude", Model: "fable", Effort: "high"}
	fallback := modelhealth.Ref{Agent: "codex", Model: "astra", Effort: "low"}
	registry, err := modelhealth.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	unavailable := modelhealth.Classify(primary, "You've hit your Fable limit", nil, now)
	if err := registry.Record(unavailable); err != nil {
		t.Fatal(err)
	}
	registry, err = modelhealth.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got := registry.Status(primary, now)
	if got != unavailable {
		t.Fatalf("reopened = %+v, want %+v", got, unavailable)
	}
	// Effort does not create another availability record.
	primary.Effort = "max"
	selected, ok := registry.Select([]modelhealth.Ref{primary, fallback}, now)
	if !ok || selected != fallback {
		t.Fatalf("selected %+v, %v", selected, ok)
	}
	if _, ok := registry.Select([]modelhealth.Ref{primary}, now); ok {
		t.Fatal("selected unavailable model")
	}
	selected, ok = registry.Select([]modelhealth.Ref{primary, fallback}, now.Add(30*time.Minute))
	if !ok || selected != primary {
		t.Fatalf("expired selected %+v, %v", selected, ok)
	}
	if got := registry.Status(primary, now.Add(30*time.Minute)); got.State != "unknown" || got.Reason != "cooldown_expired" {
		t.Fatalf("expired = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(root, "model-health.json")); err != nil {
		t.Fatal(err)
	}
	second, err := modelhealth.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Record(modelhealth.Classify(fallback, "ok", nil, now)); err != nil {
		t.Fatal(err)
	}
	if err := registry.Record(unavailable); err != nil {
		t.Fatal(err)
	}
	registry, err = modelhealth.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if registry.Status(fallback, now).State != "ok" {
		t.Fatal("another writer's model lost")
	}
}

func TestRefRoundTrip(t *testing.T) {
	for value, key := range map[string]string{"codex:gpt-6.2-astra:max": "codex:gpt-6.2-astra", "codex::low": "codex:", "claude:fable:": "claude:fable", "claude:fable:high": "claude:fable"} {
		ref, err := modelhealth.Parse(value)
		if err != nil || ref.String() != value || ref.Key() != key {
			t.Fatalf("parse %q = %+v, key %q, err %v", value, ref, ref.Key(), err)
		}
	}
	for _, value := range []string{"", ":model:low", "codex:model:low:extra", "codex"} {
		if _, err := modelhealth.Parse(value); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
}

func TestRegistryRetainsNewerProbe(t *testing.T) {
	root := t.TempDir()
	stale, err := modelhealth.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	current, err := modelhealth.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ref := modelhealth.Ref{Agent: "claude", Model: "m"}
	now := time.Now().UTC()
	newer := modelhealth.Status{Ref: ref, State: modelhealth.Unavailable, Reason: "usage_limit", CheckedAt: now.Add(time.Second), Until: now.Add(time.Hour)}
	if err := current.Record(newer); err != nil {
		t.Fatal(err)
	}
	if err := stale.Record(modelhealth.Classify(ref, "ok", nil, now)); err != nil {
		t.Fatal(err)
	}
	reopened, err := modelhealth.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*modelhealth.Registry{stale, reopened} {
		if got := r.Status(ref, newer.CheckedAt); got != newer {
			t.Fatalf("status = %+v, want %+v", got, newer)
		}
		if _, ok := r.Select([]modelhealth.Ref{ref}, newer.CheckedAt); ok {
			t.Fatal("selected a model in cooldown")
		}
	}
}

func TestRegistryKeepsCooldownOverUnknownProbe(t *testing.T) {
	r, err := modelhealth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref := modelhealth.Ref{Agent: "claude", Model: "m"}
	now := time.Date(2026, 11, 19, 2, 0, 0, 0, time.UTC)
	limited := modelhealth.Status{Ref: ref, State: modelhealth.Unavailable, Reason: "usage_limit", CheckedAt: now, Until: now.Add(time.Hour)}
	if err := r.Record(limited); err != nil {
		t.Fatal(err)
	}
	if err := r.Record(modelhealth.Classify(ref, "", context.DeadlineExceeded, now.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if got := r.Status(ref, now.Add(2*time.Minute)); got != limited {
		t.Fatalf("after timeout = %+v, want cooldown %+v", got, limited)
	}
	recovered := modelhealth.Classify(ref, "ok", nil, now.Add(3*time.Minute))
	if err := r.Record(recovered); err != nil {
		t.Fatal(err)
	}
	if got := r.Status(ref, now.Add(4*time.Minute)); got != recovered {
		t.Fatalf("after ok = %+v, want %+v", got, recovered)
	}
}

func TestRegistryKeepsLongerCooldown(t *testing.T) {
	r, err := modelhealth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref := modelhealth.Ref{Agent: "claude", Model: "m"}
	now := time.Date(2026, 11, 19, 2, 0, 0, 0, time.UTC)
	long := modelhealth.Status{Ref: ref, State: modelhealth.Unavailable, Reason: "usage_limit", CheckedAt: now, Until: now.Add(48 * time.Hour)}
	if err := r.Record(long); err != nil {
		t.Fatal(err)
	}
	short := modelhealth.Status{Ref: ref, State: modelhealth.Unavailable, Reason: "usage_limit", CheckedAt: now.Add(time.Minute), Until: now.Add(31 * time.Minute)}
	if err := r.Record(short); err != nil {
		t.Fatal(err)
	}
	if got := r.Status(ref, now.Add(time.Hour)); got.State != modelhealth.Unavailable || !got.Until.Equal(long.Until) {
		t.Fatalf("status = %+v, want the 48 hour cooldown kept", got)
	}
}

func TestClassifyCodexUsageLimitRecorded(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	prevLocal := time.Local
	time.Local = shanghai
	t.Cleanup(func() { time.Local = prevLocal })

	b, err := os.ReadFile(filepath.Join("../../testdata/recorded", "codex-usage-limit.txt"))
	if err != nil {
		t.Fatal(err)
	}
	output := "\n" + string(b)
	ref := modelhealth.Ref{Agent: "codex", Model: "gpt-6.3-astra", Effort: "low"}
	exitErr := errors.New("exit status 1")

	before := time.Date(2026, 12, 22, 14, 9, 0, 0, shanghai)
	got := modelhealth.Classify(ref, output, exitErr, before)
	if got.State != modelhealth.Unavailable || got.Reason != "usage_limit" || got.Ref != ref || !got.CheckedAt.Equal(before) {
		t.Fatalf("before status = %+v", got)
	}
	if got.Until.Format(time.RFC3339) != "2026-12-27T14:42:00+08:00" {
		t.Fatalf("before until = %s, want 2026-12-27T14:42:00+08:00", got.Until.Format(time.RFC3339))
	}

	after := time.Date(2026, 12, 28, 9, 0, 0, 0, shanghai)
	gotAfter := modelhealth.Classify(ref, output, exitErr, after)
	if gotAfter.State != modelhealth.Unavailable || gotAfter.Reason != "usage_limit" || gotAfter.Ref != ref || !gotAfter.CheckedAt.Equal(after) {
		t.Fatalf("after status = %+v", gotAfter)
	}
	wantAfter := after.Add(modelhealth.DefaultCooldown)
	if !gotAfter.Until.Equal(wantAfter) {
		t.Fatalf("after until = %s, want %s", gotAfter.Until.Format(time.RFC3339), wantAfter.Format(time.RFC3339))
	}
}

func TestClassifyCodexUsageLimitVariants(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	prevLocal := time.Local
	time.Local = shanghai
	t.Cleanup(func() { time.Local = prevLocal })

	ref := modelhealth.Ref{Agent: "codex", Model: "gpt-6.3-astra", Effort: "low"}
	now := time.Date(2026, 12, 22, 14, 9, 0, 0, shanghai)
	exitErr := errors.New("exit status 1")

	for _, tc := range []struct {
		name   string
		output string
		err    error
		state  string
		reason string
		until  time.Time
	}{
		{
			name:   "ascii apostrophe and leading spaces with 1st",
			output: "  \t error: you've hit your usage limit. try again at Jan 1st, 2027 12:05 AM.\n",
			err:    exitErr,
			state:  modelhealth.Unavailable,
			reason: "usage_limit",
			until:  time.Date(2027, 1, 1, 0, 5, 0, 0, shanghai),
		},
		{
			name:   "ordinal 2nd",
			output: "ERROR: You’ve hit your usage limit. Or try again at Feb 2nd, 2027 9:30 AM.\n",
			state:  modelhealth.Unavailable,
			reason: "usage_limit",
			until:  time.Date(2027, 2, 2, 9, 30, 0, 0, shanghai),
		},
		{
			name:   "ordinal 3rd",
			output: "ERROR: You've hit your usage limit. Or try again at Mar 3rd, 2027 11:59 PM.\n",
			state:  modelhealth.Unavailable,
			reason: "usage_limit",
			until:  time.Date(2027, 3, 3, 23, 59, 0, 0, shanghai),
		},
		{
			name:   "unparseable time falls back to default cooldown",
			output: "ERROR: You've hit your usage limit. Try again at Foo 99th, 2027 25:99 PM.\n",
			err:    exitErr,
			state:  modelhealth.Unavailable,
			reason: "usage_limit",
			until:  now.Add(modelhealth.DefaultCooldown),
		},
		{
			name:   "missing time falls back to default cooldown",
			output: "ERROR: You've hit your usage limit.\n",
			err:    exitErr,
			state:  modelhealth.Unavailable,
			reason: "usage_limit",
			until:  now.Add(modelhealth.DefaultCooldown),
		},
		{
			name:   "reset equal to now falls back to default cooldown",
			output: "ERROR: You've hit your usage limit. Try again at Dec 22nd, 2026 2:09 PM.\n",
			err:    exitErr,
			state:  modelhealth.Unavailable,
			reason: "usage_limit",
			until:  now.Add(modelhealth.DefaultCooldown),
		},
		{
			name:   "timestamp on different line is ignored",
			output: "ERROR: You've hit your usage limit.\ntry again at Dec 27th, 2026 2:42 PM.\n",
			err:    exitErr,
			state:  modelhealth.Unavailable,
			reason: "usage_limit",
			until:  now.Add(modelhealth.DefaultCooldown),
		},
		{
			name:   "quoted mid-line is not matched",
			output: "worker 转述：ERROR: You’ve hit your usage limit. Try again at Dec 27th, 2026 2:42 PM.\n",
			state:  modelhealth.Unknown,
			reason: "unexpected_output",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := modelhealth.Classify(ref, tc.output, tc.err, now)
			if got.State != tc.state || got.Reason != tc.reason || !got.Until.Equal(tc.until) {
				t.Fatalf("got state=%s reason=%s until=%s; want state=%s reason=%s until=%s",
					got.State, got.Reason, got.Until.Format(time.RFC3339),
					tc.state, tc.reason, tc.until.Format(time.RFC3339))
			}
		})
	}
}
