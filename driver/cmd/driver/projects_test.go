package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
	"github.com/vmxmy/orca-factory/driver/internal/projects"
)

func TestProjectsUsageError(t *testing.T) {
	if code := runProjects(nil); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if code := runProjects([]string{"--bogus"}); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

// fakeOrcaRepoList writes a stub orca binary that answers `repo list --json`
// with one repository, and returns its path for AGENT_ORCA_BIN.
func fakeOrcaRepoList(t *testing.T, path, canonicalKey string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "orca")
	body := `{"id":"3b3ee508-1f2b-4b8e-9b5a-6fbb2c5b8a3b","ok":true,"result":{"repos":[{"path":"` + path + `","gitRemoteIdentity":{"canonicalKey":"` + canonicalKey + `"}}]}}`
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho '"+body+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// Without a configured factory_root, discoverProjects rejects every
// discovered repository for that reason alone (OF-42).
func TestDiscoverProjectsFactoryRootUnconfigured(t *testing.T) {
	t.Setenv("AGENT_ORCA_BIN", fakeOrcaRepoList(t, "/repo/orca-factory", "github.com/vmxmy/orca-factory"))
	result, _, err := discoverProjects(context.Background(), config.Config{}, &orca.Client{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Eligible) != 0 || len(result.Rejected) != 1 || result.Rejected[0].Reason != projects.ReasonFactoryRootUnconfigured {
		t.Fatalf("result=%+v, want one rejection for ReasonFactoryRootUnconfigured", result)
	}
}

// TestProjectsCommandJSON drives the `projects --json` command end to end
// against a fake Orca binary, with no factory_root configured.
func TestProjectsCommandJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_ORCA_BIN", fakeOrcaRepoList(t, "/repo/orca-factory", "github.com/vmxmy/orca-factory"))
	stdout := captureStdout(t, func() {
		if code := runProjects([]string{"--json"}); code != 0 {
			t.Fatalf("exit code = %d", code)
		}
	})
	var result projects.Result
	if err := json.Unmarshal(stdout, &result); err != nil {
		t.Fatalf("invalid JSON %s: %v", stdout, err)
	}
	if len(result.Eligible) != 0 || len(result.Rejected) != 1 || result.Rejected[0].Reason != projects.ReasonFactoryRootUnconfigured {
		t.Fatalf("result=%+v", result)
	}
}

func TestDiscoverCoreModifiedReason(t *testing.T) {
	const remote = "github.com/example/modified"
	cases := []struct {
		name         string
		checkOut     string
		recorded     string
		reasonJSON   string
		doctorReason string
	}{
		{
			name: "core files edited",
			checkOut: strings.Join([]string{
				"check: ok       install.sh",
				"check: BEHIND   roles/onboard.md",
				"check: DIFFERS  gate.sh",
				"check: OVERRIDDEN constitution/workflow.md (shared clause must match core; put project rules in constitution/local-*.md)",
			}, "\n") + "\n",
			reasonJSON:   `"Reason":"core 副本被本地修改","CoreModified":["gate.sh","constitution/workflow.md"]`,
			doctorReason: "core_modified: gate.sh, constitution/workflow.md",
		},
		{
			name: "retired file edited",
			checkOut: strings.Join([]string{
				"check: DIFFERS  gate.sh",
				"check: DIFFERS  linear-precheck.sh (retired from core, locally modified; remove it by hand)",
			}, "\n") + "\n",
			reasonJSON:   `"Reason":"check 失败"`,
			doctorReason: "config_invalid",
		},
		{
			name: "placeholder left",
			checkOut: strings.Join([]string{
				"check: DIFFERS  gate.sh",
				"check: project file still has {{placeholders}}: agent-graph.env",
			}, "\n") + "\n",
			reasonJSON:   `"Reason":"check 失败"`,
			doctorReason: "config_invalid",
		},
		{
			name:         "no finding",
			checkOut:     "",
			reasonJSON:   `"Reason":"check 失败"`,
			doctorReason: "config_invalid",
		},
		// Recorded 2026-12-09 with `bin/orca-factory check --ref origin/main <temp clone>`:
		// a clone of factory 6d13f51 with local edits to gate.sh and
		// constitution/workflow.md committed and origin/main pointed at that
		// commit; steps in driver/CONTRACTS.md, external contracts table (OF-770 row).
		{
			name:         "recorded check output",
			recorded:     "orca-factory-check-core-modified",
			reasonJSON:   `"Reason":"core 副本被本地修改","CoreModified":["constitution/workflow.md","gate.sh"]`,
			doctorReason: "core_modified: constitution/workflow.md, gate.sh",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			factory := t.TempDir()
			repo := t.TempDir()

			cfgDir := filepath.Join(home, ".config", "orca-factory")
			if err := os.MkdirAll(cfgDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "driver.toml"), []byte(fmt.Sprintf("factory_root = %q\n", factory)), 0o600); err != nil {
				t.Fatal(err)
			}

			binDir := filepath.Join(factory, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			var script string
			if tc.recorded != "" {
				script = fmt.Sprintf("#!/bin/sh\ncat %q\nexit \"$(cat %q)\"\n",
					recordedPath(t, tc.recorded+".stdout"), recordedPath(t, tc.recorded+".exit"))
			} else {
				outFile := filepath.Join(factory, "check.out")
				if err := os.WriteFile(outFile, []byte(tc.checkOut), 0o600); err != nil {
					t.Fatal(err)
				}
				script = fmt.Sprintf("#!/bin/sh\ncat %q\nexit 1\n", outFile)
			}
			if err := os.WriteFile(filepath.Join(binDir, "orca-factory"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			gatesDir := filepath.Join(repo, "scripts", "agent-gates")
			if err := os.MkdirAll(gatesDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(gatesDir, "agent-graph.env"), []byte("AGENT_ISSUE_BACKEND=feishu\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", home)
			t.Setenv("AGENT_ORCA_BIN", fakeOrcaRepoList(t, repo, remote))

			stdout := captureStdout(t, func() {
				if code := runProjects([]string{"--json"}); code != 0 {
					t.Fatalf("exit code = %d, want 0", code)
				}
			})

			want := fmt.Sprintf(`{"Eligible":null,"Rejected":[{"Path":%q,"Remote":%q,%s}]}`+"\n", repo, remote, tc.reasonJSON)
			if string(stdout) != want {
				t.Fatalf("stdout =\n%s\nwant =\n%s", string(stdout), want)
			}

			var result projects.Result
			if err := json.Unmarshal(stdout, &result); err != nil {
				t.Fatalf("invalid JSON %s: %v", stdout, err)
			}
			if got := unloadedRepositories(result.Rejected, []issues.LedgerProject{{Remote: remote, Enabled: true}}); len(got) != 1 {
				t.Fatalf("enabled ledger unloadedRepositories = %+v, want 1", got)
			}
			if got := unloadedRepositories(result.Rejected, []issues.LedgerProject{{Remote: remote, Enabled: false}}); len(got) != 0 {
				t.Fatalf("disabled ledger unloadedRepositories = %+v, want 0", got)
			}

			probe := modelFixtureProbe(time.Date(2026, 11, 19, 2, 0, 0, 0, time.UTC), t.TempDir())
			got := probe.checkModels(context.Background(), nil, unloadedRepositories(result.Rejected, nil))
			if got.Status != healthFail {
				t.Fatalf("checkModels status = %q, want %q (%+v)", got.Status, healthFail, got)
			}
			assertDoctorModel(t, got.Details.([]doctorModelStatus), remote, "profile", "::", "unknown", tc.doctorReason)
		})
	}
}

func captureStdout(t *testing.T, run func()) []byte {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = original }()
	run()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
