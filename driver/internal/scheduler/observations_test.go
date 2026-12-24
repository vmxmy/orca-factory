package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
)

func TestAutomationDisabledRefusedPersistsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	repo := config.Repository{Path: "/repo", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "org/repo"}}
	const wantError = "automation read failed: unavailable"

	t.Run("restart and expiry", func(t *testing.T) {
		root := t.TempDir()
		oc := &startupOrca{failRead: 1, fakeOrca: fakeOrca{automations: receipt(`{"automations":[]}`)}}
		first := &Runtime{StateRoot: root, Orca: oc}
		before := time.Now()
		disabled, err := first.AutomationDisabled(ctx, repo)
		if disabled || err == nil || err.Error() != wantError || oc.reads != 1 {
			t.Fatalf("first read: disabled=%v err=%v reads=%d", disabled, err, oc.reads)
		}
		path := filepath.Join(root, "automations-refused", "816fc349d3faebf8")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var cached struct {
			Error     string
			ExpiresAt time.Time
		}
		if err := json.Unmarshal(data, &cached); err != nil {
			t.Fatal(err)
		}
		if cached.Error != wantError || cached.ExpiresAt.Before(before.Add(10*time.Minute)) || cached.ExpiresAt.After(time.Now().Add(10*time.Minute)) {
			t.Fatalf("persisted refusal = %+v", cached)
		}
		second := &Runtime{StateRoot: root, Orca: oc}
		disabled, err = second.AutomationDisabled(ctx, repo)
		if disabled || err == nil || err.Error() != wantError || oc.reads != 1 {
			t.Fatalf("restart: disabled=%v err=%v reads=%d", disabled, err, oc.reads)
		}

		third := &Runtime{StateRoot: root, Orca: oc, Now: func() time.Time { return time.Now().Add(10*time.Minute + time.Second) }}
		disabled, err = third.AutomationDisabled(ctx, repo)
		if !disabled || err != nil || oc.reads != 2 {
			t.Fatalf("expired file: disabled=%v err=%v reads=%d", disabled, err, oc.reads)
		}
	})

	t.Run("single repository startup", func(t *testing.T) {
		root := t.TempDir()
		oc := &startupOrca{failRead: 1, fakeOrca: fakeOrca{automations: receipt(`{"automations":[]}`)}}
		first := &Runtime{StateRoot: root, Orca: oc}
		disabled, err := first.AutomationDisabled(ctx, repo)
		if disabled || err == nil || err.Error() != wantError || oc.reads != 1 {
			t.Fatalf("first read: disabled=%v err=%v reads=%d", disabled, err, oc.reads)
		}

		second := &Runtime{StateRoot: root, Orca: oc}
		clientCalls := 0
		newClient := func(context.Context, map[string]string) (issues.Store, error) {
			clientCalls++
			return &fakeIssues{}, nil
		}
		if err := second.initialize(ctx, []config.Repository{repo}, newClient); err != nil {
			t.Errorf("initialize() = %v, want nil", err)
		}
		if clientCalls != 0 || oc.reads != 1 {
			t.Errorf("after initialize: client calls=%d, Orca reads=%d, want 0 and 1", clientCalls, oc.reads)
		}
		disabled, err = second.AutomationDisabled(ctx, repo)
		if disabled || err == nil || err.Error() != wantError || oc.reads != 1 {
			t.Errorf("after initialize: disabled=%v err=%v reads=%d, want false, %q, 1", disabled, err, oc.reads, wantError)
		}
	})

	t.Run("no state root", func(t *testing.T) {
		cwd := t.TempDir()
		t.Chdir(cwd)
		oc := &startupOrca{failRead: 1, fakeOrca: fakeOrca{automations: receipt(`{"automations":[]}`)}}
		r := &Runtime{Orca: oc}
		disabled, err := r.AutomationDisabled(ctx, repo)
		if disabled || err == nil || err.Error() != wantError {
			t.Fatalf("read failure: disabled=%v err=%v", disabled, err)
		}
		disabled, err = r.AutomationDisabled(ctx, repo)
		if !disabled || err != nil || oc.reads != 2 {
			t.Fatalf("retry without persistence: disabled=%v err=%v reads=%d", disabled, err, oc.reads)
		}
		r.refused = map[string]error{repo.Path: errors.New("memory refusal")}
		disabled, err = r.AutomationDisabled(ctx, repo)
		if disabled || err == nil || err.Error() != "memory refusal" || oc.reads != 2 {
			t.Fatalf("memory refusal: disabled=%v err=%v reads=%d", disabled, err, oc.reads)
		}
		entries, err := os.ReadDir(cwd)
		if err != nil || len(entries) != 0 {
			t.Fatalf("no state root wrote files: entries=%v err=%v", entries, err)
		}
	})
}

type backoffOrca struct {
	fakeOrca
	result string
	reads  int
}

func (f *backoffOrca) AutomationsList(ctx context.Context) (orca.Receipt, error) {
	f.reads++
	switch f.result {
	case "fail":
		return nil, errors.New("unavailable")
	case "canceled":
		return nil, ctx.Err()
	case "enabled":
		return receipt(`{"automations":[{"enabled":true,"runContext":{"path":"/repo"}}]}`), nil
	}
	return receipt(`{"automations":[]}`), nil
}

func TestAutomationReadFailureRefusalExpires(t *testing.T) {
	const (
		backoff     = 10 * time.Minute
		reuseWindow = 30 * time.Second
	)
	repo := config.Repository{Path: "/repo", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "org/repo"}}
	cachePath := func(root string) string { return filepath.Join(root, "automations-refused", "816fc349d3faebf8") }
	start := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

	t.Run("cache outliving the backoff is ignored", func(t *testing.T) {
		root := t.TempDir()
		data, err := json.Marshal(struct {
			Error     string
			ExpiresAt time.Time
		}{"automation read failed: unavailable", start.Add(24 * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(cachePath(root)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cachePath(root), data, 0600); err != nil {
			t.Fatal(err)
		}
		oc := &backoffOrca{result: "disabled"}
		r := &Runtime{StateRoot: root, Orca: oc, Now: func() time.Time { return start }}
		disabled, err := r.AutomationDisabled(context.Background(), repo)
		if !disabled || err != nil || oc.reads != 1 {
			t.Fatalf("disabled=%v err=%v reads=%d, want true, nil, 1", disabled, err, oc.reads)
		}
	})

	advances := []time.Duration{0, time.Second, reuseWindow - time.Second, reuseWindow, time.Minute, backoff - time.Second, backoff, backoff + time.Second, time.Hour, 25 * time.Hour}
	results := []string{"fail", "canceled", "disabled", "enabled"}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for seed := uint64(0); seed < 300; seed++ {
		root := t.TempDir()
		path := cachePath(root)
		rng := rand.New(rand.NewPCG(seed, 0))
		now := start
		clock := func() time.Time { return now }
		oc := &backoffOrca{}
		r := &Runtime{StateRoot: root, Orca: oc, Now: clock}
		var lastFail *time.Time
		var lastRead *time.Time
		var lastDisabled bool
		for step := 0; step < 40; step++ {
			now = now.Add(advances[rng.IntN(len(advances))])
			if rng.IntN(4) == 0 {
				r = &Runtime{StateRoot: root, Orca: oc, Now: clock}
				lastRead = nil
			}
			oc.result = results[rng.IntN(len(results))]
			ctx := context.Background()
			if oc.result == "canceled" {
				ctx = canceled
			}
			before, beforeErr := os.ReadFile(path)
			reads := oc.reads
			disabled, err := r.AutomationDisabled(ctx, repo)
			where := fmt.Sprintf("seed %d step %d result %s", seed, step, oc.result)

			read := oc.reads > reads
			refused := lastFail != nil && now.Before(lastFail.Add(backoff))
			reused := !refused && lastRead != nil && now.Before(lastRead.Add(reuseWindow))
			wantRead := !refused && !reused
			if read != wantRead {
				t.Fatalf("%s: read=%v, want %v (refused=%v reused=%v)", where, read, wantRead, refused, reused)
			}
			if refused {
				if disabled || err == nil {
					t.Fatalf("%s: refused call returned (%v, %v), want refusal", where, disabled, err)
				}
				after, afterErr := os.ReadFile(path)
				if (beforeErr == nil) != (afterErr == nil) || !bytes.Equal(before, after) {
					t.Fatalf("%s: refused call changed cache: %q -> %q", where, before, after)
				}
				continue
			}
			if reused {
				if disabled != lastDisabled || err != nil {
					t.Fatalf("%s: reused call returned (%v, %v), want (%v, nil)", where, disabled, err, lastDisabled)
				}
				after, afterErr := os.ReadFile(path)
				if (beforeErr == nil) != (afterErr == nil) || !bytes.Equal(before, after) {
					t.Fatalf("%s: reused call changed cache: %q -> %q", where, before, after)
				}
				continue
			}
			switch oc.result {
			case "fail", "canceled":
				if disabled || err == nil {
					t.Fatalf("%s: returned (%v, %v), want refusal", where, disabled, err)
				}
			case "disabled":
				if !disabled || err != nil {
					t.Fatalf("%s: returned (%v, %v), want (true, nil)", where, disabled, err)
				}
			case "enabled":
				if disabled || err != nil {
					t.Fatalf("%s: returned (%v, %v), want (false, nil)", where, disabled, err)
				}
			}
			after, afterErr := os.ReadFile(path)
			switch oc.result {
			case "fail":
				failedAt := now
				lastFail = &failedAt
				if afterErr != nil {
					t.Fatalf("%s: cache missing after failure: %v", where, afterErr)
				}
			case "canceled":
				if (beforeErr == nil) != (afterErr == nil) || !bytes.Equal(before, after) {
					t.Fatalf("%s: canceled read changed cache: %q -> %q", where, before, after)
				}
			default:
				readAt := now
				lastRead = &readAt
				lastDisabled = oc.result == "disabled"
				if !errors.Is(afterErr, os.ErrNotExist) {
					t.Fatalf("%s: cache after successful read: %v", where, afterErr)
				}
			}
		}
	}
}

type concurrentAutomationOrca struct {
	fakeOrca
	reads atomic.Int64
}

func (f *concurrentAutomationOrca) AutomationsList(context.Context) (orca.Receipt, error) {
	f.reads.Add(1)
	return f.automations, nil
}

func TestAutomationListSharedAcrossRepositories(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	enabled := config.Repository{Path: "/repo", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "org/repo"}}
	others := []config.Repository{
		{Path: "/other-a", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "org/a"}},
		{Path: "/other-b", Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "org/b"}},
	}

	t.Run("window reuse, expiry, and canceled context within window", func(t *testing.T) {
		now := start
		oc := &backoffOrca{result: "enabled"}
		r := &Runtime{Orca: oc, Now: func() time.Time { return now }}

		if disabled, err := r.AutomationDisabled(ctx, enabled); disabled || err != nil {
			t.Fatalf("enabled repo: disabled=%v err=%v; want false, nil", disabled, err)
		}
		for _, repo := range others {
			if disabled, err := r.AutomationDisabled(ctx, repo); !disabled || err != nil {
				t.Fatalf("%s: disabled=%v err=%v; want true, nil", repo.Path, disabled, err)
			}
		}
		if oc.reads != 1 {
			t.Fatalf("three repos at one instant: automations list reads=%d; want 1", oc.reads)
		}

		now = start.Add(29 * time.Second)
		oc.result = "disabled"
		if disabled, err := r.AutomationDisabled(ctx, enabled); disabled || err != nil || oc.reads != 1 {
			t.Fatalf("29s later reuses list: disabled=%v err=%v reads=%d; want false, nil, 1", disabled, err, oc.reads)
		}

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if disabled, err := r.AutomationDisabled(canceled, enabled); disabled || err != nil || oc.reads != 1 {
			t.Fatalf("canceled ctx within reuse window: disabled=%v err=%v reads=%d; want false, nil, 1", disabled, err, oc.reads)
		}

		now = start.Add(30 * time.Second)
		if disabled, err := r.AutomationDisabled(ctx, enabled); !disabled || err != nil || oc.reads != 2 {
			t.Fatalf("30s later reads again: disabled=%v err=%v reads=%d; want true, nil, 2", disabled, err, oc.reads)
		}

		// A new Runtime (service restart) starts with an empty reuse cache.
		restarted := &Runtime{Orca: oc, Now: func() time.Time { return now }}
		if disabled, err := restarted.AutomationDisabled(ctx, enabled); !disabled || err != nil || oc.reads != 3 {
			t.Fatalf("new Runtime reads fresh: disabled=%v err=%v reads=%d; want true, nil, 3", disabled, err, oc.reads)
		}
	})

	t.Run("failed, canceled, and incomplete reads are not reused", func(t *testing.T) {
		failing := &backoffOrca{result: "fail"}
		f := &Runtime{Orca: failing, Now: func() time.Time { return start }}
		for _, repo := range others {
			if disabled, err := f.AutomationDisabled(ctx, repo); disabled || err == nil {
				t.Fatalf("failed read refuses %s: disabled=%v err=%v", repo.Path, disabled, err)
			}
		}
		if failing.reads != 2 {
			t.Fatalf("failed reads are not reused: reads=%d; want 2", failing.reads)
		}

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		canceling := &backoffOrca{result: "canceled"}
		c := &Runtime{Orca: canceling, Now: func() time.Time { return start }}
		for _, repo := range others {
			if disabled, err := c.AutomationDisabled(canceled, repo); disabled || err == nil {
				t.Fatalf("canceled read refuses %s: disabled=%v err=%v", repo.Path, disabled, err)
			}
		}
		if canceling.reads != 2 {
			t.Fatalf("canceled reads are not reused: reads=%d; want 2", canceling.reads)
		}

		incomplete := &startupOrca{fakeOrca: fakeOrca{automations: receipt(`{}`)}}
		inc := &Runtime{Orca: incomplete, Now: func() time.Time { return start }}
		for _, repo := range others {
			if disabled, err := inc.AutomationDisabled(ctx, repo); disabled || err == nil {
				t.Fatalf("incomplete read refuses %s: disabled=%v err=%v", repo.Path, disabled, err)
			}
		}
		if incomplete.reads != 2 {
			t.Fatalf("incomplete reads are not reused: reads=%d; want 2", incomplete.reads)
		}
	})

	t.Run("refusal cache and memory refusal are not bypassed by another repo read", func(t *testing.T) {
		root := t.TempDir()
		now := start
		oc := &backoffOrca{result: "fail"}
		r := &Runtime{StateRoot: root, Orca: oc, Now: func() time.Time { return now }}

		if disabled, err := r.AutomationDisabled(ctx, others[0]); disabled || err == nil {
			t.Fatalf("initial failure for other-a: disabled=%v err=%v", disabled, err)
		}
		now = start.Add(time.Minute)
		oc.result = "disabled"
		if disabled, err := r.AutomationDisabled(ctx, others[1]); !disabled || err != nil {
			t.Fatalf("other-b succeeds: disabled=%v err=%v", disabled, err)
		}
		now = now.Add(5 * time.Second)
		if disabled, err := r.AutomationDisabled(ctx, others[0]); disabled || err == nil || oc.reads != 2 {
			t.Fatalf("other-a refusal cache bypassed: disabled=%v err=%v reads=%d; want false, non-nil, 2", disabled, err, oc.reads)
		}

		r.refused = map[string]error{others[1].Path: errors.New("already refused")}
		if disabled, err := r.AutomationDisabled(ctx, others[1]); disabled || err == nil || err.Error() != "already refused" || oc.reads != 2 {
			t.Fatalf("memory refusal bypassed: disabled=%v err=%v reads=%d", disabled, err, oc.reads)
		}
	})

	t.Run("per-repo matching and concurrent access", func(t *testing.T) {
		var clockMu sync.Mutex
		now := start
		oc := &concurrentAutomationOrca{
			fakeOrca: fakeOrca{
				automations: receipt(`{"automations":[{"enabled":true,"runContext":{"path":"/repo"}},{"enabled":true,"runContext":{"projectId":"github:org/a"}},{"enabled":false,"runContext":{"path":"/other-b"}}]}`),
			},
		}
		r := &Runtime{
			Orca: oc,
			Now: func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			},
		}
		cases := []struct {
			repo config.Repository
			want bool
		}{
			{enabled, false},
			{others[0], false},
			{others[1], true},
		}
		var wg sync.WaitGroup
		errs := make(chan error, 60)
		for i := range 60 {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if i == 20 || i == 40 {
					clockMu.Lock()
					now = now.Add(30 * time.Second)
					clockMu.Unlock()
				}
				tc := cases[i%len(cases)]
				got, err := r.AutomationDisabled(ctx, tc.repo)
				if err != nil || got != tc.want {
					errs <- fmt.Errorf("%s: got (%v, %v), want (%v, nil)", tc.repo.Path, got, err, tc.want)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		if oc.reads.Load() == 0 {
			t.Fatal("expected at least one Orca read")
		}
	})
}

const folderID = "folder:00000000-0000-4000-8000-000000000001"

// The list fixture is a real `orca automations list --json` row that runs in a
// folder workspace and names no repository.
func TestAutomationInUnrelatedFolderAdmitsRepository(t *testing.T) {
	data, err := os.ReadFile("../../testdata/recorded/orca-automations-list-folder.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct{ Result orca.Receipt }
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	repo, folder := filepath.Join(root, "repo"), filepath.Join(root, "repo-notes")
	for _, dir := range []string{repo, folder} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runtime{Orca: &fakeOrca{automations: recorded.Result, folders: map[string]string{folderID: folder}}}
	disabled, err := r.AutomationDisabled(context.Background(), config.Repository{Path: repo, Env: map[string]string{"AGENT_GH_REPO": "org/repo"}})
	if !disabled || err != nil {
		t.Fatalf("disabled=%v err=%v; want true, nil", disabled, err)
	}
}

func TestAutomationTiedToRepositoryOrUnknownStillRefuses(t *testing.T) {
	root := t.TempDir()
	dir := func(name string) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	repo, inside, unrelated := dir("home/repo"), dir("home/repo/docs"), dir("notes")
	linked := filepath.Join(root, "link")
	if err := os.Symlink(repo, linked); err != nil {
		t.Fatal(err)
	}
	gitDir, worktree := dir("home/repo/.git/worktrees/wt"), dir("wt/docs")
	if err := os.WriteFile(filepath.Join(root, "wt", ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	row := func(fields string) string { return `{"enabled":true,"workspaceId":"` + folderID + `"` + fields + `}` }
	unowned := row(`,"projectId":"","runContext":null,"sourceContext":null`)
	for _, tc := range []struct{ name, row, folder string }{
		{"folder is the repository", unowned, repo},
		{"folder inside the repository", unowned, inside},
		{"folder contains the repository", unowned, filepath.Dir(repo)},
		{"folder is a symlink to the repository", unowned, linked},
		{"folder inside a linked worktree", unowned, worktree},
		{"folder does not exist", unowned, filepath.Join(root, "gone")},
		{"workspace lookup fails", unowned, ""},
		{"run context names the repository", row(`,"projectId":"","runContext":{"path":"` + repo + `"},"sourceContext":null`), unrelated},
		{"source context present", row(`,"projectId":"","runContext":null,"sourceContext":{"projectId":"github:org/repo"}`), unrelated},
		{"project id present", row(`,"projectId":"p1","runContext":null,"sourceContext":null`), unrelated},
		{"project id missing", row(`,"runContext":null,"sourceContext":null`), unrelated},
		{"run context missing", row(`,"projectId":"","sourceContext":null`), unrelated},
		{"source context missing", row(`,"projectId":"","runContext":null`), unrelated},
		{"enabled missing", strings.Replace(unowned, `"enabled":true,`, "", 1), unrelated},
		{"workspace is not a folder", strings.Replace(unowned, "folder:", "id:", 1), unrelated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folders := map[string]string{}
			if tc.folder != "" {
				folders[folderID] = tc.folder
			}
			r := &Runtime{Orca: &fakeOrca{automations: receipt(`{"automations":[` + tc.row + `]}`), folders: folders}}
			if disabled, _ := r.AutomationDisabled(context.Background(), config.Repository{Path: repo, Env: map[string]string{"AGENT_GH_REPO": "org/repo"}}); disabled {
				t.Fatal("repository admitted")
			}
		})
	}
}
