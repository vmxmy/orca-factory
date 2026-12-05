package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	im "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/vmxmy/orca-factory/driver/internal/feishu"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

// Ledger is the part of a project's issues.Store the gateway writes through:
// List for dependency and duplicate lookups, Create for submission (OF-15);
// Read, the event history and UpdateIssue for approval and rejection (OF-16).
type Ledger interface {
	List(context.Context) ([]issues.Task, error)
	Create(context.Context, issues.CreateInput) (issues.Task, error)
	Read(context.Context, string) (issues.Task, error)
	ListComments(context.Context, string) ([]task.Comment, error)
	CreateComment(context.Context, string, string) (task.Comment, error)
	UpdateIssue(context.Context, string, string, []string, []string) (task.Issue, error)
	Edit(context.Context, string, []byte) (issues.Task, error)
}

const (
	confirmCommand = "确认提交"
	// submitMarker tags every ticket the gateway creates with its thread (and
	// draft key, for multi-ticket drafts), so a repeated confirm or a restart
	// finds the ticket in the ledger instead of creating it again.
	submitMarker = "intake-chat-v1: "
	// draftCorrections bounds the extra Agent turns spent fixing a draft that
	// failed validation within one requester message.
	draftCorrections = 2

	requesterOnlyReply = "仅需求人可以确认提交"
	noDraftReply       = "当前没有待确认的草稿"
)

var (
	draftBlock = regexp.MustCompile("(?s)```intake-draft-v1\\s*\\n(.*?)\\n```")
	draftKey   = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	validSizes = []float64{1, 2, 3, 5, 8}
)

// draftWire is the Agent's intake-draft-v1 JSON: either one ticket at the
// top level, or a tickets array whose entries carry a local key and
// depends_on. A lane in the draft is ignored; the gateway computes it.
type draftWire struct {
	draftTicketWire
	Tickets []draftTicketWire `json:"tickets"`
}

type draftTicketWire struct {
	Key       string   `json:"key"`
	DependsOn []string `json:"depends_on"`
	Title     string   `json:"title"`
	Todo      []string `json:"要做"`
	Check     string   `json:"CHECK"`
	Scope     string   `json:"SCOPE"`
	Body      struct {
		Now    string `json:"现状"`
		Assert string `json:"断言"`
		Deps   string `json:"依赖说明"`
	} `json:"正文"`
	Estimate float64  `json:"estimate"`
	Blockers []string `json:"blockers"`
	Related  []string `json:"related"`
}

// PendingTicket is one validated draft ticket awaiting the requester's
// confirmation. Blockers holds draft keys (created earlier in the same
// submission) or ledger identifiers; Related holds ledger identifiers.
// Description is the full ticket face, including the gateway-computed lane,
// the proposer and the thread marker.
type PendingTicket struct {
	Key         string   `json:"key,omitempty"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Scope       string   `json:"scope"`
	Check       string   `json:"check"`
	Estimate    float64  `json:"estimate"`
	Lane        int      `json:"lane"`
	ScopeFiles  int      `json:"scope_files"`
	Blockers    []string `json:"blockers"`
	Related     []string `json:"related"`
}

func hasDraft(answer string) bool { return draftBlock.MatchString(answer) }

// validateDraft parses the draft in answer and checks it against the
// project checkout and ledger. It returns the tickets in dependency order,
// or the problems to hand back to the Agent.
func validateDraft(ctx context.Context, p Project, thread, requester, answer string) ([]PendingTicket, []string) {
	m := draftBlock.FindStringSubmatch(answer)
	var wire draftWire
	if err := json.Unmarshal([]byte(m[1]), &wire); err != nil {
		return nil, []string{"草稿不是合法 JSON：" + err.Error()}
	}
	drafts := wire.Tickets
	multi := len(drafts) > 0
	if !multi {
		drafts = []draftTicketWire{wire.draftTicketWire}
	}
	tasks, err := p.Ledger.List(ctx)
	if err != nil {
		return nil, []string{"账本读取失败，无法核对依赖：" + err.Error()}
	}
	ledger := map[string]issues.Task{}
	for _, t := range tasks {
		for _, ref := range []string{t.Metadata.Identifier, t.Metadata.ID} {
			if ref != "" {
				ledger[ref] = t
			}
		}
	}
	files, err := checkoutFiles(p.Checkout)
	if err != nil {
		return nil, []string{"检出读取失败，无法核对 SCOPE：" + err.Error()}
	}
	keys := map[string]bool{}
	for _, d := range drafts {
		keys[d.Key] = true
	}
	var problems []string
	out := make([]PendingTicket, 0, len(drafts))
	for i, d := range drafts {
		name := fmt.Sprintf("第 %d 张票", i+1)
		if multi {
			name = fmt.Sprintf("票 %q", d.Key)
			if !draftKey.MatchString(d.Key) || slices.ContainsFunc(drafts[:i], func(o draftTicketWire) bool { return o.Key == d.Key }) {
				problems = append(problems, fmt.Sprintf("%s：key 必须唯一且只含字母、数字、-、_", name))
			}
		} else if d.Key != "" || len(d.DependsOn) > 0 {
			problems = append(problems, "单票草稿不写 key 与 depends_on；多张票请用 tickets 数组")
		}
		problems = append(problems, missingFields(name, d)...)
		problems = append(problems, smuggledLines(name, d)...)
		scope := strings.Fields(d.Scope)
		for _, glob := range scope {
			if _, err := path.Match(glob, ""); err != nil || !slices.ContainsFunc(files, func(f string) bool { return globMatch(glob, f) }) {
				problems = append(problems, fmt.Sprintf("%s：SCOPE %s 在检出中没有匹配的路径", name, glob))
			}
		}
		blockers := slices.Concat(d.Blockers, d.DependsOn)
		refs := slices.Concat(blockers, d.Related)
		if len(slices.Compact(slices.Sorted(slices.Values(refs)))) != len(refs) {
			problems = append(problems, fmt.Sprintf("%s：blockers、depends_on、related 中有重复的票", name))
		}
		for _, ref := range refs {
			if multi && keys[ref] && ref != d.Key && slices.Contains(blockers, ref) {
				continue
			}
			t, ok := ledger[ref]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s：依赖 %s 在账本和本草稿中都不存在", name, ref))
			} else if !t.Metadata.Complete {
				problems = append(problems, fmt.Sprintf("%s：依赖 %s 尚未纳管", name, ref))
			}
		}
		lane := predictLane(files, scope, strings.Fields(p.Lane2Globs), strings.Fields(p.Lane3Globs))
		scopeFiles := 0
		for _, f := range files {
			if matchAny(f, scope) {
				scopeFiles++
			}
		}
		out = append(out, PendingTicket{Key: d.Key, Title: strings.TrimSpace(d.Title), Description: ticketFace(d, lane, thread, requester), Scope: strings.Join(scope, " "), Check: strings.TrimSpace(d.Check),
			Estimate: d.Estimate, Lane: lane, ScopeFiles: scopeFiles, Blockers: nonEmpty(blockers), Related: nonEmpty(d.Related)})
	}
	if len(problems) > 0 {
		return nil, problems
	}
	ordered, ok := topoOrder(out)
	if !ok {
		return nil, []string{"票之间的 depends_on 成环，请拆开循环依赖"}
	}
	return ordered, nil
}

func missingFields(name string, d draftTicketWire) []string {
	var missing []string
	for field, v := range map[string]string{"title": d.Title, "CHECK": d.Check, "SCOPE": d.Scope, "正文.现状": d.Body.Now, "正文.断言": d.Body.Assert, "正文.依赖说明": d.Body.Deps} {
		if strings.TrimSpace(v) == "" {
			missing = append(missing, field)
		}
	}
	if len(d.Todo) == 0 || slices.ContainsFunc(d.Todo, func(s string) bool { return strings.TrimSpace(s) == "" }) {
		missing = append(missing, "要做")
	}
	if !slices.Contains(validSizes, d.Estimate) {
		missing = append(missing, "estimate（1、2、3、5、8）")
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return []string{fmt.Sprintf("%s：缺少或不合格的字段 %s", name, strings.Join(missing, "、"))}
}

// smuggledLines refuses free text whose lines a ledger reader would take as
// a ticket field, a heading or a protocol line: ParseTicket, the lane
// heading, intakeMarker and the scheduler's comment parsers all read lines.
func smuggledLines(name string, d draftTicketWire) []string {
	fields := []struct{ field, text string }{{"正文.现状", d.Body.Now}, {"正文.断言", d.Body.Assert}, {"正文.依赖说明", d.Body.Deps}}
	for _, item := range d.Todo {
		fields = append(fields, struct{ field, text string }{"要做", item})
	}
	var problems []string
	if strings.ContainsAny(strings.TrimSpace(d.Check), "\r\n") {
		problems = append(problems, fmt.Sprintf("%s：CHECK 必须写在一行里，换行后的内容会被当成票面字段", name))
	}
	for _, f := range fields {
		for line := range strings.Lines(f.text) {
			if kind := protocolLine(line); kind != "" {
				problems = append(problems, fmt.Sprintf("%s：%s 夹带了%s行 %q，自由文本里不能有这类行", name, f.field, kind, strings.TrimSpace(line)))
			}
		}
	}
	return problems
}

func protocolLine(line string) string {
	text := strings.TrimSpace(line)
	if strings.HasPrefix(text, "#") {
		return "标题"
	}
	text = strings.Trim(text, "`* ")
	for _, prefix := range []string{submitMarker, merge.HandoffPrefix, merge.ProgressPrefix} {
		if strings.HasPrefix(text, strings.TrimSuffix(prefix, ": ")) {
			return "协议"
		}
	}
	key, _, ok := strings.Cut(text, ":")
	if !ok {
		key, _, ok = strings.Cut(text, "：")
	}
	key = strings.Trim(key, "`* ")
	switch {
	case !ok && ticketFieldName(key):
		// ParseTicket opens a field section on a bare keyword line and appends the following lines to it.
		return "票面字段"
	case !ok:
		return ""
	case key == "阶段" || key == "归属":
		return "协议"
	case key == "CHECK" || key == "SCOPE" || key == "要做" || strings.HasPrefix(key, "CHECK_"):
		return "票面字段"
	}
	return ""
}

// ticketFieldName lists the keywords executor.ParseTicket reads as field starts.
func ticketFieldName(s string) bool {
	switch s {
	case "要做", "CHECK", "SCOPE", "CHECK_TEST_FILES", "CHECK_IS_NEW_TEST", "CHECK_ASSERTION":
		return true
	}
	return false
}

func nonEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// topoOrder sorts tickets so every draft-local blocker comes first, keeping
// draft order among independent tickets. ok is false on a cycle.
func topoOrder(tickets []PendingTicket) ([]PendingTicket, bool) {
	local := map[string]bool{}
	for _, t := range tickets {
		local[t.Key] = true
	}
	placed := map[string]bool{}
	out := make([]PendingTicket, 0, len(tickets))
	for len(out) < len(tickets) {
		progressed := false
		for _, t := range tickets {
			if placed[t.Key] || slices.ContainsFunc(t.Blockers, func(b string) bool { return local[b] && !placed[b] }) {
				continue
			}
			placed[t.Key], progressed = true, true
			out = append(out, t)
		}
		if !progressed {
			return nil, false
		}
	}
	return out, true
}

// checkoutFiles lists the checkout's files as slash paths, skipping git
// metadata and the gateway's own .intake/ context.
func checkoutFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() && (e.Name() == ".git" || e.Name() == ".intake") {
			return filepath.SkipDir
		}
		if e.Type().IsRegular() {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files, err
}

// globMatch matches like core/gate.sh's [[ $f == $glob ]]: * crosses /.
func globMatch(glob, file string) bool {
	matched, err := path.Match(strings.ReplaceAll(glob, "/", "\x00"), strings.ReplaceAll(file, "/", "\x00"))
	return err == nil && matched
}

func matchAny(file string, globs []string) bool {
	return slices.ContainsFunc(globs, func(g string) bool { return globMatch(g, file) })
}

// predictLane applies core/gate.sh's lane rule to every checkout file the
// SCOPE covers: any lane-3 hit makes 3, otherwise any lane-2 hit makes 2.
func predictLane(files, scope, lane2, lane3 []string) int {
	lane := 1
	for _, f := range files {
		if !matchAny(f, scope) {
			continue
		}
		if matchAny(f, lane3) {
			return 3
		}
		if matchAny(f, lane2) {
			lane = 2
		}
	}
	return lane
}

// ticketFace renders the intake ticket template issues.Create parses:
// everything outside 要做, 验收 and SCOPE lands in the ledger's 正文,
// including the proposer and the thread marker.
func ticketFace(d draftTicketWire, lane int, thread, requester string) string {
	marker := submitMarker + thread
	if d.Key != "" {
		marker += " " + d.Key
	}
	var todo strings.Builder
	for i, item := range d.Todo {
		fmt.Fprintf(&todo, "%d. %s\n", i+1, strings.TrimSpace(item))
	}
	return fmt.Sprintf("## 现状\n%s\n\n## 断言\n%s\n\n## 依赖说明\n%s\n\n## LANE 预判\n%d（网关按 AGENT_LANE2_GLOBS / AGENT_LANE3_GLOBS 计算）\n\n## 来源\n提出人：%s（飞书话题 %s）\n%s\n\n## 要做\n%s\n## 验收\nCHECK: %s\n\n## SCOPE\n%s\n",
		strings.TrimSpace(d.Body.Now), strings.TrimSpace(d.Body.Assert), strings.TrimSpace(d.Body.Deps), lane, requester, thread, marker,
		todo.String(), strings.TrimSpace(d.Check), strings.Join(strings.Fields(d.Scope), " "))
}

// draftSummary is the ticket-face summary posted for confirmation, after any
// text the Agent wrote around its draft block.
func draftSummary(answer string, tickets []PendingTicket) string {
	var b strings.Builder
	if rest := strings.TrimSpace(draftBlock.ReplaceAllString(answer, "")); rest != "" {
		b.WriteString(rest + "\n\n")
	}
	fmt.Fprintf(&b, "票面摘要（共 %d 张）：\n", len(tickets))
	for i, t := range tickets {
		deps := "无"
		if len(t.Blockers) > 0 {
			deps = strings.Join(t.Blockers, ", ")
		}
		fmt.Fprintf(&b, "%d. %s\n   LANE 预判：%d\n   SCOPE：%s\n   CHECK：%s\n   依赖：%s\n", i+1, t.Title, t.Lane, t.Scope, t.Check, deps)
	}
	b.WriteString("需求人回复“确认提交”以提交")
	return b.String()
}

func correctionPrompt(problems []string) string {
	return "[网关] 草稿未通过校验，请修正后重新输出完整的 intake-draft-v1 草稿；需要需求人决定时先问需求人：\n- " + strings.Join(problems, "\n- ")
}

// submit creates the pending tickets in order. A ticket whose thread marker
// is already in the ledger is reused, not created again, so a repeated
// confirm or a crash between Create and the session write never duplicates.
func submit(ctx context.Context, ledger Ledger, thread string, pending []PendingTicket) ([]issues.Task, error) {
	tasks, err := ledger.List(ctx)
	if err != nil {
		return nil, err
	}
	ids := map[string]string{}
	existing := map[string]issues.Task{}
	for _, t := range tasks {
		ids[t.Metadata.Identifier], ids[t.Metadata.ID] = t.Metadata.ID, t.Metadata.ID
		if marked, key, ok := intakeMarker(t.Description); ok && marked == thread {
			existing[key] = t
		}
	}
	created := map[string]issues.Task{}
	out := make([]issues.Task, 0, len(pending))
	for _, p := range pending {
		task, ok := existing[p.Key]
		if !ok {
			if task, err = createTicket(ctx, ledger, p, ids, created); err != nil {
				return nil, err
			}
		}
		created[p.Key] = task
		out = append(out, task)
	}
	return out, nil
}

func createTicket(ctx context.Context, ledger Ledger, p PendingTicket, ids map[string]string, created map[string]issues.Task) (issues.Task, error) {
	resolve := func(refs []string, local bool) ([]string, error) {
		out := make([]string, 0, len(refs))
		for _, ref := range refs {
			if t, ok := created[ref]; ok && local {
				out = append(out, t.Metadata.ID)
			} else if id, ok := ids[ref]; ok {
				out = append(out, id)
			} else {
				return nil, fmt.Errorf("intake dependency %s unavailable", ref)
			}
		}
		return out, nil
	}
	blockers, err := resolve(p.Blockers, true)
	if err != nil {
		return issues.Task{}, err
	}
	related, err := resolve(p.Related, false)
	if err != nil {
		return issues.Task{}, err
	}
	estimate := p.Estimate
	task, err := ledger.Create(ctx, issues.CreateInput{Title: p.Title, Description: p.Description, State: "Todo", Labels: []string{}, Estimate: &estimate, Blockers: blockers, Related: related})
	if err != nil {
		return issues.Task{}, fmt.Errorf("intake create %q: %w", p.Title, err)
	}
	return task, nil
}

// intakeMarker returns the thread and draft key ("" for a single-ticket
// draft) from the marker line the gateway wrote into a ticket it submitted.
func intakeMarker(description string) (thread, key string, ok bool) {
	for _, line := range strings.Split(description, "\n") {
		rest, found := strings.CutPrefix(strings.TrimSpace(line), submitMarker)
		fields := strings.Fields(rest)
		if !found || len(fields) == 0 {
			continue
		}
		if len(fields) > 1 {
			key = fields[1]
		}
		return fields[0], key, true
	}
	return "", "", false
}

const cardHint = "\n审批人可点卡片「批准放行」，或发：批准 <票号>"

func submittedReply(tasks, held, approvers []string) string {
	var b strings.Builder
	b.WriteString("已提交，待审批人放行：\n" + strings.Join(tasks, "\n"))
	if len(held) > 0 {
		b.WriteString("\n\n未放行：\n" + strings.Join(held, "\n"))
	}
	if len(approvers) > 0 {
		b.WriteString("\n请审批：")
		for _, a := range approvers {
			fmt.Fprintf(&b, `<at user_id="%s"></at>`, a)
		}
	}
	return b.String()
}

// confirm handles “确认提交”: only the session requester can submit.
func (g *Gateway) confirm(ctx context.Context, id, thread, path string, session Session, sender string) error {
	g.addReceipt(ctx, id)
	if sender != session.Requester {
		return g.reply(ctx, id, requesterOnlyReply)
	}
	_, _, err := g.submitConfirmed(ctx, id, thread, path, session, sender)
	return err
}

// submitConfirmed runs the requester's confirm, typed or pressed, replying
// to id: only a pending draft is submitted, and a submitted thread just
// repeats its tickets. It returns the thread's submitted lines, nil when
// nothing is submitted, and whether every ticket is released.
func (g *Gateway) submitConfirmed(ctx context.Context, id, thread, path string, session Session, sender string) ([]string, bool, error) {
	p := g.project(session.Project)
	reply := "本话题已提交：\n" + strings.Join(session.Submitted, "\n")
	if session.State != Submitted {
		if session.State != AwaitingConfirm || len(session.Draft) == 0 || p.Ledger == nil {
			return nil, false, g.reply(ctx, id, noDraftReply)
		}
		tasks, err := submit(ctx, p.Ledger, thread, session.Draft)
		if err != nil {
			fmt.Fprintf(os.Stderr, "intake submit failed for thread %s: %v\n", thread, err)
			return nil, false, g.reply(ctx, id, failedReply)
		}
		session.Submitted = make([]string, 0, len(tasks))
		for _, t := range tasks {
			session.Submitted = append(session.Submitted, fmt.Sprintf("%s %s %s", t.Metadata.Identifier, t.Title, t.URL))
		}
		session.State, session.Draft, session.LastMessage = Submitted, nil, g.now()
		if err := writeJSON(path, session); err != nil {
			return nil, false, err
		}
		reply = submittedReply(session.Submitted, nil, g.approvers) + cardHint
	}
	released := false
	if slices.Contains(g.approvers, sender) {
		reply, released = g.selfRelease(ctx, p, sender, session.Submitted)
	}
	err := g.reply(ctx, id, reply)
	g.sendApprovalCards(ctx, id, p, session.Submitted)
	return session.Submitted, released, err
}

// draftFingerprint names a draft on its confirm card, so a press on the card
// of a replaced draft submits nothing.
func draftFingerprint(draft []PendingTicket) string {
	b, _ := json.Marshal(draft)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// confirmCard renders the confirm card for a validated draft.
func confirmCard(thread string, draft []PendingTicket) string {
	tickets := make([]feishu.ConfirmTicket, 0, len(draft))
	for _, t := range draft {
		deps := "无"
		if len(t.Blockers) > 0 {
			deps = strings.Join(t.Blockers, ", ")
		}
		tickets = append(tickets, feishu.ConfirmTicket{Title: t.Title, Deps: deps, Lane: t.Lane, ScopeFiles: t.ScopeFiles})
	}
	return feishu.ConfirmCard(thread, draftFingerprint(draft), tickets)
}

func isConfirmAction(event *callback.CardActionTriggerEvent) bool {
	return cardAction(event) == feishu.ConfirmAction
}

// handleConfirmAction answers a confirm card press with a toast. The submit
// runs afterwards under the thread lock, rechecked there, through the same
// path as “确认提交”, and then settles the card even when the text reply
// failed. The callback reads the local session file because refusing a
// non-requester or a stale card with an error toast needs Requester and the
// current Draft, as the project picker's callback does; it never touches the
// ledger or sends anything.
func (g *Gateway) handleConfirmAction(event *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, func(context.Context) error) {
	e := event.Event
	thread, _ := e.Action.Value[feishu.ConfirmThreadKey].(string)
	draft, _ := e.Action.Value[feishu.ConfirmDraftKey].(string)
	if e.Operator == nil || e.Operator.OpenID == "" || e.Context == nil || !threadRoot.MatchString(thread) || !threadRoot.MatchString(e.Context.OpenMessageID) {
		return toast("error", "无法识别的卡片操作"), nil
	}
	if _, owned := g.chatProject(e.Context.OpenChatID); e.Context.OpenChatID != g.chat && !owned {
		return toast("error", "无法识别的卡片操作"), nil
	}
	operator, card := e.Operator.OpenID, e.Context.OpenMessageID
	path := filepath.Join(g.dir, thread+".json")
	if refusal := g.confirmRefusal(path, operator, draft); refusal != "" {
		return toast("error", refusal), nil
	}
	return toast("success", "正在提交"), func(ctx context.Context) error {
		unlock := g.lockThread(thread)
		defer unlock()
		if refusal := g.confirmRefusal(path, operator, draft); refusal != "" {
			return g.reply(ctx, card, refusal)
		}
		session, _, err := readSession(path)
		if err != nil {
			return err
		}
		submitted, released, err := g.submitConfirmed(ctx, card, thread, path, session, operator)
		if submitted == nil {
			return err
		}
		tickets := make([]string, 0, len(submitted))
		for _, line := range submitted {
			ticket, _, _ := strings.Cut(line, " ")
			tickets = append(tickets, ticket)
		}
		if !released {
			released = allReleased(ctx, g.project(session.Project).Ledger, tickets)
		}
		return errors.Join(err, g.updateCard(ctx, card, feishu.ConfirmedCard(tickets, released)))
	}
}

// allReleased reports whether the ledger shows every ticket with
// ready-for-agent; a missing ledger or a failed read counts as not released.
func allReleased(ctx context.Context, ledger Ledger, tickets []string) bool {
	if ledger == nil {
		return false
	}
	for _, ticket := range tickets {
		t, err := ledger.Read(ctx, ticket)
		if err != nil || !slices.ContainsFunc(t.Labels.Nodes, func(l task.NamedID) bool { return l.Name == readyForAgent }) {
			return false
		}
	}
	return true
}

// confirmRefusal returns why operator's press on the card for draft must
// not submit the thread at path, or "".
func (g *Gateway) confirmRefusal(path, operator, draft string) string {
	if !slices.Contains(g.users, operator) {
		return deniedReply
	}
	session, resume, err := readSession(path)
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "intake confirm card read %s failed: %v\n", path, err)
		return failedReply
	case !resume || session.State == Closed || g.now().Sub(session.LastMessage) > idleClose:
		return "本话题已关闭"
	case operator != session.Requester:
		return requesterOnlyReply
	case session.State != Submitted && draftFingerprint(session.Draft) != draft:
		return "草稿已更新，请使用最新的确认卡片"
	}
	return ""
}

// sendApprovalCards replies an approval card for each submitted line's
// ticket. A failed card is logged; the text reply names the commands.
func (g *Gateway) sendApprovalCards(ctx context.Context, id string, p Project, submitted []string) {
	if p.Ledger == nil {
		return
	}
	for _, line := range submitted {
		ticket, _, _ := strings.Cut(line, " ")
		g.sendApprovalCard(ctx, id, p, ticket)
	}
}

const bareApprovalTrailer = "。！!~～"

var bareApprovalWords = []string{"放行", "批准", "同意", "通过", "同意放行", "批准放行", "可以放行"}

// bareApproval reports whether an approver's thread reply is a bare
// approval word in a submitted thread, returning that thread's session.
// Every real mention, the bot's or a person's, is removed once by its key in
// m.Mentions (bareText); hand-typed @ text, a copied key included, stays,
// so such a reply is not a bare approval.
func (g *Gateway) bareApproval(m *im.EventMessage, sender string) (Session, bool, error) {
	thread := value(m.RootId)
	text := bareText(m)
	if value(m.ThreadId) == "" || !threadRoot.MatchString(thread) || !slices.Contains(g.approvers, sender) || !slices.Contains(bareApprovalWords, text) {
		return Session{}, false, nil
	}
	session, resume, err := readSession(filepath.Join(g.dir, thread+".json"))
	if err != nil || !resume || session.State != Submitted {
		return Session{}, false, err
	}
	return session, true, nil
}

// bareText is the raw message text with each m.Mentions key deleted once per
// mention, longest first so "@_user_1" never cuts into "@_user_10", then
// trimmed of spaces and a trailing bareApprovalTrailer. A hand-typed copy of
// a key outlives its single deletion and keeps the text off the word list.
func bareText(m *im.EventMessage) string {
	var keys []string
	for _, mention := range m.Mentions {
		if mention != nil && value(mention.Key) != "" {
			keys = append(keys, value(mention.Key))
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	text := contentText(m)
	for _, key := range keys {
		text = strings.Replace(text, key, "", 1)
	}
	return strings.TrimRight(strings.TrimSpace(text), bareApprovalTrailer)
}

// remindApproval answers a bare approval: it never writes the ledger, only
// reports each submitted ticket's standing and resends its approval card.
func (g *Gateway) remindApproval(ctx context.Context, id string, session Session) error {
	g.addReceipt(ctx, id)
	p := g.project(session.Project)
	if p.Ledger == nil {
		return g.reply(ctx, id, fmt.Sprintf("未找到项目 %s 的账本", session.Project))
	}
	lines := make([]string, 0, len(session.Submitted))
	for _, line := range session.Submitted {
		ticket, _, _ := strings.Cut(line, " ")
		lines = append(lines, g.sendApprovalCard(ctx, id, p, ticket))
	}
	return g.reply(ctx, id, strings.Join(lines, "\n"))
}

// submittedStatus is the line telling the Agent the thread is submitted.
func submittedStatus(submitted []string) string {
	tickets := make([]string, 0, len(submitted))
	for _, line := range submitted {
		if i := strings.LastIndex(line, " "); i > 0 {
			line = line[:i]
		}
		tickets = append(tickets, line)
	}
	return "[网关] 本话题已提交：" + strings.Join(tickets, "；") + "。放行由审批人在卡片或用“批准 票号”完成，审批结果以账本为准。"
}

// sendApprovalCard holds the review lock from reading ticket to sending its
// card, so an approval cannot land in between, and returns the ticket's
// reminder line from that one read. A released, refused or lane-3 ticket
// gets no card; the card's lane comes from this one checkout scan.
func (g *Gateway) sendApprovalCard(ctx context.Context, id string, p Project, ticket string) string {
	unlock := g.lockThread("review/" + ticket)
	defer unlock()
	prefix, _, _ := strings.Cut(ticket, "-")
	t, err := p.Ledger.Read(ctx, ticket)
	if err != nil {
		fmt.Fprintf(os.Stderr, "intake approval card %s read failed: %v\n", ticket, err)
		return fmt.Sprintf("账本中读取 %s 失败", ticket)
	}
	if slices.ContainsFunc(t.Labels.Nodes, func(l task.NamedID) bool { return l.Name == readyForAgent }) {
		return ticket + " 已放行"
	}
	if refusal, _ := newReview("批准", prefix, ticket, "").check(t, p); refusal != "" {
		return refusal
	}
	files, err := checkoutFiles(p.Checkout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "intake approval card %s checkout failed: %v\n", ticket, err)
		return fmt.Sprintf("%s 检出读取失败，无法计算 lane，不放行", ticket)
	}
	scope := faceScope(t.Description)
	matched := 0
	for _, f := range files {
		if matchAny(f, scope) {
			matched++
		}
	}
	lane := predictLane(files, scope, strings.Fields(p.Lane2Globs), strings.Fields(p.Lane3Globs))
	if lane == 3 {
		return lane3Reply
	}
	card := feishu.IntakeCard{Ticket: ticket, Title: t.Title, URL: t.URL, Lane: lane, ScopeFiles: matched, Approvers: g.approvers}.JSON()
	if err := g.replyCard(ctx, id, card); err != nil {
		fmt.Fprintf(os.Stderr, "intake approval card %s failed: %v\n", ticket, err)
	}
	return fmt.Sprintf("请点卡片「批准放行」确认 %s，或发：批准 %s", ticket, ticket)
}

// selfRelease applies a requester-approver's confirm as “批准” to each
// submitted line's ticket under the approval rules, and returns the reply
// and whether every ticket is released.
// Already released tickets and recorded events are skipped, so a repeated
// confirm only fills in what a crash left out.
func (g *Gateway) selfRelease(ctx context.Context, p Project, requester string, submitted []string) (string, bool) {
	var held []string
	for _, line := range submitted {
		ticket, _, _ := strings.Cut(line, " ")
		if reason := g.releaseTicket(ctx, p, requester, ticket); reason != "" {
			held = append(held, reason)
		}
	}
	if len(held) == 0 {
		return "已提交并放行（需求人即审批人）：\n" + strings.Join(submitted, "\n"), true
	}
	return submittedReply(submitted, held, g.approvers) + cardHint, false
}

// releaseTicket returns why ticket stays unreleased, or "" once released.
func (g *Gateway) releaseTicket(ctx context.Context, p Project, requester, ticket string) string {
	if p.Ledger == nil {
		fmt.Fprintf(os.Stderr, "intake self release %s failed: project %s has no ledger\n", ticket, p.Prefix)
		return ticket + " 放行失败，重发“确认提交”重试"
	}
	unlock := g.lockThread("review/" + ticket)
	defer unlock()
	prefix, _, _ := strings.Cut(ticket, "-")
	r := newReview("批准", prefix, ticket, "")
	t, err := p.Ledger.Read(ctx, ticket)
	if err == nil {
		refusal, done := r.check(t, p)
		if done {
			return ""
		}
		if refusal == lane3Reply {
			return ticket + " " + refusal
		}
		if refusal != "" {
			return refusal
		}
		err = g.applyReview(ctx, p.Ledger, t.Metadata.ID, requester, r)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "intake self release %s failed: %v\n", ticket, err)
		return ticket + " 放行失败，重发“确认提交”重试"
	}
	return ""
}

// reviewDraft validates a draft in the Agent's answer, giving the Agent up
// to draftCorrections extra turns to fix it before the requester sees
// anything. It returns the text to post, the confirm card to post after it
// for a newly validated draft, and the session with the draft recorded; an
// answer without a draft passes through unchanged.
func (g *Gateway) reviewDraft(ctx context.Context, thread string, session Session, answer string) (string, string, Session, error) {
	p := g.project(session.Project)
	if p.Ledger == nil {
		return answer, "", session, nil
	}
	for attempt := 0; hasDraft(answer); attempt++ {
		tickets, problems := validateDraft(ctx, p, thread, session.Requester, answer)
		if problems == nil {
			session.State, session.Draft = AwaitingConfirm, tickets
			return draftSummary(answer, tickets), confirmCard(thread, tickets), session, nil
		}
		if attempt == draftCorrections {
			fmt.Fprintf(os.Stderr, "intake draft rejected for thread %s after %d corrections\n", thread, attempt)
			return "草稿未通过网关校验：\n- " + strings.Join(problems, "\n- "), "", session, nil
		}
		var err error
		if answer, err = g.turn(ctx, Turn{Session: session.ID, Resume: true, Prompt: correctionPrompt(problems), Project: p}); err != nil {
			return "", "", session, err
		}
		session.Turns++
	}
	return answer, "", session, nil
}
