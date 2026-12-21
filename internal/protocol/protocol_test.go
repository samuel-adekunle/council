package protocol

import (
	"strings"
	"testing"
)

func TestParseVoteBlockValid(t *testing.T) {
	raw := `I prefer WAL mode for single-node services.

` + "```council-vote" + `
{
  "stance": "Use SQLite WAL for single-writer workloads.",
  "vote": "agree",
  "confidence": 1.4,
  "changed_mind": true,
  "agreements": ["Simpler ops", "Sub-ms reads"],
  "blocking_objections": []
}
` + "```"

	v := ParseVoteBlock(raw)
	if !v.ParseOK {
		t.Fatalf("expected ParseOK=true")
	}
	if v.Vote != "AGREE" {
		t.Fatalf("expected AGREE, got %s", v.Vote)
	}
	if v.Confidence != 1.0 {
		t.Fatalf("expected confidence clamped to 1.0, got %f", v.Confidence)
	}
	if !v.ChangedMind {
		t.Fatalf("expected ChangedMind=true")
	}
	if strings.Contains(v.CleanMarkdown, "council-vote") {
		t.Fatalf("expected vote fence stripped from CleanMarkdown, got %q", v.CleanMarkdown)
	}
}

func TestParseVoteBlockAgreeWithObjectionDowngrades(t *testing.T) {
	raw := "Position.\n```council-vote\n" + `{
  "stance": "Mostly agree",
  "vote": "AGREE",
  "confidence": 0.7,
  "changed_mind": false,
  "agreements": ["Fast"],
  "blocking_objections": ["Missing backup story"]
}` + "\n```"

	v := ParseVoteBlock(raw)
	if !v.ParseOK {
		t.Fatalf("expected ParseOK=true")
	}
	if v.Vote != "CONDITIONAL" {
		t.Fatalf("expected AGREE with blocking_objections downgraded to CONDITIONAL, got %s", v.Vote)
	}
}

func TestParseVoteBlockMalformedFailsClosed(t *testing.T) {
	v := ParseVoteBlock("Just prose with no JSON fence.")
	if v.ParseOK {
		t.Fatalf("expected ParseOK=false")
	}
	if v.Vote != "DISSENT" {
		t.Fatalf("expected DISSENT fallback, got %s", v.Vote)
	}
	if len(v.BlockingObjections) == 0 {
		t.Fatalf("expected blocking objection on malformed vote")
	}
}

func TestParseVoteBlockJSONFallback(t *testing.T) {
	raw := "Prose.\n```json\n" + `{"stance":"Hold firm","vote":"DISSENT","confidence":0.8,"changed_mind":false,"agreements":[],"blocking_objections":["Write contention"]}` + "\n```"
	v := ParseVoteBlock(raw)
	if !v.ParseOK || v.Vote != "DISSENT" || v.Confidence != 0.8 {
		t.Fatalf("unexpected fallback parse: %+v", v)
	}
}

func TestEvaluateConsensus(t *testing.T) {
	votes := []ParsedVote{
		{Vote: "AGREE", ParseOK: true},
		{Vote: "AGREE", ParseOK: true},
		{Vote: "AGREE", ParseOK: true},
		{Vote: "CONDITIONAL", ParseOK: true, BlockingObjections: []string{"Need benchmarks"}},
	}
	s := EvaluateConsensus(votes, 0.75)
	if !s.Reached {
		t.Fatalf("expected 3/4 to reach 0.75 threshold, got %+v", s)
	}
	sStrict := EvaluateConsensus(votes, 1.0)
	if sStrict.Reached {
		t.Fatalf("expected 3/4 to miss 1.0 threshold")
	}
	votesWithObj := []ParsedVote{
		{Vote: "AGREE", ParseOK: true, BlockingObjections: []string{"still blocked"}},
		{Vote: "AGREE", ParseOK: true},
	}
	sObj := EvaluateConsensus(votesWithObj, 0.75)
	if sObj.StrictAgree != 1 || sObj.Reached {
		t.Fatalf("expected blocking objection to prevent strict agree, got %+v", sObj)
	}
}

func TestRebuttalPromptAnonymization(t *testing.T) {
	prior := []PriorTurn{
		{
			Round:         1,
			PanelistLabel: "Panelist A",
			ModelLabel:    "Secret Model X",
			Vote: ParsedVote{
				Vote:          "DISSENT",
				Confidence:    0.9,
				Stance:        "Use Postgres",
				CleanMarkdown: "Multi-writer safety matters.",
			},
		},
	}
	_, anonPrompt := BuildRebuttalPrompts("DB?", "", 2, "Panelist B", prior, nil, true)
	if strings.Contains(anonPrompt, "Secret Model X") {
		t.Fatalf("anonymized prompt leaked model label")
	}
	_, namedPrompt := BuildRebuttalPrompts("DB?", "", 2, "Panelist B", prior, nil, false)
	if !strings.Contains(namedPrompt, "Secret Model X") {
		t.Fatalf("named prompt omitted model label")
	}
}
