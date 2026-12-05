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

// The intake confirm card's callback contract (OF-723): the button names
// the thread root and the fingerprint of the draft the card shows.
const (
	ConfirmAction    = "intake_confirm"
	ConfirmThreadKey = "thread"
	ConfirmDraftKey  = "draft"
)

// ConfirmTicket is one draft ticket as the confirm card shows it.
type ConfirmTicket struct {
	Title, Deps      string
	Lane, ScopeFiles int
}

// ConfirmCard asks the requester to submit the validated draft. Titles and
// dependencies come from the intake Agent's draft, so every element is
// plain_text.
func ConfirmCard(thread, draft string, tickets []ConfirmTicket) string {
	elements := make([]any, 0, len(tickets)+2)
	for _, t := range tickets {
		elements = append(elements, plainDiv(fmt.Sprintf("%s\nLANE %d · SCOPE %d 个文件 · 依赖：%s", t.Title, t.Lane, t.ScopeFiles, t.Deps)))
	}
	elements = append(elements,
		map[string]any{"tag": "button", "name": "intake_confirm", "text": buttonText("确认提交"), "type": "primary",
			"behaviors": []any{map[string]any{"type": "callback", "value": map[string]any{
				HumanActionKey: ConfirmAction, ConfirmThreadKey: thread, ConfirmDraftKey: draft,
			}}}},
		plainDiv("仅需求人可确认；也可回复“确认提交”"))
	return cardBody(fmt.Sprintf("待确认 · %d 张票", len(tickets)), "blue", elements)
}

// ConfirmedCard replaces the confirm card once the thread is submitted, so
// no button remains to press.
func ConfirmedCard(tickets []string, released bool) string {
	title := "已提交"
	if released {
		title = "已提交并放行"
	}
	return cardBody(title, "green", []any{plainDiv(title + "：" + strings.Join(tickets, "、"))})
}
