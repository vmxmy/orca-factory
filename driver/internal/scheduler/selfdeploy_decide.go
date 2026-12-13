package scheduler

import (
	"strconv"
	"strings"
	"time"
)

type selfDeployIdleDecision struct {
	Done         bool
	TimedOut     bool
	ShouldReport bool
	ReportStep   time.Duration
	Started      time.Time
	Elapsed      time.Duration
}

func selfDeployFlag(self bool) string {
	if self {
		return "1"
	}
	return ""
}

func guardUnit(sha string) string {
	return "orca-factory-self-deploy-guard-" + sha[:12]
}

// DriverBinaryInput reports whether a repository-relative path can affect the
// compiled driver binary.
func DriverBinaryInput(path string) bool {
	return strings.HasPrefix(path, "driver/") && !strings.HasSuffix(path, ".md") && !strings.HasSuffix(path, "_test.go")
}

// decideSelfDeployCooldown parses an idle-timeout marker ("<RFC3339Nano> <count>")
// and returns the next round number plus any remaining cooldown duration.
func decideSelfDeployCooldown(raw string, now time.Time, retryWindow time.Duration) (round int, remaining time.Duration, err error) {
	if raw == "" {
		return 1, 0, nil
	}
	timestamp, count, _ := strings.Cut(raw, " ")
	timedOut, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return 0, 0, err
	}
	timeouts, err := strconv.Atoi(count)
	if err != nil {
		return 0, 0, err
	}
	rem := timedOut.Add(retryWindow).Sub(now)
	if rem < 0 {
		rem = 0
	}
	return timeouts + 1, rem, nil
}

// decideSelfDeployIdleWait evaluates one tick of the self-deployment idle wait
// from the persisted marker payload and whether admitted writes remain. Live
// sessions run outside the driver unit and do not block installation.
func decideSelfDeployIdleWait(raw string, writersActive bool, now time.Time, reportInterval, waitLimit time.Duration) (selfDeployIdleDecision, error) {
	startText, reportedText, _ := strings.Cut(raw, " ")
	started, err := time.Parse(time.RFC3339Nano, startText)
	if err != nil {
		return selfDeployIdleDecision{}, err
	}
	reported, err := time.ParseDuration(reportedText)
	if err != nil {
		return selfDeployIdleDecision{}, err
	}
	if !writersActive {
		return selfDeployIdleDecision{Done: true, Started: started}, nil
	}
	elapsed := now.Sub(started)
	step := elapsed.Truncate(reportInterval)
	return selfDeployIdleDecision{
		Done:         false,
		TimedOut:     elapsed >= waitLimit,
		ShouldReport: step > reported,
		ReportStep:   step,
		Started:      started,
		Elapsed:      elapsed,
	}, nil
}
