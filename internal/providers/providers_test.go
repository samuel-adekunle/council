package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuel-adekunle/council/internal/catalog"
)

func TestStreamOpenAICompatExtraBodyCannotOverrideCoreFields(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	router := NewRouter(&catalog.Loader{PricingPath: filepath.Join(t.TempDir(), "missing.json")})
	model := catalog.ModelSpec{
		ID:         "openrouter/openai/gpt-6.1-terra",
		Provider:   "openrouter",
		UpstreamID: "openai/gpt-6.1-terra",
		BaseURL:    srv.URL,
	}
	extra := map[string]any{
		"model":      "hijacked/model",
		"stream":     false,
		"max_tokens": 1,
		"provider":   map[string]any{"zdr": true, "only": []string{"azure"}},
	}

	res, status, err := router.streamOpenAICompat(
		context.Background(),
		model,
		srv.URL,
		"test-key",
		extra,
		"sys",
		"usr",
		1234,
		nil,
		false,
	)
	if err != nil || status != http.StatusOK || res.Text != "hi" {
		t.Fatalf("unexpected result: res=%+v status=%d err=%v", res, status, err)
	}
	if captured["model"] != "openai/gpt-6.1-terra" {
		t.Fatalf("extraBody overrode model: %v", captured["model"])
	}
	if captured["stream"] != true {
		t.Fatalf("extraBody overrode stream: %v", captured["stream"])
	}
	if captured["max_tokens"] != float64(1234) {
		t.Fatalf("extraBody overrode max_tokens: %v", captured["max_tokens"])
	}
	prov, _ := captured["provider"].(map[string]any)
	if prov["zdr"] != true {
		t.Fatalf("provider.zdr not preserved: %+v", captured["provider"])
	}
}

func TestStreamOpenCodeZenArgLimitAndMultiStepAndPartialErrors(t *testing.T) {
	router := NewRouter(&catalog.Loader{})
	model := catalog.ModelSpec{ID: "opencode/deepseek-v4.1-flash-free", Provider: "opencode"}

	// 1. Prompt exceeding arg limit fails cleanly before exec.
	oversized := strings.Repeat("a", maxOpenCodeArgBytes+10)
	_, err := router.streamOpenCodeZen(context.Background(), model, "sys", oversized, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected arg limit error, got %v", err)
	}

	// 2. Fake opencode binary verifying multi-step accumulation (+= and reasoning in OutputTokens).
	binDir := t.TempDir()
	script := filepath.Join(binDir, "opencode")
	writeFake := func(body string) {
		if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	writeFake(`
cat <<'EOF'
{"type":"text","part":{"text":"part1 "}}
{"type":"step_finish","part":{"tokens":{"input":10,"output":20,"reasoning":5,"cache":{"read":100,"write":4}}}}
{"type":"text","part":{"text":"part2"}}
{"type":"step_finish","part":{"tokens":{"input":15,"output":25,"reasoning":7,"cache":{"read":200,"write":6}}}}
EOF
`)
	res, err := router.streamOpenCodeZen(context.Background(), model, "sys", "usr", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Text != "part1 part2" {
		t.Fatalf("unexpected text: %q", res.Text)
	}
	if res.InputTokens != 35 || res.CachedTokens != 300 || res.ReasoningTokens != 12 || res.OutputTokens != 57 {
		t.Fatalf("unexpected accumulated tokens: %+v", res)
	}
	if res.CostUSD != 0 {
		t.Fatalf("expected Zen CLI cost 0, got %v", res.CostUSD)
	}

	// 3. Partial text + non-zero exit must still return error.
	writeFake(`
echo '{"type":"text","part":{"text":"partial"}}'
echo 'boom' >&2
exit 2
`)
	res, err = router.streamOpenCodeZen(context.Background(), model, "sys", "usr", nil)
	if err == nil || !strings.Contains(err.Error(), "boom") || res.Text != "partial" {
		t.Fatalf("expected partial text + error, got res=%+v err=%v", res, err)
	}

	// 4. Partial text + JSON error event must still return error.
	writeFake(`
echo '{"type":"text","part":{"text":"partial"}}'
echo '{"type":"error","error":{"message":"rate limited"}}'
`)
	res, err = router.streamOpenCodeZen(context.Background(), model, "sys", "usr", nil)
	if err == nil || !strings.Contains(err.Error(), "rate limited") || res.Text != "partial" {
		t.Fatalf("expected partial text + JSON error, got res=%+v err=%v", res, err)
	}

	// 5. Default agent is "council", "--" precedes prompt, and invalid agent is rejected.
	argsFile := filepath.Join(binDir, "args.txt")
	writeFake(`printf '%s\n' "$@" > "` + argsFile + `"
echo '{"type":"text","part":{"text":"ok"}}'`)
	t.Setenv("COUNCIL_OPENCODE_AGENT", "")
	if _, err := router.streamOpenCodeZen(context.Background(), model, "-leading-flag", "usr", nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	argsRaw, _ := os.ReadFile(argsFile)
	argsText := string(argsRaw)
	if !strings.Contains(argsText, "--agent\ncouncil\n") {
		t.Fatalf("expected default agent council, got:\n%s", argsText)
	}
	if !strings.Contains(argsText, "--auto\n--\n-leading-flag") {
		t.Fatalf("expected -- separator before prompt, got:\n%s", argsText)
	}
	t.Setenv("COUNCIL_OPENCODE_AGENT", "--bad-flag")
	if _, err := router.streamOpenCodeZen(context.Background(), model, "sys", "usr", nil); err == nil {
		t.Fatalf("expected invalid COUNCIL_OPENCODE_AGENT to fail")
	}
}

func TestCouncilReasoningDefaultsAreOneBelowMax(t *testing.T) {
	wantGo := map[string]string{
		"deepseek-v4.1-flash": "high",
		"hy4-flash":           "none",
		"kimi-k3.2-flash":     "high",
		"minimax-m4":          "xhigh",
	}
	for upstreamID, want := range wantGo {
		if got := openCodeGoExtraBody(catalog.ModelSpec{UpstreamID: upstreamID})["reasoning_effort"]; got != want {
			t.Fatalf("%s reasoning_effort got %v want %s", upstreamID, got, want)
		}
	}
	override := catalog.ModelSpec{
		UpstreamID: "minimax-m4",
		ExtraBody:  map[string]any{"reasoning_effort": "medium"},
	}
	if got := openCodeGoExtraBody(override)["reasoning_effort"]; got != "medium" {
		t.Fatalf("explicit Go body override got %v", got)
	}

	sonnet := openRouterExtraBody(catalog.ModelSpec{UpstreamID: "anthropic/claude-sonnet-5.6"})
	reasoning, _ := sonnet["reasoning"].(map[string]any)
	if reasoning["effort"] != "xhigh" {
		t.Fatalf("unexpected Sonnet reasoning body: %+v", sonnet)
	}
	for _, upstreamID := range []string{"gemini-4-neon", "gemini-helium"} {
		level := geminiThinkingLevel(upstreamID)
		if level == nil || string(*level) != "high" {
			t.Fatalf("%s thinking level got %v", upstreamID, level)
		}
	}
	if geminiThinkingLevel("unknown") != nil {
		t.Fatal("expected no default thinking level for unknown Gemini model")
	}
}

func TestStreamOpenCodeGoDirectHTTPAndCredentials(t *testing.T) {
	var captured map[string]any
	var gotAuth, gotSession, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotSession = r.Header.Get("x-opencode-session")
		gotUA = r.Header.Get("User-Agent")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":30,\"cost\":0,\"prompt_tokens_details\":{\"cached_tokens\":20}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	t.Setenv("TEST_GO_KEY", "go-secret")
	router := NewRouter(&catalog.Loader{PricingPath: filepath.Join(t.TempDir(), "missing.json")})
	model := catalog.ModelSpec{
		ID:         "opencode-go/deepseek-v4.1-flash",
		Provider:   "opencode-go",
		UpstreamID: "deepseek-v4.1-flash",
		BaseURL:    srv.URL,
		APIKeyEnv:  "TEST_GO_KEY",
	}

	res, err := router.Stream(context.Background(), model, "sys", "usr", 1000, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Text != "hi" || res.InputTokens != 80 || res.CachedTokens != 20 || res.OutputTokens != 30 {
		t.Fatalf("unexpected result: %+v", res)
	}
	want := (80*0.15 + 20*0.003 + 30*0.6) / 1_000_000.0
	if res.CostUSD < want-1e-9 || res.CostUSD > want+1e-9 {
		t.Fatalf("expected Go list-rate cost %v, got %v", want, res.CostUSD)
	}
	if gotAuth != "Bearer go-secret" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if gotSession == "" || gotSession == "council" {
		t.Fatalf("expected generated session id, got %q", gotSession)
	}
	if gotUA != "council/1.0" {
		t.Fatalf("unexpected user agent: %q", gotUA)
	}
	if captured["model"] != "deepseek-v4.1-flash" || captured["stream"] != true || captured["max_tokens"] != float64(openCodeGoMaxTokens(1000)) {
		t.Fatalf("unexpected request body: %+v", captured)
	}

	export := []byte(`[{"integrationID":"openrouter","value":{"key":"or-key"}},{"integrationID":"opencode","value":{"access":"oauth-access","refresh":"r"}}]`)
	if got := extractOpenCodeGoKey(export); got != "oauth-access" {
		t.Fatalf("expected oauth access token, got %q", got)
	}
}

func TestAcquireOpenCodeSlotCapsConcurrency(t *testing.T) {
	router := NewRouter(&catalog.Loader{})
	release1, err := router.acquireOpenCodeSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release2, err := router.acquireOpenCodeSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := router.acquireOpenCodeSlot(ctx); err == nil {
		t.Fatal("expected third slot acquisition to block until release")
	}
	release1()
	release2()
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	release3, err := router.acquireOpenCodeSlot(ctx2)
	if err != nil {
		t.Fatalf("expected slot after release, got %v", err)
	}
	release3()
}

func TestGeminiMaxOutputTokensAddsThinkingHeadroom(t *testing.T) {
	if got := geminiMaxOutputTokens(4000); got != 4000+geminiThinkingHeadroomTokens {
		t.Fatalf("unexpected panelist Gemini max output tokens: %d", got)
	}
	if got := geminiMaxOutputTokens(3000); got != 3000+geminiThinkingHeadroomTokens {
		t.Fatalf("unexpected chair Gemini max output tokens: %d", got)
	}
	if got := geminiMaxOutputTokens(0); got != 1600+geminiThinkingHeadroomTokens {
		t.Fatalf("unexpected default Gemini max output tokens: %d", got)
	}
}

func TestRefererRejectsUserinfoAndSecretRefs(t *testing.T) {
	t.Setenv("COUNCIL_REFERER", "https://user:pass@evil.example.com/")
	if got := resolveOpenRouterReferer(); got != "https://github.com/samuel-adekunle/council" {
		t.Fatalf("expected fallback for referer with userinfo, got %q", got)
	}
	t.Setenv("COUNCIL_REFERER", "https://council.example.com")
	if got := resolveOpenRouterReferer(); got != "https://council.example.com" {
		t.Fatalf("expected valid referer preserved, got %q", got)
	}

	keyFile := filepath.Join(t.TempDir(), "or.key")
	if err := os.WriteFile(keyFile, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_CUSTOM_KEY", "env-secret")
	router := NewRouter(&catalog.Loader{})
	if got, err := router.getOpenRouterKey(context.Background(), catalog.ModelSpec{APIKeyEnv: "TEST_CUSTOM_KEY"}, false); err != nil || got != "env-secret" {
		t.Fatalf("expected env-secret, got %q err=%v", got, err)
	}
	if got, err := router.getOpenRouterKey(context.Background(), catalog.ModelSpec{APIKeyPath: keyFile}, false); err != nil || got != "file-secret" {
		t.Fatalf("expected file-secret, got %q err=%v", got, err)
	}

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	if _, err := router.streamVLLM(context.Background(), catalog.ModelSpec{
		ID:         "vllm/test",
		Provider:   "vllm",
		UpstreamID: "test",
		BaseURL:    srv.URL,
		APIKeyEnv:  "TEST_CUSTOM_KEY",
	}, "s", "u", 32, nil); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer env-secret" {
		t.Fatalf("expected Bearer env-secret on vLLM request, got %q", gotAuth)
	}
}
