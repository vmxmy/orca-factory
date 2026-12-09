package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/maintenance"
	"github.com/vmxmy/orca-factory/driver/internal/scheduler"
)

func TestGitHubCLIAndLedger(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nprintf test-token\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int64
	body := `<!-- orca-task-v1: {"id":"01234567-1234-1234-1234-012345678901","identifier":"ZII-42","project":"o/r","state":"In Progress","complete":true,"blockers":[],"related":[]} -->`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("read command wrote %s", r.Method)
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/repos/o/r/issues" {
			_, _ = fmt.Fprintf(w, `[{"number":42,"title":"[ledger] agent-graph","body":%q,"state":"open","labels":[],"updated_at":"2026-10-06T00:00:00Z"}]`, body)
			return
		}
		if r.URL.Path == "/repos/o/r/issues/42/comments" {
			reads.Add(1)
			_, _ = fmt.Fprint(w, `[{"id":5,"body":"归属: 人","created_at":"2026-10-06T00:00:00Z","updated_at":"2026-10-06T00:00:00Z"}]`)
			return
		}
		t.Errorf("unexpected REST path %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer s.Close()
	command := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestCLIProcess$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "DRIVER_TEST_PROCESS=1", "HOME="+bin, "AGENT_DRIVER_STATE_ROOT="+filepath.Join(bin, "state"), "PATH="+bin, "AGENT_ISSUE_BACKEND=github", "AGENT_GH_REPO=o/r", "AGENT_GH_API_URL="+s.URL)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("command %v: %v stderr=%s", args, err, stderr.String())
		}
		return stdout.Bytes()
	}
	var snapshot struct {
		OK     bool `json:"ok"`
		Result struct {
			Complete bool `json:"complete"`
			Issues   []struct {
				ID               string `json:"id"`
				CommentsComplete bool   `json:"commentsComplete"`
			}
		} `json:"result"`
	}
	if err := json.Unmarshal(command("issues", "snapshot"), &snapshot); err != nil {
		t.Fatal(err)
	}
	if !snapshot.OK || !snapshot.Result.Complete || len(snapshot.Result.Issues) != 1 || snapshot.Result.Issues[0].CommentsComplete || reads.Load() != 0 {
		t.Fatalf("snapshot fanout or schema: %+v comment reads=%d", snapshot, reads.Load())
	}
	var read struct {
		Result struct {
			Issue struct {
				Identifier, Owner string
				Number            int
				CommentsComplete  bool
				Comments          struct{ Nodes []struct{ Body string } }
			}
		}
	}
	if err := json.Unmarshal(command("issues", "read", "--id", "ZII-42"), &read); err != nil {
		t.Fatal(err)
	}
	if read.Result.Issue.Identifier != "ZII-42" || read.Result.Issue.Number != 42 || read.Result.Issue.Owner != "人" || !read.Result.Issue.CommentsComplete || len(read.Result.Issue.Comments.Nodes) != 1 {
		t.Fatalf("read lost logical issue: %+v", read)
	}
	if out := command("ledger", "stats", "--all"); !strings.Contains(string(out), "runs=0") {
		t.Fatalf("ledger stats=%s", out)
	}
}

func TestGitHubCLICreateRejectsImportedIdentity(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nprintf test-token\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = fmt.Fprint(w, `[]`)
			return
		}
		writes.Add(1)
		http.Error(w, "unexpected mutation", http.StatusBadRequest)
	}))
	defer s.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCLIProcess$", "--", "issues", "create", "--input", "-")
	cmd.Env = append(os.Environ(), "DRIVER_TEST_PROCESS=1", "HOME="+bin, "AGENT_DRIVER_STATE_ROOT="+filepath.Join(bin, "state"), "PATH="+bin, "AGENT_ISSUE_BACKEND=github", "AGENT_GH_REPO=o/r", "AGENT_GH_API_URL="+s.URL)
	cmd.Stdin = strings.NewReader(`{"id":"01234567-1234-1234-1234-012345678901","title":"unvalidated","description":"no task brief","state":"Todo","labels":["ready-for-agent"],"blockers":[],"related":[]}`)
	out, err := cmd.CombinedOutput()
	if err == nil || writes.Load() != 0 {
		t.Fatalf("public create bypassed adoption: writes=%d err=%v output=%s", writes.Load(), err, out)
	}
}

func TestIssueImportBudgetPreservesParentCancellation(t *testing.T) {
	for _, command := range []string{"import", "release-hold"} {
		ctx, stop := issueCommandContext(context.Background(), command)
		deadline, ok := ctx.Deadline()
		stop()
		if !ok || time.Until(deadline) < 29*time.Minute {
			t.Fatalf("%s budget cannot cover a full destination read-back: %v", command, deadline)
		}
	}
	parent, cancel := context.WithCancel(context.Background())
	ctx, stop := issueCommandContext(parent, "import")
	defer stop()
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) < 29*time.Minute || time.Until(deadline) > 30*time.Minute {
		t.Fatalf("import budget cannot cover validated paced writes: %v", deadline)
	}
	cancel()
	select {
	case <-ctx.Done():
		if ctx.Err() != context.Canceled {
			t.Fatal(ctx.Err())
		}
	default:
		t.Fatal("import detached parent cancellation")
	}
	short, shortCancel := context.WithTimeout(context.Background(), time.Second)
	defer shortCancel()
	bounded, boundedCancel := issueCommandContext(short, "import")
	defer boundedCancel()
	parentDeadline, _ := short.Deadline()
	childDeadline, _ := bounded.Deadline()
	if !parentDeadline.Equal(childDeadline) {
		t.Fatal("import extended parent deadline")
	}
}

// Both standalone CLI paths must carry the configured deadline through the
// selected backend.
func TestGitHubCLIConfiguredHTTPTimeout(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nprintf test-token\n"), 0700); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	configDir := filepath.Join(home, ".config", "orca-factory")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "driver.toml"), []byte("[github]\nhttp_timeout = \"1s\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	canceled := make(chan struct{}, 2)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			canceled <- struct{}{}
		case <-time.After(10 * time.Second):
		}
	}))
	defer s.Close()
	for _, args := range [][]string{{"issues", "snapshot"}, {"ledger", "stats", "--all"}} {
		t.Run(args[0], func(t *testing.T) {
			cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestCLIProcess$", "--"}, args...)...)
			cmd.Env = append(os.Environ(), "DRIVER_TEST_PROCESS=1", "HOME="+home, "PATH="+bin, "AGENT_ISSUE_BACKEND=github", "AGENT_GH_REPO=o/r", "AGENT_GH_API_URL="+s.URL)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("configured HTTP deadline ignored: %s", out)
			}
			select {
			case <-canceled:
			case <-time.After(10 * time.Second):
				t.Fatalf("request was not canceled by configured deadline: %v: %s", err, out)
			}
		})
	}
}

func TestIssueMigrationWritesRequireStoppedServeAndDrain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_DRIVER_STATE_ROOT", t.TempDir())
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("guarded migration wrote %s %s", r.Method, r.URL.Path)
		}
		_, _ = fmt.Fprint(w, `[]`)
	}))
	defer s.Close()
	manifest := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestCLIProcess$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "DRIVER_TEST_PROCESS=1", "HOME="+home, "AGENT_ISSUE_BACKEND=github", "AGENT_GH_REPO=o/r", "AGENT_GH_API_URL="+s.URL)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		_ = cmd.Run()
		return stdout.String(), stderr.String()
	}
	if out, _ := run("issues", "backend"); strings.TrimSpace(out) != `{"backend":"github","repository":"o/r"}` {
		t.Fatalf("backend = %q", out)
	}
	for _, args := range [][]string{{"issues", "import", "--input", manifest, "--apply"}, {"issues", "release-hold", "--input", manifest, "--apply"}} {
		if out, errText := run(args...); out != "" || !strings.Contains(errText, "maintenance draining required") {
			t.Fatalf("%v while running: stdout=%q stderr=%q", args, out, errText)
		}
	}
	if err := maintenance.Set("draining"); err != nil {
		t.Fatal(err)
	}
	lock, err := scheduler.Acquire(filepath.Join(home, ".local", "state", "orca-factory", "driver-serve.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	for _, args := range [][]string{{"issues", "import", "--input", manifest, "--apply"}, {"issues", "release-hold", "--input", manifest, "--apply"}} {
		if out, errText := run(args...); out != "" || !strings.Contains(errText, "stop driver serve") {
			t.Fatalf("%v while serve holds lock: stdout=%q stderr=%q", args, out, errText)
		}
	}
}

func TestIssuesCLIUsesProfileFeishuBase(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, ".config", "orca-factory")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "profiles.toml"), []byte("default = 'daily'\n\n[profile.daily]\nAGENT_FEISHU_BASE = 'https://example.feishu.cn/base/PROFILEBASE'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var tablesPath string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			_, _ = fmt.Fprint(w, `{"code":0,"msg":"ok","tenant_access_token":"test-token","expire":7200}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/tables") {
			mu.Lock()
			tablesPath = r.URL.Path
			mu.Unlock()
		}
		http.Error(w, "stop", http.StatusInternalServerError)
	}))
	defer s.Close()

	runSnapshot := func(extraEnv ...string) string {
		t.Helper()
		mu.Lock()
		tablesPath = ""
		mu.Unlock()
		cmd := exec.Command(os.Args[0], "-test.run=^TestCLIProcess$", "--", "issues", "snapshot")
		cmd.Env = append([]string{
			"DRIVER_TEST_PROCESS=1",
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + home,
			"AGENT_DRIVER_STATE_ROOT=" + filepath.Join(home, "state"),
			"AGENT_ISSUE_BACKEND=feishu",
			"AGENT_FEISHU_PROJECT=github.com/o/r",
			"AGENT_FEISHU_ENDPOINT=" + s.URL,
			"AGENT_FEISHU_APP_ID=cli_test",
			"AGENT_FEISHU_APP_SECRET=secret",
		}, extraEnv...)
		_ = cmd.Run()
		mu.Lock()
		defer mu.Unlock()
		return tablesPath
	}

	t.Run("profile fills unset base", func(t *testing.T) {
		if got := runSnapshot(); got != "/open-apis/base/v3/bases/PROFILEBASE/tables" {
			t.Fatalf("tables path = %q, want /open-apis/base/v3/bases/PROFILEBASE/tables", got)
		}
	})
	t.Run("process base wins", func(t *testing.T) {
		if got := runSnapshot("AGENT_FEISHU_BASE=CALLERBASE"); got != "/open-apis/base/v3/bases/CALLERBASE/tables" {
			t.Fatalf("tables path = %q, want /open-apis/base/v3/bases/CALLERBASE/tables", got)
		}
	})
	t.Run("explicit empty base stays empty", func(t *testing.T) {
		if got := runSnapshot("AGENT_FEISHU_BASE="); got != "" {
			t.Fatalf("tables path = %q, want empty when AGENT_FEISHU_BASE is explicitly empty", got)
		}
	})
	t.Run("reviewer fallback names an agent from driver.toml", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(configDir, "driver.toml"), []byte("[agents.antigravity]\nbinary = 'agy'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(configDir, "profiles.toml"), []byte("default = 'daily'\n\n[profile.daily]\nAGENT_FEISHU_BASE = 'https://example.feishu.cn/base/PROFILEBASE'\nAGENT_ROLE_REVIEWER_FALLBACK = 'antigravity:gemini-4-carbon-high:high'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := runSnapshot(); got != "/open-apis/base/v3/bases/PROFILEBASE/tables" {
			t.Fatalf("tables path = %q, want /open-apis/base/v3/bases/PROFILEBASE/tables", got)
		}
	})
}
