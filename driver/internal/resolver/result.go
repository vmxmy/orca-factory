package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
	"strings"
)

// Resolution is a proposal; the scheduler still verifies all merge/deploy gates.
type Resolution struct {
	Branch  string         `json:"branch,omitempty"`
	Head    string         `json:"head,omitempty"`
	Title   string         `json:"title,omitempty"`
	Body    string         `json:"body,omitempty"`
	Action  string         `json:"action"`
	Reason  string         `json:"reason"`
	Handoff *merge.Handoff `json:"handoff,omitempty"`
	Queue   string         `json:"queue,omitempty"`
	PR      int            `json:"pr,omitempty"`
	SHA     string         `json:"sha,omitempty"`
	// Class identifies the escalation block for cross review and final review.
	Class string `json:"class,omitempty"`
	// Scope lists the files a scope-extension escalate asks a human to add.
	Scope []string `json:"scope,omitempty"`
}

// ScopeRequest is the file list an approver can accept as is.
func (p Resolution) ScopeRequest() []string {
	if p.Action != "escalate" || p.Class != "scope-extension" {
		return nil
	}
	return p.Scope
}

func ParseResult(body string) (Resolution, error) {
	var p Resolution
	if json.Unmarshal([]byte(body), &p) != nil || strings.TrimSpace(p.Reason) == "" || strings.ContainsAny(p.Reason, "\r\n") {
		return p, errors.New("invalid resolver result")
	}
	switch p.Action {
	case "ruling":
	case "open-pr":
		if strings.TrimSpace(p.Branch) == "" || strings.TrimSpace(p.Title) == "" || strings.TrimSpace(p.Body) == "" || len(p.Head) != 40 || strings.Trim(p.Head, "0123456789abcdef") != "" {
			return p, errors.New("resolver requires branch, full head SHA, title and body")
		}
		var raw struct {
			Handoff json.RawMessage `json:"handoff"`
		}
		if json.Unmarshal([]byte(body), &raw) != nil {
			return p, errors.New("invalid resolver result")
		}
		if raw.Handoff != nil || p.Handoff != nil {
			if p.Handoff == nil || p.Handoff.QueueID == "" || p.Handoff.Head != p.Head || p.Handoff.PR != 0 {
				return p, errors.New("open-pr handoff requires queue_id, the proposal head and pr 0")
			}
			if err := p.Handoff.Validated(); err != nil {
				return p, fmt.Errorf("open-pr requires validated merge handoff: %w", err)
			}
		}
	case "merge":
		if p.Handoff == nil || p.Handoff.QueueID == "" {
			return p, errors.New("resolver requires validated merge handoff")
		}
		if err := p.Handoff.Validated(); err != nil {
			return p, fmt.Errorf("resolver requires validated merge handoff: %w", err)
		}
	case "escalate":
		if strings.TrimSpace(p.Body) == "" {
			return p, errors.New("resolver escalation requires evidence body")
		}
	case "retry-workflow", "retry-smoke", "confirm-passed":
		if p.Queue == "" || len(p.SHA) != 40 || strings.Trim(p.SHA, "0123456789abcdef") != "" {
			return p, errors.New("resolver requires pinned deployment identity")
		}
	case "landed-done":
		if p.PR < 1 || len(p.SHA) != 40 || strings.Trim(p.SHA, "0123456789abcdef") != "" {
			return p, errors.New("resolver requires merged PR number and full merge SHA")
		}
	default:
		return p, errors.New("unknown resolver action")
	}
	return p, nil
}
