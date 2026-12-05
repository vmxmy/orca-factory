package feishu

import (
	"fmt"
	"strings"
)

// The intake approval card's callback contract. It shares the human-ticket
// card's value and form keys and differs in the action.
const (
	IntakeAction = "intake_review"
	VerbApprove  = "批准"
	VerbReject   = "驳回"
)

// IntakeCard asks the approvers to release or reject a submitted intake
// ticket. Approvers are open_ids from AGENT_FEISHU_APPROVERS.
type IntakeCard struct {
	Ticket, Title, URL string
	Lane, ScopeFiles   int
	Approvers          []string
}

func (c IntakeCard) button(name, label, verb, style string) map[string]any {
	return map[string]any{"tag": "button", "name": name, "text": buttonText(label), "type": style, "form_action_type": "submit",
		"behaviors": []any{map[string]any{"type": "callback", "value": map[string]any{
			HumanActionKey: IntakeAction, HumanVerbKey: verb, HumanTicketKey: c.Ticket,
		}}}}
}

// JSON renders the card. Title is ledger text, so it stays plain_text; the
// markdown element holds only the approvers' mentions.
func (c IntakeCard) JSON() string {
	var mentions strings.Builder
	mentions.WriteString("请审批：")
	for _, approver := range c.Approvers {
		fmt.Fprintf(&mentions, "<at id=%s></at>", approver)
	}
	elements := []any{
		plainDiv(c.Title),
		plainDiv(fmt.Sprintf("LANE %d · SCOPE %d 个文件", c.Lane, c.ScopeFiles)),
		map[string]any{"tag": "markdown", "content": mentions.String()},
		map[string]any{"tag": "form", "name": "intake_review_form", "elements": []any{
			map[string]any{"tag": "input", "name": HumanNoteField, "required": false, "placeholder": buttonText("驳回时填写理由")},
			c.button("intake_approve", "批准放行", VerbApprove, "primary"),
			c.button("intake_reject", "驳回", VerbReject, "danger"),
		}},
	}
	if c.URL != "" {
		elements = append(elements, map[string]any{"tag": "button", "text": buttonText("打开票据"), "type": "default",
			"behaviors": []any{map[string]any{"type": "open_url", "default_url": c.URL}}})
	}
	elements = append(elements, plainDiv(fmt.Sprintf("也可发文字：批准 %[1]s、驳回 %[1]s <理由>", c.Ticket)))
	return cardBody("待审批 "+c.Ticket, "orange", elements)
}
