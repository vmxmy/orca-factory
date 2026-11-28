package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/agentcli"
)

func TestConfigContractListsEveryRoleAndRoutingKey(t *testing.T) {
	contract, err := os.ReadFile(filepath.Join("..", "..", "CONTRACTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(contract), "\n## driver config 快照\n")
	if !found {
		t.Fatal("CONTRACTS.md lacks the driver config section")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	if !strings.Contains(section, "`driver-config-v1`") {
		t.Fatal("driver config section lacks driver-config-v1")
	}
	for _, role := range configRoles {
		t.Run("role/"+role.role, func(t *testing.T) {
			if !strings.Contains(section, "`"+role.role+"`") {
				t.Errorf("driver-config-v1 contract lacks role %q", role.role)
			}
		})
	}
	for _, routing := range configRouting {
		t.Run("routing/"+routing.key, func(t *testing.T) {
			if !strings.Contains(section, "`"+routing.key+"`") {
				t.Errorf("driver-config-v1 contract lacks routing key %q", routing.key)
			}
		})
	}
}

// TestDriverConfigShowsEffectiveValuesWithoutSecrets runs `config --json` on
// a machine whose only eligible repository is the factory itself, with a
// driver.env holding credentials and a service the test cannot reach.
func TestDriverConfigShowsEffectiveValuesWithoutSecrets(t *testing.T) {
	for _, withProfile := range []bool{false, true} {
		name := "repository"
		if withProfile {
			name = "profile"
		}
		t.Run(name, func(t *testing.T) { testConfigSnapshot(t, withProfile) })
	}
}

func testConfigSnapshot(t *testing.T, withProfile bool) {
	const appSecret = "fake-app-secret-7f3a"
	const envSecret = "fake-driverenv-token-91c2"
	const proxyPassword = "fake-proxy-pass-55d0"
	f := newOnboardFixture(t)
	ledger, server := newWizardFeishuServer(t)
	ledger.rows = []feishuFakeRow{{id: "rec1", cells: map[string]any{
		"名称": "orca-factory", "仓库远端": "github.com/vmxmy/orca-factory", "编号前缀": "OF", "启用": true,
	}}}
	t.Setenv("AGENT_FEISHU_ENDPOINT", server.URL)
	t.Setenv("AGENT_FEISHU_APP_ID", "test-app")
	t.Setenv("AGENT_FEISHU_APP_SECRET", appSecret)
	t.Setenv("AGENT_ORCA_BIN", fakeOrcaRepoList(t, f.factory, "github.com/vmxmy/orca-factory"))
	writeExecutable(t, filepath.Join(f.factory, "bin", "orca-factory"), "#!/bin/sh\nexit 0\n")
	bin := t.TempDir()
	writeExecutable(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\nexit 1\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	writeTestFile(t, filepath.Join(f.home, ".config/orca-factory/driver.toml"),
		"factory_root = \""+f.factory+"\"\nmax_in_flight = 3\n[scheduler]\npause_fraction = 0.1\nresume_fraction = 0.2\n")
	writeTestFile(t, filepath.Join(f.home, ".config/orca-factory/driver.env"),
		"AGENT_FEISHU_APP_SECRET="+envSecret+"\nAGENT_MODEL_PROXY_URL=http://operator:"+proxyPassword+"@127.0.0.1:7890\nAGENT_EMPTY=\n")
	writeTestFile(t, filepath.Join(f.factory, "scripts/agent-gates/agent-graph.env"), strings.Join([]string{
		"AGENT_ISSUE_BACKEND=feishu",
		"AGENT_FEISHU_BASE=BASE_TOKEN",
		"AGENT_FEISHU_PROJECT=github.com/vmxmy/orca-factory",
		"AGENT_TIER_DEFAULT='codex::low'",
		"AGENT_TIER_STRONG='claude:claude-opus-5-5:high'",
		"AGENT_ROLE_INTAKE='codex:gpt-6.1-sol:high'",
		"AGENT_ROLE_RESOLVER_TOP='codex:gpt-6.2-astra:max'",
		"AGENT_MODE=auto",
		"AGENT_DEPLOY_WORKFLOW='Deploy to Cloudflare'",
		"AGENT_ROLE_REVIEWER_CMD='env -u ORCA_PANE_KEY AGENT_X=1 /usr/local/bin/codex exec -m gpt-6-astra -c model_reasoning_effort=xhigh --sandbox read-only -'",
		"",
	}, "\n"))

	if withProfile {
		writeTestFile(t, filepath.Join(f.home, ".config/orca-factory/profiles.toml"),
			"default='daily'\n[profile.daily]\nAGENT_TIER_DEFAULT='codex:profile:high'\nAGENT_ROLE_RESOLVER='codex:resolver:high'\nAGENT_TIER_ESCALATE='1'\n")
		writeTestFile(t, filepath.Join(f.state, "gear.json"), fmt.Sprintf(
			`{"github.com/vmxmy/orca-factory":{"path":%q,"mode":"manual","operator":"tester","reason":"pause","updatedAt":"2026-11-19T00:00:00Z"}}`, f.factory))
	}

	var code int
	out := captureStdout(t, func() { code = run([]string{"config", "--json"}) })
	if code != 0 {
		t.Fatalf("exit=%d, want 0\noutput=%s", code, out)
	}
	for _, secret := range []string{appSecret, envSecret, proxyPassword} {
		if strings.Contains(string(out), secret) {
			t.Fatalf("output leaks %q:\n%s", secret, out)
		}
	}
	type entry struct {
		Key    string  `json:"key"`
		Value  *string `json:"value"`
		Source string  `json:"source"`
		Set    bool    `json:"set"`
		Secret bool    `json:"secret"`
	}
	type role struct{ Role, Agent, Model, Effort, Key, Raw, Source string }
	var snapshot struct {
		Schema string `json:"schema"`
		Repos  []struct {
			Name    string  `json:"name"`
			Profile string  `json:"profile"`
			Roles   []role  `json:"roles"`
			Routing []entry `json:"routing"`
		} `json:"repos"`
		Scheduler   []entry  `json:"scheduler"`
		Environment []entry  `json:"environment"`
		Problems    []string `json:"problems"`
	}
	if err := json.Unmarshal(out, &snapshot); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	if snapshot.Schema != "driver-config-v1" {
		t.Fatalf("schema=%q", snapshot.Schema)
	}

	secretEntry := entry{Key: "AGENT_FEISHU_APP_SECRET", Source: "driver.env", Set: true, Secret: true}
	found := false
	for _, e := range snapshot.Environment {
		if e.Key == secretEntry.Key && e.Source == "driver.env" {
			found = e == secretEntry
		}
	}
	if !found {
		t.Fatalf("environment lacks %+v without a value: %+v", secretEntry, snapshot.Environment)
	}

	if len(snapshot.Scheduler) != 8 {
		t.Fatalf("scheduler has %d keys, want 8: %+v", len(snapshot.Scheduler), snapshot.Scheduler)
	}
	scheduler := map[string]entry{}
	for _, e := range snapshot.Scheduler {
		scheduler[e.Key] = e
	}
	for key, want := range map[string][2]string{
		"max_in_flight":                {"3", "driver.toml"},
		"token_bucket.capacity":        {"4", "default"},
		"scheduler.unregistered_grace": {"3m", "default"},
	} {
		got := scheduler[key]
		if got.Value == nil || *got.Value != want[0] || got.Source != want[1] {
			t.Fatalf("scheduler %s=%+v, want value %q source %q", key, got, want[0], want[1])
		}
	}

	if len(snapshot.Repos) != 1 || snapshot.Repos[0].Name != "orca-factory" {
		t.Fatalf("repos=%+v, want only orca-factory", snapshot.Repos)
	}
	routing := map[string]entry{}
	for _, e := range snapshot.Repos[0].Routing {
		routing[e.Key] = e
	}
	wantMode, wantSource := "auto", "agent-graph.env"
	if withProfile {
		wantMode, wantSource = "manual", "override"
	}
	if got := routing["AGENT_MODE"]; got.Value == nil || *got.Value != wantMode || got.Source != wantSource || !got.Set {
		t.Fatalf("AGENT_MODE=%+v, want %s %s", got, wantMode, wantSource)
	}
	for key, want := range map[string]entry{
		"AGENT_DEPLOY_WORKFLOW": {Key: "AGENT_DEPLOY_WORKFLOW", Value: routing["AGENT_DEPLOY_WORKFLOW"].Value, Source: "agent-graph.env", Set: true},
		"AGENT_SMOKE_CMD":       {Key: "AGENT_SMOKE_CMD", Value: routing["AGENT_SMOKE_CMD"].Value, Source: "default"},
		"AGENT_SELF_DEPLOY":     {Key: "AGENT_SELF_DEPLOY", Value: routing["AGENT_SELF_DEPLOY"].Value, Source: "default"},
	} {
		if got := routing[key]; got != want {
			t.Fatalf("routing %s=%+v, want %+v", key, got, want)
		}
	}
	if v := routing["AGENT_DEPLOY_WORKFLOW"].Value; v == nil || *v != "Deploy to Cloudflare" {
		t.Fatalf("deploy workflow value: %+v", routing["AGENT_DEPLOY_WORKFLOW"])
	}
	if withProfile && snapshot.Repos[0].Profile != "daily" {
		t.Fatalf("profile=%q, want daily", snapshot.Repos[0].Profile)
	}
	if got := routing["AGENT_TIER_CHAIN"]; got.Value == nil || *got.Value != "default strong" || got.Source != "default" || !got.Set {
		t.Fatalf("tier chain=%+v", got)
	}
	if got := routing["AGENT_TIER_ESCALATE"]; withProfile && (got.Source != "profile:daily" || got.Value == nil || *got.Value != "1") {
		t.Fatalf("escalation=%+v", got)
	}

	wantRoles := []role{
		{"worker_default", "codex", "", "", "AGENT_TIER_DEFAULT", "codex::low", "repository"},
		{"worker_strong", "claude", "claude-opus-5-5", "high", "AGENT_TIER_STRONG", "claude:claude-opus-5-5:high", "repository"},
		{"reviewer", "codex", "gpt-6-astra", "xhigh", "AGENT_ROLE_REVIEWER_CMD", "env -u ORCA_PANE_KEY AGENT_X=1 /usr/local/bin/codex exec -m gpt-6-astra -c model_reasoning_effort=xhigh --sandbox read-only -", "repository"},
		{"resolver", "claude", "claude-opus-5-5", "high", "AGENT_TIER_STRONG", "claude:claude-opus-5-5:high", "repository"},
		{"resolver_top", "codex", "gpt-6.2-astra", "max", "AGENT_ROLE_RESOLVER_TOP", "codex:gpt-6.2-astra:max", "repository"},
		{"intake", "codex", "gpt-6.1-sol", "high", "AGENT_ROLE_INTAKE", "codex:gpt-6.1-sol:high", "repository"},
		{"correction", "claude", "claude-opus-5-5", "high", "AGENT_TIER_STRONG", "claude:claude-opus-5-5:high", "repository"},
	}
	if withProfile {
		wantRoles[3] = role{"resolver", "codex", "resolver", "high", "AGENT_ROLE_RESOLVER", "codex:resolver:high", "profile:daily"}
	}
	if got := snapshot.Repos[0].Roles; len(got) != len(wantRoles) {
		t.Fatalf("roles=%+v, want %+v", got, wantRoles)
	}
	for i, want := range wantRoles {
		if got := snapshot.Repos[0].Roles[i]; got != want {
			t.Fatalf("roles[%d]=%+v, want %+v", i, got, want)
		}
	}

	problems := strings.Join(snapshot.Problems, "\n")
	for _, want := range []string{"scheduler.resume_fraction", "scheduler.pause_fraction", "服务", "OF 的需求助手档位不是 claude"} {
		if !strings.Contains(problems, want) {
			t.Fatalf("problems=%q, want %q", snapshot.Problems, want)
		}
	}
}

func TestRepositoryRolesWithoutSourcesKeepsReviewerCommand(t *testing.T) {
	command := "env -u ORCA_PANE_KEY -u ORCA_AGENT_HOOK_PORT -u ORCA_AGENT_HOOK_TOKEN codex exec -m gpt-6-astra -c model_reasoning_effort=high --sandbox read-only -"
	roles := repositoryRoles(map[string]string{"AGENT_ROLE_REVIEWER_CMD": command}, nil)
	want := configRole{Role: "reviewer", Agent: "codex", Model: "gpt-6-astra", Effort: "high", Key: "AGENT_ROLE_REVIEWER_CMD", Raw: command, Source: "repository"}
	if len(roles) == 0 || roles[0] != want {
		t.Fatalf("roles=%+v, want first %+v", roles, want)
	}
}

func TestRepositoryFallbacksListEveryFallbackKey(t *testing.T) {
	env := map[string]string{
		"AGENT_TIER_STRONG":                "claude:claude-opus-5-5:high",
		"AGENT_TIER_STRONG_FALLBACK":       "codex:gpt-6.1-sol:xhigh",
		"AGENT_TIER_MAX_FALLBACK":          "codex:gpt-6.1-sol:max",
		"AGENT_ROLE_RESOLVER_TOP_FALLBACK": " claude:claude-opus-5-5:max  codex:gpt-6-astra:xhigh ",
		"AGENT_ROLE_INTAKE_FALLBACK":       "claude:claude-sonnet-5-5:high",
		"GITHUB_TOKEN_FALLBACK":            "fake-token-not-a-model",
	}
	got := repositoryFallbacks(env, map[string]string{"AGENT_TIER_MAX_FALLBACK": "profile:daily"})
	want := []string{
		"AGENT_ROLE_INTAKE_FALLBACK=claude:claude-sonnet-5-5:high@agent-graph.env",
		"AGENT_ROLE_RESOLVER_TOP_FALLBACK=claude:claude-opus-5-5:max codex:gpt-6-astra:xhigh@agent-graph.env",
		"AGENT_TIER_MAX_FALLBACK=codex:gpt-6.1-sol:max@profile:daily",
		"AGENT_TIER_STRONG_FALLBACK=codex:gpt-6.1-sol:xhigh@agent-graph.env",
	}
	lines := []string{}
	for _, entry := range got {
		lines = append(lines, entry.Key+"="+*entry.Value+"@"+entry.Source)
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("fallbacks=%q, want %q", lines, want)
	}
}

// TestGearRecordingIsEmbeddedInPluginSample keeps the ziikoo-driver plugin's
// gear samples identical to the recorded `config --json` before and after
// `gear set <repo> manual`, and after that with a machine profile selected; the
// plugin test runner cannot read files outside its own directory.
func TestGearRecordingIsEmbeddedInPluginSample(t *testing.T) {
	recorded, err := os.ReadFile(filepath.Join("..", "..", "testdata", "recorded", "driver-config-json-gear.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	sample, err := os.ReadFile(filepath.Join("..", "..", "..", ".claude", "skills", "ziikoo-driver", "test", "sample-config.ts"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
	wants := []struct {
		mode, source, constant string
		profiled               bool
	}{
		{"auto", "agent-graph.env", "RECORDED_GEAR_CONFIG", false},
		{"manual", "override", "RECORDED_GEAR_MANUAL_CONFIG", false},
		{"manual", "override", "RECORDED_GEAR_PROFILE_CONFIG", true},
	}
	if len(lines) != len(wants) {
		t.Fatalf("recording has %d lines, want %d", len(lines), len(wants))
	}
	for i, want := range wants {
		var snapshot struct {
			Schema string `json:"schema"`
			Repos  []struct {
				Name    string `json:"name"`
				Roles   []struct{ Role string }
				Routing []struct {
					Key    string `json:"key"`
					Value  string `json:"value"`
					Source string `json:"source"`
				} `json:"routing"`
			} `json:"repos"`
		}
		if err := json.Unmarshal([]byte(lines[i]), &snapshot); err != nil {
			t.Fatalf("line %d: %v", i+1, err)
		}
		if snapshot.Schema != "driver-config-v1" || len(snapshot.Repos) == 0 || snapshot.Repos[0].Name != "orca-factory" {
			t.Fatalf("line %d: schema=%q repos=%d, want driver-config-v1 with orca-factory first", i+1, snapshot.Schema, len(snapshot.Repos))
		}
		repo := snapshot.Repos[0]
		mode := false
		for _, entry := range repo.Routing {
			mode = mode || entry.Key == "AGENT_MODE" && entry.Value == want.mode && entry.Source == want.source
		}
		if !mode {
			t.Fatalf("line %d: AGENT_MODE is not %s from %s: %+v", i+1, want.mode, want.source, repo.Routing)
		}
		top := false
		for _, role := range repo.Roles {
			top = top || role.Role == "resolver_top"
		}
		if !top {
			t.Fatalf("line %d: roles lack resolver_top: %+v", i+1, repo.Roles)
		}
		profiled := false
		for _, other := range snapshot.Repos {
			for _, entry := range other.Routing {
				profiled = profiled || strings.HasPrefix(entry.Source, "profile:")
			}
		}
		if profiled != want.profiled {
			t.Fatalf("line %d: routing has a profile source = %v, want %v", i+1, profiled, want.profiled)
		}
		if embedded := "export const " + want.constant + ": string = String.raw`" + lines[i] + "`"; !strings.Contains(string(sample), embedded) {
			t.Errorf("sample-config.ts does not embed recording line %d as %s", i+1, want.constant)
		}
	}
}

func TestResolverTopPrecedesCorrectionWithoutIntake(t *testing.T) {
	roles := configRepositoryRoles(map[string]string{"AGENT_TIER_DEFAULT": "codex::low"}, nil)
	var order []string
	for _, role := range withResolverTop(roles, "codex:gpt-6.2-astra:max") {
		order = append(order, role.Role)
	}
	if got, want := strings.Join(order, " "), "worker_default resolver resolver_top correction"; got != want {
		t.Fatalf("roles=%q, want %q", got, want)
	}
}

// TestCorrectionRecordingIsEmbeddedInPluginSample keeps the ziikoo-driver
// plugin's RECORDED_CORRECTION_CONFIG identical to the recorded `config --json`
// whose every repository lists correction right after intake.
func TestCorrectionRecordingIsEmbeddedInPluginSample(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "recorded", "driver-config-json-correction.json"))
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Repos []struct {
			Name  string
			Roles []struct{ Role string }
		}
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Repos) == 0 {
		t.Fatal("recording has no repositories")
	}
	for _, repo := range snapshot.Repos {
		roles := make([]string, 0, len(repo.Roles))
		for _, role := range repo.Roles {
			roles = append(roles, role.Role)
		}
		if !strings.HasSuffix(strings.Join(roles, " "), "intake correction") {
			t.Fatalf("%s roles=%q, want intake then correction last", repo.Name, roles)
		}
	}
	sample, err := os.ReadFile(filepath.Join("..", "..", "..", ".claude", "skills", "ziikoo-driver", "test", "sample-recorded.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sample), "RECORDED_CORRECTION_CONFIG: string = String.raw`"+strings.TrimSpace(string(raw))+"`") {
		t.Fatal("panel RECORDED_CORRECTION_CONFIG differs from driver-config-json-correction.json")
	}
}

func TestConfigListsRegisteredAgentTools(t *testing.T) {
	t.Cleanup(func() { agentcli.Configure(nil) })
	f := newOnboardFixture(t)
	ledger, server := newWizardFeishuServer(t)
	ledger.rows = []feishuFakeRow{{id: "rec1", cells: map[string]any{
		"名称": "orca-factory", "仓库远端": "github.com/vmxmy/orca-factory", "编号前缀": "OF", "启用": true,
	}}}
	t.Setenv("AGENT_FEISHU_ENDPOINT", server.URL)
	t.Setenv("AGENT_FEISHU_APP_ID", "test-app")
	t.Setenv("AGENT_FEISHU_APP_SECRET", "test-secret")
	writeTestFile(t, filepath.Join(f.home, ".config/orca-factory/driver.toml"),
		"factory_root = \""+f.factory+"\"\n[agents.zz-agent]\nbinary = \"agy-test\"\n")
	serviceBin := t.TempDir()
	writeExecutable(t, filepath.Join(serviceBin, "agy-test"), "exit 0\n")
	service := exec.Command("sleep", "60")
	service.Env = []string{"PATH=" + serviceBin}
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Process.Kill(); _ = service.Wait() })
	bin := t.TempDir()
	writeExecutable(t, filepath.Join(bin, "systemctl"), fmt.Sprintf("echo %d\n", service.Process.Pid))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	snapshot := readConfigSnapshot(context.Background(), time.Now())
	var entries []configEntry
	for _, e := range snapshot.Environment {
		if e.Source == sourceService {
			entries = append(entries, e)
		}
	}
	if len(entries) < len(configServiceKeys) {
		t.Fatalf("service entries=%+v, problems=%q", entries, snapshot.Problems)
	}
	tools := entries[len(configServiceKeys):]
	keys := []string{}
	for _, e := range tools {
		keys = append(keys, e.Key)
	}
	if want := "go gh git jq claude codex agy-test"; strings.Join(keys, " ") != want {
		t.Fatalf("tools=%q, want %q", keys, want)
	}
	if last := tools[len(tools)-1]; !last.Set || last.Value == nil || *last.Value != filepath.Join(serviceBin, "agy-test") {
		t.Fatalf("agy-test entry=%+v, want resolved in service PATH", last)
	}
}
