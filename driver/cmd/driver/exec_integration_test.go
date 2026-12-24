package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExecCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		ticket string
	}{
		{"empty", []string{"exec"}, 2, "unknown"},
		{"ordinary", []string{"exec", "ENG-1"}, 1, "ENG-1"},
		{"merging", []string{"exec", "--merging", "ENG-1"}, 1, "ENG-1"},
		{"missing ticket", []string{"exec", "--merging"}, 2, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestCLIProcess$", "--"}, tc.args...)...)
			cmd.Dir = home
			cmd.Env = append(os.Environ(), "DRIVER_TEST_PROCESS=1", "HOME="+home, "AGENT_DRIVER_STATE_ROOT="+filepath.Join(home, ".local", "state", "orca-factory"), "ORCA_PANE_KEY=", "ORCA_TERMINAL_HANDLE=test-terminal", "PATH="+home)
			out, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				if e, ok := err.(*exec.ExitError); ok {
					code = e.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			if code != tc.code {
				t.Fatalf("exit=%d want=%d output=%s", code, tc.code, out)
			}
			if tc.code == 2 && !strings.Contains(string(out), "usage:") {
				t.Fatalf("missing usage: %s", out)
			}
			if tc.code == 1 && strings.Contains(string(out), "usage:") {
				t.Fatalf("valid args rejected: %s", out)
			}
			path := filepath.Join(home, ".local", "state", "orca-factory", "unknown", tc.ticket, "executor.log")
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.code == 1 && !strings.Contains(string(raw), `"executable":"git"`) {
				t.Fatalf("missing external command log: %s", raw)
			}
			if tc.code == 1 {
				var viewed bytes.Buffer
				if err := streamLogs(context.Background(), &viewed, filepath.Join(home, ".local", "state", "orca-factory"), tc.ticket, time.Time{}, true, false); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(viewed.String(), `"msg":"executor failed"`) || !strings.Contains(viewed.String(), `"phase":"initialization"`) {
					t.Fatalf("driver logs missing executor initialization error: %s", &viewed)
				}
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("wrong log path: %v", err)
			}
		})
	}
}

func TestExecutorLogRepositoryReadsOriginMain(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	repo := filepath.Join(root, "repo")
	other := filepath.Join(root, "other")
	gitIn(t, root, "init", "--quiet", "--bare", "-b", "main", origin)
	gitIn(t, root, "clone", "--quiet", origin, repo)

	envRel := filepath.Join("scripts", "agent-gates", "agent-graph.env")
	writeLines(t, filepath.Join(repo, envRel), "AGENT_GH_REPO=owner/old")
	gitIn(t, repo, "add", envRel)
	gitIn(t, repo, "commit", "--quiet", "-m", "old")
	gitIn(t, repo, "push", "--quiet", "origin", "HEAD:main")

	gitIn(t, root, "clone", "--quiet", origin, other)
	writeLines(t, filepath.Join(other, envRel), "AGENT_GH_REPO=owner/merged")
	gitIn(t, other, "add", envRel)
	gitIn(t, other, "commit", "--quiet", "-m", "merged")
	gitIn(t, other, "push", "--quiet", "origin", "HEAD:main")

	gitIn(t, repo, "fetch", "--quiet", "origin", "main")
	writeLines(t, filepath.Join(repo, envRel), "AGENT_GH_REPO=owner/edited")

	t.Chdir(repo)
	if got := executorLogRepository(); got != "merged" {
		t.Fatalf("executorLogRepository() = %q, want %q", got, "merged")
	}
}

// TestMain re-invokes the test binary as the driver. Building one here would
// compile every package a second time into the 1 GiB /tmp of the CI runner.
func TestExecErrorLogged(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "checkout")
	if err := os.MkdirAll(filepath.Join(repo, "scripts", "agent-gates"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", repo)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git: %s %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(repo, "scripts", "agent-gates", "agent-graph.env"), []byte("AGENT_GH_REPO=owner/demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_DRIVER_STATE_ROOT", filepath.Join(root, "state"))
	t.Setenv("ORCA_TERMINAL_HANDLE", "")
	t.Setenv("DRIVER_TEST_PROCESS", "1")
	cmd = exec.Command(os.Args[0], "exec", "ZII-897")
	cmd.Dir = repo
	b, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("expected exec failure")
	}
	data, err := os.ReadFile(filepath.Join(root, "state", "demo", "ZII-897", "executor.log"))
	if err != nil {
		t.Fatalf("log missing: %v; output: %s", err, b)
	}
	if !strings.Contains(string(data), "driver exec requires a current Orca terminal") || !strings.Contains(string(data), `"exit_code":1`) || !strings.Contains(string(data), `"event":"start"`) {
		t.Fatalf("missing lifecycle/error: %s", data)
	}
	t.Run("log open failure preserves command exit", func(t *testing.T) {
		blocked := filepath.Join(root, "blocked")
		if err := os.WriteFile(blocked, []byte("not a directory"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AGENT_DRIVER_STATE_ROOT", blocked)
		for _, command := range []string{"exec", "serve"} {
			cmd := exec.Command(os.Args[0], command, "extra", "argument")
			cmd.Dir = repo
			output, err := cmd.CombinedOutput()
			exitErr, ok := err.(*exec.ExitError)
			if !ok || exitErr.ExitCode() != 2 || !strings.Contains(string(output), "usage: driver "+command) {
				t.Fatalf("%s must retain usage failure: err=%v output=%s", command, err, output)
			}
			if !strings.Contains(string(output), `"event":"log_open_error"`) {
				t.Fatalf("%s did not report log failure: %s", command, output)
			}
		}
	})
}
