package scheduler

import (
	"reflect"
	"testing"
	"time"
)

func TestReclaimPrecheckBlocks(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	idleAt := now.Add(-2 * time.Hour).UnixMilli()
	recentAt := now.Add(-10 * time.Minute).UnixMilli()

	cases := []struct {
		name        string
		pinned      bool
		terminals   []terminalSnapshot
		terminalErr bool
		canClose    bool
		want        []string
	}{
		{
			name:     "closed workspace with idle shell terminal has no blockers",
			canClose: true,
			terminals: []terminalSnapshot{
				{AgentIdentity: "", LastOutputAt: idleAt},
			},
			want: nil,
		},
		{
			name:     "closed workspace with active agent terminal is blocked",
			canClose: true,
			terminals: []terminalSnapshot{
				{AgentIdentity: "codex", LastOutputAt: idleAt},
			},
			want: []string{"terminal-running"},
		},
		{
			name:     "closed workspace with recent terminal output is blocked",
			canClose: true,
			terminals: []terminalSnapshot{
				{AgentIdentity: "", LastOutputAt: recentAt},
			},
			want: []string{"terminal-running"},
		},
		{
			name:        "pinned and terminal list failure accumulate",
			pinned:      true,
			terminalErr: true,
			canClose:    true,
			want:        []string{"pinned", "terminal-unknown"},
		},
		{
			name:     "open ticket with idle terminal stays blocked",
			canClose: false,
			terminals: []terminalSnapshot{
				{AgentIdentity: "", LastOutputAt: idleAt},
			},
			want: []string{"terminal-running"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reclaimPrecheckBlocks(tc.pinned, tc.terminals, tc.terminalErr, tc.canClose, now)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got=%v want=%v", got, tc.want)
			}
		})
	}
}

func TestCanBackupReclaim(t *testing.T) {
	cases := []struct {
		name     string
		canClose bool
		blocks   []string
		want     bool
	}{
		{"closed dirty and unpushed", true, []string{"dirty", "unpushed"}, true},
		{"closed clean needs no backup", true, nil, false},
		{"closed with pinned cannot backup", true, []string{"dirty", "pinned"}, false},
		{"open ticket never backs up", false, []string{"dirty"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canBackupReclaim(tc.canClose, tc.blocks); got != tc.want {
				t.Fatalf("canBackupReclaim(%v, %v)=%v want=%v", tc.canClose, tc.blocks, got, tc.want)
			}
		})
	}
}
