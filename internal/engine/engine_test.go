package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samuel-adekunle/council/internal/catalog"
	"github.com/samuel-adekunle/council/internal/providers"
	"github.com/samuel-adekunle/council/internal/store"
)

type fnStreamer struct {
	fn func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error)
}

func (f *fnStreamer) Stream(
	ctx context.Context,
	model catalog.ModelSpec,
	sys, usr string,
	maxTokens int,
	onDelta func(string),
) (providers.CompletionResult, error) {
	return f.fn(ctx, model, sys, usr, onDelta)
}

func newTestManager(t *testing.T, models []string, streamer providers.Streamer) (*Manager, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.jsonc")
	pricingPath := filepath.Join(dir, "pricing.json")
	entries := make([]string, 0, len(models))
	for _, m := range models {
		short := strings.TrimPrefix(m, "openrouter/")
		entries = append(entries, `"`+short+`": {"disabled": false}`)
	}
	ocJSON := `{"providers":{"openrouter":{"body":{"provider":{"zdr":true}},"models":{` + strings.Join(entries, ",") + `}}}}`
	if err := os.WriteFile(ocPath, []byte(ocJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pricingPath, []byte(`{"exact":{},"models":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	t.Setenv("GEMINI_API_KEY", "")
	loader := &catalog.Loader{
		OpenCodeConfigPath: ocPath,
		PricingPath:        pricingPath,
		GeminiKeyPath:      filepath.Join(dir, "missing"),
	}
	mgr := NewManager(st, loader, streamer)
	t.Cleanup(func() {
		mgr.CancelAll()
		mgr.Wait()
	})
	return mgr, st
}

func waitDebate(t *testing.T, st *store.Store, id string, want ...string) *store.DebateFull {
	t.Helper()
	targets := map[string]bool{}
	for _, s := range want {
		targets[s] = true
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		df, err := st.GetDebateFull(id)
		if err == nil && targets[df.Debate.Status] {
			return df
		}
		time.Sleep(15 * time.Millisecond)
	}
	df, _ := st.GetDebateFull(id)
	t.Fatalf("timed out waiting for %v, got %+v", want, df)
	return nil
}

func TestSynthesizeNowDuringActiveRound(t *testing.T) {
	roundStarted := make(chan struct{}, 2)
	releaseRound := make(chan struct{})
	models := []string{"openrouter/a/m1", "openrouter/b/m2"}

	mgr, st := newTestManager(t, models, &fnStreamer{
		fn: func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error) {
			if strings.Contains(sys, "Council Chair") {
				return providers.CompletionResult{Text: "## Verdict\nManual synth."}, nil
			}
			select {
			case roundStarted <- struct{}{}:
			default:
			}
			<-releaseRound
			return providers.CompletionResult{
				Text: "Opening.\n```council-vote\n" + `{"stance":"Hold","vote":"DISSENT","confidence":0.8,"changed_mind":false,"agreements":[],"blocking_objections":["Open"]}` + "\n```",
			}, nil
		},
	})

	d, err := mgr.Start(StartRequest{
		Topic:      "Active synth test",
		Models:     models,
		ChairModel: models[0],
		MaxRounds:  4,
		BudgetUSD:  1.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	<-roundStarted
	if err := mgr.SynthesizeNow(d.ID); err != nil {
		t.Fatalf("SynthesizeNow failed: %v", err)
	}
	close(releaseRound)

	df := waitDebate(t, st, d.ID, "completed")
	if df.Debate.StopReason != "chair_manual" {
		t.Fatalf("expected chair_manual, got %s", df.Debate.StopReason)
	}
	if df.Debate.CurrentRound != 1 {
		t.Fatalf("expected stop after round 1, got round %d", df.Debate.CurrentRound)
	}
}

func TestRestartPausedConcurrentNextRoundAndSynthesize(t *testing.T) {
	models := []string{"openrouter/a/m1", "openrouter/b/m2"}
	gate := make(chan struct{})
	mgr, st := newTestManager(t, models, &fnStreamer{
		fn: func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error) {
			<-gate
			if strings.Contains(sys, "Council Chair") {
				return providers.CompletionResult{Text: "## Verdict\nDone."}, nil
			}
			return providers.CompletionResult{
				Text: "Ok.\n```council-vote\n" + `{"stance":"Ok","vote":"AGREE","confidence":0.9,"changed_mind":false,"agreements":["ok"],"blocking_objections":[]}` + "\n```",
			}, nil
		},
	})

	d, err := st.CreateDebate(store.Debate{
		ID:           "ccl_paused_race",
		Topic:        "Race test",
		Models:       models,
		ChairModel:   models[0],
		Threshold:    0.75,
		MaxRounds:    2,
		BudgetUSD:    1.0,
		Status:       "paused",
		CurrentRound: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = mgr.NextRound(d.ID, "")
		}(i)
	}
	wg.Wait()
	close(gate)

	okCount := 0
	for _, e := range errs {
		if e == nil {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("expected exactly 1 NextRound success, got %d (errs=%v)", okCount, errs)
	}
	waitDebate(t, st, d.ID, "completed")

	// Also verify concurrent SynthesizeNow on a restart-paused debate.
	gate2 := make(chan struct{})
	mgr.Streamer = &fnStreamer{
		fn: func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error) {
			<-gate2
			return providers.CompletionResult{Text: "## Verdict\nSynthesized."}, nil
		},
	}
	d2, err := st.CreateDebate(store.Debate{
		ID:           "ccl_synth_race",
		Topic:        "Synth race",
		Models:       models,
		ChairModel:   models[0],
		Threshold:    0.75,
		MaxRounds:    3,
		BudgetUSD:    1.0,
		Status:       "paused",
		CurrentRound: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	errs2 := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs2[idx] = mgr.SynthesizeNow(d2.ID)
		}(i)
	}
	wg.Wait()
	close(gate2)
	okCount2 := 0
	for _, e := range errs2 {
		if e == nil {
			okCount2++
		}
	}
	if okCount2 != 1 {
		t.Fatalf("expected exactly 1 SynthesizeNow success, got %d (errs=%v)", okCount2, errs2)
	}
	waitDebate(t, st, d2.ID, "completed")
}

func TestNextRoundAtMaxRoundsSynthesizesInsteadOfStalling(t *testing.T) {
	models := []string{"openrouter/a/m1", "openrouter/b/m2"}
	mgr, st := newTestManager(t, models, &fnStreamer{
		fn: func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error) {
			if strings.Contains(sys, "Council Chair") {
				return providers.CompletionResult{Text: "## Verdict\nFinal synthesis."}, nil
			}
			t.Errorf("unexpected panelist turn after max rounds")
			return providers.CompletionResult{}, nil
		},
	})
	d, err := st.CreateDebate(store.Debate{
		ID:           "ccl_maxed",
		Topic:        "Max rounds test",
		Models:       models,
		ChairModel:   models[0],
		Threshold:    0.75,
		MaxRounds:    2,
		BudgetUSD:    1.0,
		Status:       "paused",
		CurrentRound: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.NextRound(d.ID, "Final note"); err != nil {
		t.Fatal(err)
	}
	df := waitDebate(t, st, d.ID, "completed")
	if df.Debate.StopReason != "max_rounds" {
		t.Fatalf("expected max_rounds, got %s", df.Debate.StopReason)
	}
	if len(df.Interjections) != 1 {
		t.Fatalf("expected interjection persisted, got %+v", df.Interjections)
	}
}

func TestConsensusRequiresQuorumAndCountsErroredTurns(t *testing.T) {
	models := []string{"openrouter/a/m1", "openrouter/b/m2", "openrouter/c/m3", "openrouter/d/m4"}
	agreeText := "Yes.\n```council-vote\n" + `{"stance":"Yes","vote":"AGREE","confidence":0.9,"changed_mind":false,"agreements":["ok"],"blocking_objections":[]}` + "\n```"

	// Case 1: 2 agree, 2 error -> 2/4 (50%) must NOT reach 75% consensus.
	mgr, st := newTestManager(t, models, &fnStreamer{
		fn: func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error) {
			if strings.Contains(sys, "Council Chair") {
				return providers.CompletionResult{Text: "## Verdict\nMax rounds."}, nil
			}
			if model.ID == models[0] || model.ID == models[1] {
				return providers.CompletionResult{Text: agreeText}, nil
			}
			return providers.CompletionResult{}, context.DeadlineExceeded
		},
	})
	d, err := mgr.Start(StartRequest{
		Topic:      "Quorum test half fail",
		Models:     models,
		ChairModel: models[0],
		Threshold:  0.75,
		MaxRounds:  2,
		BudgetUSD:  1.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	df := waitDebate(t, st, d.ID, "completed")
	if df.Debate.StopReason != "max_rounds" {
		t.Fatalf("expected max_rounds when half panel errors, got %s (rate=%v)", df.Debate.StopReason, df.Debate.ConsensusRate)
	}
	if df.Debate.ConsensusRate != 0.5 {
		t.Fatalf("expected consensus_rate=0.5, got %v", df.Debate.ConsensusRate)
	}

	// Case 2: 3 agree, 1 errors -> 3/4 (75%) with 3 non-errored >= 2 reaches consensus.
	mgr2, st2 := newTestManager(t, models, &fnStreamer{
		fn: func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error) {
			if strings.Contains(sys, "Council Chair") {
				return providers.CompletionResult{Text: "## Verdict\nConsensus."}, nil
			}
			if model.ID != models[3] {
				return providers.CompletionResult{Text: agreeText}, nil
			}
			return providers.CompletionResult{}, context.DeadlineExceeded
		},
	})
	d2, err := mgr2.Start(StartRequest{
		Topic:      "Quorum test one fail",
		Models:     models,
		ChairModel: models[0],
		Threshold:  0.75,
		MaxRounds:  3,
		BudgetUSD:  1.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	df2 := waitDebate(t, st2, d2.ID, "completed")
	if df2.Debate.StopReason != "consensus" {
		t.Fatalf("expected consensus with 3/4 agreeing, got %s (rate=%v)", df2.Debate.StopReason, df2.Debate.ConsensusRate)
	}

	// Case 3: 1 survivor agrees, 3 error -> nonErrored=1 < 2, never consensus even with low threshold.
	mgr3, st3 := newTestManager(t, models, &fnStreamer{
		fn: func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error) {
			if strings.Contains(sys, "Council Chair") {
				return providers.CompletionResult{Text: "## Verdict\nNo quorum."}, nil
			}
			if model.ID == models[0] {
				return providers.CompletionResult{Text: agreeText}, nil
			}
			return providers.CompletionResult{}, context.DeadlineExceeded
		},
	})
	d3, err := mgr3.Start(StartRequest{
		Topic:      "Quorum test one survivor",
		Models:     models,
		ChairModel: models[0],
		Threshold:  0.2,
		MaxRounds:  2,
		BudgetUSD:  1.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	df3 := waitDebate(t, st3, d3.ID, "completed")
	if df3.Debate.StopReason != "max_rounds" {
		t.Fatalf("expected max_rounds with only 1 survivor, got %s", df3.Debate.StopReason)
	}
}

func TestSubscriptionDropsDeltasButPreservesLifecycleEvents(t *testing.T) {
	mgr, _ := newTestManager(t, []string{"openrouter/a/m1", "openrouter/b/m2"}, nil)
	sub := mgr.Subscribe("ccl_sub")
	defer mgr.Unsubscribe("ccl_sub", sub)

	for range droppableQueueLimit + 100 {
		mgr.broadcast("ccl_sub", SSEEvent{Type: "token_delta", Data: "tok"})
		mgr.broadcast("ccl_sub", SSEEvent{Type: "chair_delta", Data: "ctok"})
	}
	mgr.broadcast("ccl_sub", SSEEvent{Type: "turn_complete", Data: map[string]int{"round": 1}})
	mgr.broadcast("ccl_sub", SSEEvent{Type: "round_complete", Data: map[string]int{"round": 1}})
	mgr.broadcast("ccl_sub", SSEEvent{Type: "debate_complete", Data: map[string]string{"status": "completed"}})

	events, _ := sub.Drain()
	lifecycle := []string{}
	for _, ev := range events {
		if !isDroppableEvent(ev.Type) {
			lifecycle = append(lifecycle, ev.Type)
		}
	}
	if strings.Join(lifecycle, ",") != "turn_complete,round_complete,debate_complete" {
		t.Fatalf("expected all lifecycle events preserved, got %v", lifecycle)
	}
	if len(events) != droppableQueueLimit+3 {
		t.Fatalf("expected %d events (128 deltas + 3 lifecycle), got %d", droppableQueueLimit+3, len(events))
	}
}

func TestPauseRejectedWhenPausedAndNextRoundNoInterjectionOnResolveError(t *testing.T) {
	models := []string{"openrouter/a/m1", "openrouter/b/m2"}
	mgr, st := newTestManager(t, models, &fnStreamer{
		fn: func(ctx context.Context, model catalog.ModelSpec, sys, usr string, onDelta func(string)) (providers.CompletionResult, error) {
			return providers.CompletionResult{
				Text: "Hold.\n```council-vote\n" + `{"stance":"Hold","vote":"DISSENT","confidence":0.8,"changed_mind":false,"agreements":[],"blocking_objections":["Open"]}` + "\n```",
			}, nil
		},
	})
	d, err := mgr.Start(StartRequest{
		Topic:      "Pause guard test",
		Models:     models,
		ChairModel: models[0],
		StepByStep: true,
		MaxRounds:  3,
		BudgetUSD:  1.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitDebate(t, st, d.ID, "paused")
	if err := mgr.RequestPause(d.ID); err == nil {
		t.Fatalf("expected RequestPause error when already paused")
	}

	// Restart-paused debate: corrupt OpenCodeConfigPath so ResolveMap fails; interjection must NOT be stored.
	d2, err := st.CreateDebate(store.Debate{
		ID:           "ccl_bad_cfg",
		Topic:        "Resolve fail test",
		Models:       models,
		ChairModel:   models[0],
		Threshold:    0.75,
		MaxRounds:    3,
		BudgetUSD:    1.0,
		Status:       "paused",
		CurrentRound: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	origPath := mgr.Loader.OpenCodeConfigPath
	mgr.Loader.OpenCodeConfigPath = filepath.Join(t.TempDir(), "broken.jsonc")
	if err := os.WriteFile(mgr.Loader.OpenCodeConfigPath, []byte(`{invalid`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.NextRound(d2.ID, "should not persist"); err == nil {
		t.Fatalf("expected NextRound error when ResolveMap fails")
	}
	df2, err := st.GetDebateFull(d2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(df2.Interjections) != 0 {
		t.Fatalf("expected 0 interjections after failed ResolveMap, got %+v", df2.Interjections)
	}
	mgr.Loader.OpenCodeConfigPath = origPath

	// Missing chair model fails cleanly in SynthesizeNow.
	d3, err := st.CreateDebate(store.Debate{
		ID:           "ccl_missing_chair",
		Topic:        "Missing chair",
		Models:       models,
		ChairModel:   "openrouter/deleted/chair",
		Threshold:    0.75,
		MaxRounds:    3,
		BudgetUSD:    1.0,
		Status:       "paused",
		CurrentRound: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.SynthesizeNow(d3.ID); err == nil {
		t.Fatalf("expected SynthesizeNow error for missing chair model")
	}

	// Missing panelist model inside executeRound records an errored turn instead of crashing.
	d4, err := st.CreateDebate(store.Debate{
		ID:           "ccl_missing_panelist",
		Topic:        "Missing panelist",
		Models:       []string{models[0], "openrouter/deleted/p2"},
		ChairModel:   models[0],
		Threshold:    0.75,
		MaxRounds:    2,
		BudgetUSD:    1.0,
		Status:       "paused",
		CurrentRound: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.NextRound(d4.ID, ""); err != nil {
		t.Fatal(err)
	}
	df4 := waitDebate(t, st, d4.ID, "completed")
	foundErr := false
	for _, turn := range df4.Turns {
		if turn.ModelID == "openrouter/deleted/p2" && strings.Contains(turn.Error, "no longer available") {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("expected errored turn for missing panelist, got %+v", df4.Turns)
	}
}
