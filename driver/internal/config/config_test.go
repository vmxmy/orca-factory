package config

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGearOverrideWinsOverRepository(t *testing.T) {
	state := t.TempDir()
	t.Setenv("AGENT_DRIVER_STATE_ROOT", state)
	const upstream = "github.com/dujiao-next/dujiao-next"
	const fork = "github.com/vmxmy/dujiao-next"
	repo := t.TempDir()
	writeProfileTestFile(t, filepath.Join(repo, "scripts/agent-gates/agent-graph.env"), "AGENT_MODE=auto\nAGENT_ISSUE_BACKEND=feishu\nAGENT_FEISHU_PROJECT="+upstream+"\n")
	githubBackend := t.TempDir()
	writeProfileTestFile(t, filepath.Join(githubBackend, "scripts/agent-gates/agent-graph.env"), "AGENT_MODE=auto\nAGENT_ISSUE_BACKEND=github\nAGENT_FEISHU_PROJECT="+upstream+"\n")
	file := filepath.Join(state, "gear.json")
	for _, tc := range []struct {
		name, gears, remote   string
		mode, source, wantErr string
	}{
		{"manual beside malformed entries", `{"github.com/dujiao-next/dujiao-next":{"mode":"manual","path":"/old/checkout"},"github.com/test/scalar":7,"github.com/test/mode":{"mode":null}}`, upstream, "manual", "override", ""},
		{"auto", `{"github.com/dujiao-next/dujiao-next":{"mode":"auto"}}`, upstream, "auto", "override", ""},
		{"another remote at this path", `{"github.com/dujiao-next/dujiao-next":{"mode":"manual"}}`, fork, "auto", "repository", ""},
		{"registered remote is not the ledger project", `{"github.com/vmxmy/dujiao-next":{"mode":"manual"}}`, fork, "auto", "repository", ""},
		{"invalid mode", `{"github.com/dujiao-next/dujiao-next":{"mode":"invalid"}}`, upstream, "", "", "manual or auto"},
		{"null mode", `{"github.com/dujiao-next/dujiao-next":{"mode":null}}`, upstream, "", "", "manual or auto"},
		{"mode key differs in case", `{"github.com/dujiao-next/dujiao-next":{"mode":"invalid","MODE":"auto"}}`, upstream, "", "", "manual or auto"},
		{"entry not an object", `{"github.com/dujiao-next/dujiao-next":"manual"}`, upstream, "", "", "manual or auto"},
		{"registration without remote identity", `{"":{"mode":"manual"}}`, "", "auto", "repository", ""},
		{"empty file object", `{}`, upstream, "auto", "repository", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeProfileTestFile(t, file, tc.gears)
			got, err := LoadRegisteredRepository(tc.remote, repo)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("load error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got.Env["AGENT_MODE"] != tc.mode || got.Sources["AGENT_MODE"] != tc.source {
				t.Fatalf("mode=%q source=%q err=%v, want %q %q", got.Env["AGENT_MODE"], got.Sources["AGENT_MODE"], err, tc.mode, tc.source)
			}
		})
	}
	if err := SetGearOverride(fork, repo, "manual", "t", "r"); err == nil || !strings.Contains(err.Error(), "ledger project") {
		t.Fatalf("set under a remote other than the ledger project: err=%v", err)
	}
	if err := SetGearOverride(upstream, githubBackend, "manual", "t", "r"); err == nil || !strings.Contains(err.Error(), "feishu") {
		t.Fatalf("set on a GitHub-backend checkout: err=%v", err)
	}
	if err := SetGearOverride(upstream, repo, "manual", "t", "r"); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadRegisteredRepository(upstream, githubBackend); err != nil || got.Env["AGENT_MODE"] != "auto" || got.Sources["AGENT_MODE"] != "repository" {
		t.Fatalf("GitHub-backend checkout under the same ledger key: %v %v err=%v", got.Env["AGENT_MODE"], got.Sources["AGENT_MODE"], err)
	}
	if got, err := LoadRegisteredRepository(upstream, repo); err != nil || got.Env["AGENT_MODE"] != "manual" || got.Sources["AGENT_MODE"] != "override" {
		t.Fatalf("after set: %v %v err=%v", got.Env["AGENT_MODE"], got.Sources["AGENT_MODE"], err)
	}
	for remote, want := range map[string]bool{upstream: true, fork: false, "": false} {
		profile := Repository{Env: map[string]string{"AGENT_ISSUE_BACKEND": "feishu", "AGENT_FEISHU_PROJECT": remote}}
		if got, err := HasGearOverride(profile); err != nil || got != want {
			t.Fatalf("HasGearOverride(%q)=%v err=%v, want %v", remote, got, err, want)
		}
	}
	github := Repository{Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_FEISHU_PROJECT": upstream}}
	if got, err := HasGearOverride(github); err != nil || got {
		t.Fatalf("HasGearOverride on a GitHub-backend checkout=%v err=%v, want false", got, err)
	}
	valid, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	writeProfileTestFile(t, file, `{"github.com/dujiao-next/dujiao-next":"broken"}`)
	if got, err := HasGearOverride(github); err != nil || got {
		t.Fatalf("HasGearOverride on a GitHub-backend checkout with a broken gear.json=%v err=%v, want false", got, err)
	}
	writeProfileTestFile(t, file, string(valid))
	if err := SetGearOverride(upstream, repo, "", "t", "r"); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadRegisteredRepository(upstream, repo); err != nil || got.Env["AGENT_MODE"] != "auto" || got.Sources["AGENT_MODE"] != "repository" {
		t.Fatalf("after clear: %v %v err=%v", got.Env["AGENT_MODE"], got.Sources["AGENT_MODE"], err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadRegisteredRepository(upstream, repo); err != nil || got.Sources["AGENT_MODE"] != "repository" {
		t.Fatalf("without gear.json: %v err=%v", got.Sources["AGENT_MODE"], err)
	}
}

func TestDefaultMachineLimit(t *testing.T) {
	home := t.TempDir()
	c, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxInFlight != 4 {
		t.Fatalf("limit=%d, want 4", c.MaxInFlight)
	}
}

func TestEnvIsData(t *testing.T) {
	env, err := ParseEnv(strings.NewReader("# profile\nAGENT_MAX_IN_FLIGHT=3 # cap\nAGENT_INSTALL_CMD='echo # literal' # comment\nEMPTY=''\nEVIL='$(touch forbidden)'\nsource /etc/profile\nexport NO=ignored\n"))
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"AGENT_MAX_IN_FLIGHT": "3", "AGENT_INSTALL_CMD": "echo # literal", "EMPTY": "", "EVIL": "$(touch forbidden)"} {
		if got, ok := env[key]; !ok || got != want {
			t.Fatalf("%s=%q, want %q", key, got, want)
		}
	}
	if _, ok := env["NO"]; ok {
		t.Fatal("parsed shell statement")
	}
}

func TestEnvRejectsShellSubstitution(t *testing.T) {
	for _, line := range []string{
		`AGENT_FEISHU_BASE="${AGENT_FEISHU_BASE:-}"`,
		`AGENT_FEISHU_BASE=${AGENT_FEISHU_BASE:-}`,
		`AGENT_FEISHU_BASE="https://x.feishu.cn/base/$TOKEN" # comment`,
		`AGENT_FEISHU_BASE=$(cat base)`,
	} {
		t.Run(line, func(t *testing.T) {
			_, err := ParseEnv(strings.NewReader("AGENT_GH_REPO=o/r\n" + line + "\n"))
			if err == nil {
				t.Fatalf("ParseEnv accepted %s", line)
			}
			msg := err.Error()
			if !strings.Contains(msg, "AGENT_FEISHU_BASE") {
				t.Fatalf("error = %q, want key AGENT_FEISHU_BASE", msg)
			}
			for _, leaked := range []string{"TOKEN", "cat base", "${AGENT_FEISHU_BASE:-}"} {
				if strings.Contains(msg, leaked) {
					t.Fatalf("error = %q, must not leak %q", msg, leaked)
				}
			}
		})
	}

	env, err := ParseEnv(strings.NewReader("LITERAL='${X:-}' # cost $5\nPLAIN=1 # $HOME\n"))
	if err != nil {
		t.Fatalf("single quotes and trailing comments rejected: %v", err)
	}
	if env["LITERAL"] != "${X:-}" || env["PLAIN"] != "1" {
		t.Fatalf("parsed=%v, want LITERAL=${X:-} PLAIN=1", env)
	}

	repo := t.TempDir()
	writeProfileTestFile(t, filepath.Join(repo, "scripts/agent-gates/agent-graph.env"), "AGENT_FEISHU_BASE=\"${AGENT_FEISHU_BASE:-}\"\n")
	if _, err := LoadRepository(repo); err == nil || !strings.Contains(err.Error(), "AGENT_FEISHU_BASE") || strings.Contains(err.Error(), "${AGENT_FEISHU_BASE:-}") {
		t.Fatalf("LoadRepository error = %v, want AGENT_FEISHU_BASE without value", err)
	}
}

func TestMachineAndRepositoryConfig(t *testing.T) {
	home := t.TempDir()
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "scripts", "agent-gates"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "scripts", "agent-gates", "agent-graph.env"), []byte("AGENT_MAX_IN_FLIGHT=2\nAGENT_STALE_HOURS=8\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "orca-factory")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// A deployed driver.toml may still carry the retired repositories key; it
	// must load and must not read the listed path (OF-43).
	body := "max_in_flight=6\nrepositories=[\"/missing\"]\n[token_bucket]\ncapacity=3\nrefill_per_second=0.5\n"
	if err := os.WriteFile(filepath.Join(dir, "driver.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxInFlight != 6 || c.TokenBucket.Capacity != 3 || c.TokenBucket.RefillPerSecond != 0.5 {
		t.Fatalf("configuration: %+v", c)
	}
	r, err := LoadRepository(repo)
	if err != nil || r.MaxInFlight != 2 || r.StaleHours != 8 {
		t.Fatalf("repository: %+v %v", r, err)
	}
}

func TestRepositoryAgentMode(t *testing.T) {
	for _, tc := range []struct {
		name, assignment, want string
		invalid                bool
	}{
		{"default", "", "", false},
		{"manual", "AGENT_MODE=manual\n", "manual", false},
		{"auto", "AGENT_MODE=auto\n", "auto", false},
		{"empty", "AGENT_MODE=\n", "", true},
		{"unknown", "AGENT_MODE=automatic\n", "", true},
		{"case sensitive", "AGENT_MODE=AUTO\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			dir := filepath.Join(repo, "scripts", "agent-gates")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "agent-graph.env"), []byte(tc.assignment), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := LoadRepository(repo)
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "AGENT_MODE") {
					t.Fatalf("invalid mode must fail with its key: %v", err)
				}
				return
			}
			if err != nil || got.Env["AGENT_MODE"] != tc.want {
				t.Fatalf("mode=%q err=%v, want %q", got.Env["AGENT_MODE"], err, tc.want)
			}
		})
	}
}

func TestRejectNonFiniteTokenRefill(t *testing.T) {
	for _, value := range []string{"nan", "inf", "-inf"} {
		t.Run(value, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".config", "orca-factory")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "driver.toml"), []byte("[token_bucket]\nrefill_per_second="+value+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(home); err == nil {
				t.Fatal("accepted nonfinite refill")
			}
		})
	}
}

// Tuning sections override only named fields; the rest keep defaults, and an absent
// section keeps the whole default.
func TestTuningOverridesNamedFields(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "orca-factory")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	body := "max_in_flight=4\nrepositories=[]\n[scheduler]\nunregistered_grace=\"2m\"\n[orca]\nworker_start_wait=\"3m\"\n"
	if err := os.WriteFile(filepath.Join(dir, "driver.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tuning.Scheduler.UnregisteredGrace != 2*time.Minute {
		t.Fatalf("scheduler tuning: %+v", c.Tuning.Scheduler)
	}
	if c.Tuning.Orca.WorkerStartWait != 3*time.Minute || c.Tuning.Orca.CallTimeout != 30*time.Second {
		t.Fatalf("orca tuning: %+v", c.Tuning.Orca)
	}
	if c.Tuning.GitHub.HTTPTimeout != 30*time.Second || c.Tuning.Ledger.FlushInterval != 10*time.Minute {
		t.Fatalf("untouched sections must keep defaults: %+v", c.Tuning)
	}
}

// Without any [tuning] section, Load returns the built-in defaults.
func TestTuningDefaultsWhenAbsent(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "orca-factory")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "driver.toml"), []byte("max_in_flight=4\nrepositories=[]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tuning.Scheduler.UnregisteredGrace != 3*time.Minute {
		t.Fatalf("scheduler defaults: %+v", c.Tuning.Scheduler)
	}
}

func TestModelRelayEnv(t *testing.T) {
	const token = "fake-relay-token-sentinel"
	for _, tc := range []struct {
		name, file, url, token string
		want                   map[string]string
		fail                   bool
	}{
		{name: "empty"},
		{name: "url only", file: "AGENT_MODEL_PROXY_URL=https://relay.invalid\n"},
		{name: "both", file: "AGENT_MODEL_PROXY_URL=https://relay.invalid\nAGENT_MODEL_PROXY_TOKEN=" + token + "\n", want: map[string]string{"ANTHROPIC_BASE_URL": "https://relay.invalid", "ANTHROPIC_AUTH_TOKEN": token}},
		{name: "token only", token: token, fail: true},
		{name: "invalid scheme", url: "ftp://" + token, token: token, fail: true},
		{name: "invalid url", url: "https://relay.invalid/" + token + "%", token: token, fail: true},
		{name: "malformed file", file: "AGENT_MODEL_PROXY_TOKEN='" + token, fail: true},
		{name: "process overrides", file: "AGENT_MODEL_PROXY_URL=https://file.invalid\nAGENT_MODEL_PROXY_TOKEN=file-fake\n", url: "http://process.invalid", token: token, want: map[string]string{"ANTHROPIC_BASE_URL": "http://process.invalid", "ANTHROPIC_AUTH_TOKEN": token}},
		{name: "per key fallback", file: "AGENT_MODEL_PROXY_URL=https://file.invalid\nAGENT_MODEL_PROXY_TOKEN=file-fake\n", token: token, want: map[string]string{"ANTHROPIC_BASE_URL": "https://file.invalid", "ANTHROPIC_AUTH_TOKEN": token}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("AGENT_MODEL_PROXY_URL", tc.url)
			t.Setenv("AGENT_MODEL_PROXY_TOKEN", tc.token)
			if tc.file != "" {
				writeProfileTestFile(t, filepath.Join(home, ".config/orca-factory/driver.env"), tc.file)
			}
			got, err := ModelRelay(home)
			if (err != nil) != tc.fail {
				t.Fatalf("error presence = %v, want %v", err != nil, tc.fail)
			}
			if err != nil && strings.Contains(err.Error(), token) {
				t.Fatal("credential leaked in error")
			}
			if !maps.Equal(got, tc.want) {
				t.Fatal("unexpected relay environment")
			}
		})
	}
}

func TestLoadRepositoryReadsOriginMain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	repo := filepath.Join(root, "repo")
	other := filepath.Join(root, "other")
	git(root, "init", "--quiet", "--bare", "-b", "main", origin)
	git(root, "clone", "--quiet", origin, repo)

	envRel := filepath.Join("scripts", "agent-gates", "agent-graph.env")
	writeProfileTestFile(t, filepath.Join(repo, envRel), "AGENT_MAX_IN_FLIGHT=2\n")
	git(repo, "add", envRel)
	git(repo, "commit", "--quiet", "-m", "init")
	git(repo, "push", "--quiet", "origin", "HEAD:main")

	git(root, "clone", "--quiet", origin, other)
	writeProfileTestFile(t, filepath.Join(other, envRel), "AGENT_MAX_IN_FLIGHT=5\n")
	git(other, "add", envRel)
	git(other, "commit", "--quiet", "-m", "bump")
	git(other, "push", "--quiet", "origin", "HEAD:main")

	git(repo, "fetch", "--quiet", "origin", "main")
	writeProfileTestFile(t, filepath.Join(repo, envRel), "AGENT_MAX_IN_FLIGHT=9\n")

	got, err := LoadRepository(repo)
	if err != nil || got.MaxInFlight != 5 {
		t.Fatalf("lagging dirty checkout: MaxInFlight=%d err=%v, want 5 from origin/main", got.MaxInFlight, err)
	}

	local := filepath.Join(root, "local")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	git(local, "init", "--quiet", "-b", "main")
	writeProfileTestFile(t, filepath.Join(local, envRel), "AGENT_MAX_IN_FLIGHT=7\n")
	gotLocal, err := LoadRepository(local)
	if err != nil || gotLocal.MaxInFlight != 7 {
		t.Fatalf("git repo without origin/main: MaxInFlight=%d err=%v, want 7 from worktree", gotLocal.MaxInFlight, err)
	}

	git(other, "rm", "--quiet", envRel)
	git(other, "commit", "--quiet", "-m", "remove profile")
	git(other, "push", "--quiet", "origin", "HEAD:main")
	git(repo, "fetch", "--quiet", "origin", "main")

	if gotDeleted, err := LoadRepository(repo); err == nil {
		t.Fatalf("missing on origin/main fell back to worktree: %+v", gotDeleted)
	}
}

func TestRecordedGitLogProfileCommitTime(t *testing.T) {
	out, err := os.ReadFile("../../testdata/recorded/git-log-format-ci-agent-graph-env.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseProfileCommitTime(out)
	if err != nil {
		t.Fatalf("parse recorded git log %%cI output %q: %v", out, err)
	}
	if want := time.Date(2026, 12, 9, 2, 5, 17, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("commit time = %s, want %s", got, want)
	}
	if _, offset := got.Zone(); offset != 8*3600 {
		t.Fatalf("zone offset = %d, want %d (+08:00)", offset, 8*3600)
	}
}
