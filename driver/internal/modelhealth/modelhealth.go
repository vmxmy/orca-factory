// Package modelhealth records model availability independently of dispatch policy.
package modelhealth

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"
)

const (
	OK              = "ok"
	Unavailable     = "unavailable"
	Unknown         = "unknown"
	DefaultCooldown = 30 * time.Minute
)

type Ref struct {
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

func Parse(value string) (Ref, error) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 || parts[0] == "" {
		return Ref{}, errors.New("model reference requires agent:model:effort")
	}
	return Ref{Agent: parts[0], Model: parts[1], Effort: parts[2]}, nil
}
func (r Ref) String() string { return r.Agent + ":" + r.Model + ":" + r.Effort }
func (r Ref) Key() string    { return r.Agent + ":" + r.Model }

type Status struct {
	Ref       Ref       `json:"ref"`
	State     string    `json:"state"`
	Reason    string    `json:"reason"`
	Until     time.Time `json:"until"`
	CheckedAt time.Time `json:"checkedAt"`
}

// usageLimit matches Claude's quota notice line, which ends at the limit name
// or continues with "· resets ...", not any sentence that mentions a limit.
// A probe that timed out counts as limited only when the line names its reset.
var (
	usageLimit      = regexp.MustCompile(`(?im)^\W*you['’]ve hit your [^\n]*\blimit[ \t]*(?:·|$)`)
	usageLimitReset = regexp.MustCompile(`(?im)^\W*you['’]ve hit your [^\n]*\blimit[ \t]*·[ \t]*resets\b`)
)

// codexUsageLimit matches Codex's quota notice line, which starts with ERROR:
// (allowing only leading horizontal whitespace) followed by the usage-limit sentence.
var (
	codexUsageLimit = regexp.MustCompile(`(?im)^[ \t]*error:[ \t]*you['’]ve hit your usage limit\.[^\n]*`)
	codexResetDate  = regexp.MustCompile(`(?i)\btry again at ([a-z]{3}) ([0-9]{1,2})(?:st|nd|rd|th), ([0-9]{4}) ([0-9]{1,2}:[0-9]{2}) (am|pm)\b`)
)

// loginRequired matches Claude's own authentication failure lines: the -p
// error and the interactive notice. The leading run may hold only symbols and
// spaces, so an agent quoting the notice inside a sentence does not match.
var loginRequired = regexp.MustCompile(`(?im)^[^\p{L}\p{N}\n]*(?:failed to authenticate[.:][ \t]*(?:oauth|api error: 401)\b|login expired[ \t]*·[ \t]*please run /login[ \t]*$)`)

var resetDate = regexp.MustCompile(`resets ([A-Z][a-z]{2} [0-9]{1,2}), ([0-9]{1,2}(?::[0-9]{2})?[ap]m) \(([^)]+)\)`)

func parseCodexReset(output string) time.Time {
	for _, line := range codexUsageLimit.FindAllString(output, -1) {
		match := codexResetDate.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		month := strings.ToUpper(match[1][:1]) + strings.ToLower(match[1][1:])
		stamp := fmt.Sprintf("%s %s, %s %s %s", month, match[2], match[3], match[4], strings.ToUpper(match[5]))
		if t, err := time.ParseInLocation("Jan 2, 2006 3:04 PM", stamp, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

// Classify retains only reason codes, never raw provider output.
func Classify(ref Ref, output string, err error, now time.Time) Status {
	s := Status{Ref: ref, State: Unknown, Reason: "unexpected_output", CheckedAt: now}
	lower := strings.ToLower(output)
	switch {
	case strings.Contains(lower, "not supported when using codex with a chatgpt account"):
		s.State, s.Reason = Unavailable, "model_not_supported"
	case loginRequired.MatchString(output):
		s.State, s.Reason = Unavailable, "login_required"
	case errors.Is(err, context.DeadlineExceeded) && !usageLimitReset.MatchString(output):
		s.Reason = "timeout"
	case usageLimit.MatchString(output):
		s.State, s.Reason = Unavailable, "usage_limit"
		if match := resetDate.FindStringSubmatch(output); match != nil {
			if loc, e := time.LoadLocation(match[3]); e == nil {
				layout := "2006 Jan 2 3pm"
				if strings.Contains(match[2], ":") {
					layout = "2006 Jan 2 3:04pm"
				}
				s.Until, _ = time.ParseInLocation(layout, fmt.Sprintf("%d %s %s", now.In(loc).Year(), match[1], match[2]), loc)
				if !s.Until.IsZero() && now.In(loc).Month() == time.December && s.Until.Month() == time.January {
					s.Until = s.Until.AddDate(1, 0, 0)
				}
			}
		}
	case codexUsageLimit.MatchString(output):
		s.State, s.Reason = Unavailable, "usage_limit"
		s.Until = parseCodexReset(output)
	case err != nil:
		s.Reason = "probe_failed"
	case strings.TrimSpace(output) == "ok":
		s.State, s.Reason = OK, "probe_ok"
	}
	if s.State == Unavailable && !s.Until.After(now) {
		s.Until = now.Add(DefaultCooldown)
	}
	return s
}
