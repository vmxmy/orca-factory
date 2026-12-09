package mergechannel

import (
	"errors"
	"testing"

	"github.com/vmxmy/orca-factory/driver/internal/merge"
)

func TestHandoffBranch(t *testing.T) {
	h := merge.Handoff{Identifier: "OF-466", Unit: "executor"}
	if got := HandoffBranch(&h); got != "agent/OF-466/executor" {
		t.Fatalf("branch = %q, want agent/OF-466/executor", got)
	}
}

func TestPolicyLane3BeforeLane2Review(t *testing.T) {
	env := map[string]string{
		"AGENT_LANE3_GLOBS": "deploy/*",
	}
	err := Policy(env, 2, false, []string{"src/a.go", "deploy/x"})
	if !errors.Is(err, merge.ErrHumanRequired) {
		t.Fatalf("Policy() = %v, want %v", err, merge.ErrHumanRequired)
	}
}
