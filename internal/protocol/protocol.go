package protocol

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
)

// ParsedVote is the structured decision extracted from a panelist turn.
type ParsedVote struct {
	Stance             string   `json:"stance"`
	Vote               string   `json:"vote"` // AGREE | CONDITIONAL | DISSENT
	Confidence         float64  `json:"confidence"`
	ChangedMind        bool     `json:"changed_mind"`
	Agreements         []string `json:"agreements"`
	BlockingObjections []string `json:"blocking_objections"`
	ParseOK            bool     `json:"parse_ok"`
	CleanMarkdown      string   `json:"clean_markdown"`
}

// ConsensusSummary aggregates votes for convergence checks.
type ConsensusSummary struct {
	ActiveCount     int      `json:"active_count"`
	StrictAgree     int      `json:"strict_agree"`
	Conditional     int      `json:"conditional"`
	Dissent         int      `json:"dissent"`
	Malformed       int      `json:"malformed"`
	AgreeRatio      float64  `json:"agree_ratio"`
	Threshold       float64  `json:"threshold"`
	Reached         bool     `json:"reached"`
	BlockingSummary []string `json:"blocking_summary"`
}

// PriorTurn carries one panelist's output for building rebuttal/chair prompts.
type PriorTurn struct {
	Round         int
	PanelistLabel string
	ModelID       string
	ModelLabel    string
	Content       string
	Vote          ParsedVote
	Errored       bool
}

// Interjection is a Chair (user) steer injected between rounds.
type Interjection struct {
	AfterRound int
	Content    string
}

var (
	councilVoteFenceRe = regexp.MustCompile("(?s)```council-vote\\s*(.*?)\\s*```")
	jsonFenceRe        = regexp.MustCompile("(?s)```json\\s*(.*?)\\s*```")
)

const voteFormatInstructions = `End EVERY response with EXACTLY one fenced block using the tag council-vote containing valid JSON matching this schema:
` + "```council-vote" + `
{
  "stance": "One crisp sentence stating your current position or recommended proposal",
  "vote": "AGREE | CONDITIONAL | DISSENT",
  "confidence": 0.0,
  "changed_mind": false,
  "agreements": ["concrete points shared with peers"],
  "blocking_objections": ["specific unresolved objections that prevent endorsing a shared proposal; empty array ONLY if vote is AGREE"]
}
` + "```" + `
Strict voting rules:
- Set "confidence" between 0.0 and 1.0.
- Vote "AGREE" ONLY if you endorse a concrete shared proposal with zero blocking objections ("blocking_objections": []).
- Do NOT hedge into vague compromise just to be polite.`

// PanelistLabel assigns deterministic letters ("Panelist A", "Panelist B", ...).
func PanelistLabel(index int) string {
	if index < 26 {
		return fmt.Sprintf("Panelist %c", 'A'+index)
	}
	return fmt.Sprintf("Panelist %d", index+1)
}

// BuildRound1Prompts creates the blind opening prompt pair.
func BuildRound1Prompts(topic, contextText string) (systemPrompt, userPrompt string) {
	systemPrompt = `You are a rigorous panelist in a multi-model technical and strategic debate council.
Round 1 is a BLIND opening round. You have not seen any other panelist's response.
Rules:
- Take a crisp, unhedged stance in sentence one.
- Surface your strongest evidence, assumptions, and failure modes concisely.
- Avoid filler, fluff, and meta-commentary. Keep your main argument under 350 words.
- ` + voteFormatInstructions

	var b strings.Builder
	b.WriteString("Topic for the council:\n")
	b.WriteString(strings.TrimSpace(topic))
	if strings.TrimSpace(contextText) != "" {
		b.WriteString("\n\nAdditional context:\n")
		b.WriteString(strings.TrimSpace(contextText))
	}
	b.WriteString("\n\nPresent your independent opening position and finish with the council-vote JSON block.")
	return systemPrompt, b.String()
}

// BuildRebuttalPrompts creates a cross-examination prompt for Round >= 2.
func BuildRebuttalPrompts(
	topic, contextText string,
	roundNum int,
	selfLabel string,
	priorTurns []PriorTurn,
	interjections []Interjection,
	anonymize bool,
) (systemPrompt, userPrompt string) {
	systemPrompt = fmt.Sprintf(`You are %s in Round %d of a multi-model debate council.
Anti-sycophancy rules:
- Directly cross-examine the strongest rival argument by label before stating your own updated view.
- Never collapse into polite mush or fake consensus. Preserve real technical or value disagreements.
- Set "changed_mind": true ONLY if a specific peer argument genuinely shifted your position, and name that exact argument in your text.
- Vote "AGREE" ONLY when you endorse one concrete shared proposal with zero remaining blocking objections.
- Otherwise vote "CONDITIONAL" (naming the exact condition needed) or "DISSENT" (naming the crux).
- Keep your main argument under 350 words.
- %s`, selfLabel, roundNum, voteFormatInstructions)

	var b strings.Builder
	b.WriteString("Topic:\n")
	b.WriteString(strings.TrimSpace(topic))
	if strings.TrimSpace(contextText) != "" {
		b.WriteString("\n\nContext:\n")
		b.WriteString(strings.TrimSpace(contextText))
	}

	b.WriteString(fmt.Sprintf("\n\n--- Prior Round (%d) Positions ---\n", roundNum-1))
	for _, t := range priorTurns {
		if t.Errored {
			continue
		}
		name := t.PanelistLabel
		if !anonymize && t.ModelLabel != "" {
			name = fmt.Sprintf("%s (%s)", t.PanelistLabel, t.ModelLabel)
		}
		if t.PanelistLabel == selfLabel {
			name += " [YOU]"
		}
		b.WriteString(fmt.Sprintf("\n### %s | Vote: %s | Confidence: %.0f%%\n", name, t.Vote.Vote, t.Vote.Confidence*100))
		if t.Vote.Stance != "" {
			b.WriteString("Stance: " + t.Vote.Stance + "\n")
		}
		b.WriteString(strings.TrimSpace(t.Vote.CleanMarkdown))
		if len(t.Vote.BlockingObjections) > 0 {
			b.WriteString("\nBlocking objections:\n")
			for _, obj := range t.Vote.BlockingObjections {
				b.WriteString("- " + obj + "\n")
			}
		}
		b.WriteString("\n")
	}

	if len(interjections) > 0 {
		b.WriteString("\n--- Chair Interjections (Human Moderator) ---\n")
		for _, ij := range interjections {
			b.WriteString(fmt.Sprintf("[After Round %d]: %s\n", ij.AfterRound, strings.TrimSpace(ij.Content)))
		}
	}

	b.WriteString(fmt.Sprintf("\nNow write Round %d as %s. Address the strongest rival claim, refine or defend your concrete proposal, and end with the council-vote JSON block.", roundNum, selfLabel))
	return systemPrompt, b.String()
}

// BuildChairPrompts generates the final Chair synthesis prompt.
func BuildChairPrompts(
	topic, contextText string,
	allTurns []PriorTurn,
	finalSummary ConsensusSummary,
	stopReason string,
	interjections []Interjection,
) (systemPrompt, userPrompt string) {
	systemPrompt = `You are the Council Chair synthesizing a completed multi-model debate into a crisp decision brief.
Requirements:
- Use exact Markdown sections:
  ## Verdict
  ## Points of Agreement
  ## Unresolved Cruxes & Dissent
  ## Argument Shifts
- Be candid and concrete. Do not paper over genuine dissent or claim consensus if the stop reason is not "consensus".
- Name panelists with both their label and model name when distinguishing positions.
- Keep prose direct, scannable, and free of filler or em dashes.`

	var b strings.Builder
	b.WriteString("Topic:\n" + strings.TrimSpace(topic))
	if strings.TrimSpace(contextText) != "" {
		b.WriteString("\n\nContext:\n" + strings.TrimSpace(contextText))
	}
	b.WriteString(fmt.Sprintf("\n\nStop reason: %s\nFinal strict vote tally: %d/%d AGREE (%.0f%% vs %.0f%% threshold), %d CONDITIONAL, %d DISSENT, %d malformed.\n",
		stopReason,
		finalSummary.StrictAgree, finalSummary.ActiveCount,
		finalSummary.AgreeRatio*100, finalSummary.Threshold*100,
		finalSummary.Conditional, finalSummary.Dissent, finalSummary.Malformed,
	))

	if len(interjections) > 0 {
		b.WriteString("\nChair interjections during debate:\n")
		for _, ij := range interjections {
			b.WriteString(fmt.Sprintf("- After Round %d: %s\n", ij.AfterRound, strings.TrimSpace(ij.Content)))
		}
	}

	b.WriteString("\n--- Full Debate Record ---\n")
	curRound := 0
	for _, t := range allTurns {
		if t.Errored {
			continue
		}
		if t.Round != curRound {
			curRound = t.Round
			b.WriteString(fmt.Sprintf("\n### Round %d\n", curRound))
		}
		changed := ""
		if t.Vote.ChangedMind {
			changed = " [CHANGED MIND]"
		}
		b.WriteString(fmt.Sprintf("\n#### %s (%s) | %s (%.0f%%)%s\n", t.PanelistLabel, t.ModelLabel, t.Vote.Vote, t.Vote.Confidence*100, changed))
		if t.Vote.Stance != "" {
			b.WriteString("Stance: " + t.Vote.Stance + "\n")
		}
		b.WriteString(strings.TrimSpace(t.Vote.CleanMarkdown) + "\n")
		if len(t.Vote.BlockingObjections) > 0 {
			b.WriteString("Blocking objections: " + strings.Join(t.Vote.BlockingObjections, "; ") + "\n")
		}
	}

	b.WriteString("\nWrite the final Chair synthesis using the four required Markdown headings.")
	return systemPrompt, b.String()
}

type rawVotePayload struct {
	Stance             string   `json:"stance"`
	Vote               string   `json:"vote"`
	Confidence         float64  `json:"confidence"`
	ChangedMind        bool     `json:"changed_mind"`
	Agreements         []string `json:"agreements"`
	BlockingObjections []string `json:"blocking_objections"`
}

func malformedVote(clean string, reason string) ParsedVote {
	return ParsedVote{
		Vote:               "DISSENT",
		Confidence:         0.0,
		ChangedMind:        false,
		Agreements:         []string{},
		BlockingObjections: []string{reason},
		ParseOK:            false,
		CleanMarkdown:      strings.TrimSpace(clean),
	}
}

// ParseVoteBlock extracts and normalizes the structured council-vote block.
// Malformed or missing blocks fail closed as DISSENT so they cannot trigger consensus.
func ParseVoteBlock(raw string) ParsedVote {
	var matchLoc []int
	var jsonBody string

	all := councilVoteFenceRe.FindAllStringSubmatchIndex(raw, -1)
	if len(all) > 0 {
		last := all[len(all)-1]
		matchLoc = last[0:2]
		jsonBody = raw[last[2]:last[3]]
	} else {
		// Fallback: last ```json block containing "vote".
		jall := jsonFenceRe.FindAllStringSubmatchIndex(raw, -1)
		for i := len(jall) - 1; i >= 0; i-- {
			cand := raw[jall[i][2]:jall[i][3]]
			if strings.Contains(strings.ToLower(cand), `"vote"`) {
				matchLoc = jall[i][0:2]
				jsonBody = cand
				break
			}
		}
	}

	if matchLoc == nil {
		return malformedVote(raw, "Malformed or missing structured vote block")
	}

	clean := strings.TrimSpace(raw[:matchLoc[0]] + "\n" + raw[matchLoc[1]:])
	var payload rawVotePayload
	if err := json.Unmarshal([]byte(strings.TrimSpace(jsonBody)), &payload); err != nil {
		return malformedVote(clean, "Malformed or missing structured vote block")
	}

	normVote := strings.ToUpper(strings.TrimSpace(payload.Vote))
	switch normVote {
	case "AGREE", "CONDITIONAL", "DISSENT":
	default:
		return malformedVote(clean, "Malformed or missing structured vote block")
	}

	conf := payload.Confidence
	if math.IsNaN(conf) || math.IsInf(conf, 0) {
		conf = 0
	}
	if conf < 0 {
		conf = 0
	}
	if conf > 1 {
		conf = 1
	}

	agreements := make([]string, 0, len(payload.Agreements))
	for _, a := range payload.Agreements {
		if s := strings.TrimSpace(a); s != "" {
			agreements = append(agreements, s)
		}
	}
	objections := make([]string, 0, len(payload.BlockingObjections))
	for _, o := range payload.BlockingObjections {
		if s := strings.TrimSpace(o); s != "" {
			objections = append(objections, s)
		}
	}

	// Enforce invariant: AGREE with blocking objections downgrades to CONDITIONAL.
	if normVote == "AGREE" && len(objections) > 0 {
		normVote = "CONDITIONAL"
	}

	return ParsedVote{
		Stance:             strings.TrimSpace(payload.Stance),
		Vote:               normVote,
		Confidence:         conf,
		ChangedMind:        payload.ChangedMind,
		Agreements:         agreements,
		BlockingObjections: objections,
		ParseOK:            true,
		CleanMarkdown:      clean,
	}
}

// EvaluateConsensus checks strict convergence across active panelists.
func EvaluateConsensus(votes []ParsedVote, threshold float64) ConsensusSummary {
	if threshold <= 0 || threshold > 1 {
		threshold = 0.75
	}
	s := ConsensusSummary{
		ActiveCount:     len(votes),
		Threshold:       threshold,
		BlockingSummary: []string{},
	}
	for _, v := range votes {
		if !v.ParseOK {
			s.Malformed++
			s.Dissent++
			s.BlockingSummary = append(s.BlockingSummary, v.BlockingObjections...)
			continue
		}
		if v.Vote == "AGREE" && len(v.BlockingObjections) == 0 {
			s.StrictAgree++
		} else if v.Vote == "CONDITIONAL" {
			s.Conditional++
			s.BlockingSummary = append(s.BlockingSummary, v.BlockingObjections...)
		} else {
			s.Dissent++
			s.BlockingSummary = append(s.BlockingSummary, v.BlockingObjections...)
		}
	}
	if s.ActiveCount > 0 {
		s.AgreeRatio = float64(s.StrictAgree) / float64(s.ActiveCount)
		s.Reached = s.AgreeRatio+1e-9 >= threshold
	}
	return s
}
