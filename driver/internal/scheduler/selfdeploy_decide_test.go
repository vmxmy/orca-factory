package scheduler

import (
	"testing"
	"time"
)

func TestDecideSelfDeployCooldown(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	round, rem, err := decideSelfDeployCooldown("", base, 15*time.Minute)
	if err != nil || round != 1 || rem != 0 {
		t.Fatalf("empty: round=%d rem=%v err=%v", round, rem, err)
	}

	raw := base.Format(time.RFC3339Nano) + " 2"
	round, rem, err = decideSelfDeployCooldown(raw, base.Add(5*time.Minute), 15*time.Minute)
	if err != nil || round != 3 || rem != 10*time.Minute {
		t.Fatalf("cooling: round=%d rem=%v err=%v", round, rem, err)
	}

	round, rem, err = decideSelfDeployCooldown(raw, base.Add(20*time.Minute), 15*time.Minute)
	if err != nil || round != 3 || rem != 0 {
		t.Fatalf("elapsed: round=%d rem=%v err=%v", round, rem, err)
	}
}

func TestDecideSelfDeployIdleWait(t *testing.T) {
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	raw := started.Format(time.RFC3339Nano) + " -1ns"

	t.Run("idle immediately completes", func(t *testing.T) {
		got, err := decideSelfDeployIdleWait(raw, false, false, started.Add(5*time.Minute), 10*time.Minute, time.Hour)
		if err != nil || !got.Done || got.TimedOut || got.ShouldReport {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})

	t.Run("reports at interval boundary and waits", func(t *testing.T) {
		got, err := decideSelfDeployIdleWait(raw, true, false, started.Add(12*time.Minute), 10*time.Minute, time.Hour)
		if err != nil || got.Done || got.TimedOut || !got.ShouldReport || got.ReportStep != 10*time.Minute {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})

	t.Run("does not re-report same step", func(t *testing.T) {
		reportedRaw := started.Format(time.RFC3339Nano) + " 10m0s"
		got, err := decideSelfDeployIdleWait(reportedRaw, false, true, started.Add(15*time.Minute), 10*time.Minute, time.Hour)
		if err != nil || got.Done || got.TimedOut || got.ShouldReport {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})

	t.Run("times out at wait limit", func(t *testing.T) {
		got, err := decideSelfDeployIdleWait(raw, false, true, started.Add(time.Hour), 10*time.Minute, time.Hour)
		if err != nil || got.Done || !got.TimedOut || !got.ShouldReport || got.ReportStep != time.Hour {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})
}
