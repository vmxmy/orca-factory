package scheduler

import (
	"encoding/json"
	"strings"
	"time"
)

const (
	crossReviewPrefix      = "cross-review-v1: "
	crossReviewUnavailable = "unavailable"
	crossReviewListLimit   = 50
)

// crossReviewClasses are the blocks two reviewers could clear without a person.
// An escalation of any other class, or of none, is not reviewed at all.
var crossReviewClasses = map[string]bool{"scope-extension": true, "brief-interpretation": true}

// crossReviewForbidden holds paths no model may clear, on top of a repository's
// own lane 3 and manual globs. The driver matches them itself because ticket
// text can steer both reviewers at once.
var crossReviewForbidden = []string{".github/*", ".env*", "*/.env*", ".dev.vars*", "*secrets*", "*migrations/*", "wrangler*", "*/wrangler*", "deploy/*", "*/deploy/*", "scripts/agent-gates/*"}

type crossReviewOpinion struct {
	Reviewer         string `json:"reviewer"`
	Verdict          string `json:"verdict"`
	ExpandsAuthority bool   `json:"expands_authority"`
	Reason           string `json:"reason"`
}

// crossReviewRecord is shadow data for judging the reviewers later. Nothing
// reads it to decide ownership, merging or budgets.
type crossReviewRecord struct {
	Version      int                  `json:"version"`
	TicketID     string               `json:"ticket_id"`
	Dispatch     string               `json:"dispatch"`
	Class        string               `json:"class"`
	Head         string               `json:"head"`
	Base         string               `json:"base"`
	Paths        int                  `json:"paths"`
	OutsideScope []string             `json:"outside_scope"`
	Forbidden    []string             `json:"forbidden"`
	Opinions     []crossReviewOpinion `json:"opinions"`
	WouldRelease bool                 `json:"would_release"`
	Reason       string               `json:"reason"`
	At           time.Time            `json:"at"`
}

// crossReviewDecision is what a later release step would decide; the gate on
// the final head is not part of the shadow run and would still be required.
func crossReviewDecision(forbidden []string, opinions []crossReviewOpinion) (bool, string) {
	if len(forbidden) > 0 {
		return false, "forbidden path: " + forbidden[0]
	}
	if len(opinions) != 2 {
		return false, "two reviewer opinions required"
	}
	for _, o := range opinions {
		switch {
		case o.Verdict != "green":
			return false, o.Reviewer + " " + o.Verdict
		case o.ExpandsAuthority:
			return false, o.Reviewer + " reports new authority"
		}
	}
	return true, "both reviewers green"
}

// Only a complete object at the end of stdout counts, as for the lane reviewer;
// anything else is unavailable, never green.
func parseCrossReviewOpinion(name, output string) crossReviewOpinion {
	output = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(output), "```"))
	for i := 0; i < len(output); i++ {
		if output[i] != '{' {
			continue
		}
		var result struct {
			Step             string `json:"step"`
			Verdict          string `json:"verdict"`
			ExpandsAuthority *bool  `json:"expands_authority"`
			Reason           string `json:"reason"`
		}
		if json.Unmarshal([]byte(output[i:]), &result) == nil && result.Step == "cross-review" && (result.Verdict == "green" || result.Verdict == "red") && result.ExpandsAuthority != nil && strings.TrimSpace(result.Reason) != "" {
			return crossReviewOpinion{Reviewer: name, Verdict: result.Verdict, ExpandsAuthority: *result.ExpandsAuthority, Reason: ledgerLine(result.Reason)}
		}
	}
	return crossReviewOpinion{Reviewer: name, Verdict: crossReviewUnavailable, Reason: "no verdict JSON"}
}

// classifyCrossReviewPaths partitions NUL-delimited git diff paths into
// forbidden and outside-scope buckets without touching the filesystem.
func classifyCrossReviewPaths(names string, scope, forbiddenGlobs []string) (paths int, outsideScope, forbidden []string) {
	for _, name := range strings.Split(strings.TrimRight(names, "\x00"), "\x00") {
		if name == "" {
			continue
		}
		paths++
		if matchesAny(forbiddenGlobs, name) {
			forbidden = appendLimited(forbidden, name)
		}
		if !matchesAny(scope, name) {
			outsideScope = appendLimited(outsideScope, name)
		}
	}
	return paths, outsideScope, forbidden
}
