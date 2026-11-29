package issues_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/vmxmy/orca-factory/driver/internal/executor"
	"github.com/vmxmy/orca-factory/driver/internal/issues"
)

func TestFeishuReadRenderedBriefParses(t *testing.T) {
	brief := issues.FeishuBrief{Todo: "做 A\n第二步", Check: "cd driver && go test ./... -run 'TestX'", Scope: "driver/internal/issues\ndriver/internal/feishu", Body: "## 现状\n说明\n\nCHECK_IS_NEW_TEST: yes\nCHECK_TEST_FILES: test/probe.sh test/assertion.json\nCHECK_ASSERTION: test/assertion.json", Blockers: []string{"b"}, Related: []string{}}
	ticket, err := executor.ParseTicket("id", "OF-1", "标题", brief.Description())
	if err != nil {
		t.Fatal(err)
	}
	if !ticket.NewTest || ticket.Assertion != "test/assertion.json" || ticket.TestFiles != "test/probe.sh test/assertion.json" {
		t.Fatalf("lost assertion evidence: %+v", ticket)
	}
	if ticket.Todo != "做 A\n第二步" || ticket.Check != brief.Check || ticket.Scope != "driver/internal/issues driver/internal/feishu" {
		t.Fatalf("parsed todo=%q check=%q scope=%q", ticket.Todo, ticket.Check, ticket.Scope)
	}
}

func TestFeishuRenderedTodoKeepsAssertionAndSubheadings(t *testing.T) {
	constructed := issues.FeishuBrief{Todo: "断言：\n- 行为 A\n- 行为 B\n### 步骤\n1. 第一步\n断言: 行为 C", Check: "make test", Scope: "driver/internal/executor/artifacts.go"}
	// OF-696 was created with 要做 opening on 「断言：」; rev 5134 rewrote it after the executor failed twice to parse it.
	var history struct {
		Response struct {
			Data struct {
				Items []struct {
					Rev     int
					Changes []struct {
						Field  string `json:"field_name"`
						Before json.RawMessage
					} `json:"field_changes"`
				}
			}
		}
	}
	if err := json.Unmarshal(recordedSample(t, "feishu/history-OF-696-todo.json"), &history); err != nil {
		t.Fatal(err)
	}
	of696 := issues.FeishuBrief{Check: constructed.Check, Scope: constructed.Scope}
	for _, item := range history.Response.Data.Items {
		for _, change := range item.Changes {
			if item.Rev == 5134 && change.Field == "要做" {
				if err := json.Unmarshal(change.Before, &of696.Todo); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if !strings.HasPrefix(of696.Todo, "断言：\n- ") {
		t.Fatalf("recorded OF-696 要做 before rev 5134 = %q", of696.Todo)
	}
	of604Description := string(recordedSample(t, "feishu-description-OF-604-todo-subheading.md"))
	body, rest, _ := strings.Cut(of604Description, "\n\n## 要做\n")
	todo, rest, _ := strings.Cut(rest, "\n\n## 验收\nCHECK: ")
	check, rest, _ := strings.Cut(rest, "\n\n## SCOPE\n")
	scope, deps, _ := strings.Cut(rest, "\n\n## 依赖\nDEPENDENCIES: ")
	var declared issues.AdoptInput
	if err := json.Unmarshal([]byte(deps), &declared); err != nil {
		t.Fatal(err)
	}
	of604 := issues.FeishuBrief{Body: body, Todo: todo, Check: check, Scope: scope, Blockers: declared.Blockers, Related: declared.Related}
	if of604.Description() != of604Description || !strings.Contains(of604.Todo, "\n### 2026-11-20 01:10 终审处置请求的人工裁定") {
		t.Fatalf("recorded OF-604 description does not render from its fields: %+v", of604)
	}
	for _, test := range []struct {
		name        string
		brief       issues.FeishuBrief
		description string
	}{
		{name: "constructed 要做 and 断言 after CHECK", brief: constructed, description: strings.Replace(constructed.Description(), "CHECK: make test\n", "CHECK: make test\n断言: 不进 CHECK\n", 1)},
		{name: "recorded OF-696 要做 before rev 5134", brief: of696, description: of696.Description()},
		{name: "recorded OF-604 要做 with ### subheading", brief: of604, description: of604Description},
	} {
		t.Run(test.name, func(t *testing.T) {
			ticket, err := executor.ParseTicket("id", "OF-1", "标题", test.description)
			if err != nil {
				t.Fatal(err)
			}
			if ticket.Todo != test.brief.Todo || ticket.Check != test.brief.Check || ticket.Scope != test.brief.Scope {
				t.Fatalf("parsed todo=%q check=%q scope=%q", ticket.Todo, ticket.Check, ticket.Scope)
			}
		})
	}
}

func recordedSample(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/recorded/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
