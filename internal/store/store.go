package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Debate represents the top-level debate metadata.
type Debate struct {
	ID            string   `json:"id"`
	Topic         string   `json:"topic"`
	Context       string   `json:"context"`
	Models        []string `json:"models"`
	ChairModel    string   `json:"chair_model"`
	Anonymize     bool     `json:"anonymize"`
	StepByStep    bool     `json:"step_by_step"`
	Threshold     float64  `json:"threshold"`
	MaxRounds     int      `json:"max_rounds"`
	BudgetUSD     float64  `json:"budget_usd"`
	Status        string   `json:"status"` // running | paused | synthesizing | completed | cancelled | error
	StopReason    string   `json:"stop_reason"`
	CurrentRound  int      `json:"current_round"`
	TotalInput    int      `json:"total_input_tokens"`
	TotalCached   int      `json:"total_cached_tokens"`
	TotalOutput   int      `json:"total_output_tokens"`
	TotalCostUSD  float64  `json:"total_cost_usd"`
	ChairVerdict  string   `json:"chair_verdict"`
	ChairError    string   `json:"chair_error"`
	ErrorMessage  string   `json:"error_message"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
	ConsensusRate float64  `json:"consensus_rate"`
}

// Turn represents one panelist's output in a specific round.
type Turn struct {
	ID                 int64    `json:"id"`
	DebateID           string   `json:"debate_id"`
	Round              int      `json:"round"`
	PanelistIndex      int      `json:"panelist_index"`
	PanelistLabel      string   `json:"panelist_label"`
	ModelID            string   `json:"model_id"`
	ModelLabel         string   `json:"model_label"`
	Privacy            string   `json:"privacy"`
	RawContent         string   `json:"raw_content"`
	CleanMarkdown      string   `json:"clean_markdown"`
	Stance             string   `json:"stance"`
	Vote               string   `json:"vote"`
	Confidence         float64  `json:"confidence"`
	ChangedMind        bool     `json:"changed_mind"`
	Agreements         []string `json:"agreements"`
	BlockingObjections []string `json:"blocking_objections"`
	ParseOK            bool     `json:"parse_ok"`
	InputTokens        int      `json:"input_tokens"`
	CachedTokens       int      `json:"cached_tokens"`
	OutputTokens       int      `json:"output_tokens"`
	ReasoningTokens    int      `json:"reasoning_tokens"`
	CostUSD            float64  `json:"cost_usd"`
	LatencyMS          int64    `json:"latency_ms"`
	Error              string   `json:"error"`
	CreatedAt          string   `json:"created_at"`
}

// Interjection represents a human moderator steer between rounds.
type Interjection struct {
	ID         int64  `json:"id"`
	DebateID   string `json:"debate_id"`
	AfterRound int    `json:"after_round"`
	Content    string `json:"content"`
	CreatedAt  string `json:"created_at"`
}

// DebateFull bundles a debate with its turns and interjections.
type DebateFull struct {
	Debate        Debate         `json:"debate"`
	Turns         []Turn         `json:"turns"`
	Interjections []Interjection `json:"interjections"`
}

// Store wraps SQLite WAL access.
type Store struct {
	db *sql.DB
}

// DefaultDBPath returns ~/.local/share/council/council.db.
func DefaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "council", "council.db")
}

// Open opens and migrates the SQLite database.
func Open(path string) (*Store, error) {
	if path == "" {
		path = DefaultDBPath()
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	dsn := path
	if path != ":memory:" {
		dsn = path + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if path == ":memory:" {
		db.SetMaxOpenConns(1)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = ON;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite handle.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS debates (
	id TEXT PRIMARY KEY,
	topic TEXT NOT NULL,
	context TEXT NOT NULL DEFAULT '',
	models_json TEXT NOT NULL,
	chair_model TEXT NOT NULL,
	anonymize INTEGER NOT NULL DEFAULT 1,
	step_by_step INTEGER NOT NULL DEFAULT 0,
	threshold REAL NOT NULL DEFAULT 0.75,
	max_rounds INTEGER NOT NULL DEFAULT 4,
	budget_usd REAL NOT NULL DEFAULT 0.50,
	status TEXT NOT NULL,
	stop_reason TEXT NOT NULL DEFAULT '',
	current_round INTEGER NOT NULL DEFAULT 0,
	total_input_tokens INTEGER NOT NULL DEFAULT 0,
	total_cached_tokens INTEGER NOT NULL DEFAULT 0,
	total_output_tokens INTEGER NOT NULL DEFAULT 0,
	total_cost_usd REAL NOT NULL DEFAULT 0.0,
	chair_verdict TEXT NOT NULL DEFAULT '',
	chair_error TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	consensus_rate REAL NOT NULL DEFAULT 0.0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS turns (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	debate_id TEXT NOT NULL REFERENCES debates(id) ON DELETE CASCADE,
	round INTEGER NOT NULL,
	panelist_index INTEGER NOT NULL,
	panelist_label TEXT NOT NULL,
	model_id TEXT NOT NULL,
	model_label TEXT NOT NULL,
	privacy TEXT NOT NULL DEFAULT '',
	raw_content TEXT NOT NULL DEFAULT '',
	clean_markdown TEXT NOT NULL DEFAULT '',
	stance TEXT NOT NULL DEFAULT '',
	vote TEXT NOT NULL DEFAULT 'DISSENT',
	confidence REAL NOT NULL DEFAULT 0.0,
	changed_mind INTEGER NOT NULL DEFAULT 0,
	agreements_json TEXT NOT NULL DEFAULT '[]',
	blocking_objections_json TEXT NOT NULL DEFAULT '[]',
	parse_ok INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	cached_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0.0,
	latency_ms INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_turns_debate_id ON turns(debate_id, round, panelist_index);

CREATE TABLE IF NOT EXISTS interjections (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	debate_id TEXT NOT NULL REFERENCES debates(id) ON DELETE CASCADE,
	after_round INTEGER NOT NULL,
	content TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_interjections_debate_id ON interjections(debate_id, after_round);
`
	_, err := s.db.Exec(schema)
	return err
}

func nowISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// MarkInterruptedAsPaused converts orphaned running/synthesizing debates on startup.
func (s *Store) MarkInterruptedAsPaused() error {
	_, err := s.db.Exec(
		`UPDATE debates SET status = 'paused', updated_at = ? WHERE status IN ('running', 'synthesizing')`,
		nowISO(),
	)
	return err
}

// CreateDebate persists a new debate row.
func (s *Store) CreateDebate(d Debate) (Debate, error) {
	now := nowISO()
	if d.CreatedAt == "" {
		d.CreatedAt = now
	}
	d.UpdatedAt = now
	modelsJSON, err := json.Marshal(d.Models)
	if err != nil {
		return d, err
	}
	_, err = s.db.Exec(`
		INSERT INTO debates (
			id, topic, context, models_json, chair_model, anonymize, step_by_step,
			threshold, max_rounds, budget_usd, status, stop_reason, current_round,
			total_input_tokens, total_cached_tokens, total_output_tokens, total_cost_usd,
			chair_verdict, chair_error, error_message, consensus_rate, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.Topic, d.Context, string(modelsJSON), d.ChairModel,
		boolToInt(d.Anonymize), boolToInt(d.StepByStep),
		d.Threshold, d.MaxRounds, d.BudgetUSD, d.Status, d.StopReason, d.CurrentRound,
		d.TotalInput, d.TotalCached, d.TotalOutput, d.TotalCostUSD,
		d.ChairVerdict, d.ChairError, d.ErrorMessage, d.ConsensusRate, d.CreatedAt, d.UpdatedAt,
	)
	return d, err
}

func scanDebate(scanner interface{ Scan(dest ...any) error }) (Debate, error) {
	var d Debate
	var modelsJSON string
	var anon, step int
	err := scanner.Scan(
		&d.ID, &d.Topic, &d.Context, &modelsJSON, &d.ChairModel,
		&anon, &step, &d.Threshold, &d.MaxRounds, &d.BudgetUSD,
		&d.Status, &d.StopReason, &d.CurrentRound,
		&d.TotalInput, &d.TotalCached, &d.TotalOutput, &d.TotalCostUSD,
		&d.ChairVerdict, &d.ChairError, &d.ErrorMessage, &d.ConsensusRate,
		&d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		return d, err
	}
	d.Anonymize = anon != 0
	d.StepByStep = step != 0
	_ = json.Unmarshal([]byte(modelsJSON), &d.Models)
	if d.Models == nil {
		d.Models = []string{}
	}
	return d, nil
}

const debateSelectCols = `id, topic, context, models_json, chair_model, anonymize, step_by_step,
	threshold, max_rounds, budget_usd, status, stop_reason, current_round,
	total_input_tokens, total_cached_tokens, total_output_tokens, total_cost_usd,
	chair_verdict, chair_error, error_message, consensus_rate, created_at, updated_at`

// ListDebates returns debates ordered newest-updated first.
func (s *Store) ListDebates() ([]Debate, error) {
	rows, err := s.db.Query(`SELECT ` + debateSelectCols + ` FROM debates ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Debate{}
	for rows.Next() {
		d, err := scanDebate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDebateFull returns a debate, its turns, and its interjections.
func (s *Store) GetDebateFull(id string) (*DebateFull, error) {
	d, err := scanDebate(s.db.QueryRow(`SELECT `+debateSelectCols+` FROM debates WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}

	trows, err := s.db.Query(`
		SELECT id, debate_id, round, panelist_index, panelist_label, model_id, model_label, privacy,
			raw_content, clean_markdown, stance, vote, confidence, changed_mind,
			agreements_json, blocking_objections_json, parse_ok,
			input_tokens, cached_tokens, output_tokens, reasoning_tokens,
			cost_usd, latency_ms, error, created_at
		FROM turns WHERE debate_id = ? ORDER BY round ASC, panelist_index ASC, id ASC`, id)
	if err != nil {
		return nil, err
	}
	defer trows.Close()
	turns := []Turn{}
	for trows.Next() {
		var t Turn
		var changed, parseOK int
		var agJSON, objJSON string
		if err := trows.Scan(
			&t.ID, &t.DebateID, &t.Round, &t.PanelistIndex, &t.PanelistLabel,
			&t.ModelID, &t.ModelLabel, &t.Privacy, &t.RawContent, &t.CleanMarkdown,
			&t.Stance, &t.Vote, &t.Confidence, &changed, &agJSON, &objJSON, &parseOK,
			&t.InputTokens, &t.CachedTokens, &t.OutputTokens, &t.ReasoningTokens,
			&t.CostUSD, &t.LatencyMS, &t.Error, &t.CreatedAt,
		); err != nil {
			return nil, err
		}
		t.ChangedMind = changed != 0
		t.ParseOK = parseOK != 0
		_ = json.Unmarshal([]byte(agJSON), &t.Agreements)
		_ = json.Unmarshal([]byte(objJSON), &t.BlockingObjections)
		if t.Agreements == nil {
			t.Agreements = []string{}
		}
		if t.BlockingObjections == nil {
			t.BlockingObjections = []string{}
		}
		turns = append(turns, t)
	}
	if err := trows.Err(); err != nil {
		return nil, err
	}

	irows, err := s.db.Query(`
		SELECT id, debate_id, after_round, content, created_at
		FROM interjections WHERE debate_id = ? ORDER BY after_round ASC, id ASC`, id)
	if err != nil {
		return nil, err
	}
	defer irows.Close()
	ijs := []Interjection{}
	for irows.Next() {
		var ij Interjection
		if err := irows.Scan(&ij.ID, &ij.DebateID, &ij.AfterRound, &ij.Content, &ij.CreatedAt); err != nil {
			return nil, err
		}
		ijs = append(ijs, ij)
	}
	if err := irows.Err(); err != nil {
		return nil, err
	}

	return &DebateFull{
		Debate:        d,
		Turns:         turns,
		Interjections: ijs,
	}, nil
}

// UpdateDebateState persists mutable debate counters and status.
func (s *Store) UpdateDebateState(d Debate) error {
	_, err := s.db.Exec(`
		UPDATE debates SET
			status = ?, stop_reason = ?, current_round = ?,
			total_input_tokens = ?, total_cached_tokens = ?, total_output_tokens = ?,
			total_cost_usd = ?, chair_verdict = ?, chair_error = ?, error_message = ?,
			consensus_rate = ?, updated_at = ?
		WHERE id = ?`,
		d.Status, d.StopReason, d.CurrentRound,
		d.TotalInput, d.TotalCached, d.TotalOutput,
		d.TotalCostUSD, d.ChairVerdict, d.ChairError, d.ErrorMessage,
		d.ConsensusRate, nowISO(), d.ID,
	)
	return err
}

// SaveTurn inserts one completed panelist turn.
func (s *Store) SaveTurn(t Turn) (Turn, error) {
	if t.CreatedAt == "" {
		t.CreatedAt = nowISO()
	}
	if t.Agreements == nil {
		t.Agreements = []string{}
	}
	if t.BlockingObjections == nil {
		t.BlockingObjections = []string{}
	}
	agJSON, _ := json.Marshal(t.Agreements)
	objJSON, _ := json.Marshal(t.BlockingObjections)
	res, err := s.db.Exec(`
		INSERT INTO turns (
			debate_id, round, panelist_index, panelist_label, model_id, model_label, privacy,
			raw_content, clean_markdown, stance, vote, confidence, changed_mind,
			agreements_json, blocking_objections_json, parse_ok,
			input_tokens, cached_tokens, output_tokens, reasoning_tokens,
			cost_usd, latency_ms, error, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.DebateID, t.Round, t.PanelistIndex, t.PanelistLabel, t.ModelID, t.ModelLabel, t.Privacy,
		t.RawContent, t.CleanMarkdown, t.Stance, t.Vote, t.Confidence, boolToInt(t.ChangedMind),
		string(agJSON), string(objJSON), boolToInt(t.ParseOK),
		t.InputTokens, t.CachedTokens, t.OutputTokens, t.ReasoningTokens,
		t.CostUSD, t.LatencyMS, t.Error, t.CreatedAt,
	)
	if err != nil {
		return t, err
	}
	id, _ := res.LastInsertId()
	t.ID = id
	return t, nil
}

// AddInterjection inserts a Chair interjection.
func (s *Store) AddInterjection(debateID string, afterRound int, content string) (Interjection, error) {
	ij := Interjection{
		DebateID:   debateID,
		AfterRound: afterRound,
		Content:    strings.TrimSpace(content),
		CreatedAt:  nowISO(),
	}
	res, err := s.db.Exec(
		`INSERT INTO interjections (debate_id, after_round, content, created_at) VALUES (?, ?, ?, ?)`,
		ij.DebateID, ij.AfterRound, ij.Content, ij.CreatedAt,
	)
	if err != nil {
		return ij, err
	}
	ij.ID, _ = res.LastInsertId()
	return ij, nil
}

// DeleteDebate removes a debate and cascading turns/interjections.
func (s *Store) DeleteDebate(id string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM debates WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ExportMarkdown formats the complete debate transcript as clean Markdown.
func ExportMarkdown(df *DebateFull) string {
	d := df.Debate
	var b strings.Builder
	b.WriteString("# Council Debate: " + d.Topic + "\n\n")
	if strings.TrimSpace(d.Context) != "" {
		b.WriteString("**Context:** " + strings.TrimSpace(d.Context) + "\n\n")
	}
	b.WriteString("| Field | Value |\n| :--- | :--- |\n")
	b.WriteString(fmt.Sprintf("| Status | `%s` |\n", d.Status))
	if d.StopReason != "" {
		b.WriteString(fmt.Sprintf("| Stop Reason | `%s` |\n", d.StopReason))
	}
	b.WriteString(fmt.Sprintf("| Rounds | %d / %d |\n", d.CurrentRound, d.MaxRounds))
	b.WriteString(fmt.Sprintf("| Consensus | %.0f%% (threshold %.0f%%) |\n", d.ConsensusRate*100, d.Threshold*100))
	b.WriteString(fmt.Sprintf("| Chair | `%s` |\n", d.ChairModel))
	b.WriteString(fmt.Sprintf("| Panelists | `%s` |\n", strings.Join(d.Models, "`, `")))
	b.WriteString(fmt.Sprintf("| Tokens | %d in / %d cached / %d out |\n", d.TotalInput, d.TotalCached, d.TotalOutput))
	b.WriteString(fmt.Sprintf("| Estimated Cost | $%.4f (cap $%.2f) |\n", d.TotalCostUSD, d.BudgetUSD))
	b.WriteString(fmt.Sprintf("| Created | %s |\n\n", d.CreatedAt))

	hasVerdict := strings.TrimSpace(d.ChairVerdict) != ""
	hasChairErr := strings.TrimSpace(d.ChairError) != ""
	if hasVerdict || hasChairErr {
		b.WriteString("---\n\n# Chair Synthesis\n\n")
		if hasChairErr {
			b.WriteString("> Chair synthesis error: " + strings.TrimSpace(d.ChairError) + "\n\n")
		}
		if hasVerdict {
			b.WriteString(strings.TrimSpace(d.ChairVerdict) + "\n\n")
		}
	}

	ijByRound := map[int][]Interjection{}
	for _, ij := range df.Interjections {
		ijByRound[ij.AfterRound] = append(ijByRound[ij.AfterRound], ij)
	}

	curRound := 0
	for _, t := range df.Turns {
		if t.Round != curRound {
			if curRound > 0 {
				for _, ij := range ijByRound[curRound] {
					b.WriteString(fmt.Sprintf("> **Chair Interjection (after Round %d):** %s\n\n", curRound, ij.Content))
				}
			}
			curRound = t.Round
			b.WriteString(fmt.Sprintf("---\n\n## Round %d\n\n", curRound))
		}
		meta := fmt.Sprintf("`%s` | Vote: **%s** | Confidence: **%.0f%%** | $%.4f | %dms",
			t.ModelID, t.Vote, t.Confidence*100, t.CostUSD, t.LatencyMS)
		if t.ChangedMind {
			meta += " | *Changed mind*"
		}
		b.WriteString(fmt.Sprintf("### %s: %s\n%s\n\n", t.PanelistLabel, t.ModelLabel, meta))
		if t.Error != "" {
			b.WriteString("> Error: " + t.Error + "\n\n")
			continue
		}
		if t.Stance != "" {
			b.WriteString("**Stance:** " + t.Stance + "\n\n")
		}
		b.WriteString(strings.TrimSpace(t.CleanMarkdown) + "\n\n")
		if len(t.BlockingObjections) > 0 {
			b.WriteString("**Blocking objections:**\n")
			for _, obj := range t.BlockingObjections {
				b.WriteString("- " + obj + "\n")
			}
			b.WriteString("\n")
		}
	}
	if curRound > 0 {
		for _, ij := range ijByRound[curRound] {
			b.WriteString(fmt.Sprintf("> **Chair Interjection (after Round %d):** %s\n\n", curRound, ij.Content))
		}
	}
	return b.String()
}
