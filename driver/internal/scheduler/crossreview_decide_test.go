package scheduler

import (
	"reflect"
	"testing"
)

func TestCrossReviewDecisionAndClassification(t *testing.T) {
	t.Run("classifyCrossReviewPaths separates forbidden and outside-scope paths", func(t *testing.T) {
		raw := "driver/a.go\x00.github/workflows/ci.yml\x00docs/note.md\x00"
		paths, outside, forbidden := classifyCrossReviewPaths(raw, []string{"driver/*"}, crossReviewForbidden)
		if paths != 3 {
			t.Fatalf("paths=%d want 3", paths)
		}
		if !reflect.DeepEqual(forbidden, []string{".github/workflows/ci.yml"}) {
			t.Fatalf("forbidden=%v", forbidden)
		}
		if !reflect.DeepEqual(outside, []string{".github/workflows/ci.yml", "docs/note.md"}) {
			t.Fatalf("outside=%v", outside)
		}
	})

	t.Run("crossReviewDecision enforces forbidden, count, verdict, and authority expansion", func(t *testing.T) {
		greenA := crossReviewOpinion{Reviewer: "A", Verdict: "green", ExpandsAuthority: false, Reason: "ok"}
		greenB := crossReviewOpinion{Reviewer: "B", Verdict: "green", ExpandsAuthority: false, Reason: "ok"}
		expandB := crossReviewOpinion{Reviewer: "B", Verdict: "green", ExpandsAuthority: true, Reason: "adds token"}
		redB := crossReviewOpinion{Reviewer: "B", Verdict: "red", ExpandsAuthority: false, Reason: "bug"}

		if ok, _ := crossReviewDecision(nil, []crossReviewOpinion{greenA, greenB}); !ok {
			t.Fatal("expected two clean green opinions to release")
		}
		if ok, reason := crossReviewDecision([]string{".env"}, []crossReviewOpinion{greenA, greenB}); ok || reason != "forbidden path: .env" {
			t.Fatalf("forbidden: ok=%v reason=%q", ok, reason)
		}
		if ok, reason := crossReviewDecision(nil, []crossReviewOpinion{greenA, expandB}); ok || reason != "B reports new authority" {
			t.Fatalf("authority: ok=%v reason=%q", ok, reason)
		}
		if ok, reason := crossReviewDecision(nil, []crossReviewOpinion{greenA, redB}); ok || reason != "B red" {
			t.Fatalf("red: ok=%v reason=%q", ok, reason)
		}
		if ok, reason := crossReviewDecision(nil, []crossReviewOpinion{greenA}); ok || reason != "two reviewer opinions required" {
			t.Fatalf("single: ok=%v reason=%q", ok, reason)
		}
	})

	t.Run("parseCrossReviewOpinion rejects incomplete JSON and parses valid trailing block", func(t *testing.T) {
		valid := "analysis\n```json\n{\"step\":\"cross-review\",\"verdict\":\"green\",\"expands_authority\":false,\"reason\":\"safe\"}\n```"
		got := parseCrossReviewOpinion("r1", valid)
		if got.Verdict != "green" || got.ExpandsAuthority || got.Reason != "safe" {
			t.Fatalf("valid=%+v", got)
		}
		invalid := `{"step":"cross-review","verdict":"green","reason":"missing authority flag"}`
		gotBad := parseCrossReviewOpinion("r1", invalid)
		if gotBad.Verdict != crossReviewUnavailable {
			t.Fatalf("invalid=%+v want unavailable", gotBad)
		}
	})
}
