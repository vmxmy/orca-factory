package config

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/vmxmy/orca-factory/driver/internal/modelhealth"
)

func TestRepositoryProfiles(t *testing.T) {
	const profiles = `default = "daily"
[profile.daily]
AGENT_TIER_DEFAULT = "codex:daily:low"
AGENT_TIER_STRONG = "claude:strong:high"
AGENT_ROLE_RESOLVER = "codex:resolver:high"
AGENT_ROLE_INTAKE = "claude:intake:medium"
AGENT_TIER_ESCALATE = "1"
[profile.alternate]
AGENT_TIER_DEFAULT = "codex:alternate:high"
`
	for _, tc := range []struct {
		name, file, env string
		want            map[string]string
		wantErr         string
	}{
		{name: "missing file", env: "AGENT_TIER_DEFAULT=codex:repo:high\n", want: map[string]string{"AGENT_TIER_DEFAULT": "codex:repo:high"}},
		{name: "fills roles", file: profiles, want: map[string]string{"AGENT_TIER_DEFAULT": "codex:daily:low", "AGENT_TIER_STRONG": "claude:strong:high", "AGENT_ROLE_RESOLVER": "codex:resolver:high", "AGENT_ROLE_INTAKE": "claude:intake:medium", "AGENT_TIER_ESCALATE": "1"}},
		{name: "repository wins including empty", file: profiles, env: "AGENT_PROFILE=alternate\nAGENT_TIER_DEFAULT=\nAGENT_ROLE_INTAKE=claude:repo:high\n", want: map[string]string{"AGENT_PROFILE": "alternate", "AGENT_TIER_DEFAULT": "", "AGENT_ROLE_INTAKE": "claude:repo:high"}},
		{name: "repository selects profile", file: profiles, env: "AGENT_PROFILE=alternate\n", want: map[string]string{"AGENT_PROFILE": "alternate", "AGENT_TIER_DEFAULT": "codex:alternate:high"}},
		{name: "missing selected profile", file: profiles, env: "AGENT_PROFILE=missing\n", want: map[string]string{"AGENT_PROFILE": "missing"}},
		{name: "no selection", file: "[profile.daily]\nAGENT_TIER_DEFAULT='codex:daily:low'\n", want: map[string]string{}},
		{name: "unknown key in unselected profile", file: profiles + "SECRET='hidden'\n", wantErr: "SECRET"},
		{name: "unknown top level", file: "unknown='hidden'\n" + profiles, wantErr: "unknown"},
		{name: "invalid syntax", file: "default = [", wantErr: "profiles.toml"},
		{name: "invalid role value", file: "[profile.daily]\nAGENT_TIER_DEFAULT='broken'\n", wantErr: "AGENT_TIER_DEFAULT"},
		{name: "fills tier chain", file: "default='daily'\n[profile.daily]\nAGENT_TIER_CHAIN='default strong max'\nAGENT_TIER_MAX='codex:max:high'\n", want: map[string]string{"AGENT_TIER_CHAIN": "default strong max", "AGENT_TIER_MAX": "codex:max:high"}},
		{name: "invalid chain tier value", file: "[profile.daily]\nAGENT_TIER_MAX='broken'\n", wantErr: "AGENT_TIER_MAX"},
		{name: "invalid chain name", file: "[profile.daily]\nAGENT_TIER_CHAIN='default Max!'\n", wantErr: "AGENT_TIER_CHAIN"},
		{name: "invalid escalation", file: "[profile.daily]\nAGENT_TIER_ESCALATE='codex:model:high'\n", wantErr: "AGENT_TIER_ESCALATE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			repo := t.TempDir()
			writeProfileTestFile(t, filepath.Join(repo, "scripts/agent-gates/agent-graph.env"), tc.env)
			if tc.file != "" {
				writeProfileTestFile(t, filepath.Join(home, ".config/orca-factory/profiles.toml"), tc.file)
			}
			got, err := LoadRepository(repo)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error=%v, want %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Env, tc.want) {
				t.Fatalf("env=%v, want %v", got.Env, tc.want)
			}
		})
	}
}

func writeProfileTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestProfilesReloadWithoutRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	path := filepath.Join(home, ".config/orca-factory/profiles.toml")
	apply := func(want string) {
		t.Helper()
		env := map[string]string{}
		if _, _, err := ApplyProfile(env); err != nil {
			t.Fatalf("ApplyProfile failed: %v", err)
		}
		if want == "" {
			if value, ok := env["AGENT_TIER_DEFAULT"]; ok {
				t.Fatalf("AGENT_TIER_DEFAULT = %q, want absent", value)
			}
			return
		}
		if got := env["AGENT_TIER_DEFAULT"]; got != want {
			t.Fatalf("AGENT_TIER_DEFAULT = %q, want %q", got, want)
		}
	}

	writeProfileTestFile(t, path, "default='daily'\n[profile.daily]\nAGENT_TIER_DEFAULT='codex:a:low'\n")
	apply("codex:a:low")

	writeProfileTestFile(t, path, "default='daily'\n[profile.daily]\nAGENT_TIER_DEFAULT='codex:b:low'\n")
	apply("codex:b:low")

	invalidCases := []struct {
		body    string
		wantErr string
	}{
		{
			body:    "default = [",
			wantErr: "invalid profiles.toml",
		},
		{
			body:    "default='daily'\n[profile.daily]\nNOT_A_PROFILE_KEY='hidden-value'\n",
			wantErr: "profiles.toml: unknown key profile.daily.NOT_A_PROFILE_KEY",
		},
		{
			body:    "default='daily'\n[profile.daily]\nAGENT_TIER_DEFAULT='hidden-value'\n",
			wantErr: "profiles.toml: profile daily key AGENT_TIER_DEFAULT requires agent:model:effort",
		},
	}
	for _, tc := range invalidCases {
		writeProfileTestFile(t, path, tc.body)
		apply("codex:b:low")
		apply("codex:b:low")
	}

	writeProfileTestFile(t, path, "default='daily'\n[profile.daily]\nAGENT_TIER_DEFAULT='codex:c:high'\n")
	apply("codex:c:high")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	apply("")

	logText := logs.String()
	for _, tc := range invalidCases {
		if count := strings.Count(logText, tc.wantErr); count != 1 {
			t.Fatalf("log count for %q = %d, want 1\nlogs:\n%s", tc.wantErr, count, logText)
		}
	}
	lines := strings.Split(strings.TrimSuffix(logText, "\n"), "\n")
	if logText == "" || len(lines) != 3 {
		t.Fatalf("log lines = %d, want 3\nlogs:\n%s", len(lines), logText)
	}
	if strings.Contains(logText, "hidden-value") {
		t.Fatalf("logs leaked profile value:\n%s", logText)
	}
}

func TestMachineConfigRejectsInvalidProfiles(t *testing.T) {
	home := t.TempDir()
	writeProfileTestFile(t, filepath.Join(home, ".config/orca-factory/profiles.toml"), "[profile.unselected]\nAGENT_ROLE_REVIEWER_CMD='secret command'\n")
	_, err := Load(home)
	if err == nil || !strings.Contains(err.Error(), "AGENT_ROLE_REVIEWER_CMD") {
		t.Fatalf("invalid machine profiles accepted: %v", err)
	}
	if strings.Contains(err.Error(), "secret command") {
		t.Fatalf("error exposes profile value: %v", err)
	}
}

func TestAssignedKeysMatchParseEnv(t *testing.T) {
	data := "PLAIN=1\n  QUOTED='codex:repository:high' # comment\nexport EXPORTED=2\ndeclare -x DECLARED=3\n# COMMENTED=4\nsource /etc/profile\nunset PLAIN\n"
	env, err := ParseEnv(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	parsed := map[string]bool{}
	for key := range env {
		parsed[key] = true
	}
	if got := AssignedKeys([]byte(data)); !reflect.DeepEqual(got, parsed) {
		t.Fatalf("assigned=%v, ParseEnv keys=%v", got, parsed)
	}
}

func TestFallbackKeysParse(t *testing.T) {
	got, err := ParseFallback(" claude:claude-opus-5-5:max  codex:gpt-6-astra:xhigh ")
	want := []modelhealth.Ref{{Agent: "claude", Model: "claude-opus-5-5", Effort: "max"}, {Agent: "codex", Model: "gpt-6-astra", Effort: "xhigh"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseFallback = %+v, %v; want %+v", got, err, want)
	}
	if got, err := ParseFallback(""); err != nil || got != nil {
		t.Fatalf("empty fallback = %+v, %v", got, err)
	}
	if _, err := ParseFallback("codex:gpt-6-astra"); err == nil {
		t.Fatal("candidate without effort accepted")
	}
	if got, err := ParseFallback("codex::low"); err != nil || len(got) != 1 {
		t.Fatalf("default-model candidate = %+v, %v", got, err)
	}
	for _, invalid := range []string{"gpt-secret-model", "nosuch:gpt-secret-model:high"} {
		value := "codex:gpt-6-astra:high " + invalid
		_, err := ParseFallback(value)
		if invalid == "gpt-secret-model" && err == nil {
			t.Fatalf("invalid candidate %q accepted", invalid)
		}
		if err == nil {
			err = validFallback("AGENT_ROLE_REVIEWER", value)
		}
		if err == nil || strings.Contains(err.Error(), "gpt-secret-model") || strings.Contains(err.Error(), "nosuch") {
			t.Fatalf("fallback error for %q = %v, want an error without the configured value", invalid, err)
		}
	}
	for key, want := range map[string]bool{"AGENT_TIER_MAX_FALLBACK": true, "AGENT_ROLE_RESOLVER_TOP_FALLBACK": true, "AGENT_ROLE_INTAKE_FALLBACK": true, "GITHUB_TOKEN_FALLBACK": false, "AGENT_TIER_CHAIN_FALLBACK": false, "AGENT_TIER_MAX": false} {
		if IsFallbackKey(key) != want {
			t.Errorf("IsFallbackKey(%q) = %v, want %v", key, !want, want)
		}
	}
	if FallbackKey("AGENT_ROLE_RESOLVER_TOP") != "AGENT_ROLE_RESOLVER_TOP_FALLBACK" {
		t.Fatal("fallback key name changed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "orca-factory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	profiles := "[profile.daily]\nAGENT_TIER_DEFAULT_FALLBACK = \"codex:gpt-6.1-sol:high claude:claude-opus-5-5:high\"\nAGENT_ROLE_REVIEWER_FALLBACK = \"codex:gpt-6-astra:high\"\n"
	if err := os.WriteFile(filepath.Join(dir, "profiles.toml"), []byte(profiles), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readProfiles(filepath.Join(dir, "profiles.toml")); err != nil {
		t.Fatalf("profile fallback keys rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "profiles.toml"), []byte("[profile.daily]\nAGENT_ROLE_INTAKE_FALLBACK = \"codex:gpt-6-astra:high\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readProfiles(filepath.Join(dir, "profiles.toml")); err == nil {
		t.Fatal("non-claude intake fallback accepted")
	}
}

func TestProfileAcceptsAntigravityIntakeFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.toml")
	for value, accepted := range map[string]bool{
		"antigravity:gemini-4-neon-high:high claude:claude-sonnet-5-5:high": true,
		"codex:gpt-6-astra:high": false,
	} {
		if err := os.WriteFile(path, []byte("[profile.daily]\nAGENT_ROLE_INTAKE_FALLBACK = \""+value+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readProfiles(path); (err == nil) != accepted {
			t.Errorf("AGENT_ROLE_INTAKE_FALLBACK=%q: err=%v, want accepted=%v", value, err, accepted)
		}
	}
}

func TestProfileAcceptsCorrectionFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.toml")
	valid := "[profile.daily]\nAGENT_CORRECTION = \"claude:claude-opus-5-5:high\"\nAGENT_CORRECTION_FALLBACK = \"codex:gpt-6.2-astra:high claude:claude-sonnet-5-5:high\"\n"
	writeProfileTestFile(t, path, valid)
	if _, err := readProfiles(path); err != nil {
		t.Fatalf("correction fallback list rejected: %v", err)
	}
	for _, invalid := range []string{"AGENT_CORRECTION_FALLBACK = \"codex:gpt-6.2-astra:high broken\"", "AGENT_CORRECTION = \"broken\""} {
		writeProfileTestFile(t, path, "[profile.daily]\n"+invalid+"\n")
		if _, err := readProfiles(path); err == nil {
			t.Fatalf("invalid correction profile accepted: %s", invalid)
		}
	}
}

func TestProfileSuppliesFeishuBase(t *testing.T) {
	const (
		profileURL   = "https://example.feishu.cn/base/PROFILEBASE?table=tbl1"
		profileToken = "PROFILEBASE"
	)
	for _, tc := range []struct {
		name        string
		profileBase string
		repoEnv     string
		wantValue   string
		wantSource  string
		wantErr     bool
	}{
		{
			name:        "profile URL",
			profileBase: profileURL,
			repoEnv:     "AGENT_ISSUE_BACKEND=feishu\n",
			wantValue:   profileURL,
			wantSource:  "profile:daily",
		},
		{
			name:        "profile token",
			profileBase: profileToken,
			repoEnv:     "AGENT_ISSUE_BACKEND=feishu\n",
			wantValue:   profileToken,
			wantSource:  "profile:daily",
		},
		{
			name:        "repository overrides profile",
			profileBase: profileURL,
			repoEnv:     "AGENT_ISSUE_BACKEND=feishu\nAGENT_FEISHU_BASE=REPOBASE\n",
			wantValue:   "REPOBASE",
			wantSource:  "repository",
		},
		{
			name:        "repository empty blocks profile",
			profileBase: profileURL,
			repoEnv:     "AGENT_ISSUE_BACKEND=feishu\nAGENT_FEISHU_BASE=\n",
			wantValue:   "",
			wantSource:  "repository",
		},
		{
			name:        "invalid http URL",
			profileBase: "http://example.feishu.cn/base/SECRETBASE",
			repoEnv:     "AGENT_ISSUE_BACKEND=feishu\n",
			wantErr:     true,
		},
		{
			name:        "invalid wiki URL",
			profileBase: "https://example.feishu.cn/wiki/SECRETBASE",
			repoEnv:     "AGENT_ISSUE_BACKEND=feishu\n",
			wantErr:     true,
		},
		{
			name:        "empty profile base",
			profileBase: "",
			repoEnv:     "AGENT_ISSUE_BACKEND=feishu\n",
			wantErr:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			repo := t.TempDir()
			writeProfileTestFile(t, filepath.Join(repo, "scripts/agent-gates/agent-graph.env"), tc.repoEnv)
			writeProfileTestFile(t, filepath.Join(home, ".config/orca-factory/profiles.toml"),
				"default = \"daily\"\n[profile.daily]\nAGENT_FEISHU_BASE = '"+tc.profileBase+"'\n")
			got, err := LoadRepository(repo)
			if tc.wantErr {
				for label, gotErr := range map[string]error{"LoadRepository": err, "Load": func() error { _, e := Load(home); return e }()} {
					if gotErr == nil {
						t.Fatalf("%s accepted invalid AGENT_FEISHU_BASE", label)
					}
					msg := gotErr.Error()
					if !strings.Contains(msg, "AGENT_FEISHU_BASE") || strings.Contains(msg, "SECRETBASE") || strings.Contains(msg, "unknown key") {
						t.Fatalf("%s error = %q, want AGENT_FEISHU_BASE without SECRETBASE or unknown key", label, msg)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Env["AGENT_FEISHU_BASE"] != tc.wantValue {
				t.Fatalf("Env[AGENT_FEISHU_BASE] = %q, want %q", got.Env["AGENT_FEISHU_BASE"], tc.wantValue)
			}
			if got.Sources["AGENT_FEISHU_BASE"] != tc.wantSource {
				t.Fatalf("Sources[AGENT_FEISHU_BASE] = %q, want %q", got.Sources["AGENT_FEISHU_BASE"], tc.wantSource)
			}
		})
	}
}

func TestProfileSuppliesResolverTop(t *testing.T) {
	const profile = "default = \"daily\"\n[profile.daily]\nAGENT_ROLE_RESOLVER_TOP = 'codex:top-model:max'\n"
	for _, tc := range []struct {
		name       string
		repoEnv    string
		wantValue  string
		wantSource string
	}{
		{
			name:       "fills absent top resolver",
			repoEnv:    "",
			wantValue:  "codex:top-model:max",
			wantSource: "profile:daily",
		},
		{
			name:       "repository wins",
			repoEnv:    "AGENT_ROLE_RESOLVER_TOP=claude:repo-model:high\n",
			wantValue:  "claude:repo-model:high",
			wantSource: "repository",
		},
		{
			name:       "repository empty blocks profile",
			repoEnv:    "AGENT_ROLE_RESOLVER_TOP=\n",
			wantValue:  "",
			wantSource: "repository",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			repo := t.TempDir()
			writeProfileTestFile(t, filepath.Join(repo, "scripts/agent-gates/agent-graph.env"), tc.repoEnv)
			writeProfileTestFile(t, filepath.Join(home, ".config/orca-factory/profiles.toml"), profile)
			got, err := LoadRepository(repo)
			if err != nil {
				t.Fatal(err)
			}
			if got.Env["AGENT_ROLE_RESOLVER_TOP"] != tc.wantValue {
				t.Fatalf("Env[AGENT_ROLE_RESOLVER_TOP] = %q, want %q", got.Env["AGENT_ROLE_RESOLVER_TOP"], tc.wantValue)
			}
			if got.Sources["AGENT_ROLE_RESOLVER_TOP"] != tc.wantSource {
				t.Fatalf("Sources[AGENT_ROLE_RESOLVER_TOP] = %q, want %q", got.Sources["AGENT_ROLE_RESOLVER_TOP"], tc.wantSource)
			}
		})
	}

	t.Run("invalid value in unselected profile", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeProfileTestFile(t, filepath.Join(home, ".config/orca-factory/profiles.toml"),
			"[profile.unselected]\nAGENT_ROLE_RESOLVER_TOP = 'codex:SECRETMODEL'\n")
		_, err := Load(home)
		if err == nil {
			t.Fatal("Load accepted invalid AGENT_ROLE_RESOLVER_TOP")
		}
		msg := err.Error()
		if !strings.Contains(msg, "AGENT_ROLE_RESOLVER_TOP requires agent:model:effort") || strings.Contains(msg, "SECRETMODEL") {
			t.Fatalf("Load error = %q, want AGENT_ROLE_RESOLVER_TOP requires agent:model:effort without SECRETMODEL", msg)
		}
	})
}
