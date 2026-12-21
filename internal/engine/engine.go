package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/samuel-adekunle/council/internal/catalog"
	"github.com/samuel-adekunle/council/internal/protocol"
	"github.com/samuel-adekunle/council/internal/providers"
	"github.com/samuel-adekunle/council/internal/store"
)

// SSEEvent is broadcast to connected browser clients.
type SSEEvent struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// StartRequest defines the payload for POST /api/debates.
type StartRequest struct {
	Topic      string   `json:"topic"`
	Context    string   `json:"context"`
	Models     []string `json:"models"`
	ChairModel string   `json:"chair_model"`
	Anonymize  *bool    `json:"anonymize"`
	StepByStep bool     `json:"step_by_step"`
	Threshold  float64  `json:"threshold"`
	MaxRounds  int      `json:"max_rounds"`
	BudgetUSD  float64  `json:"budget_usd"`
}

const (
	droppableQueueLimit = 128
	maxSubscriberQueue  = 4096
)

func isDroppableEvent(evType string) bool {
	return evType == "token_delta" || evType == "chair_delta"
}

// Subscription delivers SSE events while preserving non-droppable lifecycle events.
type Subscription struct {
	mu     sync.Mutex
	queue  []SSEEvent
	notify chan struct{}
	closed bool
}

func newSubscription() *Subscription {
	return &Subscription{
		notify: make(chan struct{}, 1),
	}
}

// Notify signals when events are available or the subscription has closed.
func (s *Subscription) Notify() <-chan struct{} {
	return s.notify
}

// Drain returns all currently queued events and whether the subscription is closed.
func (s *Subscription) Drain() ([]SSEEvent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil, s.closed
	}
	out := s.queue
	s.queue = nil
	return out, s.closed
}

func (s *Subscription) send(ev SSEEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if isDroppableEvent(ev.Type) {
		if len(s.queue) >= droppableQueueLimit {
			return
		}
	} else if len(s.queue) >= maxSubscriberQueue {
		// Disconnect wedged clients instead of dropping terminal lifecycle events.
		s.closed = true
		select {
		case s.notify <- struct{}{}:
		default:
		}
		return
	}
	s.queue = append(s.queue, ev)
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *Subscription) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		select {
		case s.notify <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()
}

type activeControl struct {
	cancel         context.CancelFunc
	done           chan struct{}
	doneOnce       sync.Once
	mu             sync.Mutex
	pauseReq       bool
	synthesizeReq  bool
	isSynthesizing bool
	waitingPaused  bool
	resumeCh       chan resumeAction
}

func (c *activeControl) markDone() {
	c.doneOnce.Do(func() { close(c.done) })
}

type resumeAction struct {
	synthesize   bool
	interjection string
}

// Manager orchestrates live debates, streaming fan-out, and Chair controls.
type Manager struct {
	Store    *store.Store
	Loader   *catalog.Loader
	Streamer providers.Streamer

	mu     sync.Mutex
	active map[string]*activeControl
	subs   map[string]map[*Subscription]struct{}
	wg     sync.WaitGroup
}

// NewManager creates a debate manager.
func NewManager(st *store.Store, loader *catalog.Loader, streamer providers.Streamer) *Manager {
	return &Manager{
		Store:    st,
		Loader:   loader,
		Streamer: streamer,
		active:   make(map[string]*activeControl),
		subs:     make(map[string]map[*Subscription]struct{}),
	}
}

// Wait blocks until all background debate goroutines exit.
func (m *Manager) Wait() {
	m.wg.Wait()
}

// CancelAll cancels all active debates on shutdown.
func (m *Manager) CancelAll() {
	m.mu.Lock()
	ctrls := make([]*activeControl, 0, len(m.active))
	for _, c := range m.active {
		ctrls = append(ctrls, c)
	}
	m.mu.Unlock()
	for _, c := range ctrls {
		c.cancel()
	}
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "ccl_" + hex.EncodeToString(b[:])
}

// Subscribe attaches an SSE subscription for a debate.
func (m *Manager) Subscribe(debateID string) *Subscription {
	sub := newSubscription()
	m.mu.Lock()
	if m.subs[debateID] == nil {
		m.subs[debateID] = make(map[*Subscription]struct{})
	}
	m.subs[debateID][sub] = struct{}{}
	m.mu.Unlock()
	return sub
}

// Unsubscribe detaches and closes a subscription.
func (m *Manager) Unsubscribe(debateID string, sub *Subscription) {
	m.mu.Lock()
	if set, ok := m.subs[debateID]; ok {
		if _, exists := set[sub]; exists {
			delete(set, sub)
			sub.close()
		}
		if len(set) == 0 {
			delete(m.subs, debateID)
		}
	}
	m.mu.Unlock()
}

func (m *Manager) broadcast(debateID string, ev SSEEvent) {
	m.mu.Lock()
	set := m.subs[debateID]
	targets := make([]*Subscription, 0, len(set))
	for sub := range set {
		targets = append(targets, sub)
	}
	m.mu.Unlock()
	for _, sub := range targets {
		sub.send(ev)
	}
}

// Start validates a debate request, persists it, and launches execution.
func (m *Manager) Start(req StartRequest) (store.Debate, error) {
	req.Topic = strings.TrimSpace(req.Topic)
	if len(req.Topic) == 0 {
		return store.Debate{}, fmt.Errorf("topic is required")
	}
	if len(req.Models) < 2 {
		return store.Debate{}, fmt.Errorf("select at least 2 panelists")
	}
	if len(req.Models) > 8 {
		return store.Debate{}, fmt.Errorf("maximum 8 panelists per council")
	}
	modelMap, err := m.Loader.ResolveMap(context.Background())
	if err != nil {
		return store.Debate{}, err
	}
	seen := make(map[string]bool, len(req.Models))
	dedup := make([]string, 0, len(req.Models))
	for _, id := range req.Models {
		if _, ok := modelMap[id]; !ok {
			return store.Debate{}, fmt.Errorf("unknown or disabled model: %s", id)
		}
		if !seen[id] {
			seen[id] = true
			dedup = append(dedup, id)
		}
	}
	if len(dedup) < 2 {
		return store.Debate{}, fmt.Errorf("select at least 2 distinct panelists")
	}
	chair := req.ChairModel
	if chair == "" {
		chair = dedup[0]
	}
	if _, ok := modelMap[chair]; !ok {
		return store.Debate{}, fmt.Errorf("unknown or disabled chair model: %s", chair)
	}
	anon := true
	if req.Anonymize != nil {
		anon = *req.Anonymize
	}
	if math.IsNaN(req.Threshold) || math.IsInf(req.Threshold, 0) || req.Threshold < 0 || req.Threshold > 1 {
		return store.Debate{}, fmt.Errorf("threshold must be finite and in (0, 1]")
	}
	threshold := req.Threshold
	if threshold == 0 {
		threshold = 0.75
	}
	maxRounds := req.MaxRounds
	if maxRounds < 2 {
		maxRounds = 2
	}
	if maxRounds > 8 {
		maxRounds = 8
	}
	if math.IsNaN(req.BudgetUSD) || math.IsInf(req.BudgetUSD, 0) || req.BudgetUSD < 0 || req.BudgetUSD > 50 {
		return store.Debate{}, fmt.Errorf("budget_usd must be finite and in (0, 50]")
	}
	budget := req.BudgetUSD
	if budget == 0 {
		budget = 0.50
	}

	d := store.Debate{
		ID:         newID(),
		Topic:      req.Topic,
		Context:    req.Context,
		Models:     dedup,
		ChairModel: chair,
		Anonymize:  anon,
		StepByStep: req.StepByStep,
		Threshold:  threshold,
		MaxRounds:  maxRounds,
		BudgetUSD:  budget,
		Status:     "running",
	}
	d, err = m.Store.CreateDebate(d)
	if err != nil {
		return d, err
	}

	m.launchDebate(d, modelMap)
	return d, nil
}

func (m *Manager) releaseReserved(id string, ctrl *activeControl) {
	m.mu.Lock()
	if m.active[id] == ctrl {
		delete(m.active, id)
	}
	m.mu.Unlock()
	ctrl.cancel()
	ctrl.markDone()
}

func (m *Manager) launchDebate(d store.Debate, modelMap map[string]catalog.ModelSpec) {
	ctx, cancel := context.WithCancel(context.Background())
	ctrl := &activeControl{
		cancel:   cancel,
		done:     make(chan struct{}),
		resumeCh: make(chan resumeAction, 1),
	}
	m.mu.Lock()
	m.active[d.ID] = ctrl
	m.mu.Unlock()
	m.launchReservedDebate(ctx, ctrl, d, modelMap)
}

func (m *Manager) launchReservedDebate(ctx context.Context, ctrl *activeControl, d store.Debate, modelMap map[string]catalog.ModelSpec) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.releaseReserved(d.ID, ctrl)
		m.runDebateLoop(ctx, ctrl, d, modelMap)
	}()
}

// RequestPause asks a running debate to pause at the end of the current round.
func (m *Manager) RequestPause(id string) error {
	m.mu.Lock()
	ctrl, ok := m.active[id]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("debate is not active")
	}
	ctrl.mu.Lock()
	if ctrl.isSynthesizing {
		ctrl.mu.Unlock()
		return fmt.Errorf("debate is already synthesizing")
	}
	if ctrl.waitingPaused {
		ctrl.mu.Unlock()
		return fmt.Errorf("debate is already paused")
	}
	ctrl.pauseReq = true
	ctrl.mu.Unlock()
	m.broadcast(id, SSEEvent{Type: "pause_requested", Data: map[string]any{"debate_id": id}})
	return nil
}

// NextRound resumes a paused debate (re-launching it if paused across restart) with optional interjection.
func (m *Manager) NextRound(id, interjection string) error {
	m.mu.Lock()
	if ctrl, ok := m.active[id]; ok {
		m.mu.Unlock()
		ctrl.mu.Lock()
		waiting := ctrl.waitingPaused
		ctrl.mu.Unlock()
		if !waiting {
			return fmt.Errorf("debate is not currently paused")
		}
		select {
		case ctrl.resumeCh <- resumeAction{synthesize: false, interjection: interjection}:
			return nil
		default:
			return fmt.Errorf("resume already queued")
		}
	}

	// Reserve the active slot under m.mu before reading DB to prevent concurrent double-launch.
	ctx, cancel := context.WithCancel(context.Background())
	ctrl := &activeControl{
		cancel:   cancel,
		done:     make(chan struct{}),
		resumeCh: make(chan resumeAction, 1),
	}
	m.active[id] = ctrl
	m.mu.Unlock()

	df, err := m.Store.GetDebateFull(id)
	if err != nil {
		m.releaseReserved(id, ctrl)
		return err
	}
	if df.Debate.Status != "paused" {
		m.releaseReserved(id, ctrl)
		return fmt.Errorf("debate cannot be resumed from status %s", df.Debate.Status)
	}
	if ctx.Err() != nil {
		m.releaseReserved(id, ctrl)
		return fmt.Errorf("debate was cancelled")
	}
	modelMap, err := m.Loader.ResolveMap(ctx)
	if err != nil {
		m.releaseReserved(id, ctrl)
		return err
	}
	if ctx.Err() != nil {
		m.releaseReserved(id, ctrl)
		return fmt.Errorf("debate was cancelled")
	}
	if interjection != "" {
		ij, err := m.Store.AddInterjection(id, df.Debate.CurrentRound, interjection)
		if err != nil {
			m.releaseReserved(id, ctrl)
			return err
		}
		m.broadcast(id, SSEEvent{Type: "interjection_added", Data: ij})
	}
	df.Debate.Status = "running"
	_ = m.Store.UpdateDebateState(df.Debate)
	m.launchReservedDebate(ctx, ctrl, df.Debate, modelMap)
	return nil
}

// SynthesizeNow jumps directly to Chair synthesis on an active/paused debate.
func (m *Manager) SynthesizeNow(id string) error {
	m.mu.Lock()
	if ctrl, ok := m.active[id]; ok {
		m.mu.Unlock()
		ctrl.mu.Lock()
		if ctrl.isSynthesizing {
			ctrl.mu.Unlock()
			return fmt.Errorf("debate is already synthesizing")
		}
		waiting := ctrl.waitingPaused
		if !waiting {
			ctrl.synthesizeReq = true
			ctrl.mu.Unlock()
			return nil
		}
		ctrl.mu.Unlock()
		select {
		case ctrl.resumeCh <- resumeAction{synthesize: true}:
			return nil
		default:
			return fmt.Errorf("action already queued")
		}
	}

	// Reserve the active slot under m.mu before reading DB to prevent concurrent launches.
	ctx, cancel := context.WithCancel(context.Background())
	ctrl := &activeControl{
		cancel:         cancel,
		done:           make(chan struct{}),
		isSynthesizing: true,
		resumeCh:       make(chan resumeAction, 1),
	}
	m.active[id] = ctrl
	m.mu.Unlock()

	df, err := m.Store.GetDebateFull(id)
	if err != nil {
		m.releaseReserved(id, ctrl)
		return err
	}
	if df.Debate.Status != "paused" {
		m.releaseReserved(id, ctrl)
		return fmt.Errorf("debate cannot synthesize from status %s", df.Debate.Status)
	}
	if ctx.Err() != nil {
		m.releaseReserved(id, ctrl)
		return fmt.Errorf("debate was cancelled")
	}
	modelMap, err := m.Loader.ResolveMap(ctx)
	if err != nil {
		m.releaseReserved(id, ctrl)
		return err
	}
	if ctx.Err() != nil {
		m.releaseReserved(id, ctrl)
		return fmt.Errorf("debate was cancelled")
	}
	chairSpec, ok := modelMap[df.Debate.ChairModel]
	if !ok {
		m.releaseReserved(id, ctrl)
		return fmt.Errorf("unknown or disabled chair model: %s", df.Debate.ChairModel)
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.releaseReserved(id, ctrl)
		allTurns, ijs := m.loadHistory(id)
		lastVotes, _ := latestRoundVotes(allTurns, df.Debate.CurrentRound)
		summary := protocol.EvaluateConsensus(lastVotes, df.Debate.Threshold)
		m.runChairSynthesis(ctx, &df.Debate, chairSpec, allTurns, ijs, summary, "chair_manual")
	}()
	return nil
}

// Cancel stops an active debate or marks a paused debate cancelled.
func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	if ctrl, ok := m.active[id]; ok {
		m.mu.Unlock()
		ctrl.cancel()
		return nil
	}
	m.mu.Unlock()

	df, err := m.Store.GetDebateFull(id)
	if err != nil {
		return err
	}
	if df.Debate.Status != "paused" {
		return nil
	}
	m.mu.Lock()
	if ctrl, ok := m.active[id]; ok {
		m.mu.Unlock()
		ctrl.cancel()
		return nil
	}
	df.Debate.Status = "cancelled"
	df.Debate.StopReason = "cancelled"
	err = m.Store.UpdateDebateState(df.Debate)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	m.broadcast(id, SSEEvent{Type: "debate_status", Data: df.Debate})
	return nil
}

// CancelAndWait cancels an active debate and waits for its goroutine to exit or ctx to expire.
func (m *Manager) CancelAndWait(ctx context.Context, id string) error {
	m.mu.Lock()
	ctrl, ok := m.active[id]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	ctrl.cancel()
	select {
	case <-ctrl.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) loadHistory(id string) ([]protocol.PriorTurn, []protocol.Interjection) {
	df, err := m.Store.GetDebateFull(id)
	if err != nil {
		return nil, nil
	}
	pts := make([]protocol.PriorTurn, 0, len(df.Turns))
	for _, t := range df.Turns {
		pts = append(pts, protocol.PriorTurn{
			Round:         t.Round,
			PanelistLabel: t.PanelistLabel,
			ModelID:       t.ModelID,
			ModelLabel:    t.ModelLabel,
			Content:       t.RawContent,
			Errored:       t.Error != "",
			Vote: protocol.ParsedVote{
				Stance:             t.Stance,
				Vote:               t.Vote,
				Confidence:         t.Confidence,
				ChangedMind:        t.ChangedMind,
				Agreements:         t.Agreements,
				BlockingObjections: t.BlockingObjections,
				ParseOK:            t.ParseOK,
				CleanMarkdown:      t.CleanMarkdown,
			},
		})
	}
	ijs := make([]protocol.Interjection, 0, len(df.Interjections))
	for _, ij := range df.Interjections {
		ijs = append(ijs, protocol.Interjection{
			AfterRound: ij.AfterRound,
			Content:    ij.Content,
		})
	}
	return pts, ijs
}

func roundTurns(all []protocol.PriorTurn, round int) []protocol.PriorTurn {
	out := []protocol.PriorTurn{}
	for _, t := range all {
		if t.Round == round {
			out = append(out, t)
		}
	}
	return out
}

func latestRoundVotes(all []protocol.PriorTurn, round int) ([]protocol.ParsedVote, int) {
	votes := []protocol.ParsedVote{}
	nonErrored := 0
	for _, t := range all {
		if t.Round != round {
			continue
		}
		if t.Errored {
			votes = append(votes, protocol.ParsedVote{
				Vote:               "DISSENT",
				ParseOK:            true,
				BlockingObjections: []string{"Provider error"},
			})
			continue
		}
		nonErrored++
		votes = append(votes, t.Vote)
	}
	return votes, nonErrored
}

func (m *Manager) failMissingChair(d *store.Debate, stopReason string) {
	d.StopReason = stopReason
	d.ChairError = fmt.Sprintf("chair model %q is no longer available in catalog", d.ChairModel)
	d.Status = "completed"
	_ = m.Store.UpdateDebateState(*d)
	m.broadcast(d.ID, SSEEvent{Type: "debate_complete", Data: d})
}

func (m *Manager) triggerChairSynthesis(
	ctx context.Context,
	ctrl *activeControl,
	d *store.Debate,
	modelMap map[string]catalog.ModelSpec,
	allTurns []protocol.PriorTurn,
	ijs []protocol.Interjection,
	summary protocol.ConsensusSummary,
	stopReason string,
) {
	ctrl.mu.Lock()
	ctrl.isSynthesizing = true
	ctrl.mu.Unlock()
	chairSpec, ok := modelMap[d.ChairModel]
	if !ok {
		m.failMissingChair(d, stopReason)
		return
	}
	m.runChairSynthesis(ctx, d, chairSpec, allTurns, ijs, summary, stopReason)
}

func (m *Manager) runDebateLoop(ctx context.Context, ctrl *activeControl, d store.Debate, modelMap map[string]catalog.ModelSpec) {
	startRound := d.CurrentRound + 1
	if startRound < 1 {
		startRound = 1
	}

	m.broadcast(d.ID, SSEEvent{Type: "debate_status", Data: d})

	if startRound > d.MaxRounds {
		if ctx.Err() != nil {
			d.Status = "cancelled"
			d.StopReason = "cancelled"
			_ = m.Store.UpdateDebateState(d)
			m.broadcast(d.ID, SSEEvent{Type: "debate_status", Data: d})
			return
		}
		allTurns, ijs := m.loadHistory(d.ID)
		lastVotes, _ := latestRoundVotes(allTurns, d.CurrentRound)
		summary := protocol.EvaluateConsensus(lastVotes, d.Threshold)
		m.triggerChairSynthesis(ctx, ctrl, &d, modelMap, allTurns, ijs, summary, "max_rounds")
		return
	}

	for round := startRound; round <= d.MaxRounds; round++ {
		if ctx.Err() != nil {
			d.Status = "cancelled"
			d.StopReason = "cancelled"
			_ = m.Store.UpdateDebateState(d)
			m.broadcast(d.ID, SSEEvent{Type: "debate_status", Data: d})
			return
		}

		allTurns, ijs := m.loadHistory(d.ID)
		var prior []protocol.PriorTurn
		if round > 1 {
			prior = roundTurns(allTurns, round-1)
		}

		d.CurrentRound = round
		d.Status = "running"
		_ = m.Store.UpdateDebateState(d)
		m.broadcast(d.ID, SSEEvent{Type: "round_start", Data: map[string]any{
			"debate_id": d.ID,
			"round":     round,
			"blind":     round == 1,
		}})

		turns := m.executeRound(ctx, &d, modelMap, round, prior, ijs)
		if ctx.Err() != nil {
			d.Status = "cancelled"
			d.StopReason = "cancelled"
			_ = m.Store.UpdateDebateState(d)
			m.broadcast(d.ID, SSEEvent{Type: "debate_status", Data: d})
			return
		}

		allVotes := make([]protocol.ParsedVote, 0, len(turns))
		nonErrored := 0
		for _, t := range turns {
			if t.Error != "" {
				allVotes = append(allVotes, protocol.ParsedVote{
					Vote:               "DISSENT",
					ParseOK:            true,
					BlockingObjections: []string{"Provider error"},
				})
				continue
			}
			nonErrored++
			allVotes = append(allVotes, protocol.ParsedVote{
				Stance:             t.Stance,
				Vote:               t.Vote,
				Confidence:         t.Confidence,
				ChangedMind:        t.ChangedMind,
				Agreements:         t.Agreements,
				BlockingObjections: t.BlockingObjections,
				ParseOK:            t.ParseOK,
				CleanMarkdown:      t.CleanMarkdown,
			})
		}
		summary := protocol.EvaluateConsensus(allVotes, d.Threshold)
		d.ConsensusRate = summary.AgreeRatio
		_ = m.Store.UpdateDebateState(d)
		m.broadcast(d.ID, SSEEvent{Type: "round_complete", Data: map[string]any{
			"debate_id": d.ID,
			"round":     round,
			"summary":   summary,
			"debate":    d,
		}})

		// Refresh full history for termination/chair checks.
		allTurns, ijs = m.loadHistory(d.ID)

		ctrl.mu.Lock()
		synthNow := ctrl.synthesizeReq
		ctrl.synthesizeReq = false
		shouldPause := d.StepByStep || ctrl.pauseReq
		ctrl.pauseReq = false
		ctrl.mu.Unlock()

		// Require quorum (>= 2 non-errored turns) and errored turns in denominator before consensus.
		if round >= 2 && nonErrored >= 2 && summary.Reached {
			m.triggerChairSynthesis(ctx, ctrl, &d, modelMap, allTurns, ijs, summary, "consensus")
			return
		}
		if synthNow {
			m.triggerChairSynthesis(ctx, ctrl, &d, modelMap, allTurns, ijs, summary, "chair_manual")
			return
		}
		if d.TotalCostUSD >= d.BudgetUSD {
			m.triggerChairSynthesis(ctx, ctrl, &d, modelMap, allTurns, ijs, summary, "budget_cap")
			return
		}
		if round >= d.MaxRounds {
			m.triggerChairSynthesis(ctx, ctrl, &d, modelMap, allTurns, ijs, summary, "max_rounds")
			return
		}

		if shouldPause {
			d.Status = "paused"
			_ = m.Store.UpdateDebateState(d)
			ctrl.mu.Lock()
			ctrl.waitingPaused = true
			ctrl.mu.Unlock()
			m.broadcast(d.ID, SSEEvent{Type: "debate_status", Data: d})

			select {
			case <-ctx.Done():
				d.Status = "cancelled"
				d.StopReason = "cancelled"
				_ = m.Store.UpdateDebateState(d)
				m.broadcast(d.ID, SSEEvent{Type: "debate_status", Data: d})
				return
			case act := <-ctrl.resumeCh:
				ctrl.mu.Lock()
				ctrl.waitingPaused = false
				ctrl.mu.Unlock()
				if act.interjection != "" {
					ij, err := m.Store.AddInterjection(d.ID, round, act.interjection)
					if err == nil {
						m.broadcast(d.ID, SSEEvent{Type: "interjection_added", Data: ij})
					}
				}
				if act.synthesize {
					allTurns, ijs = m.loadHistory(d.ID)
					m.triggerChairSynthesis(ctx, ctrl, &d, modelMap, allTurns, ijs, summary, "chair_manual")
					return
				}
				d.Status = "running"
				_ = m.Store.UpdateDebateState(d)
				m.broadcast(d.ID, SSEEvent{Type: "debate_status", Data: d})
			}
		}
	}
}

func (m *Manager) executeRound(
	ctx context.Context,
	d *store.Debate,
	modelMap map[string]catalog.ModelSpec,
	round int,
	prior []protocol.PriorTurn,
	ijs []protocol.Interjection,
) []store.Turn {
	results := make([]store.Turn, len(d.Models))
	var wg sync.WaitGroup
	var usageMu sync.Mutex

	for i, modelID := range d.Models {
		wg.Add(1)
		go func(idx int, mid string) {
			defer wg.Done()
			label := protocol.PanelistLabel(idx)
			spec, ok := modelMap[mid]
			if !ok {
				turn := store.Turn{
					DebateID:           d.ID,
					Round:              round,
					PanelistIndex:      idx,
					PanelistLabel:      label,
					ModelID:            mid,
					ModelLabel:         mid,
					Error:              fmt.Sprintf("model %q is no longer available in catalog", mid),
					Vote:               "DISSENT",
					BlockingObjections: []string{"Model unavailable"},
					CreatedAt:          time.Now().UTC().Format(time.RFC3339),
				}
				if ctx.Err() == nil {
					if saved, serr := m.Store.SaveTurn(turn); serr == nil {
						turn = saved
					}
					m.broadcast(d.ID, SSEEvent{Type: "turn_complete", Data: turn})
				}
				results[idx] = turn
				return
			}

			var sysPrompt, usrPrompt string
			if round == 1 {
				sysPrompt, usrPrompt = protocol.BuildRound1Prompts(d.Topic, d.Context)
			} else {
				sysPrompt, usrPrompt = protocol.BuildRebuttalPrompts(d.Topic, d.Context, round, label, prior, ijs, d.Anonymize)
			}

			m.broadcast(d.ID, SSEEvent{Type: "turn_start", Data: map[string]any{
				"round":          round,
				"panelist_index": idx,
				"panelist_label": label,
				"model_id":       spec.ID,
				"model_label":    spec.Label,
				"privacy":        spec.Privacy,
			}})

			res, err := m.Streamer.Stream(ctx, spec, sysPrompt, usrPrompt, 4000, func(delta string) {
				m.broadcast(d.ID, SSEEvent{Type: "token_delta", Data: map[string]any{
					"round":          round,
					"panelist_index": idx,
					"delta":          delta,
				}})
			})

			turn := store.Turn{
				DebateID:        d.ID,
				Round:           round,
				PanelistIndex:   idx,
				PanelistLabel:   label,
				ModelID:         spec.ID,
				ModelLabel:      spec.Label,
				Privacy:         spec.Privacy,
				RawContent:      res.Text,
				InputTokens:     res.InputTokens,
				CachedTokens:    res.CachedTokens,
				OutputTokens:    res.OutputTokens,
				ReasoningTokens: res.ReasoningTokens,
				CostUSD:         res.CostUSD,
				LatencyMS:       res.LatencyMS,
				CreatedAt:       time.Now().UTC().Format(time.RFC3339),
			}
			if err != nil {
				turn.Error = err.Error()
				turn.Vote = "DISSENT"
				turn.BlockingObjections = []string{"Provider error"}
			} else {
				parsed := protocol.ParseVoteBlock(res.Text)
				turn.CleanMarkdown = parsed.CleanMarkdown
				turn.Stance = parsed.Stance
				turn.Vote = parsed.Vote
				turn.Confidence = parsed.Confidence
				turn.ChangedMind = parsed.ChangedMind
				turn.Agreements = parsed.Agreements
				turn.BlockingObjections = parsed.BlockingObjections
				turn.ParseOK = parsed.ParseOK
			}

			if ctx.Err() == nil {
				saved, serr := m.Store.SaveTurn(turn)
				if serr == nil {
					turn = saved
				}
				usageMu.Lock()
				d.TotalInput += turn.InputTokens
				d.TotalCached += turn.CachedTokens
				d.TotalOutput += turn.OutputTokens
				d.TotalCostUSD += turn.CostUSD
				_ = m.Store.UpdateDebateState(*d)
				usageMu.Unlock()

				m.broadcast(d.ID, SSEEvent{Type: "turn_complete", Data: turn})
			}
			results[idx] = turn
		}(i, modelID)
	}
	wg.Wait()
	return results
}

func (m *Manager) runChairSynthesis(
	ctx context.Context,
	d *store.Debate,
	chair catalog.ModelSpec,
	allTurns []protocol.PriorTurn,
	ijs []protocol.Interjection,
	summary protocol.ConsensusSummary,
	stopReason string,
) {
	d.Status = "synthesizing"
	d.StopReason = stopReason
	_ = m.Store.UpdateDebateState(*d)
	m.broadcast(d.ID, SSEEvent{Type: "chair_start", Data: map[string]any{
		"debate_id":   d.ID,
		"chair_model": chair.ID,
		"chair_label": chair.Label,
		"stop_reason": stopReason,
	}})

	sysPrompt, usrPrompt := protocol.BuildChairPrompts(d.Topic, d.Context, allTurns, summary, stopReason, ijs)
	res, err := m.Streamer.Stream(ctx, chair, sysPrompt, usrPrompt, 3000, func(delta string) {
		m.broadcast(d.ID, SSEEvent{Type: "chair_delta", Data: map[string]any{
			"debate_id": d.ID,
			"delta":     delta,
		}})
	})

	d.TotalInput += res.InputTokens
	d.TotalCached += res.CachedTokens
	d.TotalOutput += res.OutputTokens
	d.TotalCostUSD += res.CostUSD
	if ctx.Err() != nil {
		d.Status = "cancelled"
		d.StopReason = "cancelled"
	} else if err != nil {
		d.ChairError = err.Error()
		d.Status = "completed"
	} else {
		d.ChairVerdict = res.Text
		d.Status = "completed"
	}
	_ = m.Store.UpdateDebateState(*d)
	m.broadcast(d.ID, SSEEvent{Type: "debate_complete", Data: d})
}

// MarshalEvent encodes an SSE event frame.
func MarshalEvent(ev SSEEvent) (string, error) {
	b, err := json.Marshal(ev.Data)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("event: %s\ndata: %s\n\n", ev.Type, string(b)), nil
}
