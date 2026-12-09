package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/github"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
	"github.com/vmxmy/orca-factory/driver/internal/projects"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
	"github.com/vmxmy/orca-factory/driver/internal/scheduler"
	"github.com/vmxmy/orca-factory/driver/internal/status"
)

func TestServeWaitWakesAtNextTick(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		s := &scheduler.Scheduler{NextTickAt: start.Add(2 * time.Second)}
		wait := newServeWait(s, root)
		if err := wait(t.Context(), start.Add(workspaceReclaimInterval)); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 2*time.Second {
			t.Fatalf("wait took %s, want 2s", elapsed)
		}
	})
}

func TestServeWaitWakesOnRequest(t *testing.T) {
	for _, beforeWait := range []bool{false, true} {
		name := "during wait"
		if beforeWait {
			name = "between waits"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s := &scheduler.Scheduler{NextTickAt: time.Now().Add(time.Minute)}
				wait := newServeWait(s, root)
				for _, reason := range []string{"first", "replacement"} {
					writeWake := func() {
						data := []byte(`{"reason":"` + reason + `","at":"` + time.Now().Format(time.RFC3339Nano) + `"}`)
						path := filepath.Join(root, "scheduler-wake.json")
						if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(path+".tmp", path); err != nil {
							t.Fatal(err)
						}
					}
					if beforeWait {
						writeWake()
					} else {
						go func() {
							time.Sleep(100 * time.Millisecond)
							writeWake()
						}()
					}
					start := time.Now()
					if err := wait(t.Context(), start.Add(workspaceReclaimInterval)); err != nil {
						t.Fatal(err)
					}
					if elapsed := time.Since(start); elapsed > time.Second {
						t.Fatalf("%s wake took %s, want at most 1s", reason, elapsed)
					}
				}
				start := time.Now()
				s.NextTickAt = start.Add(2 * time.Second)
				if err := wait(t.Context(), start.Add(workspaceReclaimInterval)); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != 2*time.Second {
					t.Fatalf("unchanged wake interrupted wait after %s", elapsed)
				}
			})
		})
	}
}

func TestServeWaitReclaimDeadline(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		s := &scheduler.Scheduler{NextTickAt: start.Add(time.Hour)}
		wait := newServeWait(s, root)
		if err := wait(t.Context(), start.Add(workspaceReclaimInterval)); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 10*time.Minute {
			t.Fatalf("reclaim wait took %s, want 10m", elapsed)
		}
	})
}

func TestServeWaitCancellation(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		s := &scheduler.Scheduler{NextTickAt: start.Add(time.Minute)}
		wait := newServeWait(s, root)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		if err := wait(ctx, start.Add(workspaceReclaimInterval)); !errors.Is(err, context.Canceled) {
			t.Fatalf("wait returned %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed != 100*time.Millisecond {
			t.Fatalf("canceled wait took %s, want 100ms", elapsed)
		}
	})
}

type statusFakeBackend struct {
	scheduler.Backend
	snapshots int
	tickets   []scheduler.Ticket
	err       error
}

func (b *statusFakeBackend) Snapshot(context.Context, []config.Repository) ([]scheduler.Ticket, error) {
	b.snapshots++
	return b.tickets, b.err
}
func (b *statusFakeBackend) ActualChanges(context.Context, scheduler.Ticket) ([]string, bool, error) {
	return []string{"actual.go"}, true, nil
}

type statusFakeClient struct {
	issues.Store
	usage github.Usage
}

func (c *statusFakeClient) Usage() github.Usage { return c.usage }

func TestStatusSnapshotServe(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "writes once per tick"
		if fail {
			name = "write failure does not stop ticks"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "status.json")
			if fail {
				path = filepath.Join(dir, "missing", "status.json")
			}
			t.Setenv("DRIVER_STATUS_FILE", path)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			now := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
			backend := &statusFakeBackend{tickets: []scheduler.Ticket{{Repo: "/repo", Identifier: "ZII-883", Owner: machine.OwnerExecutor, Phase: machine.PhaseGate}, {Repo: "/repo", Identifier: "ZII-999", Candidate: true}}}
			s := &scheduler.Scheduler{Backend: backend, Now: func() time.Time { return now }, Config: config.Config{MaxInFlight: 4, TokenBucket: config.TokenBucket{Capacity: 4, RefillPerSecond: 1}, Tuning: config.Tuning{Scheduler: config.DefaultScheduler()}}}
			var waits int
			err := serveWithStatus(ctx, filepath.Join(dir, "lock"), func(context.Context) (*scheduler.Scheduler, *scheduler.Runtime, error) {
				return s, &scheduler.Runtime{}, nil
			}, func(context.Context) error {
				waits++
				if !fail {
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					var snapshot status.Snapshot
					if err := json.Unmarshal(data, &snapshot); err != nil {
						t.Fatal(err)
					}
					expected := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
					if waits == 3 {
						expected = expected.Add(time.Minute)
					}
					if !snapshot.GeneratedAt.Equal(expected) {
						t.Fatalf("unexpected write at wait %d: %v", waits, snapshot.GeneratedAt)
					}
					if len(snapshot.Tickets) != 1 || snapshot.Tickets[0].Identifier != "ZII-883" || snapshot.Tickets[0].Owner != "执行器" || snapshot.Tickets[0].Phase != string(machine.PhaseGate) {
						t.Fatalf("tickets: %+v", snapshot.Tickets)
					}
				}
				now = now.Add(30 * time.Second)
				if waits == 3 {
					cancel()
				}
				return nil
			}, func(err error) { t.Errorf("inspection failed: %v", err) })
			if err != nil {
				t.Fatal(err)
			}
			if backend.snapshots != 2 || waits != 3 {
				t.Fatalf("snapshots=%d waits=%d", backend.snapshots, waits)
			}
		})
	}
}

func TestStatusSnapshotCollection(t *testing.T) {
	now := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
	a := &statusFakeClient{usage: github.Usage{Hour: now, Requests: 3, Limit: 100, Remaining: 97, Reset: now.Add(time.Hour)}}
	b := &statusFakeClient{usage: github.Usage{Hour: now, Requests: 5}}
	runtime := &scheduler.Runtime{Clients: map[string]issues.Store{"/b": b, "/a": a, "/shared": a}}
	backend := &statusBackend{Backend: &statusFakeBackend{}}
	s := &scheduler.Scheduler{}
	snapshot := collectStatus(s, backend, runtime, now)
	if snapshot.GitHub.Requests != 8 || !snapshot.GitHub.Hour.Equal(now) {
		t.Fatalf("usage: %+v", snapshot.GitHub)
	}
	if len(snapshot.GitHub.Limits) != 3 || snapshot.GitHub.Limits[0].Repo != "/a" || snapshot.GitHub.Limits[0].Requests.Remaining != 97 {
		t.Fatalf("limits: %+v", snapshot.GitHub.Limits)
	}
	files, found, err := backend.ActualChanges(context.Background(), scheduler.Ticket{})
	if err != nil || !found || !reflect.DeepEqual(files, []string{"actual.go"}) {
		t.Fatalf("optional backend method lost: %v %v %v", files, found, err)
	}
}

func TestStatusSnapshotFailedTick(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DRIVER_STATUS_FILE", filepath.Join(dir, "status.json"))
	now := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
	backend := &statusFakeBackend{err: errors.New("ledger unavailable")}
	s := &scheduler.Scheduler{Backend: backend, Now: func() time.Time { return now }, Config: config.Config{MaxInFlight: 4, TokenBucket: config.TokenBucket{Capacity: 4, RefillPerSecond: 1}, Tuning: config.Tuning{Scheduler: config.DefaultScheduler()}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := serveWithStatus(ctx, filepath.Join(dir, "lock"), func(context.Context) (*scheduler.Scheduler, *scheduler.Runtime, error) {
		return s, &scheduler.Runtime{}, nil
	}, func(context.Context) error {
		data, err := os.ReadFile(status.Path())
		if err != nil {
			t.Fatal(err)
		}
		var snapshot status.Snapshot
		if err := json.Unmarshal(data, &snapshot); err != nil {
			t.Fatal(err)
		}
		if !snapshot.GeneratedAt.Equal(now) || backend.snapshots != 1 {
			t.Fatalf("failed tick snapshot=%+v reads=%d", snapshot, backend.snapshots)
		}
		cancel()
		return nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestStatusServePushesGitHubUsage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("DRIVER_STATUS_FILE", filepath.Join(dir, "status.json"))
	now := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
	client := &statusFakeClient{usage: github.Usage{Hour: now, Requests: 3, Limit: 100, Remaining: 97, Reset: now.Add(time.Hour)}}
	runtime := &scheduler.Runtime{Clients: map[string]issues.Store{"/repo": client}}
	s := &scheduler.Scheduler{Backend: &statusFakeBackend{}, Now: func() time.Time { return now }, Config: config.Config{MaxInFlight: 4, TokenBucket: config.TokenBucket{Capacity: 4, RefillPerSecond: 1}, Tuning: config.Tuning{Scheduler: config.DefaultScheduler()}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := serveWithStatus(ctx, filepath.Join(dir, "lock"), func(context.Context) (*scheduler.Scheduler, *scheduler.Runtime, error) {
		return s, runtime, nil
	}, func(context.Context) error {
		cancel()
		return nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(status.PushPath())
	if err != nil {
		t.Fatal(err)
	}
	var view status.View
	if err := json.Unmarshal(data, &view); err != nil {
		t.Fatal(err)
	}
	if view.GitHub.Requests != 3 || len(view.GitHub.Limits) != 1 || view.GitHub.Limits[0].Repo != "/repo" || view.GitHub.Limits[0].Requests.Remaining != 97 {
		t.Fatalf("pushed GitHub usage: %+v", view.GitHub)
	}
}

func TestStatusServeRecordsNextScan(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("DRIVER_STATUS_FILE", filepath.Join(dir, "status.json"))
	now := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
	s := &scheduler.Scheduler{Backend: &statusFakeBackend{}, Now: func() time.Time { return now }, Config: config.Config{MaxInFlight: 4, TokenBucket: config.TokenBucket{Capacity: 4, RefillPerSecond: 1}, Tuning: config.Tuning{Scheduler: config.DefaultScheduler()}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := serveWithStatus(ctx, filepath.Join(dir, "lock"), func(context.Context) (*scheduler.Scheduler, *scheduler.Runtime, error) {
		return s, &scheduler.Runtime{}, nil
	}, func(context.Context) error {
		cancel()
		return nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	read := func(at time.Time) string {
		data, err := json.Marshal(status.Read(at, 0))
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		return string(fields["nextScanAt"])
	}
	if got := read(now); got != `"2026-10-05T08:01:00Z"` {
		t.Fatalf("snapshot file nextScanAt = %s", got)
	}
	t.Setenv("DRIVER_STATUS_FILE", "")
	if got := read(now); got != `"2026-10-05T08:01:00Z"` {
		t.Fatalf("pushed nextScanAt = %s", got)
	}
	if got := read(now.Add(status.DefaultStaleAfter + time.Second)); got != "" {
		t.Fatalf("stale snapshot kept nextScanAt = %s", got)
	}
}

// serve wraps the Runtime for status snapshots; the wrapper must still expose
// heartbeat liveness, or a killed executor is never judged dead (OF-22).
// optionalBackend records the capabilities the scheduler finds by interface
// assertion: serve wraps its Runtime in statusBackend, so one that is not
// forwarded silently never runs in production.
type optionalBackend struct {
	statusFakeBackend
	reviewed []scheduler.Ticket
	updated  []config.Repository
	released int
}

func (b *optionalBackend) ReleaseExpiredSelfDrains(context.Context) error {
	b.released++
	return nil
}

func (b *optionalBackend) AdvanceCrossReviews(_ context.Context, tickets []scheduler.Ticket) error {
	b.reviewed = tickets
	return nil
}

func (b *optionalBackend) UpdateRepository(repo config.Repository) {
	b.updated = append(b.updated, repo)
}

func TestStatusBackendForwardsOptionalCapabilities(t *testing.T) {
	source := &optionalBackend{}
	var backend scheduler.Backend = &statusBackend{Backend: source}
	reviews, ok := backend.(interface {
		AdvanceCrossReviews(context.Context, []scheduler.Ticket) error
	})
	if !ok {
		t.Fatal("cross reviews do not reach the Runtime under serve")
	}
	tickets := []scheduler.Ticket{{ID: "id"}}
	if err := reviews.AdvanceCrossReviews(context.Background(), tickets); err != nil {
		t.Fatal(err)
	}
	if len(source.reviewed) != 1 {
		t.Fatalf("reviewed=%+v", source.reviewed)
	}
	updater, ok := backend.(interface{ UpdateRepository(config.Repository) })
	if !ok {
		t.Fatal("hot reloaded configuration does not reach the Runtime under serve")
	}
	updater.UpdateRepository(config.Repository{Path: "a"})
	if len(source.updated) != 1 || source.updated[0].Path != "a" {
		t.Fatalf("updated=%+v", source.updated)
	}
	releaser, ok := backend.(interface {
		ReleaseExpiredSelfDrains(context.Context) error
	})
	if !ok {
		t.Fatal("expired self deployment drains are never released under serve")
	}
	if err := releaser.ReleaseExpiredSelfDrains(context.Background()); err != nil {
		t.Fatal(err)
	}
	if source.released != 1 {
		t.Fatalf("released=%d", source.released)
	}
}

func TestStatusBackendForwardsHeartbeatLiveness(t *testing.T) {
	root := t.TempDir()
	if err := orca.WriteBeat(orca.HeartbeatPath(root, "proj", "OF-1", "executor"), orca.Beat{PID: 7, At: time.Unix(0, 0).UTC()}); err != nil {
		t.Fatal(err)
	}
	runtime := &scheduler.Runtime{StateRoot: root, PIDAlive: func(int) bool { return false },
		Repositories: map[string]config.Repository{"/repo": {Path: "/repo", Env: map[string]string{"AGENT_GH_REPO": "o/proj"}}}}
	var backend scheduler.Backend = &statusBackend{Backend: runtime}
	liveness, ok := backend.(scheduler.LivenessBackend)
	if !ok {
		t.Fatal("status wrapper hides heartbeat liveness")
	}
	got, err := liveness.Liveness(context.Background(), scheduler.Ticket{Identifier: "OF-1", Repo: "/repo", Owner: machine.OwnerExecutor, Terminal: "-"})
	if err != nil || got != orca.LivenessDead {
		t.Fatalf("liveness=%q err=%v, want dead", got, err)
	}
}

type todayStatusBackend struct{ statusFakeBackend }

func (b *todayStatusBackend) TodayOutput(time.Time) *status.TodayOutput {
	median := 12.5
	return &status.TodayOutput{Merged: 3, Escalated: 1, MedianMinutes: &median}
}

func TestStatusBackendForwardsToday(t *testing.T) {
	now := time.Now()
	backend := &statusBackend{Backend: &todayStatusBackend{}}
	snapshot := collectStatus(&scheduler.Scheduler{}, backend, nil, now)
	if snapshot.Today == nil || snapshot.Today.Merged != 3 || snapshot.Today.Escalated != 1 || snapshot.Today.MedianMinutes == nil || *snapshot.Today.MedianMinutes != 12.5 {
		t.Fatalf("serve snapshot dropped today: %+v", snapshot.Today)
	}
	source, ok := scheduler.Backend(backend).(interface {
		TodayOutput(time.Time) *status.TodayOutput
	})
	if !ok || source.TodayOutput(now).Merged != 3 {
		t.Fatal("scheduler cannot read today through statusBackend")
	}
}

func TestProjectSourceFetchesBeforeDiscovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	repo := filepath.Join(root, "repo")
	other := filepath.Join(root, "other")
	gitIn(t, root, "init", "--quiet", "--bare", "-b", "main", origin)
	gitIn(t, root, "clone", "--quiet", origin, repo)

	envRel := filepath.Join("scripts", "agent-gates", "agent-graph.env")
	writeEnv := func(dir, chat string) {
		t.Helper()
		full := filepath.Join(dir, envRel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "AGENT_ISSUE_BACKEND=github\nAGENT_FEISHU_NOTIFY_CHAT=" + chat + "\n"
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeEnv(repo, "oc_old")
	gitIn(t, repo, "add", envRel)
	gitIn(t, repo, "commit", "--quiet", "-m", "init")
	gitIn(t, repo, "push", "--quiet", "origin", "HEAD:main")

	gitIn(t, root, "clone", "--quiet", origin, other)
	writeEnv(other, "oc_new")
	gitIn(t, other, "add", envRel)
	merged := time.Date(2026, 11, 15, 12, 34, 56, 0, time.UTC)
	commit := exec.Command("git", "-C", other, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "-m", "update chat")
	commit.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+merged.Format(time.RFC3339))
	if out, err := commit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	gitIn(t, other, "push", "--quiet", "origin", "HEAD:main")

	factory := t.TempDir()
	factoryBin := filepath.Join(factory, "bin", "orca-factory")
	if err := os.MkdirAll(filepath.Dir(factoryBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(factoryBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_ORCA_BIN", fakeOrcaRepoList(t, repo, "github.com/example/repo"))

	source := projectSource(config.Config{FactoryRoot: factory})
	result, err := source(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rejected) != 1 || result.Rejected[0].Reason != projects.ReasonLedgerNotFeishu || result.Rejected[0].Chat != "oc_new" {
		t.Fatalf("result=%+v, want 1 rejected with ReasonLedgerNotFeishu and Chat=oc_new", result)
	}
	_, updatedAt, err := readProfile(repo)
	if err != nil || !updatedAt.Equal(merged) {
		t.Fatalf("readProfile time=%v err=%v, want %v", updatedAt, err, merged)
	}

	gitIn(t, repo, "remote", "set-url", "origin", filepath.Join(root, "missing.git"))
	writeEnv(other, "oc_newer")
	gitIn(t, other, "add", envRel)
	gitIn(t, other, "commit", "--quiet", "-m", "newer chat")
	gitIn(t, other, "push", "--quiet", "origin", "HEAD:main")

	var logs bytes.Buffer
	ctx := runx.WithLogger(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)))
	result, err = source(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rejected) != 1 || result.Rejected[0].Reason != projects.ReasonLedgerNotFeishu || result.Rejected[0].Chat != "oc_new" {
		t.Fatalf("after failed fetch: result=%+v, want Chat=oc_new", result)
	}
	foundWarn := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "origin/main fetch failed") && strings.Contains(line, repo) {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("missing expected fetch WARN in logs:\n%s", logs.String())
	}
}
