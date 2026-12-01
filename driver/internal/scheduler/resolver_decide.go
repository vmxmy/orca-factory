package scheduler

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/resolver"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

type resolverTierSelection struct {
	TierKey         string
	Tier            string
	Top             bool
	Frozen          bool
	Recorded        string
	Configured      string
	RecordedChanged bool
}

func readResolution(comments []task.Comment) (*resolver.Record, error) {
	rows := append([]task.Comment(nil), comments...)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].CreatedAt.Before(rows[j].CreatedAt) })
	var p *resolver.Record
	failures, failedAttempt := 0, 0
	topUsed := false
	for _, c := range rows {
		if p != nil && p.Phase == "applied" && strings.HasPrefix(c.Body, "Agent处置: ") {
			next := *p
			next.Phase = "waiting"
			next.RetryAt = time.Time{}
			p = &next
		}
		for _, line := range strings.Split(c.Body, "\n") {
			if !strings.HasPrefix(line, resolver.Prefix) {
				continue
			}
			var next resolver.Record
			if json.Unmarshal([]byte(strings.TrimPrefix(line, resolver.Prefix)), &next) != nil || next.Version != 1 || next.Attempt < 1 {
				return nil, errors.New("invalid resolver receipt")
			}
			switch {
			case next.Phase == "waiting" && next.Outcome == "failed":
				if next.Attempt != failedAttempt {
					failures, failedAttempt = failures+1, next.Attempt
				}
			case next.Phase == "waiting" && (next.Outcome == resolver.Undispatched || next.Outcome == resolver.ModelUnavailable):
			case next.Phase == "waiting" || next.Phase == "applied":
				failures, failedAttempt = 0, 0
			}
			topUsed = topUsed || next.Top || next.TopUsed
			next.TopUsed = topUsed
			if next.Phase == "applied" || (next.Phase == "waiting" && next.Outcome == "succeeded") {
				next.Top = false
			}
			p = &next
		}
	}
	if p != nil {
		p.Failures = failures
	}
	return p, nil
}

// resolutionLines lists every resolver record line in ledger time order.
func resolutionLines(comments []task.Comment) []string {
	rows := append([]task.Comment(nil), comments...)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].CreatedAt.Before(rows[j].CreatedAt) })
	var lines []string
	for _, c := range rows {
		for _, line := range strings.Split(c.Body, "\n") {
			if strings.HasPrefix(line, resolver.Prefix) {
				lines = append(lines, line)
			}
		}
	}
	return lines
}

// scrubResolverEvidence strips embedded Spec payloads from a ticket and its
// comment history without mutating the caller's slices or records.
func scrubResolverEvidence(t Ticket, comments []task.Comment) (Ticket, []task.Comment) {
	contextTicket := t
	if t.Resolution != nil {
		cp := *t.Resolution
		cp.Spec = ""
		contextTicket.Resolution = &cp
	}
	contextComments := append([]task.Comment(nil), comments...)
	for i := range contextComments {
		lines := strings.Split(contextComments[i].Body, "\n")
		for j, line := range lines {
			if strings.HasPrefix(line, resolver.Prefix) {
				var record resolver.Record
				if json.Unmarshal([]byte(strings.TrimPrefix(line, resolver.Prefix)), &record) == nil {
					record.Spec = ""
					raw, _ := json.Marshal(record)
					lines[j] = resolver.Prefix + string(raw)
				}
			}
		}
		contextComments[i].Body = strings.Join(lines, "\n")
	}
	return contextTicket, contextComments
}

// selectResolverTier resolves the effective resolver tier key and spec from
// repository env and any frozen/top resolver record.
func selectResolverTier(res *resolver.Record, env map[string]string) resolverTierSelection {
	tierKey := "AGENT_ROLE_RESOLVER"
	tier := env[tierKey]
	if tier == "" {
		tierKey = "AGENT_TIER_STRONG"
		tier = env[tierKey]
	}
	if tier == "" {
		tierKey = "AGENT_TIER_DEFAULT"
		tier = env[tierKey]
	}
	sel := resolverTierSelection{
		TierKey: tierKey,
		Tier:    tier,
		Top:     res != nil && res.Top,
		Frozen:  res != nil && res.Phase != "" && res.Phase != "waiting",
	}
	if sel.Top {
		sel.TierKey = "AGENT_ROLE_RESOLVER_TOP"
		sel.Tier = env[sel.TierKey]
		sel.Configured = sel.Tier
		if res.Agent != "" {
			recorded := strings.Join([]string{res.Agent, res.Model, res.Effort}, ":")
			sel.Recorded = recorded
			if res.Phase != "waiting" {
				sel.Tier = recorded
			} else if recorded != sel.Tier {
				sel.RecordedChanged = true
			}
		}
	}
	if sel.Frozen && res.Agent != "" {
		sel.Tier = strings.Join([]string{res.Agent, res.Model, res.Effort}, ":")
	}
	return sel
}
