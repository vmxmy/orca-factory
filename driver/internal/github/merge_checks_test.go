package github

import (
	"context"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
)

func checkRunsOnly(t *testing.T, body []byte) *Client {
	t.Helper()
	return fixture(t, func(w http.ResponseWriter, r *http.Request) {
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
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, Options{})
}

// TestMergeChecksSkippedCountsAsPass replays the real github-check-runs-skipped.json
// recording (PR #447/OF-36: 5 success, 3 skipped): skipped/neutral check-runs count
// toward a green merge decision once at least one check-run succeeded. An all-skipped
// derivative of the same recording, with zero real successes, never counts as passing.
func TestMergeChecksSkippedCountsAsPass(t *testing.T) {
	head := "a8e0c30084e47719036583296dcb4cb32b3bb94b"
	raw, err := os.ReadFile("../../testdata/recorded/github-check-runs-skipped.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("mixed success and skipped is green", func(t *testing.T) {
		c := checkRunsOnly(t, raw)
		result, err := c.MergeChecks(context.Background(), "vmxmy", "orca-factory", head)
		if err != nil || !result.Green || result.Failed {
			t.Fatalf("want green, got %+v err=%v", result, err)
		}
	})
	t.Run("all skipped derivative is not green", func(t *testing.T) {
		allSkipped := strings.ReplaceAll(string(raw), `"conclusion": "success"`, `"conclusion": "skipped"`)
		if allSkipped == string(raw) {
			t.Fatal("replacement did not match fixture formatting")
		}
		c := checkRunsOnly(t, []byte(allSkipped))
		result, err := c.MergeChecks(context.Background(), "vmxmy", "orca-factory", head)
		if err != nil || result.Green || result.Failed {
			t.Fatalf("want not green, got %+v err=%v", result, err)
		}
	})
}

// TestRecordedCheckRunsWorkflowRun replays the real check-runs of 746c226 with
// details_url and app.slug: every GitHub Actions job points at workflow run
// 46166493122, the GitGuardian row has no run, and the recorded run reports
// run_attempt 5. Only a completed run with a failure conclusion is a confirmed
// failure: the recorded success and a queued derivative are not.
func TestRecordedCheckRunsWorkflowRun(t *testing.T) {
	head := "746c22673618a98a0e3c2b246757570658336837"
	raw, err := os.ReadFile("../../testdata/recorded/github-check-runs-actions-details.json")
	if err != nil {
		t.Fatal(err)
	}
	failed := strings.ReplaceAll(string(raw), `"conclusion": "success"`, `"conclusion": "failure"`)
	if failed == string(raw) {
		t.Fatal("replacement did not match fixture formatting")
	}
	result, err := checkRunsOnly(t, []byte(failed)).MergeChecks(context.Background(), "vmxmy", "orca-factory", head)
	if err != nil || !result.Failed || len(result.FailedNames) != 8 {
		t.Fatalf("want 8 failed checks, got %+v err=%v", result, err)
	}
	if want := []int64{46166493122}; !reflect.DeepEqual(result.FailedRuns, want) {
		t.Fatalf("failed runs = %v, want %v", result.FailedRuns, want)
	}
	run, err := os.ReadFile("../../testdata/recorded/github-actions-run-attempt.json")
	if err != nil {
		t.Fatal(err)
	}
	failure := strings.ReplaceAll(string(run), `"conclusion": "success"`, `"conclusion": "failure"`)
	queued := strings.ReplaceAll(failure, `"status": "completed"`, `"status": "queued"`)
	if failure == string(run) || queued == failure {
		t.Fatal("replacement did not match fixture formatting")
	}
	for _, tc := range []struct {
		body   string
		failed bool
	}{{string(run), false}, {failure, true}, {queued, false}} {
		c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/repos/vmxmy/orca-factory/actions/runs/46166493122" {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if _, err := w.Write([]byte(tc.body)); err != nil {
				t.Error(err)
			}
		}, Options{})
		attempt, failed, err := c.RunAttempt(context.Background(), "vmxmy", "orca-factory", 46166493122)
		if err != nil || attempt != 5 || failed != tc.failed {
			t.Fatalf("run attempt = %d failed = %v err=%v, want 5 and %v", attempt, failed, err, tc.failed)
		}
	}
}
