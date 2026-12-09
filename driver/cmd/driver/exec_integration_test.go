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
