package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vmxmy/orca-factory/driver/internal/config"
	"github.com/vmxmy/orca-factory/driver/internal/feishu"
	"github.com/vmxmy/orca-factory/driver/internal/github"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
	"github.com/vmxmy/orca-factory/driver/internal/machine"
	"github.com/vmxmy/orca-factory/driver/internal/merge"
	"github.com/vmxmy/orca-factory/driver/internal/resolver"
	"github.com/vmxmy/orca-factory/driver/internal/task"
)

func TestResolverOpenPR(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	prRaw := recorded(t, "github-pr-open-clean.json")
	var pr github.PullRequest
	if err := json.Unmarshal(prRaw, &pr); err != nil {
		t.Fatal(err)
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(recorded(t, "github-commit-main.json"), &commit); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"create", "existing", "existing-no-reference", "existing-wrong-ticket", "existing-wrong-canonical", "create-raced-no-reference", "create-recovered-no-reference", "mismatch", "missing", "create-failed", "lookup-failed", "pr-head-changed", "ticket-identity-mismatch", "non-agent-branch"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			base := newFeishuClaimBase(t, true)
			feishuServer := httptest.NewServer(base)
			t.Cleanup(feishuServer.Close)
			client, err := feishu.New(feishu.Options{Endpoint: feishuServer.URL, AppID: "cli_test", AppSecret: "secret"})
			if err != nil {
				t.Fatal(err)
			}
			store, err := issues.NewFeishu(ctx, client, "BASE_TOKEN", "https://ledger.example/base/BASE_TOKEN", feishuClaimRepo, issues.FeishuOptions{})
			if err != nil {
				t.Fatal(err)
			}
			tasks, err := store.List(ctx)
			if err != nil || len(tasks) != 1 {
				t.Fatalf("ticket list: %+v %v", tasks, err)
			}
			created := tasks[0]
			if created.URL != "https://ledger.example/base/BASE_TOKEN?table=tblT&record=recA" {
				t.Fatalf("ticket link: %q", created.URL)
			}
			head := pr.Head.SHA
			creates, lookups, branchReads := 0, 0, 0
			identifier := created.Identifier
			if mode == "ticket-identity-mismatch" {
				identifier += "-changed"
			}
			branch := "agent/" + identifier + "/executor"
			if mode == "non-agent-branch" {
				branch = "vmxmy/" + identifier + "-resolver-2"
			}
			prResponse := prRaw
			if strings.HasPrefix(mode, "existing") {
				existing := pr
				existing.Body = fmt.Sprintf("关联票: %s\n\nCanonical identifier: %s\nCanonical ID: %s\n\nEarlier verified fix", created.URL, created.Identifier, created.ID)
				switch mode {
				case "existing-no-reference":
					existing.Body = "Earlier verified fix"
				case "existing-wrong-ticket":
					existing.Body = strings.Replace(existing.Body, created.URL, created.URL+"-other", 1)
				case "existing-wrong-canonical":
					existing.Body = strings.Replace(existing.Body, "Canonical ID: "+created.ID, "Canonical ID: other", 1)
				}
				prResponse, err = json.Marshal(existing)
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "pr-head-changed" {
				var changed map[string]any
				if err := json.Unmarshal(prRaw, &changed); err != nil {
					t.Fatal(err)
				}
				changed["head"].(map[string]any)["sha"] = commit.SHA
				var err error
				prResponse, err = json.Marshal(changed)
				if err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "/commits/"):
					branchReads++
					if mode == "missing" {
						http.NotFound(w, r)
						return
					}
					remote := commit
					if mode != "mismatch" {
						remote.SHA = head
					}
					_ = json.NewEncoder(w).Encode(remote)
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls"):
					lookups++
					if mode == "lookup-failed" {
						http.Error(w, "denied", http.StatusForbidden)
						return
					}
					if strings.HasPrefix(mode, "existing") ||
						(mode == "create-raced-no-reference" && lookups == 2) ||
						(mode == "create-recovered-no-reference" && lookups == 3) {
						_, _ = w.Write(append(append([]byte("["), prResponse...), ']'))
					} else {
						_ = json.NewEncoder(w).Encode([]github.PullRequest{})
					}
				case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/pulls"):
					creates++
					var input github.CreatePRRequest
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					if input.Head != branch || input.Base != "main" || input.Title != "Recover PR" ||
						!strings.HasPrefix(input.Body, "关联票: "+created.URL+"\n") ||
						!strings.Contains(input.Body, "Canonical identifier: "+created.Identifier+"\n") ||
						!strings.Contains(input.Body, "Canonical ID: "+created.ID+"\n") ||
						!strings.Contains(input.Body, "Verified fix") {
						t.Errorf("wrong PR: %+v", input)
					}
					if mode == "create-failed" || mode == "create-recovered-no-reference" {
						http.Error(w, "invalid", http.StatusUnprocessableEntity)
						return
					}
					var created github.PullRequest
					if err := json.Unmarshal(prResponse, &created); err != nil {
						t.Error(err)
					}
					created.Body = input.Body
					_ = json.NewEncoder(w).Encode(created)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			gh, err := github.New(github.Options{BaseURL: server.URL, HTTPClient: server.Client(), Token: func(context.Context) (string, error) { return "test", nil }})
			if err != nil {
				t.Fatal(err)
			}
			wakeRoot := t.TempDir()
			runtime := &Runtime{GitHub: gh, StateRoot: wakeRoot, Clients: map[string]issues.Store{"/repo": store}, Repositories: map[string]config.Repository{"/repo": {Env: map[string]string{"AGENT_GH_REPO": "o/r"}}}}
			raw, _ := json.Marshal(map[string]string{"action": "open-pr", "branch": branch, "head": head, "title": "Recover PR", "body": "Verified fix", "reason": "gate passed"})
			ticket := Ticket{ID: created.ID, Identifier: identifier, Repo: "/repo", Owner: machine.OwnerResolver, Phase: machine.PhaseResolver, Resolution: &resolver.Record{Version: 1, Attempt: 2, Phase: "result", Result: string(raw)}}
			initial, err := json.Marshal(ticket.Resolution)
			if err != nil {
				t.Fatal(err)
			}
			base.mu.Lock()
			base.rows["tblE"] = []map[string]any{{
				"_id": "recE0", "票据": []feishu.LinkRef{{ID: "recA"}},
				"创建时间": "2026-10-15T00:09:00.000+08:00", "修改时间": "2026-10-15T00:09:00.000+08:00",
				"正文": "阶段: Agent处置\n归属: 处置Agent\n" + resolver.Prefix + string(initial),
			}}
			base.mu.Unlock()
			if err := runtime.applyResolution(ctx, ticket); err != nil {
				t.Fatal(err)
			}
			base.mu.Lock()
			events := base.events
			body := ""
			for _, row := range base.rows["tblE"] {
				if row["_id"] == "recE1" {
					body = row["正文"].(string)
				}
			}
			base.mu.Unlock()
			if events != 1 || body == "" {
				t.Fatalf("want one resolution event, got %d: %q", events, body)
			}
			record, err := readResolution([]task.Comment{{Body: body}})
			if err != nil || record == nil {
				t.Fatalf("missing receipt: %q %v", body, err)
			}
			success := mode == "create" || mode == "existing"
			if _, err := os.Stat(filepath.Join(wakeRoot, wakeFile)); success != (err == nil) {
				t.Fatalf("redispatch wake requested=%v, want %v", err == nil, success)
			}
			if mode == "non-agent-branch" {
				if record.Phase != "waiting" || record.Outcome != "failed" || !strings.Contains(record.Result, "agent/<票号>/<单元>") || strings.Contains(body, "归属: 人") {
					t.Fatalf("non-agent branch not retried: %+v %q", record, body)
				}
				if branchReads != 0 {
					t.Fatalf("read non-agent branch: %d", branchReads)
				}
			} else if success {
				if record.Phase != "waiting" || !record.RetryAt.IsZero() || record.Attempt != 2 || record.Outcome != "succeeded" {
					t.Fatalf("next attempt not ready: %+v", record)
				}
				if !strings.Contains(body, fmt.Sprintf("pr=%d head=%s", pr.Number, head)) {
					t.Fatalf("missing PR evidence: %q", body)
				}
				f := &fakeBackend{tickets: []Ticket{{ID: created.ID, Identifier: created.Identifier, Repo: "a", Owner: machine.OwnerResolver, Resolution: record}}}
				if err := setup(f).Tick(ctx); err != nil {
					t.Fatal(err)
				}
				if len(f.launched) != 1 {
					t.Fatalf("next resolver was not launched: %+v", f.launched)
				}

			} else {
				if record.Phase != "human" || record.Outcome != "failed" || !strings.Contains(body, "归属: 人") {
					t.Fatalf("failure not stopped: %q", body)
				}
				if mode == "ticket-identity-mismatch" && !strings.Contains(body, "ticket reference identity differs") {
					t.Fatalf("missing ticket identity evidence: %q", body)
				}
				if (strings.HasPrefix(mode, "existing-") || strings.HasSuffix(mode, "no-reference")) && !strings.Contains(body, "PR ticket reference differs") {
					t.Fatalf("missing PR reference evidence: %q", body)
				}
				f := &fakeBackend{tickets: []Ticket{{ID: ticket.ID, Identifier: ticket.Identifier, Repo: "a", Owner: machine.OwnerHuman, Resolution: record}}}
				if err := setup(f).Tick(ctx); err != nil {
					t.Fatal(err)
				}
				if len(f.launched) != 0 || len(f.actions) != 0 {
					t.Fatalf("failure retried: %+v %+v", f.launched, f.actions)
				}
			}
			wantCreates := 0
			if mode == "create" || mode == "create-failed" || mode == "create-recovered-no-reference" || mode == "pr-head-changed" {
				wantCreates = 1
			}
			if creates != wantCreates {
				t.Fatalf("POST count %d want %d", creates, wantCreates)
			}
			if (mode == "missing" || mode == "mismatch") && lookups != 0 {
				t.Fatal("looked up PR before confirming head")
			}
		})
	}
}

func TestResolverOpenPRWithHandoffEntersMergeQueue(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var pr github.PullRequest
	if err := json.Unmarshal(recorded(t, "github-pr-open-clean.json"), &pr); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"accepted", "gate-spec-differs"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			base := newFeishuClaimBase(t, true)
			feishuServer := httptest.NewServer(base)
			t.Cleanup(feishuServer.Close)
			client, err := feishu.New(feishu.Options{Endpoint: feishuServer.URL, AppID: "cli_test", AppSecret: "secret"})
			if err != nil {
				t.Fatal(err)
			}
			store, err := issues.NewFeishu(ctx, client, "BASE_TOKEN", "https://ledger.example/base/BASE_TOKEN", feishuClaimRepo, issues.FeishuOptions{})
			if err != nil {
				t.Fatal(err)
			}
			tasks, err := store.List(ctx)
			if err != nil || len(tasks) != 1 {
				t.Fatalf("ticket list: %+v %v", tasks, err)
			}
			created := tasks[0]
			branch := "agent/" + created.Identifier + "/executor"
			opened := pr
			opened.Head.Ref, opened.Head.Repo.FullName, opened.Base.Repo.FullName = branch, "o/r", "o/r"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "/commits/"):
					_ = json.NewEncoder(w).Encode(map[string]string{"sha": pr.Head.SHA})
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls"):
					_ = json.NewEncoder(w).Encode([]github.PullRequest{})
				case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/pulls"):
					var input github.CreatePRRequest
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					opened.Body = input.Body
					_ = json.NewEncoder(w).Encode(opened)
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/pulls/%d", pr.Number)):
					_ = json.NewEncoder(w).Encode(opened)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			gh, err := github.New(github.Options{BaseURL: server.URL, HTTPClient: server.Client(), Token: func(context.Context) (string, error) { return "test", nil }})
			if err != nil {
				t.Fatal(err)
			}
			wakeRoot := t.TempDir()
			runtime := &Runtime{GitHub: gh, Orca: &fakeOrca{}, StateRoot: wakeRoot, Clients: map[string]issues.Store{"/repo": store}, Repositories: map[string]config.Repository{"/repo": {Env: map[string]string{"AGENT_GH_REPO": "o/r"}}}}
			spec := "UNIT: executor\nSCOPE: driver/**\nCHECK: make test\nCHECK_IS_NEW_TEST: no\nCHECK_TEST_FILES: \nCHECK_ASSERTION: \nLANE: 2\n"
			if mode == "gate-spec-differs" {
				spec = strings.Replace(spec, "CHECK: make test", "CHECK: true", 1)
			}
			h := merge.Handoff{Version: 1, TicketID: created.ID, Identifier: created.Identifier, Repository: "o/r", Head: pr.Head.SHA, Baseline: strings.Repeat("b", 40), Unit: "executor", QueueID: "q-open-pr", Lane: 2, Attempt: 1, EnqueuedAt: time.Now(), Run: "run", Task: "task", Worktree: "/repo/wt", GateSpec: spec, GateOutput: "UNIT executor\nVERDICT green\nSTEP all\nREASON passed\nEVIDENCE test\nSCOPE driver/**\nLANE 2", ReviewOutput: `{"verdict":"green","step":"review"}`}
			raw, _ := json.Marshal(resolver.Resolution{Action: "open-pr", Branch: branch, Head: pr.Head.SHA, Title: "Recover PR", Body: "Verified fix", Reason: "gate passed", Handoff: &h})
			ticket := Ticket{ID: created.ID, Identifier: created.Identifier, Repo: "/repo", Owner: machine.OwnerResolver, Phase: machine.PhaseResolver, Resolution: &resolver.Record{Version: 1, Attempt: 2, Phase: "result", Result: string(raw)}}
			initial, _ := json.Marshal(ticket.Resolution)
			base.mu.Lock()
			base.rows["tblE"] = []map[string]any{{
				"_id": "recE0", "票据": []feishu.LinkRef{{ID: "recA"}},
				"创建时间": "2026-10-15T00:09:00.000+08:00", "修改时间": "2026-10-15T00:09:00.000+08:00",
				"正文": "阶段: Agent处置\n归属: 处置Agent\n" + resolver.Prefix + string(initial),
			}}
			base.mu.Unlock()
			if err := runtime.applyResolution(ctx, ticket); err != nil {
				t.Fatal(err)
			}
			base.mu.Lock()
			rows := base.rows["tblE"]
			body, _ := rows[len(rows)-1]["正文"].(string)
			base.mu.Unlock()
			if strings.Contains(body, "处置要求: 等待 CI 并提交 merge handoff") {
				t.Fatalf("handoff proposal still waits for another resolver: %q", body)
			}
			if _, err := os.Stat(filepath.Join(wakeRoot, wakeFile)); err == nil {
				t.Fatal("handoff proposal woke another resolver")
			}
			record, err := readResolution([]task.Comment{{Body: body}})
			if err != nil || record == nil {
				t.Fatalf("missing receipt: %q %v", body, err)
			}
			if mode == "gate-spec-differs" {
				if strings.Contains(body, merge.HandoffPrefix) || record.Phase != "waiting" || record.Outcome != "failed" || !strings.Contains(record.Result, "gate_spec") || !strings.Contains(record.Result, fmt.Sprintf("PR #%d", pr.Number)) {
					t.Fatalf("gate_spec mismatch not retried: %+v %q", record, body)
				}
				return
			}
			_, frozen, ok := strings.Cut(body, merge.HandoffPrefix)
			if !ok {
				t.Fatalf("missing merge handoff: %q", body)
			}
			var got merge.Handoff
			if err := json.Unmarshal([]byte(strings.SplitN(frozen, "\n", 2)[0]), &got); err != nil || got.PR != pr.Number || got.QueueID != h.QueueID {
				t.Fatalf("handoff PR not filled: %+v %v", got, err)
			}
			if !strings.Contains(body, "阶段: "+string(machine.PhaseMergeQueue)+"\n归属: "+string(machine.OwnerMerge)+"\n") || record.Phase != "applied" {
				t.Fatalf("ticket not handed to merge lane: %+v %q", record, body)
			}
			if !resolverApproved(Ticket{Resolution: record, Handoff: &got}) {
				t.Fatalf("applied open-pr handoff not treated as a merge proposal: %+v", record)
			}
		})
	}
}

// A GitHub call that gets no response must leave the result receipt for the
// next round instead of parking: ZCP-733 and WAW-778 were parked for hours.
func TestResolverOpenPRTransientGitHubRetriesNextRound(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var pr github.PullRequest
	if err := json.Unmarshal(recorded(t, "github-pr-open-clean.json"), &pr); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"branch-read", "pr-lookup", "pr-create", "pr-create-landed", "branch-missing"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			base := newFeishuClaimBase(t, true)
			feishuServer := httptest.NewServer(base)
			t.Cleanup(feishuServer.Close)
			client, err := feishu.New(feishu.Options{Endpoint: feishuServer.URL, AppID: "cli_test", AppSecret: "secret"})
			if err != nil {
				t.Fatal(err)
			}
			store, err := issues.NewFeishu(ctx, client, "BASE_TOKEN", "https://ledger.example/base/BASE_TOKEN", feishuClaimRepo, issues.FeishuOptions{})
			if err != nil {
				t.Fatal(err)
			}
			tasks, err := store.List(ctx)
			if err != nil || len(tasks) != 1 {
				t.Fatalf("ticket list: %+v %v", tasks, err)
			}
			created := tasks[0]
			branch := "agent/" + created.Identifier + "/executor"
			opened := pr
			opened.Head.Ref, opened.Head.Repo.FullName, opened.Base.Repo.FullName = branch, "o/r", "o/r"
			var mu sync.Mutex
			fault, landed, posts := true, false, 0
			drop := func(w http.ResponseWriter) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(r.URL.Path, "/commits/"):
					if fault && mode == "branch-read" {
						drop(w)
						return
					}
					if fault && mode == "branch-missing" {
						http.NotFound(w, r)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"sha": pr.Head.SHA})
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls"):
					if fault && (mode == "pr-lookup" || mode == "pr-create-landed" && landed) {
						drop(w)
						return
					}
					list := []github.PullRequest{}
					if landed {
						list = append(list, opened)
					}
					_ = json.NewEncoder(w).Encode(list)
				case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/pulls"):
					posts++
					var input github.CreatePRRequest
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					}
					if fault && mode == "pr-create" {
						drop(w)
						return
					}
					opened.Body, landed = input.Body, true
					if fault && mode == "pr-create-landed" {
						drop(w)
						return
					}
					_ = json.NewEncoder(w).Encode(opened)
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/pulls/%d", pr.Number)):
					_ = json.NewEncoder(w).Encode(opened)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			gh, err := github.New(github.Options{BaseURL: server.URL, HTTPClient: server.Client(), Token: func(context.Context) (string, error) { return "test", nil }})
			if err != nil {
				t.Fatal(err)
			}
			runtime := &Runtime{GitHub: gh, Orca: &fakeOrca{}, StateRoot: t.TempDir(), Clients: map[string]issues.Store{"/repo": store}, Repositories: map[string]config.Repository{"/repo": {Env: map[string]string{"AGENT_GH_REPO": "o/r", "AGENT_MODE": "auto"}}}}
			spec := "UNIT: executor\nSCOPE: driver/**\nCHECK: make test\nCHECK_IS_NEW_TEST: no\nCHECK_TEST_FILES: \nCHECK_ASSERTION: \nLANE: 2\n"
			h := merge.Handoff{Version: 1, TicketID: created.ID, Identifier: created.Identifier, Repository: "o/r", Head: pr.Head.SHA, Baseline: strings.Repeat("b", 40), Unit: "executor", QueueID: "q-open-pr", Lane: 2, Attempt: 1, EnqueuedAt: time.Now(), Run: "run", Task: "task", Worktree: "/repo/wt", GateSpec: spec, GateOutput: "UNIT executor\nVERDICT green\nSTEP all\nREASON passed\nEVIDENCE test\nSCOPE driver/**\nLANE 2", ReviewOutput: `{"verdict":"green","step":"review"}`}
			raw, _ := json.Marshal(resolver.Resolution{Action: "open-pr", Branch: branch, Head: pr.Head.SHA, Title: "Recover PR", Body: "Verified fix", Reason: "gate passed", Handoff: &h})
			ticket := Ticket{ID: created.ID, Identifier: created.Identifier, Repo: "/repo", Owner: machine.OwnerResolver, Phase: machine.PhaseResolver, Resolution: &resolver.Record{Version: 1, Attempt: 2, Phase: "result", TopUsed: true, Result: string(raw)}}
			initial, _ := json.Marshal(ticket.Resolution)
			base.mu.Lock()
			base.rows["tblE"] = []map[string]any{{
				"_id": "recE0", "票据": []feishu.LinkRef{{ID: "recA"}},
				"创建时间": "2026-10-15T00:09:00.000+08:00", "修改时间": "2026-10-15T00:09:00.000+08:00",
				"正文": "阶段: Agent处置\n归属: 处置Agent\n" + resolver.Prefix + string(initial),
			}}
			base.mu.Unlock()
			reread := func() (bool, []task.Comment, *resolver.Record) {
				issue, err := store.Read(ctx, created.ID)
				if err != nil {
					t.Fatal(err)
				}
				parked := false
				for _, label := range issue.Labels.Nodes {
					parked = parked || label.Name == parkedLabel
				}
				comments, err := store.ListComments(ctx, created.ID)
				if err != nil {
					t.Fatal(err)
				}
				record, err := readResolution(comments)
				if err != nil || record == nil {
					t.Fatalf("missing receipt: %+v %v", comments, err)
				}
				return parked, comments, record
			}
			hasPark := func(comments []task.Comment, prefix string) bool {
				for _, c := range comments {
					if strings.HasPrefix(c.Body, prefix) {
						return true
					}
				}
				return false
			}

			err = runtime.applyResolution(ctx, ticket)
			parked, comments, record := reread()
			if mode == "branch-missing" {
				if err != nil || !parked || !hasPark(comments, "搁置：open-pr remote branch read failed") {
					t.Fatalf("404 not parked: parked=%v err=%v comments=%+v", parked, err, comments)
				}
				return
			}
			base.mu.Lock()
			events, updates := base.events, base.updates
			base.mu.Unlock()
			if events != 0 || updates != 0 || parked || hasPark(comments, "搁置：") || err == nil {
				t.Fatalf("transient GitHub failure changed the ticket: parked=%v events=%d updates=%d err=%v", parked, events, updates, err)
			}
			if record.Phase != "result" || record.Result != string(raw) {
				t.Fatalf("result receipt not kept for the next round: %+v", record)
			}

			mu.Lock()
			fault = false
			mu.Unlock()
			ticket.Resolution = record
			if err := runtime.applyResolution(ctx, ticket); err != nil {
				t.Fatalf("second round: %v", err)
			}
			parked, comments, record = reread()
			wantPosts := 1
			if mode == "pr-create" {
				wantPosts = 2
			}
			mu.Lock()
			gotPosts, gotLanded := posts, landed
			mu.Unlock()
			if !gotLanded || gotPosts != wantPosts {
				t.Fatalf("PR created=%v POST count %d want %d", gotLanded, gotPosts, wantPosts)
			}
			body := comments[len(comments)-1].Body
			_, frozen, ok := strings.Cut(body, merge.HandoffPrefix)
			if !ok {
				t.Fatalf("missing merge handoff: %q", body)
			}
			var got merge.Handoff
			if err := json.Unmarshal([]byte(strings.SplitN(frozen, "\n", 2)[0]), &got); err != nil || got.PR != pr.Number || got.QueueID != h.QueueID {
				t.Fatalf("handoff PR not filled: %+v %v", got, err)
			}
			if !strings.Contains(body, "阶段: "+string(machine.PhaseMergeQueue)+"\n归属: "+string(machine.OwnerMerge)) || record.Phase != "applied" || parked || hasPark(comments, "搁置：") {
				t.Fatalf("ticket not handed to merge lane: parked=%v %+v %q", parked, record, body)
			}
		})
	}
}
