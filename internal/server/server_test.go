package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samuel-adekunle/council/internal/catalog"
	"github.com/samuel-adekunle/council/internal/engine"
	"github.com/samuel-adekunle/council/internal/providers"
	"github.com/samuel-adekunle/council/internal/store"
)

type mockStreamer struct {
	mu      sync.Mutex
	calls   int
	perCall func(model catalog.ModelSpec, sys, usr string) providers.CompletionResult
}

func (m *mockStreamer) Stream(
	ctx context.Context,
	model catalog.ModelSpec,
	sys, usr string,
	maxTokens int,
	onDelta func(string),
) (providers.CompletionResult, error) {
	m.mu.Lock()
	m.calls++
	fn := m.perCall
	m.mu.Unlock()
	res := fn(model, sys, usr)
	if onDelta != nil && res.Text != "" {
		onDelta(res.Text)
	}
	return res, nil
}

func newTestServer(t *testing.T, streamer providers.Streamer) (*httptest.Server, *engine.Manager) {
	t.Helper()
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.jsonc")
	pricingPath := filepath.Join(dir, "pricing.json")
	if err := os.WriteFile(ocPath, []byte(`{
		"providers": {
			"openrouter": {
				"body": {"provider": {"zdr": true}},
				"models": {
					"mistralai/mistral-5-flash": {"disabled": false},
					"z-ai/glm-5.3-flash": {"disabled": false}
				}
			}
		}
	}`), 0o600); err != nil {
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
	t.Setenv("COUNCIL_ALLOWED_ORIGINS", "https://council.example.com/")
	loader := &catalog.Loader{
		OpenCodeConfigPath: ocPath,
		PricingPath:        pricingPath,
		GeminiKeyPath:      filepath.Join(dir, "missing-gemini"),
	}
	mgr := engine.NewManager(st, loader, streamer)
	t.Cleanup(func() {
		mgr.CancelAll()
		mgr.Wait()
	})
	return httptest.NewServer(New(mgr)), mgr
}

func waitForStatus(t *testing.T, baseURL, id string, targets ...string) store.DebateFull {
	t.Helper()
	want := map[string]bool{}
	for _, s := range targets {
		want[s] = true
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/api/debates/" + id)
		if err != nil {
			t.Fatal(err)
		}
		var df store.DebateFull
		_ = json.NewDecoder(resp.Body).Decode(&df)
		_ = resp.Body.Close()
		if want[df.Debate.Status] {
			return df
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for status %v on %s", targets, id)
	return store.DebateFull{}
}

func TestDebateConsensusAndExport(t *testing.T) {
	mock := &mockStreamer{
		perCall: func(model catalog.ModelSpec, sys, usr string) providers.CompletionResult {
			if strings.Contains(sys, "Council Chair") {
				return providers.CompletionResult{
					Text:         "## Verdict\nUse SQLite WAL.\n## Points of Agreement\nSimplicity.\n## Unresolved Cruxes & Dissent\nNone.\n## Argument Shifts\nPanelist B converged.",
					InputTokens:  100,
					OutputTokens: 40,
					CostUSD:      0.002,
				}
			}
			if strings.Contains(sys, "BLIND opening") {
				return providers.CompletionResult{
					Text:         "Opening.\n```council-vote\n" + `{"stance":"Use WAL","vote":"CONDITIONAL","confidence":0.7,"changed_mind":false,"agreements":["Simple"],"blocking_objections":["Backup check"]}` + "\n```",
					InputTokens:  50,
					OutputTokens: 30,
					CostUSD:      0.001,
				}
			}
			return providers.CompletionResult{
				Text:         "Rebuttal.\n```council-vote\n" + `{"stance":"Use WAL with nightly backup","vote":"AGREE","confidence":0.9,"changed_mind":true,"agreements":["WAL + backup"],"blocking_objections":[]}` + "\n```",
				InputTokens:  80,
				OutputTokens: 30,
				CostUSD:      0.001,
			}
		},
	}
	ts, _ := newTestServer(t, mock)
	defer ts.Close()

	body, _ := json.Marshal(map[string]any{
		"topic":       "SQLite WAL vs Postgres?",
		"models":      []string{"openrouter/mistralai/mistral-5-flash", "openrouter/z-ai/glm-5.3-flash"},
		"chair_model": "openrouter/mistralai/mistral-5-flash",
		"threshold":   1.0,
		"max_rounds":  4,
		"budget_usd":  0.50,
	})
	resp, err := http.Post(ts.URL+"/api/debates", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 201, got %d: %s", resp.StatusCode, b)
	}
	var created store.Debate
	_ = json.NewDecoder(resp.Body).Decode(&created)

	df := waitForStatus(t, ts.URL, created.ID, "completed")
	if df.Debate.StopReason != "consensus" {
		t.Fatalf("expected stop_reason=consensus, got %s", df.Debate.StopReason)
	}
	if df.Debate.CurrentRound != 2 || len(df.Turns) != 4 {
		t.Fatalf("expected 2 rounds & 4 turns, got R%d turns=%d", df.Debate.CurrentRound, len(df.Turns))
	}
	if !strings.Contains(df.Debate.ChairVerdict, "Use SQLite WAL") {
		t.Fatalf("unexpected chair verdict: %q", df.Debate.ChairVerdict)
	}

	expResp, err := http.Get(ts.URL + "/api/debates/" + created.ID + "/export.md")
	if err != nil {
		t.Fatal(err)
	}
	mdBytes, _ := io.ReadAll(expResp.Body)
	_ = expResp.Body.Close()
	if !strings.Contains(string(mdBytes), "# Chair Synthesis") {
		t.Fatalf("export.md missing Chair Synthesis")
	}

	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/debates/"+created.ID, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected delete 200, err=%v", err)
	}
}

func TestStepByStepPauseInterjectionAndBudgetStop(t *testing.T) {
	mock := &mockStreamer{
		perCall: func(model catalog.ModelSpec, sys, usr string) providers.CompletionResult {
			if strings.Contains(sys, "Council Chair") {
				return providers.CompletionResult{Text: "## Verdict\nStopped on cap.", CostUSD: 0.01}
			}
			return providers.CompletionResult{
				Text:    "Still disagree.\n```council-vote\n" + `{"stance":"Dissent","vote":"DISSENT","confidence":0.8,"changed_mind":false,"agreements":[],"blocking_objections":["Open crux"]}` + "\n```",
				CostUSD: 0.03,
			}
		},
	}
	ts, _ := newTestServer(t, mock)
	defer ts.Close()

	body, _ := json.Marshal(map[string]any{
		"topic":        "Test pause and budget",
		"models":       []string{"openrouter/mistralai/mistral-5-flash", "openrouter/z-ai/glm-5.3-flash"},
		"chair_model":  "openrouter/mistralai/mistral-5-flash",
		"step_by_step": true,
		"max_rounds":   5,
		"budget_usd":   0.10,
	})
	resp, _ := http.Post(ts.URL+"/api/debates", "application/json", bytes.NewReader(body))
	var created store.Debate
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()

	df := waitForStatus(t, ts.URL, created.ID, "paused")
	if df.Debate.CurrentRound != 1 {
		t.Fatalf("expected paused after round 1, got %d", df.Debate.CurrentRound)
	}

	nextBody, _ := json.Marshal(map[string]string{"interjection": "Focus on backup recovery time."})
	nResp, err := http.Post(ts.URL+"/api/debates/"+created.ID+"/next", "application/json", bytes.NewReader(nextBody))
	if err != nil || nResp.StatusCode != http.StatusOK {
		t.Fatalf("next failed: %v", err)
	}
	_ = nResp.Body.Close()

	done := waitForStatus(t, ts.URL, created.ID, "completed")
	if done.Debate.StopReason != "budget_cap" {
		t.Fatalf("expected budget_cap stop, got %s", done.Debate.StopReason)
	}
	if len(done.Interjections) != 1 || !strings.Contains(done.Interjections[0].Content, "backup recovery") {
		t.Fatalf("expected saved interjection, got %+v", done.Interjections)
	}
}

func TestCSRFContentTypeBoundsFaviconAndChairErrorExport(t *testing.T) {
	mock := &mockStreamer{
		perCall: func(model catalog.ModelSpec, sys, usr string) providers.CompletionResult {
			return providers.CompletionResult{
				Text: "Ok.\n```council-vote\n" + `{"stance":"Ok","vote":"AGREE","confidence":0.9,"changed_mind":false,"agreements":[],"blocking_objections":[]}` + "\n```",
			}
		},
	}
	ts, mgr := newTestServer(t, mock)
	defer ts.Close()

	// 1. Favicon served with image/svg+xml
	icoResp, err := http.Get(ts.URL + "/icon.svg")
	if err != nil {
		t.Fatal(err)
	}
	icoBody, _ := io.ReadAll(icoResp.Body)
	_ = icoResp.Body.Close()
	if icoResp.StatusCode != http.StatusOK || !strings.Contains(icoResp.Header.Get("Content-Type"), "image/svg+xml") || !strings.Contains(string(icoBody), "<svg") {
		t.Fatalf("unexpected /icon.svg response: status=%d ct=%q", icoResp.StatusCode, icoResp.Header.Get("Content-Type"))
	}

	// 2. CSRF rejection on ALL POST/DELETE routes (including dynamic Host spoofing)
	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/debates", `{"topic":"x","models":["openrouter/mistralai/mistral-5-flash","openrouter/z-ai/glm-5.3-flash"]}`},
		{http.MethodPost, "/api/debates/ccl_fake/pause", ""},
		{http.MethodPost, "/api/debates/ccl_fake/next", `{"interjection":"hi"}`},
		{http.MethodPost, "/api/debates/ccl_fake/synthesize", ""},
		{http.MethodPost, "/api/debates/ccl_fake/cancel", ""},
		{http.MethodDelete, "/api/debates/ccl_fake", ""},
	}
	for _, rt := range routes {
		for _, hdr := range []map[string]string{
			{"Sec-Fetch-Site": "cross-site"},
			{"Origin": "https://evil.example.com", "Host": "evil.example.com"},
			{"Origin": "http://council.example.com"},
			{"Origin": "https://council.example.com:8080"},
			{"Origin": "https://council.example.com/extra"},
			{"Origin": "https://user:pass@council.example.com"},
			{"Origin": "https://council.example.com?foo=1"},
			{"Origin": "https://council.example.com#frag"},
			{"Origin": "null"},
		} {
			req, _ := http.NewRequest(rt.method, ts.URL+rt.path, strings.NewReader(rt.body))
			if rt.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			for k, v := range hdr {
				if k == "Host" {
					req.Host = v
				} else {
					req.Header.Set(k, v)
				}
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s with %v expected 403, got %d", rt.method, rt.path, hdr, resp.StatusCode)
			}
		}
	}

	// Allowed Tailnet origin passes CSRF (even if debate ID is missing -> 404, not 403)
	okReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/debates/ccl_missing", nil)
	okReq.Header.Set("Origin", "https://council.example.com")
	okReq.Header.Set("Sec-Fetch-Site", "same-origin")
	okResp, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected allowed origin DELETE to pass CSRF (404), got %d", okResp.StatusCode)
	}

	// 3. Content-Type enforcement on JSON POST routes
	ctResp, err := http.Post(ts.URL+"/api/debates", "text/plain", strings.NewReader(`{"topic":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = ctResp.Body.Close()
	if ctResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain on /api/debates, got %d", ctResp.StatusCode)
	}
	nCtResp, err := http.Post(ts.URL+"/api/debates/ccl_missing/next", "text/plain", strings.NewReader(`{"interjection":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = nCtResp.Body.Close()
	if nCtResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain on /next, got %d", nCtResp.StatusCode)
	}
	nBadResp, err := http.Post(ts.URL+"/api/debates/ccl_missing/next", "application/json", strings.NewReader(`{invalid`))
	if err != nil {
		t.Fatal(err)
	}
	_ = nBadResp.Body.Close()
	if nBadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON on /next, got %d", nBadResp.StatusCode)
	}

	// 4. Bounds validation on budget_usd, threshold, and whitespace topic
	validModels := []string{"openrouter/mistralai/mistral-5-flash", "openrouter/z-ai/glm-5.3-flash"}
	badPayloads := []map[string]any{
		{"topic": "   \t\n  ", "models": validModels},
		{"topic": "Valid", "models": validModels, "budget_usd": 0},
		{"topic": "Valid", "models": validModels, "budget_usd": -1},
		{"topic": "Valid", "models": validModels, "budget_usd": 50.01},
		{"topic": "Valid", "models": validModels, "threshold": 0},
		{"topic": "Valid", "models": validModels, "threshold": -0.1},
		{"topic": "Valid", "models": validModels, "threshold": 1.01},
	}
	for _, p := range badPayloads {
		b, _ := json.Marshal(p)
		resp, err := http.Post(ts.URL+"/api/debates", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for payload %v, got %d", p, resp.StatusCode)
		}
	}

	// Direct Go API NaN/Inf checks + topic trimming
	for _, bad := range []engine.StartRequest{
		{Topic: "t", Models: validModels, BudgetUSD: math.NaN()},
		{Topic: "t", Models: validModels, BudgetUSD: math.Inf(1)},
		{Topic: "t", Models: validModels, BudgetUSD: 51},
		{Topic: "t", Models: validModels, Threshold: math.NaN()},
		{Topic: "t", Models: validModels, Threshold: math.Inf(-1)},
		{Topic: "t", Models: validModels, Threshold: 1.5},
	} {
		if _, err := mgr.Start(bad); err == nil {
			t.Fatalf("expected Start error for %+v", bad)
		}
	}
	d, err := mgr.Start(engine.StartRequest{
		Topic:     "  Trimmed topic  ",
		Models:    validModels,
		BudgetUSD: 0.50,
		Threshold: 0.75,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Topic != "Trimmed topic" {
		t.Fatalf("expected trimmed topic, got %q", d.Topic)
	}

	// 5. ExportMarkdown renders ChairError even when partial ChairVerdict exists
	md := store.ExportMarkdown(&store.DebateFull{
		Debate: store.Debate{
			Topic:        "Partial Chair",
			Status:       "completed",
			ChairModel:   validModels[0],
			Models:       validModels,
			ChairVerdict: "## Verdict\nPartial text.",
			ChairError:   "stream reset",
		},
	})
	if !strings.Contains(md, "stream reset") || !strings.Contains(md, "Partial text.") {
		t.Fatalf("expected ExportMarkdown to contain both chair_error and partial verdict, got:\n%s", md)
	}

	// 6. DNS-rebinding Host allowlist + security headers across all routes
	for _, p := range []string{"/health", "/api/debates", "/api/models"} {
		badReq, _ := http.NewRequest(http.MethodGet, ts.URL+p, nil)
		badReq.Host = "evil.example:8789"
		badResp, err := http.DefaultClient.Do(badReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s with evil Host expected 403, got %d", p, badResp.StatusCode)
		}
		if badResp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			badResp.Header.Get("X-Frame-Options") != "DENY" ||
			badResp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("missing security headers on 403 response for %s: %v", p, badResp.Header)
		}
	}
	hResp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK ||
		hResp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		hResp.Header.Get("X-Frame-Options") != "DENY" ||
		hResp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing security headers on /health: status=%d headers=%v", hResp.StatusCode, hResp.Header)
	}
}
