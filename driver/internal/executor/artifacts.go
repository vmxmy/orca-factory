package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

const briefTemplate = `# {{.Ticket.Identifier}} / {{.Unit}}
Target: {{.Ticket.Title}}
Change:
{{.Ticket.Todo}}
CHECK: {{.Ticket.Check}}
SCOPE: {{.Ticket.Scope}}
CHECK_TEST_FILES: {{.Ticket.TestFiles}}
CHECK_ASSERTION: {{.Ticket.Assertion}}
Gate spec: {{.Spec}}
Branch: {{.Branch}}
`
const specTemplate = `UNIT: {{.Unit}}
SCOPE: {{.Ticket.Scope}}
CHECK: {{.Ticket.Check}}
CHECK_IS_NEW_TEST: {{if .Ticket.NewTest}}yes{{else}}no{{end}}
CHECK_TEST_FILES: {{.Ticket.TestFiles}}
CHECK_ASSERTION: {{.Ticket.Assertion}}
LANE: {{.Ticket.Lane}}
`

// readRole reads a role prompt from the repository's installed agent-gates copy.
// Rules live there so they change without a driver release; a missing role
// fails instead of starting an agent without its instructions.
func readRole(repo, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(repo, "scripts", "agent-gates", "roles", name))
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("role prompt %s missing", name)
	}
	return strings.TrimRight(string(b), "\n"), nil
}

// workerTaskSpec is driver-worker.md, the optional project local-worker.md, then
// optional skills, and the ticket brief.
func workerTaskSpec(repo, brief string, skills []string) (string, error) {
	role, err := readRole(repo, "driver-worker.md")
	if err != nil {
		return "", err
	}
	parts := []string{role}
	if local, err := readRole(repo, "local-worker.md"); err == nil {
		parts = append(parts, local)
	}
	if len(skills) > 0 {
		parts = append(parts, "开工前用 Skill 工具依次加载："+strings.Join(skills, ",")+"。这些 skill 与本角色的限制冲突时，以本角色为准。")
	}
	return strings.Join(append(parts, brief), "\n\n"), nil
}

func writeArtifacts(c Config, t Ticket, branch string) (string, string, error) {
	dir := filepath.Join(c.Root, c.Repository, t.Identifier)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", errors.New("cannot create ticket state directory")
	}
	spec := filepath.Join(dir, "gate.spec")
	data := struct {
		Ticket             Ticket
		Unit, Spec, Branch string
	}{t, c.Unit, spec, branch}
	var brief string
	for _, item := range []struct{ name, source string }{{"gate.spec", specTemplate}, {"brief.md", briefTemplate}} {
		tmpl, err := template.New(item.name).Parse(item.source)
		if err != nil {
			return "", "", errors.New("invalid artifact template")
		}
		var b bytes.Buffer
		if err = tmpl.Execute(&b, data); err != nil {
			return "", "", errors.New("artifact rendering failed")
		}
		if err = os.WriteFile(filepath.Join(dir, item.name), b.Bytes(), 0600); err != nil {
			return "", "", errors.New("artifact write failed")
		}
		if item.name == "brief.md" {
			brief = b.String()
		}
	}
	return brief, spec, nil
}
func gateVerdict(output string) (string, error) {
	verdict := ""
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "VERDICT" {
			if len(fields) != 2 || verdict != "" || (fields[1] != "green" && fields[1] != "red") {
				return "", errors.New("invalid gate verdict")
			}
			verdict = fields[1]
		}
	}
	if verdict == "" {
		return "", errors.New("missing gate verdict")
	}
	return verdict, nil
}

type reviewResult struct {
	Verdict  string          `json:"verdict"`
	Step     string          `json:"step"`
	Reason   string          `json:"reason"`
	Evidence json.RawMessage `json:"evidence"`
}

// Only a complete JSON object at the end of stdout is authoritative; an earlier
// green object followed by prose or another result cannot approve a diff.
func parseReviewResult(output string) (reviewResult, error) {
	output = strings.TrimSpace(output)
	// Reviewers often wrap the final object in a Markdown fence; only the closing fence may follow it.
	output = strings.TrimSpace(strings.TrimSuffix(output, "```"))
	for i := 0; i < len(output); i++ {
		if output[i] != '{' {
			continue
		}
		var result reviewResult
		if json.Unmarshal([]byte(output[i:]), &result) == nil && result.Step == "review" && (result.Verdict == "green" || result.Verdict == "red") {
			return result, nil
		}
	}
	return reviewResult{}, errors.New("missing reviewer verdict JSON")
}
func reviewVerdict(output string) (string, error) {
	result, err := parseReviewResult(output)
	return result.Verdict, err
}

func reviewFollowUps(output string) string {
	result, err := parseReviewResult(output)
	if err != nil || result.Verdict != "green" {
		return ""
	}
	_, followUps, _ := strings.Cut(result.Reason, "后续建议：")
	return strings.TrimSpace(followUps)
}

// reviewFindings keeps only reason and evidence of a parsed red: the reviewer's
// prose before the JSON is not part of its verdict.
func reviewFindings(output string) string {
	result, err := parseReviewResult(output)
	if err != nil || result.Verdict != "red" {
		return ""
	}
	findings := "reason: " + result.Reason
	if len(result.Evidence) > 0 {
		findings += "\nevidence: " + string(result.Evidence)
	}
	return findings
}

// ParseTicket reads explicit ticket fields without interpreting ticket text as
// shell commands during parsing. CHECK is executed only later by the repo gate.
func ParseTicket(id, identifier, title, description string) (Ticket, error) {
	t := Ticket{ID: id, Identifier: identifier, Title: title, Lane: 2}
	fields := map[string][]string{}
	section := ""
	known := func(s string) bool {
		switch s {
		case "要做", "CHECK", "SCOPE", "CHECK_TEST_FILES", "CHECK_IS_NEW_TEST", "CHECK_ASSERTION":
			return true
		}
		return false
	}
	clean := func(s string) string { return strings.Trim(strings.TrimSpace(s), "` ") }
	// Single-line fields end at their own line; the following 断言 line belongs to the ticket text.
	singleLine := func(s string) bool {
		return s == "CHECK" || s == "CHECK_TEST_FILES" || s == "CHECK_IS_NEW_TEST" || s == "CHECK_ASSERTION"
	}
	seen := map[string]bool{}
	start := func(field string) error {
		if field != "要做" && seen[field] {
			return fmt.Errorf("ticket repeats field %s", field)
		}
		seen[field] = true
		return nil
	}
	for _, line := range strings.Split(description, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			continue
		}
		heading := strings.HasPrefix(trimmed, "#")
		text := strings.TrimPrefix(clean(strings.TrimLeft(trimmed, "#")), "**")
		text = strings.TrimSuffix(text, "**")
		if heading {
			// A heading may carry a note, e.g. 「## 要做（接口票）」 or 「## SCOPE (新建)」.
			if i := strings.IndexAny(text, "（("); i > 0 {
				text = strings.TrimSpace(text[:i])
			}
		}
		if known(text) {
			if err := start(text); err != nil {
				return Ticket{}, err
			}
			section = text
			continue
		}
		key, value, ok := strings.Cut(text, ":")
		if !ok {
			key, value, ok = strings.Cut(text, "：")
		}
		key = strings.TrimSuffix(clean(key), "**")
		if ok && known(key) {
			if err := start(key); err != nil {
				return Ticket{}, err
			}
			section = key
			if value = clean(strings.TrimPrefix(value, "**")); value != "" {
				fields[key] = append(fields[key], value)
				if singleLine(key) {
					section = ""
				}
			}
			continue
		}
		// 要做 keeps its own 断言 lines and ### subheadings, matching Feishu intake validation.
		inTodo := section == "要做"
		if ok && key == "断言" && !inTodo {
			section = ""
			continue
		}
		if heading && (!inTodo || len(trimmed)-len(strings.TrimLeft(trimmed, "#")) <= 2) {
			section = ""
		}
		if section != "" {
			fields[section] = append(fields[section], clean(line))
		}
	}
	t.Todo = strings.TrimSpace(strings.Join(fields["要做"], "\n"))
	t.Check = strings.TrimSpace(strings.Join(fields["CHECK"], " "))
	t.Scope = strings.TrimSpace(strings.Join(fields["SCOPE"], " "))
	t.TestFiles = strings.TrimSpace(strings.Join(fields["CHECK_TEST_FILES"], " "))
	t.Assertion = strings.TrimSpace(strings.Join(fields["CHECK_ASSERTION"], " "))
	t.NewTest = strings.TrimSpace(strings.Join(fields["CHECK_IS_NEW_TEST"], " ")) == "yes"
	if t.Todo == "" || t.Check == "" || t.Scope == "" {
		return Ticket{}, fmt.Errorf("ticket requires 要做, CHECK and SCOPE")
	}
	return t, nil
}

// ParseReviewVerdict exposes the reviewer verdict contract to the live self-test.
func ParseReviewVerdict(output string) (string, error) { return reviewVerdict(output) }
