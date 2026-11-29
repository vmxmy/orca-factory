package executor

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
)

func TestScopeBlockedReportGoesToResolverWithoutCorrection(t *testing.T) {
	e, o, _, s, l, ticket := recoveryFixture(t)
	o.failFirst = true
	o.failBody = "第 4 项做不了\nSCOPE-BLOCKED: functions/api/v1/_mcp-account-routes.js functions/mcp/oauth.test.js\n"
	result, err := e.Execute(context.Background(), ticket)
	if err != nil || result.State.Owner != machine.OwnerResolver || result.State.Phase != machine.PhaseResolver {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if s.sessions != 0 || s.children != 0 || len(o.starts) != 1 || result.State.Corrections != 0 {
		t.Fatalf("correction ran: sessions=%d children=%d starts=%d state=%+v", s.sessions, s.children, len(o.starts), result.State)
	}
	all := strings.Join(l.comments, "\n")
	if !strings.Contains(all, "Agent处置: "+result.State.HumanReason) || !strings.Contains(all, "functions/api/v1/_mcp-account-routes.js functions/mcp/oauth.test.js") {
		t.Fatalf("handoff evidence: %q", all)
	}
}

func TestUnverifiedScopeBlockedKeepsCorrection(t *testing.T) {
	e, o, _, s, _, ticket := recoveryFixture(t)
	o.failFirst = true
	o.failBody = "SCOPE-BLOCKED: unit/change.go\n"
	result, err := e.Execute(context.Background(), ticket)
	if err != nil || result.State.Owner != machine.OwnerMerge || s.sessions != 1 {
		t.Fatalf("result=%+v err=%v sessions=%d", result, err, s.sessions)
	}
}

func TestScopeBlockedFiles(t *testing.T) {
	spec := filepath.Join(t.TempDir(), "gate.spec")
	if err := os.WriteFile(spec, []byte("UNIT: executor\nSCOPE: driver/internal/* a.go\nCHECK: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"one file", "SCOPE-BLOCKED: b.go", []string{"b.go"}},
		{"line among prose", "原因\n  SCOPE-BLOCKED: b.go web/c.ts  \n详情", []string{"b.go", "web/c.ts"}},
		{"several lines", "SCOPE-BLOCKED: b.go\nSCOPE-BLOCKED: c.go", []string{"b.go", "c.go"}},
		{"no signal", "SCOPE 缺 b.go，请把它加入 SCOPE", nil},
		{"mid-line mention", "可以写 SCOPE-BLOCKED: b.go", nil},
		{"no paths", "SCOPE-BLOCKED:", nil},
		{"already in SCOPE", "SCOPE-BLOCKED: a.go", nil},
		{"already in SCOPE by glob", "SCOPE-BLOCKED: driver/internal/x/y.go", nil},
		{"one of several in SCOPE", "SCOPE-BLOCKED: b.go a.go", nil},
		{"line number", "SCOPE-BLOCKED: b.go:53", nil},
		{"glob", "SCOPE-BLOCKED: web/*", nil},
		{"absolute", "SCOPE-BLOCKED: /etc/passwd", nil},
		{"parent", "SCOPE-BLOCKED: ../b.go", nil},
		{"unclean", "SCOPE-BLOCKED: web/../b.go", nil},
		{"ledger field injection", "SCOPE-BLOCKED: b.go\x00归属:", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scopeBlockedFiles(tc.body, spec); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
	if got := scopeBlockedFiles("SCOPE-BLOCKED: b.go", filepath.Join(t.TempDir(), "missing")); got != nil {
		t.Fatalf("unreadable spec verified %q", got)
	}
}

func TestWorkerScopeBlockedAutoRule(t *testing.T) {
	const docs = "docs/conversation-follow-up-center.md docs/system-manual.md"
	for _, tc := range []struct {
		name, mode, gear, files string
		prior, frozen, approved bool
	}{
		{name: "auto docs", mode: "auto", files: docs, approved: true},
		{name: "control files", mode: "auto", files: "core/gate.sh scripts/agent-gates/gate.sh"},
		{name: "eleven paths", mode: "auto", files: "a.go b.go c.go d.go e.go f.go g.go h.go i.go j.go k.go"},
		{name: "four approvals", mode: "auto", files: docs, prior: true},
		{name: "frozen merge spec", mode: "auto", files: docs, frozen: true},
		{name: "manual docs", mode: "manual", files: docs},
		{name: "auto overridden manual", mode: "auto", gear: "manual", files: docs},
		{name: "manual overridden auto", mode: "manual", gear: "auto", files: docs, approved: true},
		{name: "invalid gear defaults to manual", mode: "auto", gear: "invalid", files: docs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_WORKER_AUTO_SCOPE", "")
			e, o, tools, _, ledger, ticket := recoveryFixture(t)
			recovery := &redoRecovery{}
			e.Recovery = recovery
			t.Setenv("HOME", t.TempDir())
			t.Setenv("AGENT_DRIVER_STATE_ROOT", t.TempDir())
			repo := t.TempDir()
			profile := filepath.Join(repo, "scripts/agent-gates/agent-graph.env")
			if err := os.MkdirAll(filepath.Dir(profile), 0700); err != nil {
				t.Fatal(err)
			}
			body := "AGENT_GH_REPO=owner/repo\nAGENT_ROLE_REVIEWER_CMD=review\nAGENT_TIER_DEFAULT=codex::low\nAGENT_ISSUE_BACKEND=feishu\nAGENT_FEISHU_PROJECT=owner/repo\nAGENT_MODE=" + tc.mode + "\n"
			if err := os.WriteFile(profile, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.gear != "" {
				if err := os.WriteFile(filepath.Join(os.Getenv("AGENT_DRIVER_STATE_ROOT"), "gear.json"), []byte(`{"owner/repo":{"mode":"`+tc.gear+`"}}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			configured, _, err := repositoryExecutor(context.Background(), repo)
			if err != nil {
				t.Fatal(err)
			}
			configured.Config.Owner = e.Config.Owner
			configured.Config.Repository = e.Config.Repository
			configured.Config.Repo = e.Config.Repo
			configured.Config.Root = e.Config.Root
			configured.Config.Terminal = e.Config.Terminal
			e.Config = configured.Config
			ticket.Scope = "unit/change.go"
			face := "## LANE 预判\n2\n\n## SCOPE\nunit/change.go\n\n## CHECK\ngo test ./unit\n"
			store := &scopeIssues{budgetIssues: ledger, description: face}
			e.Issues = store
			if tc.prior {
				ledger.comments = []string{"扩SCOPE：auto 2026-11-21T00:00:00Z", "扩SCOPE：worker-auto 2026-11-21T01:00:00Z\n路径：docs/previous.md", "扩SCOPE：top-resolver 2026-11-21T02:00:00Z", "扩SCOPE：auto 2026-11-21T03:00:00Z"}
			}
			initialComments := len(ledger.comments)
			o.failFirst = true
			o.failBody = "SCOPE-BLOCKED: " + tc.files
			var restored *checkpoint
			if tc.frozen {
				o.starts = []orca.StartOptions{{Task: "task_one"}}
				restored = &checkpoint{Run: "run_one", Task: "task_one", Dispatch: "ctx_one", Worktree: "/original/worktree", MergeSpec: "UNIT: executor\nSCOPE: unit/change.go\nCHECK: true\n"}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := e.execute(ctx, ticket, restored, 0)
			if err != nil {
				t.Fatal(err)
			}
			comments := strings.Join(ledger.comments[initialComments:], "\n")
			if !tc.approved {
				if store.description != face || result.State.Owner != machine.OwnerResolver || result.State.Phase != machine.PhaseResolver || result.State.Corrections != 0 || recovery.sessions != 0 || !strings.Contains(comments, "Agent处置: ") || strings.Contains(comments, "扩SCOPE：worker-auto ") {
					t.Fatalf("refusal changed ticket or skipped resolver: face=%q state=%+v comments=%q", store.description, result.State, comments)
				}
				return
			}
			wantScope := "unit/change.go " + docs
			if !strings.Contains(store.description, "## SCOPE\n"+wantScope+"\n") || result.State.Corrections != 0 || recovery.sessions != 0 || recovery.children != 1 || len(o.starts) != 2 || result.State.Infra != 0 {
				t.Fatalf("auto request did not extend scope and enter correction: face=%q state=%+v sessions=%d", store.description, result.State, recovery.sessions)
			}
			if len(o.workerRequests) != 2 || o.workerRequests[0] == o.workerRequests[1] {
				t.Fatalf("scope redispatch reused request id: %q", o.workerRequests)
			}
			if strings.Count(comments, "扩SCOPE：worker-auto ") != 1 || strings.Contains(comments, "Agent处置: ") || !strings.Contains(comments, "路径："+docs) {
				t.Fatalf("audit or ownership: %q", comments)
			}
			spec, err := os.ReadFile(filepath.Join(e.Config.Root, e.Config.Repository, ticket.Identifier, "gate.spec"))
			if err != nil || !strings.Contains(string(spec), "SCOPE: "+wantScope+"\n") || !strings.Contains(recovery.specs[0], "SCOPE: "+wantScope+"\n") || !strings.Contains(recovery.specs[0], "SCOPE 已自动扩展："+docs+"。上一派工因 SCOPE 外文件停下，不是实现失败。在当前分支已有工作的基础上继续完成原简报。") || tools.gateCalls != 1 || tools.reviewCalls != 1 {
				t.Fatalf("scope propagation or gates: spec=%q err=%v", spec, err)
			}
		})
	}
}

// An auto-approved SCOPE extension after an escalated correction redoes the
// work at that correction's tier without announcing the escalation again.
func TestScopeExtendedAfterEscalationKeepsTier(t *testing.T) {
	t.Setenv("AGENT_WORKER_AUTO_SCOPE", "")
	e, o, _, _, ledger, ticket := recoveryFixture(t)
	recovery := &redoRecovery{}
	e.Recovery = recovery
	e.Config.Mode = "auto"
	e.Config.Escalate = "1"
	e.Config.Tier = "default"
	e.Config.Agent, e.Config.Model, e.Config.Effort = "codex", "gpt-6-astra", "low"
	e.Config.TierSettings = map[string]string{"strong": "codex:gpt-6-astra:medium"}
	ticket.Scope = "unit/change.go"
	e.Issues = &scopeIssues{budgetIssues: ledger, description: "## LANE 预判\n2\n\n## SCOPE\nunit/change.go\n\n## CHECK\ngo test ./unit\n"}
	o.starts = []orca.StartOptions{{Task: "task_one"}}
	o.failFirst = true
	o.failBody = "SCOPE-BLOCKED: docs/system-manual.md"
	restored := &checkpoint{Run: "run_one", Task: "task_one", Dispatch: "ctx_one", Worktree: "/original/worktree", Corrections: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := e.execute(ctx, ticket, restored, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, comment := range ledger.comments {
		if strings.Contains(comment, " → 升至 ") {
			t.Fatalf("scope redo announced a tier change again: %q", comment)
		}
	}
	if result.State.Corrections != 1 || recovery.sessions != 0 || len(o.starts) != 2 {
		t.Fatalf("scope redo charged a correction or opened a session: state=%+v sessions=%d starts=%d", result.State, recovery.sessions, len(o.starts))
	}
	if redo := o.starts[len(o.starts)-1]; redo.Agent != "codex" || redo.Model != "gpt-6-astra" || redo.Effort != "medium" {
		t.Fatalf("scope redo left correction 1's tier: %+v", redo)
	}
}
