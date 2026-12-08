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
	const backoff = 10 * time.Minute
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

	advances := []time.Duration{0, time.Second, time.Minute, backoff - time.Second, backoff, backoff + time.Second, time.Hour, 25 * time.Hour}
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
		for step := 0; step < 40; step++ {
			now = now.Add(advances[rng.IntN(len(advances))])
			if rng.IntN(4) == 0 {
				r = &Runtime{StateRoot: root, Orca: oc, Now: clock}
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
			wantRead := lastFail == nil || !now.Before(lastFail.Add(backoff))
			if read != wantRead {
				t.Fatalf("%s: read=%v, want %v", where, read, wantRead)
			}
			if !read {
				if disabled || err == nil {
					t.Fatalf("%s: no read returned (%v, %v), want refusal", where, disabled, err)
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
				if !errors.Is(afterErr, os.ErrNotExist) {
					t.Fatalf("%s: cache after successful read: %v", where, afterErr)
				}
			}
		}
	}
}
