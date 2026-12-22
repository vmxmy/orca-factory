package runx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunTimeout(t *testing.T) {
	for _, parent := range []bool{false, true} {
		t.Run(map[bool]string{false: "spec", true: "context"}[parent], func(t *testing.T) {
			ctx := context.Background()
			timeout := 40 * time.Millisecond
			if parent {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
				timeout = time.Second
			}
			start := time.Now()
			_, err := Run(ctx, Spec{Path: "/bin/sleep", Args: []string{"10"}, Timeout: timeout})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v", err)
			}
			if time.Since(start) > time.Second {
				t.Fatal("command not killed promptly")
			}
		})
	}
}
func TestRunOutputAndSafeError(t *testing.T) {
	got, err := Run(context.Background(), Spec{Path: "/bin/sh", Args: []string{"-c", "printf hello"}, Timeout: time.Second})
	if err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	_, err = Run(context.Background(), Spec{Path: "/bin/sh", Args: []string{"-c", "echo credential >&2; exit 7"}, Timeout: time.Second})
	if err == nil || err.Error() != "command failed" {
		t.Fatalf("unsafe error: %v", err)
	}
	_, err = Run(context.Background(), Spec{Path: "/bin/sleep", Args: []string{"10"}})
	if err == nil {
		t.Fatal("missing timeout accepted")
	}
}

func TestRunGitDisablesTerminalPrompt(t *testing.T) {
	t.Setenv("GIT_TERMINAL_PROMPT", "")
	home := t.TempDir()
	for _, tc := range []struct {
		name    string
		path    string
		env     []string
		prompt  string
		home    string
		wantErr bool
	}{
		{name: "git inherited environment", path: "git", prompt: "0", home: os.Getenv("HOME")},
		{name: "git explicit environment", path: "git", env: []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}, prompt: "0", home: home},
		{name: "git environment contains NUL", path: "git", env: []string{"HOME=" + home + "\x00b", "PATH=" + os.Getenv("PATH")}, wantErr: true},
		{name: "non git", path: "other", home: os.Getenv("HOME")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.path)
			if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n%s\\n' \"$GIT_TERMINAL_PROMPT\" \"$HOME\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			got, err := Run(context.Background(), Spec{Path: path, Env: tc.env, Timeout: time.Second})
			if tc.wantErr {
				if err == nil || len(got) != 0 {
					t.Fatalf("got stdout %q, error %v; want empty stdout and a start error", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.prompt + "\n" + tc.home + "\n"; string(got) != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestOrcaPathIgnoresPATH(t *testing.T) {
	home := t.TempDir()
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "orca"), []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", fake)
	t.Setenv("AGENT_ORCA_BIN", "")
	got, err := OrcaPath()
	want := filepath.Join(home, ".local/bin/orca")
	if err != nil || got != want || !filepath.IsAbs(got) {
		t.Fatalf("got %q %v", got, err)
	}
	t.Setenv("AGENT_ORCA_BIN", filepath.Join(home, "custom/orca"))
	got, err = OrcaPath()
	if err != nil || got != filepath.Join(home, "custom/orca") {
		t.Fatalf("got %q %v", got, err)
	}
	t.Setenv("AGENT_ORCA_BIN", "relative/orca")
	if _, err = OrcaPath(); err == nil {
		t.Fatal("relative override accepted")
	}
}

func TestExitReasonNamesEnding(t *testing.T) {
	if got := ExitReason(nil); got != "" {
		t.Fatalf("ExitReason(nil) = %q, want empty", got)
	}
	for _, tc := range []struct {
		name    string
		path    string
		script  string
		timeout time.Duration
		cancel  bool
		wantErr bool
		code    float64
		reason  string
	}{
		{name: "signal", path: "/bin/sh", script: "kill -KILL $$", timeout: 5 * time.Second, wantErr: true, code: -1, reason: "signal:killed"},
		{name: "wait delay", path: "/bin/sh", script: "sleep 2 & exit 0", timeout: 5 * time.Second, wantErr: true, code: -1, reason: "wait_delay"},
		{name: "start failed", path: "/nonexistent/runx-exit-reason", timeout: 5 * time.Second, wantErr: true, code: -1, reason: "start_failed"},
		{name: "timeout", path: "/bin/sh", script: "sleep 5", timeout: 50 * time.Millisecond, wantErr: true, code: -1, reason: "timeout"},
		{name: "canceled", path: "/bin/sh", script: "sleep 5", timeout: 5 * time.Second, cancel: true, wantErr: true, code: -1, reason: "canceled"},
		{name: "exit code", path: "/bin/sh", script: "exit 3", timeout: 5 * time.Second, wantErr: true, code: 3, reason: ""},
		{name: "success", path: "/bin/sh", script: "exit 0", timeout: 5 * time.Second, wantErr: false, code: 0, reason: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			ctx := WithLogger(context.Background(), slog.New(slog.NewJSONHandler(&buf, nil)))
			if tc.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				timer := time.AfterFunc(20*time.Millisecond, cancel)
				defer timer.Stop()
			}
			_, err := Run(ctx, Spec{Path: tc.path, Args: []string{"-c", tc.script}, Timeout: tc.timeout})
			if tc.wantErr && err == nil {
				t.Fatal("expected command failure")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := ExitReason(err); got != tc.reason {
				t.Fatalf("ExitReason(%v) = %q, want %q", err, got, tc.reason)
			}
			var entry map[string]any
			if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
				t.Fatalf("log %q: %v", buf.String(), err)
			}
			reason, present := entry["exit_reason"]
			if entry["exit_code"] != tc.code {
				t.Fatalf("exit_code = %v, want %v (log: %s)", entry["exit_code"], tc.code, buf.String())
			}
			if tc.reason == "" && present {
				t.Fatalf("unexpected exit_reason=%v (log: %s)", reason, buf.String())
			}
			if tc.reason != "" && reason != tc.reason {
				t.Fatalf("exit_reason = %v (present=%t), want %q (log: %s)", reason, present, tc.reason, buf.String())
			}
		})
	}
}
