package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/maintenance"
	"github.com/vmxmy/orca-factory/driver/internal/resolver"
	"github.com/vmxmy/orca-factory/driver/internal/runx"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

// unrelatedDoctorFails is what doctor reports right after a long drain: these
// fails are not caused by the deployment and must not roll it back.
const unrelatedDoctorFails = `{"checks":{"version":{"status":"warn","reason":"running differs from origin/main"},"maintenance":{"status":"fail","reason":"draining over 60 minutes"},"sync_prs":{"status":"fail","reason":"sync PR open over 24 hours"},"credentials":{"status":"fail","reason":"gh token unreadable"}},"errors":[]}`

// selfDeployHost stands in for go, systemctl, systemd-run, git worktree, the
// installed driver binary and the smoke command; every other git call runs
// for real. kill names the command during which serve is killed.
type selfDeployHost struct {
	driver                   string
	builds, restarts, smokes int
	guardStops               []string
	guard                    []string
	guardErr                 error
	smokeOut                 []byte
	smokeErr                 error
	gateway                  string
	kill                     string
	cancel                   context.CancelFunc
	build                    func() error
}

func (h *selfDeployHost) killed(step string) bool {
	if h.kill != step {
		return false
	}
	h.kill = ""
	h.cancel()
	return true
}

func (h *selfDeployHost) run(ctx context.Context, s runx.Spec) ([]byte, error) {
	switch {
	case s.Path == "go":
		if h.killed("go") {
			return nil, context.Canceled
		}
		h.builds++
		if h.build != nil {
			if err := h.build(); err != nil {
				return nil, err
			}
		}
		out := s.Args[slices.Index(s.Args, "-o")+1]
		ldflags := s.Args[slices.Index(s.Args, "-ldflags")+1]
		return nil, os.WriteFile(out, fakeDriver(strings.TrimPrefix(ldflags, "-X main.version=")), 0700)
	case s.Path == "systemd-run":
		h.guard = s.Args
		return nil, h.guardErr
	case s.Path == "systemctl" && slices.Contains(s.Args, "show") && slices.Contains(s.Args, "orca-factory-feishu-gateway"):
		return []byte(h.gateway), nil
	case s.Path == "systemctl" && slices.Contains(s.Args, "show"):
		return fmt.Appendf(nil, "MainPID=%d\nActiveState=active\n", os.Getpid()), nil
	case s.Path == "systemctl" && slices.Contains(s.Args, "stop"):
		h.guardStops = append(h.guardStops, s.Args[slices.Index(s.Args, "stop")+1:]...)
		return nil, nil
	case s.Path == "systemctl":
		if !slices.Contains(s.Args, "--no-block") || !slices.Contains(s.Args, "orca-factory-driver") {
			return nil, errors.New("restart must not wait for its own stop")
		}
		if h.killed("restart") {
			return nil, context.Canceled
		}
		h.restarts++
		return nil, nil
	case s.Path == h.driver:
		installed, err := os.ReadFile(h.driver)
		return []byte("orca-factory-driver " + driverVersion(installed) + "\n"), err
	case s.Path == "bash":
		if h.killed("smoke") {
			return nil, context.Canceled
		}
		h.smokes++
		return h.smokeOut, h.smokeErr
	case s.Path == "git" && len(s.Args) > 1 && s.Args[0] == "worktree" && s.Args[1] == "add":
		return nil, os.MkdirAll(filepath.Join(s.Args[len(s.Args)-2], "driver"), 0700)
	}
	return runx.Run(ctx, s)
}

func newSelfDeployFixture(t *testing.T) (*mergeFixture, *selfDeployHost) {
	t.Helper()
	f := newMergeFixture(t)
	root := t.TempDir()
	t.Setenv("AGENT_DRIVER_STATE_ROOT", root)
	h := &selfDeployHost{driver: filepath.Join(t.TempDir(), "orca-factory-driver"), smokeOut: []byte(unrelatedDoctorFails), smokeErr: errors.New("exit status 1"), gateway: "LoadState=loaded\nActiveState=active\n", cancel: func() {}}
	if err := os.WriteFile(h.driver, fakeDriver("old"), 0700); err != nil {
		t.Fatal(err)
	}
	f.runtime.StateRoot = root
	f.runtime.DriverPath = h.driver
	f.runtime.Run = h.run
	f.runtime.Version = "old"
	f.repos[0].Env["AGENT_SELF_DEPLOY"] = "1"
	f.repos[0].Env["AGENT_SMOKE_CMD"] = "doctor --json"
	return f, h
}

// serveAs ticks a serve process running the given driver version; a kill
// requested on h cancels the tick as systemd stopping serve would.
func serveAs(f *mergeFixture, h *selfDeployHost, version string) error {
	rebuilt := *f.runtime
	rebuilt.GitHub = nil
	rebuilt.Version = version
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.cancel = cancel
	return (&Scheduler{Config: f.config, Repositories: f.repos, Backend: &rebuilt}).Tick(ctx)
}

func firstServe(t *testing.T, f *mergeFixture, h *selfDeployHost) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.cancel = cancel
	if err := (&Scheduler{Config: f.config, Repositories: f.repos, Backend: f.runtime}).Tick(ctx); err == nil {
		t.Fatal("serve continued past its own restart")
	}
}

// fakeDriver is an executable that answers version like the real binary, so
// the guard script can run it.
func fakeDriver(version string) []byte {
	return []byte("#!/bin/sh\necho orca-factory-driver " + version + "\n")
}

func driverVersion(script []byte) string {
	_, version, _ := strings.Cut(string(script), "echo orca-factory-driver ")
	return strings.TrimSpace(version)
}

func installed(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return driverVersion(b)
}

func maintenanceMode(t *testing.T) string {
	t.Helper()
	state, err := maintenance.Read()
	if err != nil {
		t.Fatal(err)
	}
	return state.Mode
}

func lastState(f *mergeFixture) string {
	for i := len(f.tracker.bodies) - 1; i >= 0; i-- {
		if _, after, ok := strings.Cut(f.tracker.bodies[i], `"state":"`); ok {
			state, _, _ := strings.Cut(after, `"`)
			return state
		}
	}
	return ""
}

func markerExists(f *mergeFixture, sha, kind string) bool {
	_, err := os.Stat(filepath.Join(f.runtime.StateRoot, "self-deploy", sha+"."+kind))
	return err == nil
}

var selfSHA = strings.Repeat("a", 40)

func TestSelfDeployCompletesAcrossRestart(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	firstServe(t, f, h)
	if h.builds != 1 || h.restarts != 1 || h.smokes != 0 || installed(t, h.driver) != selfSHA || lastState(f) != "deploy-intent" || f.tracker.issue.State.Name == "Done" || maintenanceMode(t) != "draining" {
		t.Fatalf("deployment before restart: builds=%d restarts=%d smokes=%d installed=%q mode=%s state=%s", h.builds, h.restarts, h.smokes, installed(t, h.driver), maintenanceMode(t), lastState(f))
	}
	if !slices.Contains(h.guard, "--user") || !slices.Contains(h.guard, "--on-active=600") || !slices.Contains(h.guard, "--unit=orca-factory-self-deploy-guard-"+selfSHA[:12]) {
		t.Fatalf("guard unit not armed before restart: %v", h.guard)
	}
	// The --no-block restart returns before systemd stops the old serve.
	if err := serveAs(f, h, "old"); err == nil || h.smokes != 0 || lastState(f) != "deploy-intent" {
		t.Fatalf("old serve acted on the new binary: err=%v smokes=%d state=%s", err, h.smokes, lastState(f))
	}
	if err := serveAs(f, h, selfSHA); err != nil {
		t.Fatal(err)
	}
	if h.builds != 1 || h.restarts != 1 || h.smokes != 1 || !guardStopped(h) || !markerExists(f, selfSHA, "smoke-passed") || markerExists(f, selfSHA, "installing") || f.tracker.issue.State.Name != "Done" || lastState(f) != "passed" || maintenanceMode(t) != "running" {
		t.Fatalf("deployment after restart: builds=%d restarts=%d smokes=%d guardStops=%v state=%s ledger=%s mode=%s", h.builds, h.restarts, h.smokes, h.guardStops, f.tracker.issue.State.Name, lastState(f), maintenanceMode(t))
	}
}

func TestSelfDeploySmokeFailureRollsBack(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	firstServe(t, f, h)
	h.smokeOut, h.smokeErr = nil, errors.New("driver.toml does not load")
	if err := serveAs(f, h, selfSHA); err == nil {
		t.Fatal("failed smoke completed the deployment")
	}
	// The failed binary must not resume claims before the restart replaces it.
	if installed(t, h.driver) != "old" || h.restarts != 2 || lastState(f) != "smoke-intent" || !markerExists(f, selfSHA, "rolled-back") || maintenanceMode(t) != "draining" {
		t.Fatalf("rollback: installed=%q restarts=%d mode=%s ledger=%s", installed(t, h.driver), h.restarts, maintenanceMode(t), lastState(f))
	}
	_ = serveAs(f, h, "old")
	receipts := strings.Join(f.tracker.bodies, "\n")
	if lastState(f) != "paused" || !strings.Contains(receipts, "smoke failed") || !strings.Contains(receipts, "归属: 处置Agent") || maintenanceMode(t) != "running" || markerExists(f, selfSHA, "rolled-back") {
		t.Fatalf("restored serve: mode=%s ledger=%s", maintenanceMode(t), lastState(f))
	}
	err := serveAs(f, h, "old")
	if h.builds != 1 || h.smokes != 1 || h.restarts != 2 || f.tracker.issue.State.Name == "Done" || maintenanceMode(t) != "running" {
		t.Fatalf("paused deployment acted again: err=%v builds=%d smokes=%d restarts=%d state=%s", err, h.builds, h.smokes, h.restarts, f.tracker.issue.State.Name)
	}
}

// The gateway unit runs the same binary: a crash-looping gateway fails the
// smoke, while a machine without the unit deploys as before.
func TestSelfDeploySmokeRequiresGatewayActive(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	h.gateway = "LoadState=loaded\nActiveState=activating\n"
	firstServe(t, f, h)
	if err := serveAs(f, h, selfSHA); err == nil || !strings.Contains(err.Error(), "orca-factory-feishu-gateway") {
		t.Fatalf("smoke passed with a crash-looping gateway: err=%v", err)
	}
	if f.tracker.issue.State.Name == "Done" || installed(t, h.driver) != "old" || !markerExists(f, selfSHA, "rolled-back") {
		t.Fatalf("gateway failure did not roll back: state=%s installed=%q ledger=%s", f.tracker.issue.State.Name, installed(t, h.driver), lastState(f))
	}

	f, h = newSelfDeployFixture(t)
	h.gateway = "LoadState=not-found\nActiveState=inactive\n"
	firstServe(t, f, h)
	if err := serveAs(f, h, selfSHA); err != nil {
		t.Fatalf("missing gateway unit failed the deployment: %v", err)
	}
	if f.tracker.issue.State.Name != "Done" || lastState(f) != "passed" {
		t.Fatalf("deployment without a gateway unit: state=%s ledger=%s", f.tracker.issue.State.Name, lastState(f))
	}
}

func guardStopped(h *selfDeployHost) bool {
	unit := "orca-factory-self-deploy-guard-" + selfSHA[:12]
	return slices.Contains(h.guardStops, unit+".timer") && slices.Contains(h.guardStops, unit+".service")
}

// guardCommand builds the guard unit's command as systemd runs it after the window.
func guardCommand(t *testing.T, h *selfDeployHost, systemctlLog string) *exec.Cmd {
	t.Helper()
	i := slices.Index(h.guard, "/bin/sh")
	if i < 0 {
		t.Fatalf("guard has no command: %v", h.guard)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho \"$@\" >> "+systemctlLog+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(h.guard[i], h.guard[i+1:]...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	return cmd
}

func runGuard(t *testing.T, h *selfDeployHost, systemctlLog string) {
	t.Helper()
	if out, err := guardCommand(t, h, systemctlLog).CombinedOutput(); err != nil {
		t.Fatalf("guard: %v %s", err, out)
	}
}

func TestSelfDeployGuardRestoresCrashingBinary(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	firstServe(t, f, h)
	log := filepath.Join(t.TempDir(), "systemctl.log")
	passed := filepath.Join(f.runtime.StateRoot, "self-deploy", selfSHA+".smoke-passed")
	if err := os.WriteFile(passed, nil, 0600); err != nil {
		t.Fatal(err)
	}
	runGuard(t, h, log)
	if installed(t, h.driver) != selfSHA || markerExists(f, selfSHA, "rolled-back") {
		t.Fatal("guard rolled back a smoked deployment")
	}
	if err := os.Remove(passed); err != nil {
		t.Fatal(err)
	}
	// The new serve crashed on start: no smoke-passed marker within the window.
	runGuard(t, h, log)
	restarted, err := os.ReadFile(log)
	if err != nil || installed(t, h.driver) != "old" || !markerExists(f, selfSHA, "rolled-back") || !strings.Contains(string(restarted), "--user restart orca-factory-feishu-gateway orca-factory-driver") {
		t.Fatalf("guard: installed=%q systemctl=%q err=%v", installed(t, h.driver), restarted, err)
	}
	if err := serveAs(f, h, "old"); err == nil {
		t.Fatal("restored serve ignored the rollback")
	}
	if lastState(f) != "paused" || maintenanceMode(t) != "running" || h.smokes != 0 || markerExists(f, selfSHA, "rolled-back") || !guardStopped(h) {
		t.Fatalf("after guard rollback: state=%s mode=%s smokes=%d guardStops=%v", lastState(f), maintenanceMode(t), h.smokes, h.guardStops)
	}
}

// The guard judges smoke-passed under deploy.lock, so a serve still smoking
// cannot write passed while the guard swaps the binary back.
func TestSelfDeployGuardWaitsForDeployLock(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	firstServe(t, f, h)
	held, err := os.OpenFile(filepath.Join(f.runtime.StateRoot, "deploy.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	guard := guardCommand(t, h, filepath.Join(t.TempDir(), "systemctl.log"))
	if err = guard.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if installed(t, h.driver) != selfSHA || markerExists(f, selfSHA, "rolled-back") {
		t.Fatal("guard rolled back while serve held deploy.lock")
	}
	if err = os.WriteFile(filepath.Join(f.runtime.StateRoot, "self-deploy", selfSHA+".smoke-passed"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = held.Close(); err != nil {
		t.Fatal(err)
	}
	if err = guard.Wait(); err != nil {
		t.Fatal(err)
	}
	if installed(t, h.driver) != selfSHA || markerExists(f, selfSHA, "rolled-back") {
		t.Fatal("guard rolled back a deployment that passed under the lock")
	}
}

// The guard never swaps out a binary another deployment installed or holds:
// it gives up on a busy deploy.lock and on a version that is not its own.
func TestSelfDeployGuardLeavesOthersBinary(t *testing.T) {
	t.Run("version differs", func(t *testing.T) {
		f, h := newSelfDeployFixture(t)
		firstServe(t, f, h)
		if err := os.WriteFile(h.driver, fakeDriver("other"), 0700); err != nil {
			t.Fatal(err)
		}
		log := filepath.Join(t.TempDir(), "systemctl.log")
		runGuard(t, h, log)
		if _, err := os.Stat(log); installed(t, h.driver) != "other" || markerExists(f, selfSHA, "rolled-back") || err == nil {
			t.Fatalf("guard replaced a manually deployed driver: installed=%q", installed(t, h.driver))
		}
	})
	t.Run("lock timeout", func(t *testing.T) {
		f, h := newSelfDeployFixture(t)
		firstServe(t, f, h)
		held, err := os.OpenFile(filepath.Join(f.runtime.StateRoot, "deploy.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := held.Close(); err != nil {
				t.Error(err)
			}
		})
		if err = syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		h.guard[slices.Index(h.guard, "self-deploy-guard")+2] = "1"
		guard := guardCommand(t, h, filepath.Join(t.TempDir(), "systemctl.log"))
		if err = guard.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- guard.Wait() }()
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			err = errors.Join(errors.New("guard still waiting for deploy.lock"), guard.Process.Kill(), <-done)
		}
		if err != nil || installed(t, h.driver) != selfSHA || markerExists(f, selfSHA, "rolled-back") {
			t.Fatalf("guard on a busy lock: err=%v installed=%q", err, installed(t, h.driver))
		}
	})
}

// A failed resume after smoke pauses without claiming the smoke passed.
func TestSelfDeployResumeFailurePauses(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	firstServe(t, f, h)
	drained := filepath.Join(f.runtime.StateRoot, "self-deploy", selfSHA+".drained")
	if err := os.Remove(drained); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(drained, "undeletable"), 0700); err != nil {
		t.Fatal(err)
	}
	err := serveAs(f, h, selfSHA)
	if err == nil || lastState(f) != "paused" || maintenanceMode(t) != "running" || f.tracker.issue.State.Name == "Done" || strings.Contains(strings.Join(f.tracker.bodies, "\n"), `"smoke_passed":true`) {
		t.Fatalf("resume failure: err=%v ledger=%s mode=%s", err, lastState(f), maintenanceMode(t))
	}
	if err = serveAs(f, h, selfSHA); err != nil && strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("paused record conflicts with history: %v", err)
	}
}

func TestSelfDeployGuardFailureAbortsBeforeRestart(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	h.guardErr = errors.New("systemd-run failed")
	firstServe(t, f, h)
	if h.restarts != 0 || installed(t, h.driver) != "old" || lastState(f) != "paused" || maintenanceMode(t) != "running" {
		t.Fatalf("guard failure: restarts=%d installed=%q state=%s mode=%s", h.restarts, installed(t, h.driver), lastState(f), maintenanceMode(t))
	}
}

// Every intermediate state after the install began converges in the next
// serve: done, rolled back, or paused with maintenance running again. A crash
// before the install is TestSelfDeployInterruptedBeforeInstallRetries.
func TestSelfDeployConvergesAfterCrash(t *testing.T) {
	t.Run("replaced before restart", func(t *testing.T) {
		f, h := newSelfDeployFixture(t)
		h.kill = "restart"
		firstServe(t, f, h)
		if installed(t, h.driver) != selfSHA || h.restarts != 0 || h.guard == nil {
			t.Fatalf("crash: installed=%q restarts=%d guard=%v", installed(t, h.driver), h.restarts, h.guard)
		}
		if err := serveAs(f, h, selfSHA); err != nil || lastState(f) != "passed" || maintenanceMode(t) != "running" || h.builds != 1 {
			t.Fatalf("after crash: err=%v state=%s mode=%s builds=%d", err, lastState(f), maintenanceMode(t), h.builds)
		}
	})
	t.Run("smoke", func(t *testing.T) {
		f, h := newSelfDeployFixture(t)
		firstServe(t, f, h)
		h.kill = "smoke"
		_ = serveAs(f, h, selfSHA)
		if lastState(f) != "smoke-intent" || maintenanceMode(t) != "draining" {
			t.Fatalf("crash: state=%s mode=%s", lastState(f), maintenanceMode(t))
		}
		if err := serveAs(f, h, selfSHA); err != nil || lastState(f) != "passed" || maintenanceMode(t) != "running" || h.smokes != 1 || h.builds != 1 {
			t.Fatalf("after crash: err=%v state=%s mode=%s smokes=%d builds=%d", err, lastState(f), maintenanceMode(t), h.smokes, h.builds)
		}
	})
	t.Run("version differs", func(t *testing.T) {
		f, h := newSelfDeployFixture(t)
		firstServe(t, f, h)
		// A manual deploy.sh installed another version in the restart gap.
		if err := os.WriteFile(h.driver, fakeDriver("other"), 0700); err != nil {
			t.Fatal(err)
		}
		_ = serveAs(f, h, "other")
		if lastState(f) != "paused" || maintenanceMode(t) != "running" || installed(t, h.driver) != "other" || h.smokes != 0 || !guardStopped(h) {
			t.Fatalf("version differs: state=%s mode=%s installed=%q smokes=%d guardStops=%v", lastState(f), maintenanceMode(t), installed(t, h.driver), h.smokes, h.guardStops)
		}
	})
}

func TestSelfDeployRetrySmokeKeepsBackup(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	firstServe(t, f, h)
	h.kill = "smoke"
	_ = serveAs(f, h, selfSHA)
	recovered := *f.runtime
	recovered.GitHub = nil
	if err := recovered.ResumeDeployment(context.Background(), "ENG-1", "q1", selfSHA, "retry-smoke", "operator", "smoke interrupted", false); err != nil {
		t.Fatal(err)
	}
	if err := serveAs(f, h, selfSHA); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(f.runtime.StateRoot, "deploy-backups", "self-"+selfSHA, "orca-factory-driver")
	if h.builds != 1 || h.restarts != 1 || installed(t, backup) != "old" || lastState(f) != "passed" {
		t.Fatalf("retry-smoke reinstalled: builds=%d restarts=%d backup=%q state=%s", h.builds, h.restarts, installed(t, backup), lastState(f))
	}
}

// retry-smoke after a rollback only smokes: the restored old serve pauses again,
// also for a deployment installed before the installing marker existed.
func TestSelfDeployRetrySmokeAfterRollbackDoesNotReinstall(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			f, h := newSelfDeployFixture(t)
			firstServe(t, f, h)
			h.smokeOut, h.smokeErr = nil, errors.New("driver.toml does not load")
			_ = serveAs(f, h, selfSHA)
			_ = serveAs(f, h, "old")
			if lastState(f) != "paused" {
				t.Fatalf("rollback did not pause: state=%s", lastState(f))
			}
			if legacy {
				if err := os.Remove(f.runtime.selfMarker(selfSHA, "installing")); err != nil {
					t.Fatal(err)
				}
			}
			recovered := *f.runtime
			recovered.GitHub = nil
			if err := recovered.ResumeDeployment(context.Background(), "ENG-1", "q1", selfSHA, "retry-smoke", "operator", "reconciled failed smoke", false); err != nil {
				t.Fatal(err)
			}
			_ = serveAs(f, h, "old")
			if lastState(f) != "paused" || h.builds != 1 || h.restarts != 2 || installed(t, h.driver) != "old" {
				t.Fatalf("retry-smoke reinstalled: state=%s builds=%d restarts=%d installed=%s", lastState(f), h.builds, h.restarts, installed(t, h.driver))
			}
			if err := recovered.ResumeDeployment(context.Background(), "ENG-1", "q1", selfSHA, "retry-workflow", "operator", "reinstall after smoke", false); err == nil || lastState(f) != "paused" {
				t.Fatalf("retry-workflow reinstalled a deployment whose smoke ran: err=%v state=%s", err, lastState(f))
			}
		})
	}
}

// An uncertain install keeps its installing marker until a later pause is
// recorded, so a lost pause receipt never turns into a reinstall.
func TestSelfDeployUncertainInstallSurvivesLostPauseReceipt(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	h.kill = "go"
	firstServe(t, f, h)
	if err := os.WriteFile(f.runtime.selfMarker(selfSHA, "installing"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	f.tracker.failBody = `"state":"paused"`
	_ = serveAs(f, h, "old")
	if lastState(f) != "deploy-intent" || !markerExists(f, selfSHA, "installing") {
		t.Fatalf("lost pause receipt: state=%s installing=%t", lastState(f), markerExists(f, selfSHA, "installing"))
	}
	f.tracker.failBody = ""
	_ = serveAs(f, h, "old")
	if lastState(f) != "paused" || h.builds != 0 || h.restarts != 0 {
		t.Fatalf("uncertain install reinstalled: state=%s builds=%d restarts=%d", lastState(f), h.builds, h.restarts)
	}
}

func TestSelfDeployWaitsForLockAndIdle(t *testing.T) {
	t.Run("deploy lock", func(t *testing.T) {
		f, h := newSelfDeployFixture(t)
		held, err := os.OpenFile(filepath.Join(f.runtime.StateRoot, "deploy.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := held.Close(); err != nil {
				t.Error(err)
			}
		})
		if err = syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		_ = serveAs(f, h, "old")
		if h.builds != 0 || slices.ContainsFunc(f.tracker.bodies, func(b string) bool { return strings.Contains(b, "deploy-intent") }) {
			t.Fatalf("deployed under a held deploy.lock: builds=%d state=%s", h.builds, lastState(f))
		}
	})
}

func TestSelfDeployInstallsWithLiveSessions(t *testing.T) {
	wantRestart := []string{"--user", "--no-block", "restart", "orca-factory-feishu-gateway", "orca-factory-driver"}
	for _, smokeFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("smokeFails=%t", smokeFails), func(t *testing.T) {
			f, h := newSelfDeployFixture(t)
			var restarts [][]string
			f.runtime.Run = func(ctx context.Context, s runx.Spec) ([]byte, error) {
				if s.Path == "systemctl" && slices.Contains(s.Args, "restart") {
					restarts = append(restarts, slices.Clone(s.Args))
				}
				return h.run(ctx, s)
			}
			releaseSession, err := maintenance.Session()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(releaseSession)
			releaseWrite, err := maintenance.Write()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if releaseWrite != nil {
					releaseWrite()
				}
			})
			_ = serveAs(f, h, "old")
			if h.builds != 0 || lastState(f) != "pending" || maintenanceMode(t) != "draining" || !markerExists(f, selfSHA, "idle-wait") {
				t.Fatalf("write did not hold install: builds=%d state=%s mode=%s idle-wait=%t", h.builds, lastState(f), maintenanceMode(t), markerExists(f, selfSHA, "idle-wait"))
			}
			releaseWrite()
			releaseWrite = nil
			firstServe(t, f, h)
			if h.builds != 1 || h.restarts != 1 || installed(t, h.driver) != selfSHA || lastState(f) != "deploy-intent" {
				t.Fatalf("install with live session: builds=%d restarts=%d installed=%q state=%s", h.builds, h.restarts, installed(t, h.driver), lastState(f))
			}
			if !smokeFails {
				if err := serveAs(f, h, selfSHA); err != nil {
					t.Fatal(err)
				}
				if lastState(f) != "passed" || f.tracker.issue.State.Name != "Done" || maintenanceMode(t) != "running" {
					t.Fatalf("passed with live session: state=%s ticket=%s mode=%s", lastState(f), f.tracker.issue.State.Name, maintenanceMode(t))
				}
			} else {
				h.smokeOut, h.smokeErr = nil, errors.New("driver.toml does not load")
				if err := serveAs(f, h, selfSHA); err == nil {
					t.Fatal("failed smoke completed the deployment")
				}
				_ = serveAs(f, h, "old")
				if installed(t, h.driver) != "old" || h.restarts != 2 || lastState(f) != "paused" || maintenanceMode(t) != "running" {
					t.Fatalf("rollback with live session: installed=%q restarts=%d state=%s mode=%s", installed(t, h.driver), h.restarts, lastState(f), maintenanceMode(t))
				}
			}
			status, err := maintenance.Status()
			if err != nil {
				t.Fatal(err)
			}
			if !status.SessionsActive {
				t.Fatal("live session did not stay active")
			}
			if len(restarts) != h.restarts {
				t.Fatalf("recorded restarts=%d, want %d: %v", len(restarts), h.restarts, restarts)
			}
			for i, args := range restarts {
				if !slices.Equal(args, wantRestart) {
					t.Fatalf("restart %d args=%v, want %v", i, args, wantRestart)
				}
			}
		})
	}
}

func TestSelfDeployIdleTimeoutRetries(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovery=%t", recovery), func(t *testing.T) {
			f, h := newSelfDeployFixture(t)
			if recovery {
				h.guardErr = errors.New("guard unavailable")
				firstServe(t, f, h)
				h.guardErr = nil
				if err := f.runtime.ResumeDeployment(context.Background(), "ENG-1", "q1", selfSHA, "retry-workflow", "operator", "guard repaired", false); err != nil {
					t.Fatal(err)
				}
			}
			builds := h.builds
			now := time.Now()
			f.runtime.Now = func() time.Time { return now }
			release, err := maintenance.Write()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if release != nil {
					release()
				}
			})
			_ = serveAs(f, h, "old")
			if maintenanceMode(t) != "draining" || !markerExists(f, selfSHA, "idle-wait") {
				t.Fatalf("idle wait did not start: mode=%s", maintenanceMode(t))
			}
			now = now.Add(selfDeployIdleReport)
			_ = serveAs(f, h, "old")
			now = now.Add(selfDeployIdleWait - selfDeployIdleReport)
			_ = serveAs(f, h, "old")
			if h.builds != builds || installed(t, h.driver) != "old" || lastState(f) != "pending" || maintenanceMode(t) != "running" || markerExists(f, selfSHA, "idle-wait") {
				t.Fatalf("deployed with an admitted write: builds=%d state=%s mode=%s", h.builds, lastState(f), maintenanceMode(t))
			}
			if markerExists(f, selfSHA, "drained") || !strings.Contains(strings.Join(f.tracker.bodies, "\n"), "等待写入空闲超时，已等待 ") {
				t.Fatal("timeout did not release its drain or report the elapsed idle wait")
			}
			if !markerExists(f, selfSHA, "idle-timeout") {
				t.Error("timeout did not persist the idle-timeout marker")
			}
			timeoutReceipt := slices.IndexFunc(f.tracker.bodies, func(body string) bool {
				return strings.Contains(body, "等待写入空闲超时，已等待 ")
			})
			if !slices.ContainsFunc(f.tracker.bodies[:timeoutReceipt], func(body string) bool {
				return strings.Contains(body, "等待写入空闲，已等待 ") && !strings.Contains(body, "等待写入空闲，已等待 0s")
			}) {
				t.Error("no nonzero elapsed idle wait receipt before timeout")
			}
			round1 := f.tracker.bodies[timeoutReceipt]
			n := len(f.tracker.bodies)
			now = now.Add(15 * time.Minute)
			_ = serveAs(f, h, "old")
			now = now.Add(selfDeployIdleWait)
			_ = serveAs(f, h, "old")
			if h.builds != builds || lastState(f) != "pending" || maintenanceMode(t) != "running" || markerExists(f, selfSHA, "drained") {
				t.Fatalf("second idle timeout: builds=%d state=%s mode=%s drained=%t", h.builds, lastState(f), maintenanceMode(t), markerExists(f, selfSHA, "drained"))
			}
			if !slices.ContainsFunc(f.tracker.bodies[n:], func(body string) bool {
				return strings.Contains(body, "等待写入空闲，已等待 ")
			}) {
				t.Error("second idle wait did not write a new progress receipt")
			}
			if !slices.ContainsFunc(f.tracker.bodies[n:], func(body string) bool {
				return strings.Contains(body, "等待写入空闲超时，已等待 ")
			}) {
				t.Error("second idle wait did not write a new timeout receipt")
			}
			var lastWaitReceipt string
			for _, body := range f.tracker.bodies {
				if strings.Contains(body, "等待写入空闲") {
					lastWaitReceipt = body
				}
			}
			if lastWaitReceipt == round1 || !strings.Contains(lastWaitReceipt, "第 2 轮") {
				t.Errorf("second idle wait receipt did not identify round 2: %s", lastWaitReceipt)
			}
			release()
			release = nil
			now = now.Add(15*time.Minute - time.Nanosecond)
			_ = serveAs(f, h, "old")
			if h.builds != builds || lastState(f) != "pending" || maintenanceMode(t) != "running" {
				t.Fatalf("retried before 15 minutes: builds=%d state=%s mode=%s", h.builds, lastState(f), maintenanceMode(t))
			}
			now = now.Add(time.Nanosecond)
			firstServe(t, f, h)
			if err := serveAs(f, h, selfSHA); err != nil {
				t.Fatal(err)
			}
			if h.builds != builds+1 || lastState(f) != "passed" || maintenanceMode(t) != "running" || f.tracker.issue.State.Name != "Done" {
				t.Fatalf("retry: builds=%d state=%s mode=%s ticket=%s", h.builds, lastState(f), maintenanceMode(t), f.tracker.issue.State.Name)
			}
			if markerExists(f, selfSHA, "idle-timeout") {
				t.Error("successful idle wait retained the idle-timeout marker")
			}
		})
	}
}

func TestSelfDeployKeepsOperatorDrain(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	if err := maintenance.Set("draining"); err != nil {
		t.Fatal(err)
	}
	firstServe(t, f, h)
	if err := serveAs(f, h, selfSHA); err != nil {
		t.Fatal(err)
	}
	if mode := maintenanceMode(t); mode != "draining" || h.builds != 1 || lastState(f) != "passed" || markerExists(f, selfSHA, "drained") {
		t.Fatalf("self deployment under an operator drain: mode=%s builds=%d state=%s", mode, h.builds, lastState(f))
	}
}

func TestSelfDeployKeepsOperatorFreeze(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	held, err := os.OpenFile(filepath.Join(f.runtime.StateRoot, "deploy.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	_ = serveAs(f, h, "old")
	if lastState(f) != "pending" || h.builds != 0 {
		t.Fatalf("setup: state=%s builds=%d", lastState(f), h.builds)
	}
	if err = maintenance.Set("draining"); err != nil {
		t.Fatal(err)
	}
	if err = maintenance.Set("frozen"); err != nil {
		t.Fatal(err)
	}
	if err = held.Close(); err != nil {
		t.Fatal(err)
	}
	_ = serveAs(f, h, "old")
	if mode := maintenanceMode(t); mode != "frozen" || h.builds != 0 || h.restarts != 0 || lastState(f) != "pending" || markerExists(f, selfSHA, "drained") {
		t.Fatalf("self deployment under an operator freeze: mode=%s builds=%d restarts=%d state=%s", mode, h.builds, h.restarts, lastState(f))
	}
	if !strings.Contains(f.tracker.bodies[len(f.tracker.bodies)-1], "frozen") {
		t.Errorf("pending receipt does not name the freeze: %s", f.tracker.bodies[len(f.tracker.bodies)-1])
	}
}

func TestSelfDeployKeepsOperatorFreezeDuringIdleWait(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	now := time.Now()
	f.runtime.Now = func() time.Time { return now }
	release, err := maintenance.Write()
	if err != nil {
		t.Fatal(err)
	}
	_ = serveAs(f, h, "old")
	release()
	if !markerExists(f, selfSHA, "idle-wait") || maintenanceMode(t) != "draining" {
		t.Fatalf("setup: idle-wait=%t mode=%s", markerExists(f, selfSHA, "idle-wait"), maintenanceMode(t))
	}
	if err = maintenance.Set("frozen"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(selfDeployIdleWait)
	_ = serveAs(f, h, "old")
	if mode := maintenanceMode(t); mode != "frozen" || h.builds != 0 || lastState(f) != "pending" || markerExists(f, selfSHA, "drained") || markerExists(f, selfSHA, "idle-wait") {
		t.Fatalf("operator freeze during the idle wait: mode=%s builds=%d state=%s drained=%t idle-wait=%t", mode, h.builds, lastState(f), markerExists(f, selfSHA, "drained"), markerExists(f, selfSHA, "idle-wait"))
	}
}

func TestSelfDeployKeepsOperatorFreezeDuringFailedBuild(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	h.build = func() error {
		if err := maintenance.Set("frozen"); err != nil {
			t.Error(err)
		}
		return errors.New("build failed")
	}
	_ = serveAs(f, h, "old")
	if mode := maintenanceMode(t); h.builds != 1 || mode != "frozen" || markerExists(f, selfSHA, "drained") {
		t.Fatalf("operator freeze during a failed build: builds=%d mode=%s drained=%t state=%s", h.builds, mode, markerExists(f, selfSHA, "drained"), lastState(f))
	}
}

func TestSelfDeployKeepsOperatorFreezeBetweenReadAndResume(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	h.build = func() error { return errors.New("build failed") }
	var freezeErr error
	froze := false
	read := selfDeployMaintenanceRead
	t.Cleanup(func() { selfDeployMaintenanceRead = read })
	selfDeployMaintenanceRead = func() (maintenance.State, error) {
		state, err := read()
		if err == nil && state.Mode == "draining" && !froze {
			froze = true
			freezeErr = maintenance.Set("frozen")
		}
		return state, err
	}
	_ = serveAs(f, h, "old")
	if !froze {
		t.Fatal("setup: the operator freeze was never attempted")
	}
	if mode := maintenanceMode(t); freezeErr == nil && mode != "frozen" {
		t.Fatalf("operator freeze between read and resume was overwritten: mode=%s", mode)
	}
}

func TestSelfDeployKeepsOperatorDrainBetweenReadAndDrain(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	h.build = func() error { return errors.New("build failed") }
	drained := false
	read := selfDeployMaintenanceRead
	t.Cleanup(func() { selfDeployMaintenanceRead = read })
	selfDeployMaintenanceRead = func() (maintenance.State, error) {
		state, err := read()
		if err == nil && state.Mode == "running" && !drained {
			drained = true
			if err := maintenance.Set("draining"); err != nil {
				t.Fatal(err)
			}
		}
		return state, err
	}
	_ = serveAs(f, h, "old")
	if !drained {
		t.Fatal("setup: the operator drain was never set")
	}
	if mode := maintenanceMode(t); mode != "draining" || markerExists(f, selfSHA, "drained") {
		t.Fatalf("operator drain between read and drain was taken over: mode=%s drained=%t", mode, markerExists(f, selfSHA, "drained"))
	}
}

func TestSelfDeployKeepsOperatorFreezeWhenRunningContainsSHA(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	held, err := os.OpenFile(filepath.Join(f.runtime.StateRoot, "deploy.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	_ = serveAs(f, h, "old")
	if lastState(f) != "pending" {
		t.Fatalf("setup: state=%s", lastState(f))
	}
	if err = maintenance.Set("draining"); err != nil {
		t.Fatal(err)
	}
	if err = maintenance.Set("frozen"); err != nil {
		t.Fatal(err)
	}
	if err = held.Close(); err != nil {
		t.Fatal(err)
	}
	_ = serveAs(f, h, selfSHA)
	if mode := maintenanceMode(t); mode != "frozen" || h.builds != 0 || h.restarts != 0 || h.smokes != 0 || lastState(f) != "pending" || f.tracker.issue.State.Name == "Done" {
		t.Fatalf("operator freeze with the squash SHA already running: mode=%s builds=%d restarts=%d smokes=%d state=%s ledger=%s", mode, h.builds, h.restarts, h.smokes, lastState(f), f.tracker.issue.State.Name)
	}
}

func TestSelfDeployIdleWaitDoesNotBlockOtherRepositories(t *testing.T) {
	f, h := newSelfDeployFixture(t)
	b := &mergeIssues{labels: true, issue: task.Issue{
		ID: "b", Identifier: "OTHER-1", Project: task.NamedID{ID: "o/s"},
		State:  task.NamedID{Name: "Todo"},
		Labels: task.Connection[task.NamedID]{Nodes: []task.NamedID{{Name: "ready-for-agent"}}},
	}}
	repo := config.Repository{Path: t.TempDir(), StaleHours: 8, MaxInFlight: 3,
		Env: map[string]string{"AGENT_ISSUE_BACKEND": "github", "AGENT_GH_REPO": "o/s", "AGENT_SCOPE_AVOID": "0"}}
	f.repos = append(f.repos, repo)
	f.runtime.Repositories[repo.Path] = repo
	store := &mergeTickets{rows: []*mergeIssues{f.tracker, b}}
	f.runtime.Clients[f.repos[0].Path], f.runtime.Clients[repo.Path] = store, store
	release, err := maintenance.Write()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if release != nil {
			release()
		}
	})
	var logs strings.Builder
	s := &Scheduler{Config: f.config, Repositories: f.repos, Backend: f.runtime, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	for round := 1; round <= 2; round++ {
		if round == 2 {
			// A manual deploy.sh may take deploy.lock between ticks and resume on exit.
			if err := maintenance.SetWithin("running", time.Second); err != nil {
				t.Fatal(err)
			}
		}
		logs.Reset()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := s.Tick(ctx)
		blocked := ctx.Err()
		cancel()
		if blocked != nil {
			t.Fatalf("round %d blocked on the idle wait: %v", round, err)
		}
		if err == nil || !strings.Contains(err.Error(), "等待写入空闲，已等待 ") {
			t.Fatalf("round %d did not report the idle wait: %v", round, err)
		}
		refused := false
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "event=claim") && strings.Contains(line, "ticket=OTHER-1") && strings.Contains(line, "result=deferred") && strings.Contains(line, "maintenance blocks new claim or dispatch") {
				refused = true
			}
		}
		if !refused {
			t.Fatalf("round %d did not refuse repository B's claim through the drain:\n%s", round, logs.String())
		}
		if maintenanceMode(t) != "draining" {
			t.Fatalf("round %d left the idle wait without the drain: mode=%s", round, maintenanceMode(t))
		}
	}
	if maintenanceMode(t) != "draining" || h.builds != 0 || lastState(f) != "pending" || !markerExists(f, selfSHA, "idle-wait") {
		t.Fatalf("idle wait state: mode=%s builds=%d state=%s", maintenanceMode(t), h.builds, lastState(f))
	}
	claimed := Ticket{}
	if err := readOwnership(&claimed, b.rows); err != nil {
		t.Fatal(err)
	}
	if claimed.Owner != "" {
		t.Errorf("repository B was claimed during the drain: owner=%q", claimed.Owner)
	}
	release()
	release = nil
	firstServe(t, f, h)
	if h.builds != 1 || lastState(f) != "deploy-intent" || markerExists(f, selfSHA, "idle-wait") {
		t.Fatalf("idle deployment: builds=%d state=%s idle-wait=%t", h.builds, lastState(f), markerExists(f, selfSHA, "idle-wait"))
	}
}

// A manual deploy.sh while the deployment waited in pending may already run a
// descendant of the squash SHA, recorded as a full or a short SHA; installing
// the squash build would roll production back.
func TestSelfDeployDoesNotDowngradeInstalledDriver(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprintf("short=%t", short), func(t *testing.T) {
			f, h := newSelfDeployFixture(t)
			repo := f.repos[0].Path
			tree := gitMergeTest(t, repo, "rev-parse", "HEAD^{tree}")
			squash := gitMergeTest(t, repo, "commit-tree", tree, "-p", f.main, "-m", "squash")
			newer := gitMergeTest(t, repo, "commit-tree", tree, "-p", squash, "-m", "manual deploy")
			gitMergeTest(t, repo, "update-ref", "refs/heads/main", newer)
			f.prBody["merge_commit_sha"] = squash
			running := newer
			if short {
				running = newer[:7]
			}
			if err := os.WriteFile(h.driver, fakeDriver(running), 0700); err != nil {
				t.Fatal(err)
			}
			f.runtime.Version = running
			if err := (&Scheduler{Config: f.config, Repositories: f.repos, Backend: f.runtime}).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			receipts := strings.Join(f.tracker.bodies, "\n")
			if h.builds != 0 || h.restarts != 0 || h.guard != nil || installed(t, h.driver) != running || h.smokes != 1 || !strings.Contains(receipts, `"state":"smoke-intent"`) || lastState(f) != "passed" || f.tracker.issue.State.Name != "Done" || maintenanceMode(t) != "running" {
				t.Fatalf("downgraded or skipped smoke: builds=%d restarts=%d guard=%v installed=%q smokes=%d state=%s ledger=%s mode=%s", h.builds, h.restarts, h.guard, installed(t, h.driver), h.smokes, lastState(f), f.tracker.issue.State.Name, maintenanceMode(t))
			}
		})
	}
}

func TestRunningContainsWithMissingLocalObject(t *testing.T) {
	exitError := func(code int) error {
		t.Helper()
		_, err := exec.Command("sh", "-c", fmt.Sprintf("echo 'Not a valid object name' >&2; exit %d", code)).Output()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != code {
			t.Fatalf("exit %d fixture: %v", code, err)
		}
		return err
	}
	missing, notAncestor := exitError(128), exitError(1)
	const sha = "squash"
	const mergeBase = "merge-base --is-ancestor squash running"
	const fetch = "fetch origin squash"
	for _, tc := range []struct {
		name     string
		version  string
		commands []string
		errors   []error
		want     bool
		wantInfo bool
	}{
		{name: "fetch then ancestor", version: "running", commands: []string{mergeBase, fetch, mergeBase}, errors: []error{missing, nil, nil}, want: true},
		{name: "fetch fails", version: "running", commands: []string{mergeBase, fetch}, errors: []error{missing, errors.New("fetch failed")}, wantInfo: true},
		{name: "object still missing after fetch", version: "running", commands: []string{mergeBase, fetch, mergeBase}, errors: []error{missing, nil, missing}, wantInfo: true},
		{name: "not ancestor after fetch", version: "running", commands: []string{mergeBase, fetch, mergeBase}, errors: []error{missing, nil, notAncestor}},
		{name: "not ancestor", version: "running", commands: []string{mergeBase}, errors: []error{notAncestor}},
		{name: "same version", version: sha, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			ctx := runx.WithLogger(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)))
			repo := t.TempDir()
			calls := 0
			r := &Runtime{Version: tc.version, Run: func(_ context.Context, s runx.Spec) ([]byte, error) {
				if calls >= len(tc.commands) {
					t.Fatalf("unexpected command: %s %v", s.Path, s.Args)
				}
				if s.Path != "git" || strings.Join(s.Args, " ") != tc.commands[calls] || s.Dir != repo || s.Timeout != time.Minute {
					t.Fatalf("command %d: got %+v, want git %s in %s with a one-minute timeout", calls, s, tc.commands[calls], repo)
				}
				err := tc.errors[calls]
				calls++
				return nil, err
			}}
			if got := r.runningContains(ctx, repo, sha); got != tc.want {
				t.Errorf("runningContains = %t, want %t", got, tc.want)
			}
			if calls != len(tc.commands) {
				t.Errorf("commands = %d, want %d", calls, len(tc.commands))
			}
			if strings.Contains(logs.String(), "level=WARN") || strings.Contains(logs.String(), "level=INFO") != tc.wantInfo {
				t.Errorf("want INFO=%t and no WARN, got logs: %s", tc.wantInfo, logs.String())
			}
		})
	}
}

func TestSelfDeployConfirmPassedAfterRollbackRequiresInstalledVersion(t *testing.T) {
	for _, running := range []string{"old", "", "unknown", "exact", "short", "descendant"} {
		for _, dry := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dry=%t", running, dry), func(t *testing.T) {
				f, h := newSelfDeployFixture(t)
				repo := f.repos[0].Path
				sha := commitOnto(t, repo, f.main, map[string]string{"feature": "feature", "driver/main.go": "package main\n"})
				newer := gitMergeTest(t, repo, "commit-tree", sha+"^{tree}", "-p", sha, "-m", "manual deployment")
				f.prBody["merge_commit_sha"] = sha
				firstServe(t, f, h)
				h.smokeOut, h.smokeErr = nil, errors.New("driver.toml does not load")
				_ = serveAs(f, h, sha)
				_ = serveAs(f, h, "old")
				if lastState(f) != "paused" || installed(t, h.driver) != "old" {
					t.Fatalf("rollback not established: state=%s installed=%s", lastState(f), installed(t, h.driver))
				}
				recovered := *f.runtime
				recovered.GitHub = nil
				versions := map[string]string{"old": f.main, "": "", "unknown": "unknown", "exact": sha, "short": sha[:7], "descendant": newer[:7]}
				recovered.Version = versions[running]
				if err := os.WriteFile(h.driver, fakeDriver(recovered.Version), 0700); err != nil {
					t.Fatal(err)
				}
				before := len(f.tracker.bodies)
				builds, restarts, smokes := h.builds, h.restarts, h.smokes
				err := recovered.ResumeDeployment(context.Background(), "ENG-1", "q1", sha, "confirm-passed", "operator", "checked installed version", dry)
				accepted := running == "exact" || running == "short" || running == "descendant"
				if accepted && err != nil || !accepted && !errors.Is(err, errDeploymentProposal) {
					t.Fatalf("confirm-passed accepted=%t: %v", accepted, err)
				}
				if dry || !accepted {
					if len(f.tracker.bodies) != before || lastState(f) != "paused" {
						t.Fatalf("recovery changed paused barrier: state=%s comments=%q", lastState(f), f.tracker.bodies[before:])
					}
				} else if lastState(f) != "passed" || len(f.tracker.bodies) != before+1 {
					t.Fatalf("recovery not recorded: state=%s comments=%q", lastState(f), f.tracker.bodies[before:])
				}
				if h.builds != builds || h.restarts != restarts || h.smokes != smokes {
					t.Fatal("confirm-passed ran deployment or smoke")
				}
			})
		}
	}
}

func TestSelfDeployConfirmPassedAcceptsContainedVersion(t *testing.T) {
	for _, versionKind := range []string{"exact", "short", "descendant"} {
		t.Run(versionKind, func(t *testing.T) {
			f, host := newSelfDeployFixture(t)
			repo := f.repos[0].Path
			sha := f.main
			f.prBody["merge_commit_sha"] = sha
			host.guardErr = errors.New("guard unavailable")
			firstServe(t, f, host)
			f.runtime.Version = sha
			switch versionKind {
			case "short":
				f.runtime.Version = sha[:7]
			case "descendant":
				tree := gitMergeTest(t, repo, "rev-parse", "HEAD^{tree}")
				f.runtime.Version = gitMergeTest(t, repo, "commit-tree", tree, "-p", sha, "-m", "later deployment")
			}
			before := len(f.tracker.bodies)
			for _, dry := range []bool{true, false} {
				if err := f.runtime.ResumeDeployment(context.Background(), "ENG-1", "q1", sha, "confirm-passed", "operator", "manual deployment verified", dry); err != nil {
					t.Fatal(err)
				}
				if dry && len(f.tracker.bodies) != before || !dry && lastState(f) != "passed" {
					t.Fatalf("confirmation state: dry=%t receipts=%q", dry, f.tracker.bodies[before:])
				}
			}
		})
	}
}

// unreadTickets hides the ticket from the snapshot or fails it, as a ledger
// outage or a lost project mapping would.
type unreadTickets struct {
	*mergeIssues
	err    error
	hidden bool
}

func (u *unreadTickets) Snapshot(ctx context.Context, projects []string, since time.Time) ([]task.Issue, error) {
	if u.err != nil {
		return nil, u.err
	}
	if u.hidden {
		return nil, nil
	}
	return u.mergeIssues.Snapshot(ctx, projects, since)
}

func TestSelfDeployDrainEndsWhenTicketUnread(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		refused, snapshotErr, hidden, humanDrain bool
	}{
		{name: "repository refused", refused: true},
		{name: "snapshot error", snapshotErr: true},
		{name: "ticket not visible", hidden: true},
		{name: "refused and snapshot error", refused: true, snapshotErr: true},
		{name: "human drain kept", hidden: true, humanDrain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := newSelfDeployFixture(t)
			now := time.Now()
			f.runtime.Now = func() time.Time { return now }
			store := &unreadTickets{mergeIssues: f.tracker}
			f.runtime.Clients[f.repos[0].Path] = store
			orca := f.runtime.Orca.(*fakeOrca)
			if tc.humanDrain {
				if err := maintenance.SetWithin("draining", time.Second); err != nil {
					t.Fatal(err)
				}
			}
			release, err := maintenance.Write()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if release != nil {
					release()
				}
			})
			_ = serveAs(f, h, "old")
			if maintenanceMode(t) != "draining" || !markerExists(f, selfSHA, "idle-wait") || lastState(f) != "pending" {
				t.Fatalf("idle wait did not start: mode=%s idle-wait=%t state=%s", maintenanceMode(t), markerExists(f, selfSHA, "idle-wait"), lastState(f))
			}
			if tc.refused {
				orca.automations = receipt(fmt.Sprintf(`{"automations":[{"enabled":true,"runContext":{"path":%q}}]}`, f.repos[0].Path))
			}
			if tc.snapshotErr {
				store.err = errors.New("ledger unavailable")
			}
			store.hidden = tc.hidden
			now = now.Add(selfDeployIdleWait)
			_ = serveAs(f, h, "old")
			want := "running"
			if tc.humanDrain {
				want = "draining"
			}
			if mode := maintenanceMode(t); mode != want || h.builds != 0 || lastState(f) != "pending" {
				t.Fatalf("drain outlived the idle wait: mode=%s want=%s builds=%d state=%s", mode, want, h.builds, lastState(f))
			}
			if markerExists(f, selfSHA, "drained") || markerExists(f, selfSHA, "idle-wait") || !markerExists(f, selfSHA, "idle-timeout") {
				t.Fatalf("markers: drained=%t idle-wait=%t idle-timeout=%t", markerExists(f, selfSHA, "drained"), markerExists(f, selfSHA, "idle-wait"), markerExists(f, selfSHA, "idle-timeout"))
			}
			orca.automations = receipt(`{"automations":[]}`)
			store.err, store.hidden = nil, false
			release()
			release = nil
			now = now.Add(selfDeployIdleRetry)
			firstServe(t, f, h)
			if h.builds != 1 || lastState(f) != "deploy-intent" {
				t.Fatalf("deployment lost after the release: builds=%d state=%s", h.builds, lastState(f))
			}
		})
	}
}

func commitOnto(t *testing.T, repo, parent string, files map[string]string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	gitMergeTest(t, repo, "worktree", "add", "--detach", wt, parent)
	defer gitMergeTest(t, repo, "worktree", "remove", "--force", wt)
	for rel, content := range files {
		full := filepath.Join(wt, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	gitMergeTest(t, wt, "add", "-A")
	gitMergeTest(t, wt, "commit", "-m", "test commit")
	return gitMergeTest(t, wt, "rev-parse", "HEAD")
}

func TestSelfDeploySkipsInstallWithoutBinaryChange(t *testing.T) {
	const movedContent = "package moved\n\nfunc Value() string {\n\treturn \"moved binary input content\"\n}\n"
	cases := []struct {
		name         string
		runningFiles map[string]string
		files        map[string]string
		wantSkip     bool
	}{
		{
			name: "docs and roles",
			files: map[string]string{
				"driver/README.md":                         "docs\n",
				"driver/testdata/x.md":                     "testdata doc\n",
				"core/roles/intake.md":                     "role\n",
				"scripts/local-runner/maintenance/OF-1.md": "note\n",
			},
			wantSkip: true,
		},
		{
			name:     "go tests",
			files:    map[string]string{"driver/internal/scheduler/x_test.go": "package scheduler\n"},
			wantSkip: true,
		},
		{
			name:  "go source",
			files: map[string]string{"driver/internal/scheduler/x.go": "package scheduler\n"},
		},
		{
			name:  "module sums",
			files: map[string]string{"driver/go.sum": "example.com/x v1.0.0 h1:abc=\n"},
		},
		{
			name:  "embedded unit",
			files: map[string]string{"driver/deploy/systemd/x.service": "[Unit]\n"},
		},
		{
			name:  "embedded prices",
			files: map[string]string{"driver/internal/usage/prices.json": "{}\n"},
		},
		{
			name:  "testdata",
			files: map[string]string{"driver/testdata/x.json": "{}\n"},
		},
		{
			name:  "build file",
			files: map[string]string{"driver/Makefile": "all:\n"},
		},
		{
			name:         "binary input moved out of driver",
			runningFiles: map[string]string{"driver/internal/moved/moved.go": movedContent},
			files:        map[string]string{"docs/moved.go": movedContent},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, h := newSelfDeployFixture(t)
			repo := f.repos[0].Path
			running := f.main
			if len(tc.runningFiles) > 0 {
				running = commitOnto(t, repo, f.main, tc.runningFiles)
			}
			squashFiles := map[string]string{"feature": "feature"}
			for k, v := range tc.files {
				squashFiles[k] = v
			}
			squash := commitOnto(t, repo, f.main, squashFiles)
			if err := os.WriteFile(h.driver, fakeDriver(running), 0700); err != nil {
				t.Fatal(err)
			}
			f.runtime.Version = running
			f.prBody["merge_commit_sha"] = squash
			err := (&Scheduler{Config: f.config, Repositories: f.repos, Backend: f.runtime}).Tick(context.Background())
			if tc.wantSkip {
				if err != nil {
					t.Fatalf("Tick returned error on skip path: %v", err)
				}
				if h.builds != 0 || h.restarts != 0 || h.guard != nil || h.smokes != 1 {
					t.Fatalf("skip path ran install or missed smoke: builds=%d restarts=%d guard=%v smokes=%d", h.builds, h.restarts, h.guard, h.smokes)
				}
				if _, statErr := os.Stat(filepath.Join(f.runtime.StateRoot, "maintenance.json")); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("skip path touched maintenance.json: statErr=%v", statErr)
				}
				if markerExists(f, squash, markerIdleWait) {
					t.Fatalf("skip path created idle-wait marker for %s", squash)
				}
				receipts := strings.Join(f.tracker.bodies, "\n")
				if !strings.Contains(receipts, `"state":"deploy-intent"`) || !strings.Contains(receipts, `"state":"smoke-intent"`) || lastState(f) != "passed" || f.tracker.issue.State.Name != "Done" {
					t.Fatalf("skip path receipts or state unexpected: state=%s last=%s receipts=%q", f.tracker.issue.State.Name, lastState(f), receipts)
				}
				return
			}
			if err == nil {
				t.Fatal("Tick returned nil on install path; expected restart error")
			}
			if h.builds != 1 || h.restarts != 1 || lastState(f) != "deploy-intent" || maintenanceMode(t) != "draining" {
				t.Fatalf("install path unexpected: builds=%d restarts=%d state=%s mode=%s", h.builds, h.restarts, lastState(f), maintenanceMode(t))
			}
		})
	}
}

func TestBinaryIdenticalDriverCountsAsDeployed(t *testing.T) {
	cases := []struct {
		name     string
		binary   bool
		accepted bool
	}{
		{name: "docs only", binary: false, accepted: true},
		{name: "binary change", binary: true, accepted: false},
	}
	for _, tc := range cases {
		t.Run("confirm-passed/"+tc.name, func(t *testing.T) {
			f, h := newSelfDeployFixture(t)
			repo := f.repos[0].Path
			files := map[string]string{"feature": "feature", "driver/README.md": "x"}
			if tc.binary {
				files["driver/x.go"] = "package driver\n"
			}
			sha := commitOnto(t, repo, f.main, files)
			f.prBody["merge_commit_sha"] = sha
			firstServe(t, f, h)
			h.smokeOut, h.smokeErr = nil, errors.New("driver.toml does not load")
			_ = serveAs(f, h, sha)
			_ = serveAs(f, h, "old")
			if lastState(f) != "paused" {
				t.Fatalf("rollback not paused: state=%s", lastState(f))
			}
			recovered := *f.runtime
			recovered.GitHub = nil
			recovered.Version = f.main
			if err := os.WriteFile(h.driver, fakeDriver(f.main), 0700); err != nil {
				t.Fatal(err)
			}
			err := recovered.ResumeDeployment(context.Background(), "ENG-1", "q1", sha, "confirm-passed", "operator", "checked installed version", false)
			if tc.accepted {
				if err != nil {
					t.Fatalf("confirm-passed rejected binary-identical driver: %v", err)
				}
				if lastState(f) != "passed" {
					t.Fatalf("confirm-passed state = %s, want passed", lastState(f))
				}
			} else {
				if !errors.Is(err, errDeploymentProposal) {
					t.Fatalf("confirm-passed err = %v, want errDeploymentProposal", err)
				}
				if lastState(f) != "paused" {
					t.Fatalf("confirm-passed state = %s, want paused", lastState(f))
				}
			}
		})

		t.Run("landed-done/"+tc.name, func(t *testing.T) {
			f, host := newSelfDeployFixture(t)
			repo := f.repos[0].Path
			files := map[string]string{"driver/README.md": "x"}
			if tc.binary {
				files["driver/x.go"] = "package driver\n"
			}
			sha := commitOnto(t, repo, f.main, files)
			proposal := resolver.Resolution{Action: "landed-done", PR: 133, SHA: sha, Reason: "verified"}
			runtime, tracker, ticket := landedDoneRuntime(t, proposal, "ok", nil)
			runtime.Version = f.main
			runtime.DriverPath = host.driver
			runtime.Run = host.run
			runtime.Clients[repo] = tracker
			runtime.Repositories[repo] = runtime.Repositories[ticket.Repo]
			ticket.Repo = repo
			if err := runtime.applyResolution(context.Background(), ticket); err != nil {
				t.Fatal(err)
			}
			if tc.accepted {
				if tracker.issue.State.Name != "Done" {
					t.Fatalf("landed-done state = %s, want Done (comments=%q)", tracker.issue.State.Name, tracker.bodies)
				}
			} else {
				receipts := strings.Join(tracker.bodies, "\n")
				if tracker.issue.State.Name == "Done" || !strings.Contains(receipts, "installed driver does not contain the merge SHA") {
					t.Fatalf("landed-done accepted binary change: state=%s comments=%q", tracker.issue.State.Name, tracker.bodies)
				}
			}
		})
	}
}
