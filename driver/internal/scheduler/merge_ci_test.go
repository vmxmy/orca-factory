package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/github"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
)

// ciSnapshotGitHub feeds a real github.Client's MergeChecks and RunAttempt
// results into a merge.Snapshot through readFailedRuns, so the merge channel's
// decision runs on the same parsing code the scheduler uses, against recorded
// check-runs and workflow run payloads.
type ciSnapshotGitHub struct {
	client      *github.Client
	owner, repo string
	head, main  string
	reruns      int
}

func (g *ciSnapshotGitHub) Snapshot(ctx context.Context, _ merge.Request) (merge.Snapshot, error) {
	checks, err := g.client.MergeChecks(ctx, g.owner, g.repo, g.head)
	if err != nil {
		return merge.Snapshot{}, err
	}
	failedRuns, err := readFailedRuns(ctx, g.client, g.owner, g.repo, checks)
	if err != nil {
		return merge.Snapshot{}, err
	}
	return merge.Snapshot{Head: g.head, Main: g.main, CIHead: g.head, CIGreen: checks.Green, CIFailed: checks.Failed, FailedChecks: checks.FailedNames, FailedRuns: failedRuns, MergeableState: "clean", Behind: false}, nil
}
func (g *ciSnapshotGitHub) Squash(context.Context, merge.Request, string, string) (string, error) {
	return "", errors.New("squash must not run for a non-ready snapshot")
}
func (g *ciSnapshotGitHub) RerunFailedJobs(context.Context, merge.Request, []int64) error {
	g.reruns++
	return errors.New("rerun must not run for these snapshots")
}

func checkRunsFixture(t *testing.T, body []byte) *github.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			if _, err := w.Write(body); err != nil {
				t.Error(err)
			}
		case strings.HasSuffix(r.URL.Path, "/status"):
			if _, err := w.Write([]byte(`{"total_count":0,"statuses":[]}`)); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := github.New(github.Options{BaseURL: server.URL, Token: func(context.Context) (string, error) { return "test-secret", nil }})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// TestMergeCIFailureCorrection replays real PR head check-runs payloads: a
// finished run with failures (PR #423's recording) returns Correction naming
// every failed check, a finished green run keeps the existing merge path, and
// an unfinished run still waits.
func TestMergeCIFailureCorrection(t *testing.T) {
	t.Run("finished with failures returns correction", func(t *testing.T) {
		head := "14e794e30d716ef29d1c095de0db3e47b21c534c"
		body, err := os.ReadFile("../../testdata/recorded/github-check-runs-failure.json")
		if err != nil {
			t.Fatal(err)
		}
		gh := &ciSnapshotGitHub{client: checkRunsFixture(t, body), owner: "vmxmy", repo: "orca-factory", head: head, main: "main"}
		c := merge.New(gh, nil, nil, merge.NewValidations(), nil)
		if err := c.Enqueue(merge.Request{Repository: "vmxmy/orca-factory", Number: 421}); err != nil {
			t.Fatal(err)
		}
		r, err := c.Next(context.Background(), "vmxmy/orca-factory")
		if err != nil {
			t.Fatal(err)
		}
		if r.Status != merge.Correction || r.Corrections != 1 {
			t.Fatalf("want correction, got %+v", r)
		}
		for _, name := range []string{"Driver lint", "Driver vet", "Driver gate", "Driver build", "Driver vuln"} {
			if !strings.Contains(r.Reason, name) {
				t.Fatalf("reason %q missing failed check %q", r.Reason, name)
			}
		}
	})
	t.Run("finished green keeps the existing merge path", func(t *testing.T) {
		head := "c4e86ec5465d1e2d1f6aea45053e663b54a1350b"
		body, err := os.ReadFile("../../testdata/recorded/github-check-runs-gitguardian.json")
		if err != nil {
			t.Fatal(err)
		}
		gh := &ciSnapshotGitHub{client: checkRunsFixture(t, body), owner: "vmxmy", repo: "orca-factory", head: head, main: "main"}
		c := merge.New(gh, nil, nil, merge.NewValidations(), nil)
		if err := c.Enqueue(merge.Request{Repository: "vmxmy/orca-factory", Number: 138}); err != nil {
			t.Fatal(err)
		}
		r, err := c.Next(context.Background(), "vmxmy/orca-factory")
		if err == nil || !strings.HasPrefix(err.Error(), "squash merge unconfirmed") {
			t.Fatalf("want green CI to reach the existing squash path, got result=%+v err=%v", r, err)
		}
	})
	t.Run("unfinished CI still waits", func(t *testing.T) {
		head := strings.Repeat("f", 40)
		body := []byte(fmt.Sprintf(`{"total_count":1,"check_runs":[{"id":1,"name":"ci","status":"in_progress","head_sha":%q}]}`, head))
		gh := &ciSnapshotGitHub{client: checkRunsFixture(t, body), owner: "vmxmy", repo: "orca-factory", head: head, main: "main"}
		c := merge.New(gh, nil, nil, merge.NewValidations(), nil)
		if err := c.Enqueue(merge.Request{Repository: "vmxmy/orca-factory", Number: 1}); err != nil {
			t.Fatal(err)
		}
		r, err := c.Next(context.Background(), "vmxmy/orca-factory")
		if err != nil || r.Status != merge.Waiting || r.Corrections != 0 {
			t.Fatalf("want waiting, got result=%+v err=%v", r, err)
		}
	})
}

// TestMergeCIFailureCorrectionRerunsEveryFailedRun sends one rerun request per
// failed workflow run even when an earlier run's request fails, and names the
// failed run in the returned error.
func TestMergeCIFailureCorrectionRerunsEveryFailedRun(t *testing.T) {
	var mu sync.Mutex
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.Method+" "+r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/repos/vmxmy/orca-factory/actions/runs/7/rerun-failed-jobs":
			w.WriteHeader(http.StatusForbidden)
		case "/repos/vmxmy/orca-factory/actions/runs/8/rerun-failed-jobs":
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	var ticks int64
	client, err := github.New(github.Options{BaseURL: server.URL, Token: func(context.Context) (string, error) { return "test-secret", nil }, Now: func() time.Time { ticks++; return time.Unix(ticks, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	a := &mergeAdapter{runtime: &Runtime{GitHub: client}, owner: "vmxmy", repo: "orca-factory"}
	err = a.RerunFailedJobs(context.Background(), merge.Request{}, []int64{7, 8})
	if err == nil || !strings.Contains(err.Error(), "run 7") {
		t.Fatalf("want error naming run 7, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, id := range []string{"7", "8"} {
		if n := requests["POST /repos/vmxmy/orca-factory/actions/runs/"+id+"/rerun-failed-jobs"]; n != 1 {
			t.Fatalf("run %s rerun requests = %d, want 1 (all: %v)", id, n, requests)
		}
	}
}

// TestMergeCIFailureRunConfirmation replays 746c226's real check-runs with the
// seven GitHub Actions jobs failed (GitGuardian kept green, or failed too)
// against workflow run 46166493122, read back already rerun (attempt 5). A
// confirmed run failure returns Correction and a queued rerun waits. The
// recorded success (the rerun turned green between the two reads) cancels only
// its own seven checks: with nothing left the ticket waits, while a GitGuardian
// failure still returns Correction. No case reruns again.
func TestMergeCIFailureRunConfirmation(t *testing.T) {
	head := "746c22673618a98a0e3c2b246757570658336837"
	raw, err := os.ReadFile("../../testdata/recorded/github-check-runs-actions-details.json")
	if err != nil {
		t.Fatal(err)
	}
	checks := strings.Replace(string(raw), `"conclusion": "success"`, `"conclusion": "failure"`, 7)
	if strings.Count(checks, `"conclusion": "success"`) != 1 {
		t.Fatal("GitGuardian, the last check-run, must stay the only success")
	}
	allFailed := strings.ReplaceAll(string(raw), `"conclusion": "success"`, `"conclusion": "failure"`)
	run, err := os.ReadFile("../../testdata/recorded/github-actions-run-attempt.json")
	if err != nil {
		t.Fatal(err)
	}
	failure := strings.ReplaceAll(string(run), `"conclusion": "success"`, `"conclusion": "failure"`)
	queued := strings.ReplaceAll(string(run), `"status": "completed"`, `"status": "queued"`)
	if failure == string(run) || queued == string(run) {
		t.Fatal("replacement did not match fixture formatting")
	}
	actions := "Driver lint, Driver vet, Driver gate, Driver vuln, Driver build, Go changes and workflow validation, Driver race"
	for _, tc := range []struct {
		name, checks, run string
		status            merge.Status
		reason            string
		corrections       int
	}{
		{"rerun green between reads waits", checks, string(run), merge.Waiting, "head CI failure unconfirmed; waiting to recheck", 0},
		{"confirmed rerun failure returns correction", checks, failure, merge.Correction, "head CI failed: " + actions, 1},
		{"queued rerun waits", checks, queued, merge.Waiting, "head CI rerun in progress; waiting: " + actions, 0},
		{"green run leaves GitGuardian failure to correction", allFailed, string(run), merge.Correction, "head CI failed: GitGuardian Security Checks", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := map[string]string{
					"/repos/vmxmy/orca-factory/commits/" + head + "/check-runs": tc.checks,
					"/repos/vmxmy/orca-factory/commits/" + head + "/status":     `{"total_count":0,"statuses":[]}`,
					"/repos/vmxmy/orca-factory/actions/runs/46166493122":        tc.run,
				}[r.URL.Path]
				if r.Method != http.MethodGet || body == "" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if _, err := w.Write([]byte(body)); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			client, err := github.New(github.Options{BaseURL: server.URL, Token: func(context.Context) (string, error) { return "test-secret", nil }})
			if err != nil {
				t.Fatal(err)
			}
			gh := &ciSnapshotGitHub{client: client, owner: "vmxmy", repo: "orca-factory", head: head, main: "main"}
			c := merge.New(gh, nil, nil, merge.NewValidations(), nil)
			if err := c.Enqueue(merge.Request{Repository: "vmxmy/orca-factory", Number: 701}); err != nil {
				t.Fatal(err)
			}
			r, err := c.Next(context.Background(), "vmxmy/orca-factory")
			if err != nil || r.Status != tc.status || r.Corrections != tc.corrections || r.Reason != tc.reason {
				t.Fatalf("got result=%+v err=%v, want status %s corrections %d reason %q", r, err, tc.status, tc.corrections, tc.reason)
			}
			again, err := c.Next(context.Background(), "vmxmy/orca-factory")
			if queued := again.Request.Number == 701; err != nil || queued != (tc.status == merge.Waiting) {
				t.Fatalf("after %s the next round got result=%+v err=%v", tc.status, again, err)
			}
			if gh.reruns != 0 {
				t.Fatalf("reruns = %d, want 0", gh.reruns)
			}
		})
	}
}
