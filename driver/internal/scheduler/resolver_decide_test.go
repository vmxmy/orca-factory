package scheduler

import (
	"strings"
	"testing"

	"github.com/vmxmy/orca-factory/driver/internal/resolver"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

func TestSelectResolverTier(t *testing.T) {
	t.Run("falls back from resolver to strong to default", func(t *testing.T) {
		got := selectResolverTier(nil, map[string]string{
			"AGENT_TIER_STRONG":  "codex:gpt-6:high",
			"AGENT_TIER_DEFAULT": "codex:gpt-5:medium",
		})
		if got.TierKey != "AGENT_TIER_STRONG" || got.Tier != "codex:gpt-6:high" || got.Top || got.Frozen {
			t.Fatalf("got=%+v", got)
		}
	})

	t.Run("frozen non-waiting round keeps recorded agent/model/effort", func(t *testing.T) {
		res := &resolver.Record{Phase: "dispatched", Agent: "claude", Model: "opus", Effort: "high"}
		got := selectResolverTier(res, map[string]string{"AGENT_ROLE_RESOLVER": "codex:gpt-6:high"})
		if !got.Frozen || got.Tier != "claude:opus:high" {
			t.Fatalf("got=%+v", got)
		}
	})

	t.Run("top waiting round follows changed configuration and flags drift", func(t *testing.T) {
		res := &resolver.Record{Phase: "waiting", Top: true, Agent: "claude", Model: "old", Effort: "high"}
		got := selectResolverTier(res, map[string]string{"AGENT_ROLE_RESOLVER_TOP": "claude:new:xhigh"})
		if !got.Top || got.TierKey != "AGENT_ROLE_RESOLVER_TOP" || got.Tier != "claude:new:xhigh" || !got.RecordedChanged || got.Recorded != "claude:old:high" {
			t.Fatalf("got=%+v", got)
		}
	})
}

func TestScrubResolverEvidence(t *testing.T) {
	origTicket := Ticket{
		ID:         "t1",
		Resolution: &resolver.Record{Version: 1, Attempt: 1, Spec: "huge-prompt"},
	}
	origComments := []task.Comment{
		{Body: resolver.Prefix + `{"version":1,"attempt":1,"spec":"secret-spec","phase":"waiting"}`},
	}
	gotTicket, gotComments := scrubResolverEvidence(origTicket, origComments)
	if gotTicket.Resolution.Spec != "" || origTicket.Resolution.Spec != "huge-prompt" {
		t.Fatalf("ticket spec not scrubbed immutably: got=%q orig=%q", gotTicket.Resolution.Spec, origTicket.Resolution.Spec)
	}
	if strings.Contains(gotComments[0].Body, "secret-spec") || !strings.Contains(origComments[0].Body, "secret-spec") {
		t.Fatalf("comment spec not scrubbed immutably: got=%q orig=%q", gotComments[0].Body, origComments[0].Body)
	}
}
