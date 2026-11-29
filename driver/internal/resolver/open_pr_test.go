package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/vmxmy/orca-factory/driver/internal/merge"
	"github.com/vmxmy/orca-factory/driver/internal/orca"
)

func TestResolverOpenPRResult(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/recorded/orca-task-list.json")
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result struct {
			Tasks []orca.Task `json:"tasks"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	task := envelope.Result.Tasks[0]
	result := func(task orca.Task) string {
		t.Helper()
		c, s, o := setupController()
		s.record = &Record{Version: 1, Attempt: 1, Phase: "running", Run: task.RunID, Task: task.ID, Dispatch: "known-from-start", Spec: c.Spec, Agent: c.Agent}
		o.tasks = []orca.Task{task}
		if _, err := c.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		if s.record.Phase != "result" {
			t.Fatalf("real report ignored: %+v", s.record)
		}
		return s.record.Result
	}
	if _, err := ParseResult(result(task)); err == nil {
		t.Fatal("accepted recorded free-text worker report as a resolver proposal")
	}

	raw, err = os.ReadFile("../../testdata/recorded/github-pr-open-clean.json")
	if err != nil {
		t.Fatal(err)
	}
	var pr struct {
		Head struct{ SHA string }
	}
	if err := json.Unmarshal(raw, &pr); err != nil {
		t.Fatal(err)
	}
	var encoded string
	if err := json.Unmarshal(task.Result, &encoded); err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(encoded), &report); err != nil {
		t.Fatal(err)
	}
	branch := "agent/OF-5/executor"
	report["body"] = fmt.Sprintf(`{"action":"open-pr","branch":%q,"head":%q,"title":"Recover PR","body":"Verified fix","reason":"gate passed"}`, branch, pr.Head.SHA)
	raw, err = json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	task.Result, err = json.Marshal(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	body := result(task)
	p, err := ParseResult(body)
	if err != nil || p.Action != "open-pr" || p.Branch != branch || p.Head != pr.Head.SHA {
		t.Fatalf("valid proposal rejected: %+v %v", p, err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"branch", "head", "title", "body", "reason"} {
		for _, bad := range []any{nil, "", " ", "\n"} {
			invalid := maps.Clone(payload)
			if bad == nil {
				delete(invalid, field)
			} else {
				invalid[field] = bad
			}
			raw, err := json.Marshal(invalid)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseResult(string(raw)); err == nil {
				t.Fatalf("accepted %s=%v", field, bad)
			}
		}
	}
	for _, head := range []string{strings.Repeat("a", 39), strings.Repeat("a", 41), strings.Repeat("g", 40)} {
		invalid := maps.Clone(payload)
		invalid["head"] = head
		raw, err := json.Marshal(invalid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseResult(string(raw)); err == nil {
			t.Fatalf("accepted head %q", head)
		}
	}
}

func TestResolverOpenPRHandoffParse(t *testing.T) {
	head := strings.Repeat("a", 40)
	valid := func() merge.Handoff {
		return merge.Handoff{Version: 1, TicketID: "id", Identifier: "ENG-1", Repository: "o/r", Head: head, Baseline: strings.Repeat("b", 40), Unit: "fix", QueueID: "q", Lane: 2, Attempt: 1, Run: "run", Task: "task", Worktree: "/repo/wt", GateSpec: "UNIT: fix\nSCOPE: driver/**\nCHECK: make test", GateOutput: "UNIT fix\nVERDICT green\nSTEP all\nREASON passed\nEVIDENCE test\nSCOPE driver/**\nLANE 2", ReviewOutput: `{"verdict":"green","step":"review"}`}
	}
	proposal := func(h *merge.Handoff) string {
		raw, err := json.Marshal(Resolution{Action: "open-pr", Branch: "agent/ENG-1/fix", Head: head, Title: "Recover PR", Body: "Verified fix", Reason: "gate passed", Handoff: h})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if p, err := ParseResult(proposal(nil)); err != nil || p.Handoff != nil {
		t.Fatalf("open-pr without handoff rejected: %+v %v", p, err)
	}
	h := valid()
	if p, err := ParseResult(proposal(&h)); err != nil || p.Handoff == nil || p.Handoff.QueueID != "q" {
		t.Fatalf("open-pr with valid handoff rejected: %+v %v", p, err)
	}
	for name, edit := range map[string]func(*merge.Handoff){
		"head differs": func(h *merge.Handoff) { h.Head = strings.Repeat("c", 40) },
		"pr set":       func(h *merge.Handoff) { h.PR = 7 },
		"no queue_id":  func(h *merge.Handoff) { h.QueueID = "" },
		"not validated": func(h *merge.Handoff) {
			h.GateOutput = strings.Replace(h.GateOutput, "VERDICT green", "VERDICT red", 1)
		},
	} {
		h := valid()
		edit(&h)
		if _, err := ParseResult(proposal(&h)); err == nil {
			t.Fatalf("accepted open-pr handoff with %s", name)
		}
	}
	for _, key := range []string{"handoff", "Handoff"} {
		if _, err := ParseResult(strings.TrimSuffix(proposal(nil), "}") + `,"` + key + `":null}`); err == nil {
			t.Errorf("accepted open-pr with %q null", key)
		}
	}
}
