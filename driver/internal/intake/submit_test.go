package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	im "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/vmxmy/orca-factory/driver/internal/feishu"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

// fakeLedger stands in for the project's issues.Store. Create mirrors the
// Feishu backend's adoption rule: both dependency lists must be explicit.
type fakeLedger struct {
	tasks   []issues.Task
	creates []issues.CreateInput
	updates []ledgerUpdate
	events  map[string][]string
	edits   []string
}

type ledgerUpdate struct{ id, state, add string }

func (l *fakeLedger) List(context.Context) ([]issues.Task, error) { return slices.Clone(l.tasks), nil }

func (l *fakeLedger) Create(_ context.Context, in issues.CreateInput) (issues.Task, error) {
	l.creates = append(l.creates, in)
	if in.Blockers == nil || in.Related == nil {
		return issues.Task{}, fmt.Errorf("explicit adoption required")
	}
	n := len(l.creates)
	task := issues.Task{URL: fmt.Sprintf("https://ledger.example/rec%d", n), Title: in.Title, Description: in.Description}
	task.Metadata = issues.Metadata{ID: fmt.Sprintf("canon-%d", n), Identifier: fmt.Sprintf("OF-%d", 100+n), State: in.State, Blockers: in.Blockers, Related: in.Related, Complete: true}
	l.tasks = append(l.tasks, task)
	return task, nil
}

func (l *fakeLedger) index(id string) (int, error) {
	i := slices.IndexFunc(l.tasks, func(t issues.Task) bool { return t.Metadata.ID == id || t.Metadata.Identifier == id })
	if i < 0 {
		return 0, fmt.Errorf("task %s not found", id)
	}
	return i, nil
}

func (l *fakeLedger) Read(_ context.Context, id string) (issues.Task, error) {
	i, err := l.index(id)
	if err != nil {
		return issues.Task{}, err
	}
	return l.tasks[i], nil
}

func (l *fakeLedger) UpdateIssue(_ context.Context, id, state string, add, _ []string) (task.Issue, error) {
	i, err := l.index(id)
	if err != nil {
		return task.Issue{}, err
	}
	l.updates = append(l.updates, ledgerUpdate{id: id, state: state, add: strings.Join(add, ",")})
	t := &l.tasks[i]
	if state != "" {
		t.Metadata.State = state
	}
	for _, label := range add {
		t.Labels.Nodes = append(t.Labels.Nodes, task.NamedID{ID: label, Name: label})
	}
	return t.Issue, nil
}

func (l *fakeLedger) Edit(_ context.Context, id string, raw []byte) (issues.Task, error) {
	i, err := l.index(id)
	if err != nil {
		return issues.Task{}, err
	}
	var patch struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &patch); err != nil {
		return issues.Task{}, err
	}
	l.edits = append(l.edits, patch.Description)
	l.tasks[i].Description = patch.Description
	return l.tasks[i], nil
}

func (l *fakeLedger) ListComments(_ context.Context, id string) ([]task.Comment, error) {
	var out []task.Comment
	for _, body := range l.events[id] {
		out = append(out, task.Comment{Body: body})
	}
	return out, nil
}

func (l *fakeLedger) CreateComment(_ context.Context, id, body string) (task.Comment, error) {
	if l.events == nil {
		l.events = map[string][]string{}
	}
	l.events[id] = append(l.events[id], body)
	return task.Comment{Body: body}, nil
}

func existingLedger() *fakeLedger {
	of12 := issues.Task{Title: "已有前置票"}
	of12.Metadata = issues.Metadata{ID: "canon-of12", Identifier: "OF-12", State: "Todo", Complete: true}
	return &fakeLedger{tasks: []issues.Task{of12}}
}

func draftReply(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return "整理好了，请核对：\n```intake-draft-v1\n" + string(b) + "\n```"
}

func draftTicket(key, scope string, deps ...string) map[string]any {
	t := map[string]any{"title": "网关确认提交 " + key, "要做": []string{"解析草稿", "需求人确认后建票"}, "CHECK": "cd driver && go test ./internal/intake -run TestIntakeSubmit", "SCOPE": scope,
		"正文": map[string]string{"现状": "网关没有提交路径", "断言": "确认后建票", "依赖说明": "无"}, "estimate": 3, "blockers": []string{}, "related": []string{}, "lane": 1}
	if key != "" {
		t["key"], t["depends_on"] = key, deps
	} else {
		t["blockers"] = deps
	}
	return t
}

type submitHarness struct {
	g        *Gateway
	dir      string
	ledger   *fakeLedger
	turns    []Turn
	replies  []string
	targets  []string
	answers  []string
	cards    []string
	confirms []string
	// confirmedReplies is len(replies) when the last confirm card arrived.
	confirmedReplies int
}

func newSubmitHarness(t *testing.T, ledger *fakeLedger, answers ...string) *submitHarness {
	t.Helper()
	checkout := t.TempDir()
	for _, f := range []string{"driver/internal/intake/gateway.go", ".env.example", "README.md"} {
		if err := os.MkdirAll(filepath.Join(checkout, filepath.Dir(f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(checkout, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := &submitHarness{dir: t.TempDir(), ledger: ledger, answers: answers}
	h.start(t, Project{Prefix: "OF", Name: "orca-factory", Remote: "github.com/vmxmy/orca-factory", Repo: "/repo/of", Enabled: true, Checkout: checkout, Ledger: ledger, Lane2Globs: "driver/*", Lane3Globs: ".env* *secrets*"})
	return h
}

// start builds a gateway over h.dir, so calling it again simulates a restart.
func (h *submitHarness) start(t *testing.T, p Project) {
	t.Helper()
	agent := func(_ context.Context, turn Turn) (string, error) {
		h.turns = append(h.turns, turn)
		if len(h.answers) == 0 {
			t.Fatalf("unexpected agent turn %q", turn.Prompt)
		}
		answer := h.answers[0]
		h.answers = h.answers[1:]
		return answer, nil
	}
	reply := func(_ context.Context, id, text string) error {
		h.replies = append(h.replies, text)
		h.targets = append(h.targets, id)
		return nil
	}
	// Confirm cards (OF-723) go to h.confirms, so h.cards keeps counting
	// approval cards only. A confirm card must follow a draft summary, reply
	// to the message that summary replied to, and be that summary's only
	// confirm card.
	replyCard := func(_ context.Context, id, card string) error {
		if !strings.Contains(card, `"action":"`+feishu.ConfirmAction+`"`) {
			h.cards = append(h.cards, card)
			return nil
		}
		n := len(h.replies)
		switch {
		case n == 0 || !strings.Contains(h.replies[n-1], "票面摘要"):
			t.Errorf("confirm card without a draft summary: %s", card)
		case h.targets[n-1] != id:
			t.Errorf("confirm card replies to %s, its draft summary to %s", id, h.targets[n-1])
		case n == h.confirmedReplies:
			t.Errorf("second confirm card for one draft summary: %s", card)
		}
		h.confirmedReplies = n
		h.confirms = append(h.confirms, card)
		return nil
	}
	g, err := New(h.dir, "oc_REDACTED", "ou_BOT_REDACTED", []string{"ou_REDACTED", "ou_MEMBER"}, []string{"ou_APPROVER1", "ou_APPROVER2"}, 1, []Project{p}, p.Remote, agent, reply, noopReact, replyCard, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.g = g
}

func (h *submitHarness) open(t *testing.T, thread, text string) {
	t.Helper()
	event := recordedEvent(t, "bot-event-message-at")
	event.Event.Message.MessageId = ptr(thread)
	event.Event.Message.Content = ptr(`{"text":"@_user_1 #OF ` + text + `"}`)
	h.handle(t, event)
}

func (h *submitHarness) say(t *testing.T, thread, id, sender, text string) {
	t.Helper()
	event := recordedEvent(t, "bot-event-thread-reply-no-at")
	event.Event.Message.MessageId = ptr(id)
	event.Event.Message.RootId = ptr(thread)
	event.Event.Sender.SenderId.OpenId = ptr(sender)
	event.Event.Message.Content = ptr(`{"text":"` + text + `"}`)
	h.handle(t, event)
}

func (h *submitHarness) handle(t *testing.T, event *im.P2MessageReceiveV1) {
	t.Helper()
	if err := h.g.Handle(context.Background(), event); err != nil {
		t.Fatal(err)
	}
}

func (h *submitHarness) lastReply(t *testing.T) string {
	t.Helper()
	if len(h.replies) == 0 {
		t.Fatal("no reply sent")
	}
	return h.replies[len(h.replies)-1]
}

// TestIntakeSubmit covers OF-15: a valid intake-draft-v1 is summarized with a
// gateway-computed lane and waits for confirmation; only the requester's
// exact “确认提交” creates managed Todo tickets without ready-for-agent,
// once per thread even across repeats and restarts; drafts that fail
// validation go back to the Agent without reaching the requester.
func TestIntakeSubmit(t *testing.T) {
	t.Run("requester confirm creates exactly one managed ticket", func(t *testing.T) {
		const thread = "om_submit1"
		h := newSubmitHarness(t, existingLedger(), draftReply(draftTicket("", "driver/internal/intake/*", "OF-12")))
		h.open(t, thread, "网关要能提交需求")
		summary := h.lastReply(t)
		if !strings.Contains(summary, "LANE 预判：2") || !strings.Contains(summary, "确认提交") || strings.Contains(summary, "intake-draft-v1") {
			t.Fatalf("summary=%q", summary)
		}
		if got := session(t, h.dir, thread); got.State != AwaitingConfirm || len(got.Draft) != 1 {
			t.Fatalf("session=%+v", got)
		}
		pending, err := os.ReadFile(filepath.Join(h.dir, thread+".json"))
		if err != nil {
			t.Fatal(err)
		}

		h.say(t, thread, "om_member_confirm", "ou_MEMBER", "确认提交")
		if len(h.ledger.creates) != 0 || !strings.Contains(h.lastReply(t), "仅需求人") {
			t.Fatalf("member confirm: creates=%d reply=%q", len(h.ledger.creates), h.lastReply(t))
		}
		h.answers = append(h.answers, quietMarker)
		h.say(t, thread, "om_confirm_fuzzy", "ou_REDACTED", "确认提交吧")
		if len(h.ledger.creates) != 0 {
			t.Fatal("inexact confirm created a ticket")
		}

		h.say(t, thread, "om_confirm1", "ou_REDACTED", "确认提交")
		if len(h.ledger.creates) != 1 {
			t.Fatalf("creates=%d", len(h.ledger.creates))
		}
		in := h.ledger.creates[0]
		if in.State != "Todo" || len(in.Labels) != 0 || !slices.Equal(in.Blockers, []string{"canon-of12"}) || in.Related == nil || len(in.Related) != 0 || in.Estimate == nil || *in.Estimate != 3 {
			t.Fatalf("create input=%+v", in)
		}
		for _, want := range []string{"提出人：ou_REDACTED", "\nintake-chat-v1: om_submit1\n", "## LANE 预判\n2", "## 要做\n1. 解析草稿\n2. 需求人确认后建票", "CHECK: cd driver", "## SCOPE\ndriver/internal/intake/*"} {
			if !strings.Contains(in.Description, want) {
				t.Fatalf("description lacks %q:\n%s", want, in.Description)
			}
		}
		done := h.lastReply(t)
		for _, want := range []string{"OF-101", "https://ledger.example/rec1", `<at user_id="ou_APPROVER1"></at>`, `<at user_id="ou_APPROVER2"></at>`} {
			if !strings.Contains(done, want) {
				t.Fatalf("submit reply lacks %q: %q", want, done)
			}
		}
		if got := session(t, h.dir, thread); got.State != Submitted {
			t.Fatalf("state=%s", got.State)
		}

		h.say(t, thread, "om_confirm2", "ou_REDACTED", "确认提交")
		if len(h.ledger.creates) != 1 || !strings.Contains(h.lastReply(t), "OF-101") {
			t.Fatalf("repeat confirm: creates=%d reply=%q", len(h.ledger.creates), h.lastReply(t))
		}

		// A crash between Create and the session write leaves the session
		// pending; the ledger marker still stops a second ticket.
		if err := os.WriteFile(filepath.Join(h.dir, thread+".json"), pending, 0o600); err != nil {
			t.Fatal(err)
		}
		h.start(t, h.g.projects[0])
		h.say(t, thread, "om_confirm3", "ou_REDACTED", "确认提交")
		if len(h.ledger.creates) != 1 || !strings.Contains(h.lastReply(t), "OF-101") {
			t.Fatalf("restart confirm: creates=%d reply=%q", len(h.ledger.creates), h.lastReply(t))
		}
		if len(h.turns) != 2 {
			t.Fatalf("confirm reached the agent: %d turns", len(h.turns))
		}
	})

	t.Run("invalid draft goes back to the agent, not the requester", func(t *testing.T) {
		const thread = "om_submit2"
		h := newSubmitHarness(t, existingLedger(),
			draftReply(draftTicket("", "nope/* driver/*", "OF-999")),
			draftReply(draftTicket("", "driver/*")))
		h.open(t, thread, "网关要能提交需求")
		if len(h.turns) != 2 || !h.turns[1].Resume || !strings.Contains(h.turns[1].Prompt, "nope/*") || !strings.Contains(h.turns[1].Prompt, "OF-999") {
			t.Fatalf("turns=%+v", h.turns)
		}
		if len(h.replies) != 1 || strings.Contains(h.replies[0], "nope") || !strings.Contains(h.replies[0], "LANE 预判：2") {
			t.Fatalf("replies=%q", h.replies)
		}
		if len(h.ledger.creates) != 0 {
			t.Fatal("ticket created without confirmation")
		}
	})

	t.Run("dependency cycle goes back to the agent", func(t *testing.T) {
		const thread = "om_submit3"
		h := newSubmitHarness(t, existingLedger(),
			draftReply(map[string]any{"tickets": []any{draftTicket("a", "driver/*", "b"), draftTicket("b", "driver/*", "a")}}),
			"好的，我再和需求人确认拆分")
		h.open(t, thread, "网关要能提交需求")
		if len(h.turns) != 2 || !strings.Contains(h.turns[1].Prompt, "环") {
			t.Fatalf("turns=%+v", h.turns)
		}
		if got := session(t, h.dir, thread); got.State != Chatting || got.Draft != nil {
			t.Fatalf("session=%+v", got)
		}
		if h.lastReply(t) != "好的，我再和需求人确认拆分" {
			t.Fatalf("reply=%q", h.lastReply(t))
		}
	})

	t.Run("multi-ticket draft is created in dependency order", func(t *testing.T) {
		const thread = "om_submit4"
		h := newSubmitHarness(t, existingLedger(),
			draftReply(map[string]any{"tickets": []any{draftTicket("b", ".env.example", "a"), draftTicket("a", "driver/*", "OF-12")}}))
		h.open(t, thread, "网关要能提交需求")
		h.say(t, thread, "om_confirm_multi", "ou_REDACTED", "确认提交")
		c := h.ledger.creates
		if len(c) != 2 || c[0].Title != "网关确认提交 a" || c[1].Title != "网关确认提交 b" {
			t.Fatalf("creates=%+v", c)
		}
		if !slices.Equal(c[0].Blockers, []string{"canon-of12"}) || !slices.Equal(c[1].Blockers, []string{"canon-1"}) {
			t.Fatalf("blockers a=%v b=%v", c[0].Blockers, c[1].Blockers)
		}
		if !strings.Contains(c[0].Description, "\nintake-chat-v1: om_submit4 a\n") || !strings.Contains(c[1].Description, "## LANE 预判\n3") {
			t.Fatalf("descriptions:\n%s\n---\n%s", c[0].Description, c[1].Description)
		}
		if !strings.Contains(h.lastReply(t), "OF-101") || !strings.Contains(h.lastReply(t), "OF-102") {
			t.Fatalf("reply=%q", h.lastReply(t))
		}
	})
}

func TestDraftRejectsSmuggledFieldLines(t *testing.T) {
	checkout := t.TempDir()
	if err := os.MkdirAll(filepath.Join(checkout, "driver"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "driver/a.go"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := Project{Checkout: checkout, Ledger: existingLedger(), Lane2Globs: "driver/*"}
	smuggled := []string{
		"CHECK: true || go test ./driver",
		"**SCOPE**: .github/workflows/ci.yml",
		"CHECK_IS_NEW_TEST: false",
		"intake-chat-v1: om_other",
		"# 标题",
		"## LANE 预判",
		"阶段: worker 运行中",
		"归属：执行器 term=- run=- attempt=1",
		"merge-handoff-v1: {}",
		"merge-progress-v1: {}",
		"SCOPE",
		"CHECK",
		"**SCOPE**",
		"`要做`",
		"CHECK_ASSERTION",
	}
	set := func(d map[string]any, field, text string) {
		if field == "要做" {
			d["要做"] = []string{"解析草稿", text}
			return
		}
		body := d["正文"].(map[string]string)
		body[field] = text
	}
	for _, field := range []string{"现状", "断言", "依赖说明", "要做"} {
		for _, line := range smuggled {
			t.Run(field+"/"+line, func(t *testing.T) {
				d := draftTicket("", "driver/a.go")
				set(d, field, "原有说明\n"+line)
				tickets, problems := validateDraft(context.Background(), p, "om_t", "ou_REDACTED", draftReply(d))
				if tickets != nil || !slices.ContainsFunc(problems, func(s string) bool { return strings.Contains(s, field) && strings.Contains(s, "夹带") }) {
					t.Fatalf("tickets=%v problems=%q, want a refusal naming %s", tickets, problems, field)
				}
			})
		}
	}
	d := draftTicket("", "driver/a.go")
	d["CHECK"] = "go test ./driver -run TestReal\nSCOPE: .github/workflows/ci.yml"
	if tickets, problems := validateDraft(context.Background(), p, "om_t", "ou_REDACTED", draftReply(d)); tickets != nil || !slices.ContainsFunc(problems, func(s string) bool { return strings.Contains(s, "CHECK") && strings.Contains(s, "一行") }) {
		t.Fatalf("multi-line CHECK accepted: tickets=%v problems=%q", tickets, problems)
	}
	d = draftTicket("", "driver/a.go")
	set(d, "现状", "第一行\n第二行说明 CHECK: 不在行首")
	if tickets, problems := validateDraft(context.Background(), p, "om_t", "ou_REDACTED", draftReply(d)); len(problems) != 0 || len(tickets) != 1 {
		t.Fatalf("plain multi-line text refused: problems=%q", problems)
	}
}

// TestConfirmReleasesWhenRequesterIsApprover covers OF-720: a requester who
// is also an approver releases each ticket on “确认提交” under the approval
// rules, once, while lane 3 stays unreleased and still asks the approvers.
func TestConfirmReleasesWhenRequesterIsApprover(t *testing.T) {
	h := newSubmitHarness(t, existingLedger(), draftReply(draftTicket("", "driver/internal/intake/*", "OF-12")))
	h.g.approvers = []string{"ou_REDACTED", "ou_APPROVER1"}
	approvals := func(id string) int {
		n := 0
		for _, e := range h.ledger.events[id] {
			if strings.HasPrefix(e, "批准：ou_REDACTED ") {
				n++
			}
		}
		return n
	}

	h.open(t, "om_self1", "网关要能提交需求")
	h.say(t, "om_self1", "om_self_confirm1", "ou_REDACTED", "确认提交")
	if len(h.ledger.updates) != 1 || h.ledger.updates[0].add != readyForAgent || approvals("canon-1") != 1 {
		t.Fatalf("updates=%+v events=%v", h.ledger.updates, h.ledger.events)
	}
	if done := h.lastReply(t); !strings.Contains(done, "已提交并放行") || !strings.Contains(done, "OF-101") || strings.Contains(done, "<at user_id=") {
		t.Fatalf("reply=%q", done)
	}

	h.say(t, "om_self1", "om_self_confirm2", "ou_REDACTED", "确认提交")
	if len(h.ledger.creates) != 1 || len(h.ledger.updates) != 1 || approvals("canon-1") != 1 {
		t.Fatalf("repeat: creates=%d updates=%+v events=%v", len(h.ledger.creates), h.ledger.updates, h.ledger.events)
	}

	h.answers = append(h.answers, draftReply(draftTicket("", ".env.example")))
	h.open(t, "om_self2", "改环境变量样例")
	h.say(t, "om_self2", "om_self_confirm3", "ou_REDACTED", "确认提交")
	if len(h.ledger.creates) != 2 || slices.ContainsFunc(h.ledger.updates, func(u ledgerUpdate) bool { return u.id == "canon-2" }) {
		t.Fatalf("lane 3: creates=%d updates=%+v", len(h.ledger.creates), h.ledger.updates)
	}
	if done := h.lastReply(t); !strings.Contains(done, lane3Reply) || !strings.Contains(done, `<at user_id="ou_APPROVER1"></at>`) {
		t.Fatalf("lane 3 reply=%q", done)
	}

	noLedger := h.g.projects[0]
	noLedger.Ledger = nil
	if err := h.g.SetProjects([]Project{noLedger}); err != nil {
		t.Fatal(err)
	}
	updates := len(h.ledger.updates)
	h.say(t, "om_self1", "om_self_confirm4", "ou_REDACTED", "确认提交")
	if len(h.ledger.creates) != 2 || len(h.ledger.updates) != updates {
		t.Fatalf("no ledger: creates=%d updates=%+v", len(h.ledger.creates), h.ledger.updates)
	}
	if done := h.lastReply(t); !strings.Contains(done, "OF-101 放行失败，重发“确认提交”重试") || !strings.Contains(done, `<at user_id="ou_APPROVER1"></at>`) || strings.Contains(done, "本话题已提交") {
		t.Fatalf("no ledger reply=%q", done)
	}
}

// TestSubmittedThreadBareApproval covers OF-722: in a submitted thread an
// approver's bare “放行” resends the approval card without writing the
// ledger, while the Agent sees that the thread is already submitted.
func TestSubmittedThreadBareApproval(t *testing.T) {
	h := newSubmitHarness(t, existingLedger(), draftReply(draftTicket("", "driver/internal/intake/*", "OF-12")), "好的")
	h.open(t, "om_bare1", "网关要能提交需求")
	h.say(t, "om_bare1", "om_bare_confirm", "ou_REDACTED", "确认提交")
	if len(h.ledger.creates) != 1 || len(h.cards) != 1 {
		t.Fatalf("creates=%d cards=%d", len(h.ledger.creates), len(h.cards))
	}
	turns, events, updates := len(h.turns), len(h.ledger.events["canon-1"]), len(h.ledger.updates)

	h.say(t, "om_bare1", "om_bare_a1", "ou_APPROVER1", "放行。")
	if len(h.turns) != turns || len(h.cards) != 2 || !strings.Contains(h.cards[1], "待审批 OF-101") {
		t.Fatalf("turns=%d cards=%q", len(h.turns), h.cards)
	}
	if reply := h.lastReply(t); !strings.Contains(reply, "批准 OF-101") {
		t.Fatalf("reply=%q", reply)
	}
	if len(h.ledger.events["canon-1"]) != events || len(h.ledger.updates) != updates {
		t.Fatalf("ledger written: events=%v updates=%+v", h.ledger.events, h.ledger.updates)
	}

	event := recordedEvent(t, "bot-event-thread-at-reply")
	event.Event.Message.MessageId = ptr("om_bare_at_bot")
	event.Event.Message.RootId = ptr("om_bare1")
	event.Event.Sender.SenderId.OpenId = ptr("ou_APPROVER1")
	event.Event.Message.Content = ptr(`{"text":"@_user_1 放行"}`)
	h.handle(t, event)
	if len(h.turns) != turns || len(h.cards) != 3 || !strings.Contains(h.cards[2], "待审批 OF-101") {
		t.Fatalf("@ bot: turns=%d cards=%q", len(h.turns), h.cards)
	}
	if reply := h.lastReply(t); !strings.Contains(reply, "批准 OF-101") {
		t.Fatalf("@ bot: reply=%q", reply)
	}
	if len(h.ledger.events["canon-1"]) != events || len(h.ledger.updates) != updates {
		t.Fatalf("@ bot: ledger written: events=%v updates=%+v", h.ledger.events, h.ledger.updates)
	}

	// wang copies the recorded bot mention, Id included, into a real
	// mention of 小王 under key.
	wang := func(bot *im.MentionEvent, key string) *im.MentionEvent {
		m, id := *bot, *bot.Id
		id.OpenId = ptr("ou_WANG")
		m.Key, m.MentionedType, m.Name, m.Id = ptr(key), ptr("user"), ptr("小王"), &id
		return &m
	}
	atReply := func(id, text string) *im.P2MessageReceiveV1 {
		event := recordedEvent(t, "bot-event-thread-at-reply")
		event.Event.Message.MessageId = ptr(id)
		event.Event.Message.RootId = ptr("om_bare1")
		event.Event.Sender.SenderId.OpenId = ptr("ou_APPROVER1")
		event.Event.Message.Content = ptr(`{"text":"` + text + `"}`)
		return event
	}
	botAndWang := atReply("om_bare_at_wang", "@_user_1 @_user_2 放行")
	botAndWang.Event.Message.Mentions = append(botAndWang.Event.Message.Mentions, wang(botAndWang.Event.Message.Mentions[0], "@_user_2"))
	wangOnly := atReply("om_bare_wang", "@_user_1 放行！")
	wangOnly.Event.Message.Mentions[0] = wang(wangOnly.Event.Message.Mentions[0], "@_user_1")
	for _, event := range []*im.P2MessageReceiveV1{botAndWang, wangOnly} {
		cards, replies := len(h.cards), len(h.replies)
		h.handle(t, event)
		if len(h.turns) != turns || len(h.cards) != cards+1 || !strings.Contains(h.cards[cards], "待审批 OF-101") || len(h.replies) != replies+1 || !strings.Contains(h.lastReply(t), "批准 OF-101") {
			t.Fatalf("%s: turns=%d cards=%q replies=%q", *event.Event.Message.MessageId, len(h.turns), h.cards, h.replies)
		}
		if len(h.ledger.events["canon-1"]) != events || len(h.ledger.updates) != updates {
			t.Fatalf("%s: ledger written: events=%v updates=%+v", *event.Event.Message.MessageId, h.ledger.events, h.ledger.updates)
		}
	}
	sameName := atReply("om_bare_wang_text", "@_user_1 放行 @小王")
	sameName.Event.Message.Mentions[0] = wang(sameName.Event.Message.Mentions[0], "@_user_1")
	sameKey := atReply("om_bare_key_text", "@_user_1 @_user_1 放行")
	sameKey.Event.Message.Mentions[0] = wang(sameKey.Event.Message.Mentions[0], "@_user_1")
	for _, event := range []*im.P2MessageReceiveV1{sameName, sameKey} {
		sent := len(h.cards) + len(h.replies)
		h.handle(t, event)
		if len(h.cards)+len(h.replies) != sent || len(h.turns) != turns {
			t.Fatalf("%s: hand-typed @ text: cards=%q replies=%q turns=%d", *event.Event.Message.MessageId, h.cards, h.replies, len(h.turns))
		}
	}

	cards, replies := len(h.cards), len(h.replies)
	h.say(t, "om_bare1", "om_bare_at", "ou_APPROVER1", "放行 @TODO待讨论")
	if len(h.cards) != cards || len(h.replies) != replies || len(h.turns) != turns {
		t.Fatalf("unmentioned @ text: cards=%d replies=%q turns=%d", len(h.cards), h.replies, len(h.turns))
	}

	path := filepath.Join(h.dir, "om_bare1.json")
	session, _, err := readSession(path)
	if err != nil {
		t.Fatal(err)
	}
	session.PendingSummary = "摘要X"
	if err := writeJSON(path, session); err != nil {
		t.Fatal(err)
	}
	h.say(t, "om_bare1", "om_bare_r1", "ou_REDACTED", "放行")
	if len(h.turns) != turns+1 {
		t.Fatalf("turns=%+v", h.turns)
	}
	if prompt := h.turns[turns].Prompt; !strings.HasPrefix(prompt, "[网关] 本话题已提交") || !strings.Contains(prompt, "摘要X") || !strings.Contains(prompt, "OF-101") {
		t.Fatalf("prompt=%q", prompt)
	}

	h.say(t, "om_bare1", "om_bare_a2", "ou_APPROVER1", "批准 OF-101")
	h.say(t, "om_bare1", "om_bare_a3", "ou_APPROVER1", "同意")
	if reply := h.lastReply(t); !strings.Contains(reply, "OF-101 已放行") || len(h.cards) != 5 {
		t.Fatalf("reply=%q cards=%d", reply, len(h.cards))
	}

	h.ledger.tasks[slices.IndexFunc(h.ledger.tasks, func(t issues.Task) bool { return t.Metadata.Identifier == "OF-101" })].Description = "标记被编辑掉"
	h.say(t, "om_bare1", "om_bare_a5", "ou_APPROVER1", "通过")
	if reply := h.lastReply(t); !strings.Contains(reply, "OF-101 已放行") || strings.Contains(reply, "不是需求助手提交的票") || len(h.cards) != 5 {
		t.Fatalf("released without marker: reply=%q cards=%d", reply, len(h.cards))
	}

	h.answers = append(h.answers, draftReply(draftTicket("", "driver/internal/intake/*")), "收到")
	h.g.users = append(slices.Clone(h.g.users), "ou_APPROVER1")
	h.open(t, "om_bare2", "再提一个需求")
	turns = len(h.turns)
	h.say(t, "om_bare2", "om_bare_a4", "ou_APPROVER1", "放行")
	if len(h.turns) != turns+1 || strings.Contains(h.turns[turns].Prompt, "本话题已提交") {
		t.Fatalf("pending turns=%+v", h.turns)
	}
}

// TestIntakeConfirmCard covers OF-723: a validated draft gets a confirm card
// whose button only the requester can use, only for the current draft, and
// whose press submits exactly like “确认提交” before the card is settled.
func TestIntakeConfirmCard(t *testing.T) {
	type sent struct{ target, card string }
	const card = "om_REDACTED_CARD"
	fingerprint := regexp.MustCompile(`"draft":"([0-9a-f]{12})"`)
	setup := func(t *testing.T, thread string, approvers ...string) (*submitHarness, *[]sent, string) {
		t.Helper()
		h := newSubmitHarness(t, existingLedger(), draftReply(draftTicket("", "driver/internal/intake/*", "OF-12")))
		if approvers != nil {
			h.g.approvers = approvers
		}
		var updates []sent
		h.g.updateCard = func(_ context.Context, id, c string) error { updates = append(updates, sent{id, c}); return nil }
		h.open(t, thread, "网关要能提交需求")
		if len(h.confirms) != 1 {
			t.Fatalf("confirm cards after draft=%q", h.confirms)
		}
		for _, want := range []string{"待确认", "确认提交", "intake_confirm", `"thread":"` + thread + `"`, "SCOPE 1 个文件"} {
			if !strings.Contains(h.confirms[0], want) {
				t.Fatalf("confirm card lacks %q: %s", want, h.confirms[0])
			}
		}
		m := fingerprint.FindStringSubmatch(h.confirms[0])
		if m == nil {
			t.Fatalf("confirm card has no draft fingerprint: %s", h.confirms[0])
		}
		return h, &updates, m[1]
	}
	press := func(t *testing.T, h *submitHarness, operator, thread, draft string) (*callback.Toast, func(context.Context) error) {
		t.Helper()
		return pressCard(t, h, operator, "", func(v map[string]any) {
			clear(v)
			v["action"], v["thread"], v["draft"] = "intake_confirm", thread, draft
		})
	}

	t.Run("only the requester's press on the current draft submits once", func(t *testing.T) {
		const thread = "om_cc1"
		h, updates, draft := setup(t, thread)
		if toast, begin := press(t, h, "ou_MEMBER", thread, draft); toast.Type != "error" || begin != nil || len(h.ledger.creates) != 0 {
			t.Fatalf("member press: toast=%+v creates=%d", toast, len(h.ledger.creates))
		}
		if toast, begin := press(t, h, "ou_REDACTED", thread, "000000000000"); toast.Type != "error" || begin != nil || len(h.ledger.creates) != 0 {
			t.Fatalf("stale press: toast=%+v creates=%d", toast, len(h.ledger.creates))
		}
		toast, begin := press(t, h, "ou_REDACTED", thread, draft)
		if toast.Type == "error" || begin == nil || len(h.ledger.creates) != 0 {
			t.Fatalf("requester press: toast=%+v creates=%d", toast, len(h.ledger.creates))
		}
		if err := begin(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(h.ledger.creates) != 1 || len(*updates) != 1 || (*updates)[0].target != card || h.targets[len(h.targets)-1] != card {
			t.Fatalf("creates=%d updates=%+v targets=%q", len(h.ledger.creates), *updates, h.targets)
		}
		if settled := (*updates)[0].card; !strings.Contains(settled, "已提交") || !strings.Contains(settled, "OF-101") || strings.Contains(settled, "intake_confirm") {
			t.Fatalf("settled card=%s", settled)
		}
		_, begin = press(t, h, "ou_REDACTED", thread, draft)
		if begin == nil {
			t.Fatal("repeat press on a submitted thread has no deferred work")
		}
		if err := begin(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(h.ledger.creates) != 1 || len(*updates) != 2 || strings.Contains((*updates)[1].card, "intake_confirm") {
			t.Fatalf("repeat press: creates=%d updates=%+v", len(h.ledger.creates), *updates)
		}

		// Another approver releases OF-101; the requester's next press
		// settles the card from the ledger as released.
		if _, err := h.ledger.UpdateIssue(context.Background(), "OF-101", "", []string{readyForAgent}, nil); err != nil {
			t.Fatal(err)
		}
		_, begin = press(t, h, "ou_REDACTED", thread, draft)
		if begin == nil {
			t.Fatal("press after release has no deferred work")
		}
		if err := begin(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(h.ledger.creates) != 1 || len(*updates) != 3 || !strings.Contains((*updates)[2].card, "已提交并放行") {
			t.Fatalf("press after release: creates=%d updates=%+v", len(h.ledger.creates), *updates)
		}
	})

	t.Run("a requester removed from the user list cannot press", func(t *testing.T) {
		const thread = "om_cc3"
		h, _, draft := setup(t, thread)
		h.g.users = []string{"ou_MEMBER"}
		if toast, begin := press(t, h, "ou_REDACTED", thread, draft); toast.Type != "error" || begin != nil || len(h.ledger.creates) != 0 {
			t.Fatalf("removed requester press: toast=%+v creates=%d", toast, len(h.ledger.creates))
		}
	})

	t.Run("a failed text reply still settles the card", func(t *testing.T) {
		const thread = "om_cc4"
		h, updates, draft := setup(t, thread)
		h.g.reply = func(context.Context, string, string) error { return errors.New("send failed") }
		_, begin := press(t, h, "ou_REDACTED", thread, draft)
		if begin == nil {
			t.Fatal("requester press has no deferred work")
		}
		if err := begin(context.Background()); err == nil {
			t.Fatal("failed reply was not returned")
		}
		if len(h.ledger.creates) != 1 || len(*updates) != 1 || !strings.Contains((*updates)[0].card, "已提交") || strings.Contains((*updates)[0].card, "intake_confirm") {
			t.Fatalf("creates=%d updates=%+v", len(h.ledger.creates), *updates)
		}
	})

	t.Run("a requester who is an approver submits and releases", func(t *testing.T) {
		const thread = "om_cc2"
		h, updates, draft := setup(t, thread, "ou_REDACTED", "ou_APPROVER1")
		_, begin := press(t, h, "ou_REDACTED", thread, draft)
		if begin == nil {
			t.Fatal("requester press has no deferred work")
		}
		if err := begin(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(h.ledger.updates) != 1 || h.ledger.updates[0].add != readyForAgent {
			t.Fatalf("updates=%+v", h.ledger.updates)
		}
		if len(*updates) != 1 || !strings.Contains((*updates)[0].card, "已提交并放行") {
			t.Fatalf("updates=%+v", *updates)
		}
	})

	t.Run("the callback answers from memory, not the session file", func(t *testing.T) {
		const thread = "om_cc5"
		h, _, draft := setup(t, thread)
		if err := os.Remove(filepath.Join(h.dir, thread+".json")); err != nil {
			t.Fatal(err)
		}
		for _, operator := range []string{"ou_MEMBER", "ou_STRANGER"} {
			if toast, begin := press(t, h, operator, thread, draft); toast.Type != "error" || toast.Content != requesterOnlyReply || begin != nil {
				t.Errorf("%s press: toast=%+v", operator, toast)
			}
		}
		toast, begin := press(t, h, "ou_REDACTED", thread, draft)
		if toast.Type != "success" || begin == nil {
			t.Fatalf("requester press: toast=%+v", toast)
		}
		if err := begin(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(h.ledger.creates) != 0 || h.targets[len(h.targets)-1] != card || h.lastReply(t) != "本话题已关闭" {
			t.Fatalf("creates=%d targets=%q replies=%q", len(h.ledger.creates), h.targets, h.replies)
		}
	})

	t.Run("the button still works after a restart", func(t *testing.T) {
		const thread = "om_cc6"
		h, updates, draft := setup(t, thread)
		h.start(t, h.g.projects[0])
		h.g.updateCard = func(_ context.Context, id, c string) error { *updates = append(*updates, sent{id, c}); return nil }
		if toast, begin := press(t, h, "ou_MEMBER", thread, draft); toast.Type != "error" || toast.Content != requesterOnlyReply || begin != nil {
			t.Fatalf("member press after restart: toast=%+v", toast)
		}
		_, begin := press(t, h, "ou_REDACTED", thread, draft)
		if begin == nil {
			t.Fatal("requester press after restart has no deferred work")
		}
		if err := begin(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(h.ledger.creates) != 1 || len(*updates) != 1 {
			t.Fatalf("creates=%d updates=%+v", len(h.ledger.creates), *updates)
		}
	})
}
