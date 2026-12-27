package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/samuel-adekunle/council/internal/catalog"
	"google.golang.org/genai"
	gaos_interactions "google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

var validOpenCodeAgentRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func resolveOpenRouterReferer() string {
	const fallback = "https://github.com/samuel-adekunle/council"
	raw := strings.TrimSpace(os.Getenv("COUNCIL_REFERER"))
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return fallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.User != nil {
		return fallback
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fallback
	}
	return u.String()
}

// CompletionResult captures normalized output, usage, cost, and latency from any backend.
type CompletionResult struct {
	Text            string
	InputTokens     int
	CachedTokens    int
	OutputTokens    int
	ReasoningTokens int
	CostUSD         float64
	LatencyMS       int64
	Error           string
}

// Streamer abstracts provider streaming so tests can inject deterministic mocks.
type Streamer interface {
	Stream(
		ctx context.Context,
		model catalog.ModelSpec,
		systemPrompt string,
		userPrompt string,
		maxTokens int,
		onDelta func(string),
	) (CompletionResult, error)
}

// Router dispatches completion requests to OpenRouter, Gemini API, OpenCode Go, OpenCode Zen, or vLLM.
type Router struct {
	Loader     *catalog.Loader
	HTTPClient *http.Client

	orKeyMu sync.Mutex
	orKey   string

	goKeyMu     sync.Mutex
	goKey       string
	goSessionID string

	cliMu  sync.Mutex
	cliSem chan struct{}
}

// NewRouter constructs a production provider router.
func NewRouter(loader *catalog.Loader) *Router {
	return &Router{
		Loader: loader,
		HTTPClient: &http.Client{
			Timeout: 200 * time.Second,
		},
		goSessionID: fmt.Sprintf("council-%d", time.Now().UnixNano()),
		cliSem:      make(chan struct{}, maxConcurrentOpenCodeCLI),
	}
}

func ptr[T any](v T) *T { return &v }

func resolveConfiguredSecret(envName, filePath string) string {
	if envName != "" {
		if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
			return val
		}
	}
	if filePath != "" {
		if b, err := os.ReadFile(filePath); err == nil {
			if val := strings.TrimSpace(string(b)); val != "" {
				return val
			}
		}
	}
	return ""
}

func (r *Router) getOpenRouterKey(ctx context.Context, model catalog.ModelSpec, forceRefresh bool) (string, error) {
	if configured := resolveConfiguredSecret(model.APIKeyEnv, model.APIKeyPath); configured != "" {
		return configured, nil
	}
	r.orKeyMu.Lock()
	defer r.orKeyMu.Unlock()
	if !forceRefresh && r.orKey != "" {
		return r.orKey, nil
	}
	if env := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); env != "" {
		r.orKey = env
		return r.orKey, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "opencode", "auth", "export")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("opencode auth export failed: %w", err)
	}
	key := extractOpenRouterKey(out)
	if key == "" {
		return "", fmt.Errorf("openrouter credentials not found in opencode auth export")
	}
	r.orKey = key
	return r.orKey, nil
}

func extractOpenRouterKey(raw []byte) string {
	var entries []struct {
		IntegrationID string          `json:"integrationID"`
		Value         json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IntegrationID != "openrouter" {
			continue
		}
		var strVal string
		if err := json.Unmarshal(e.Value, &strVal); err == nil && strings.TrimSpace(strVal) != "" {
			return strings.TrimSpace(strVal)
		}
		var objVal struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(e.Value, &objVal); err == nil && strings.TrimSpace(objVal.Key) != "" {
			return strings.TrimSpace(objVal.Key)
		}
	}
	return ""
}

func (r *Router) getOpenCodeGoKey(ctx context.Context, model catalog.ModelSpec, forceRefresh bool) (string, error) {
	if configured := resolveConfiguredSecret(model.APIKeyEnv, model.APIKeyPath); configured != "" {
		return configured, nil
	}
	if env := strings.TrimSpace(os.Getenv("OPENCODE_API_KEY")); env != "" {
		return env, nil
	}
	r.goKeyMu.Lock()
	defer r.goKeyMu.Unlock()
	if !forceRefresh && r.goKey != "" {
		return r.goKey, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "opencode", "auth", "export")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("opencode auth export failed for opencode-go: %w", err)
	}
	key := extractOpenCodeGoKey(out)
	if key == "" {
		return "", fmt.Errorf("opencode credentials not found in opencode auth export")
	}
	r.goKey = key
	return r.goKey, nil
}

func extractOpenCodeGoKey(raw []byte) string {
	var entries []struct {
		IntegrationID string          `json:"integrationID"`
		Value         json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IntegrationID != "opencode" && e.IntegrationID != "opencode-go" {
			continue
		}
		var strVal string
		if err := json.Unmarshal(e.Value, &strVal); err == nil && strings.TrimSpace(strVal) != "" {
			return strings.TrimSpace(strVal)
		}
		var objVal struct {
			Access string `json:"access"`
			Key    string `json:"key"`
		}
		if err := json.Unmarshal(e.Value, &objVal); err == nil {
			if strings.TrimSpace(objVal.Access) != "" {
				return strings.TrimSpace(objVal.Access)
			}
			if strings.TrimSpace(objVal.Key) != "" {
				return strings.TrimSpace(objVal.Key)
			}
		}
	}
	return ""
}

// Stream dispatches to the model's provider implementation.
func (r *Router) Stream(
	ctx context.Context,
	model catalog.ModelSpec,
	systemPrompt string,
	userPrompt string,
	maxTokens int,
	onDelta func(string),
) (CompletionResult, error) {
	if maxTokens <= 0 {
		maxTokens = 1600
	}
	start := time.Now()
	var res CompletionResult
	var err error
	switch model.Provider {
	case "openrouter":
		res, err = r.streamOpenRouter(ctx, model, systemPrompt, userPrompt, maxTokens, onDelta)
	case "gemini":
		res, err = r.streamGemini(ctx, model, systemPrompt, userPrompt, maxTokens, onDelta)
	case "opencode":
		res, err = r.streamOpenCodeCLI(ctx, model, systemPrompt, userPrompt, onDelta)
	case "opencode-go":
		res, err = r.streamOpenCodeGo(ctx, model, systemPrompt, userPrompt, maxTokens, onDelta)
	case "vllm":
		res, err = r.streamVLLM(ctx, model, systemPrompt, userPrompt, maxTokens, onDelta)
	default:
		err = fmt.Errorf("unsupported provider: %s", model.Provider)
	}
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Error = err.Error()
	}
	return res, err
}

func (r *Router) streamOpenRouter(
	ctx context.Context,
	model catalog.ModelSpec,
	systemPrompt, userPrompt string,
	maxTokens int,
	onDelta func(string),
) (CompletionResult, error) {
	key, err := r.getOpenRouterKey(ctx, model, false)
	if err != nil {
		return CompletionResult{}, err
	}
	res, status, err := r.streamOpenAICompat(ctx, model, model.BaseURL, key, openRouterExtraBody(model), systemPrompt, userPrompt, maxTokens, onDelta, true)
	if status == http.StatusUnauthorized {
		key2, kerr := r.getOpenRouterKey(ctx, model, true)
		if kerr == nil && key2 != key {
			res, _, err = r.streamOpenAICompat(ctx, model, model.BaseURL, key2, openRouterExtraBody(model), systemPrompt, userPrompt, maxTokens, onDelta, true)
		}
	}
	return res, err
}

func (r *Router) streamOpenCodeGo(
	ctx context.Context,
	model catalog.ModelSpec,
	systemPrompt, userPrompt string,
	maxTokens int,
	onDelta func(string),
) (CompletionResult, error) {
	baseURL := model.BaseURL
	if baseURL == "" {
		baseURL = catalog.DefaultOpenCodeGoBaseURL
	}
	key, err := r.getOpenCodeGoKey(ctx, model, false)
	if err != nil {
		return CompletionResult{}, err
	}
	maxTokens = openCodeGoMaxTokens(maxTokens)
	extraBody := openCodeGoExtraBody(model)
	res, status, err := r.streamOpenAICompat(ctx, model, baseURL, key, extraBody, systemPrompt, userPrompt, maxTokens, onDelta, true)
	if status == http.StatusUnauthorized {
		key2, kerr := r.getOpenCodeGoKey(ctx, model, true)
		if kerr == nil && key2 != key {
			res, _, err = r.streamOpenAICompat(ctx, model, baseURL, key2, extraBody, systemPrompt, userPrompt, maxTokens, onDelta, true)
		}
	}
	return res, err
}

func (r *Router) streamVLLM(
	ctx context.Context,
	model catalog.ModelSpec,
	systemPrompt, userPrompt string,
	maxTokens int,
	onDelta func(string),
) (CompletionResult, error) {
	apiKey := resolveConfiguredSecret(model.APIKeyEnv, model.APIKeyPath)
	res, _, err := r.streamOpenAICompat(ctx, model, model.BaseURL, apiKey, nil, systemPrompt, userPrompt, maxTokens, onDelta, false)
	res.CostUSD = 0
	return res, err
}

func (r *Router) streamOpenAICompat(
	ctx context.Context,
	model catalog.ModelSpec,
	baseURL string,
	apiKey string,
	extraBody map[string]any,
	systemPrompt, userPrompt string,
	maxTokens int,
	onDelta func(string),
	usePricing bool,
) (CompletionResult, int, error) {
	payload := make(map[string]any, len(extraBody)+5)
	for k, v := range extraBody {
		payload[k] = v
	}
	payload["model"] = model.UpstreamID
	payload["messages"] = []map[string]string{
		{"role": "system", "content": systemPrompt},
		{"role": "user", "content": userPrompt},
	}
	payload["stream"] = true
	payload["stream_options"] = map[string]any{"include_usage": true}
	payload["max_tokens"] = maxTokens
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return CompletionResult{}, 0, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	url := strings.TrimRight(baseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return CompletionResult{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if model.Provider == "openrouter" {
		req.Header.Set("HTTP-Referer", resolveOpenRouterReferer())
		req.Header.Set("X-Title", "Council")
	}
	if model.Provider == "opencode-go" {
		sessionID := r.goSessionID
		if sessionID == "" {
			sessionID = "council"
		}
		req.Header.Set("User-Agent", "council/1.0")
		req.Header.Set("x-opencode-session", sessionID)
	}

	resp, err := r.HTTPClient.Do(req)
	if err != nil {
		return CompletionResult{}, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return CompletionResult{}, resp.StatusCode, fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, model.Provider, strings.TrimSpace(string(errBody)))
	}

	var out strings.Builder
	var res CompletionResult
	costReported := false

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			res.Text = out.String()
			return res, resp.StatusCode, ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int      `json:"prompt_tokens"`
				CompletionTokens    int      `json:"completion_tokens"`
				Cost                *float64 `json:"cost"`
				PromptTokensDetails *struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
				CompletionTokensDetails *struct {
					ReasoningTokens int `json:"reasoning_tokens"`
				} `json:"completion_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			res.Text = out.String()
			return res, resp.StatusCode, fmt.Errorf("%s error: %s", model.Provider, chunk.Error.Message)
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			tok := chunk.Choices[0].Delta.Content
			out.WriteString(tok)
			if onDelta != nil {
				onDelta(tok)
			}
		}
		if chunk.Usage != nil {
			cached := 0
			if chunk.Usage.PromptTokensDetails != nil {
				cached = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			fresh := chunk.Usage.PromptTokens - cached
			if fresh < 0 {
				fresh = 0
			}
			res.InputTokens = fresh
			res.CachedTokens = cached
			res.OutputTokens = chunk.Usage.CompletionTokens
			if chunk.Usage.CompletionTokensDetails != nil {
				res.ReasoningTokens = chunk.Usage.CompletionTokensDetails.ReasoningTokens
			}
			if chunk.Usage.Cost != nil && model.Provider != "opencode-go" {
				res.CostUSD = *chunk.Usage.Cost
				costReported = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		res.Text = out.String()
		return res, resp.StatusCode, err
	}
	res.Text = out.String()
	if usePricing && !costReported {
		res.CostUSD = r.Loader.EstimateCostUSD(model.ID, res.InputTokens, res.CachedTokens, res.OutputTokens)
	}
	return res, resp.StatusCode, nil
}

func (r *Router) streamGemini(
	ctx context.Context,
	model catalog.ModelSpec,
	systemPrompt, userPrompt string,
	maxTokens int,
	onDelta func(string),
) (CompletionResult, error) {
	apiKey, err := r.Loader.ReadGeminiKey()
	if err != nil {
		return CompletionResult{}, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()

	client, err := genai.NewClient(reqCtx, &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		return CompletionResult{}, fmt.Errorf("init genai client: %w", err)
	}

	// Never pass Temperature/TopP/TopK on Gemini 4 models.
	body := operations.NewCreateInteractionRequestBody(gaos_interactions.CreateModelInteraction{
		Model:             gaos_interactions.Model(model.UpstreamID),
		Input:             ptr(gaos_interactions.NewInteractionsInput(userPrompt)),
		SystemInstruction: ptr(systemPrompt),
		Store:             ptr(false),
		Stream:            ptr(true),
		GenerationConfig: &gaos_interactions.GenerationConfig{
			MaxOutputTokens: ptr(geminiMaxOutputTokens(maxTokens)),
			ThinkingLevel:   geminiThinkingLevel(model.UpstreamID),
		},
	})

	resp, err := client.Interactions.Create(reqCtx, operations.CreateInteractionRequest{Body: body})
	if err != nil {
		return CompletionResult{}, fmt.Errorf("gemini interactions error: %w", err)
	}
	stream := resp.GetInteractionSSEStreamEvent()
	if stream == nil {
		return CompletionResult{}, fmt.Errorf("gemini response was not an SSE stream")
	}
	defer stream.Close()

	var out strings.Builder
	var res CompletionResult

	for stream.Next() {
		if ctx.Err() != nil {
			res.Text = out.String()
			return res, ctx.Err()
		}
		ev := stream.Value()
		if ev == nil {
			continue
		}
		if errEv := ev.GetDataError(); errEv != nil {
			msg := "gemini stream error"
			if e := errEv.GetError(); e != nil && e.Message != nil && *e.Message != "" {
				msg = *e.Message
			}
			res.Text = out.String()
			return res, fmt.Errorf("%s", msg)
		}
		if sd := ev.GetDataStepDelta(); sd != nil {
			if td := sd.GetDeltaText(); td != nil {
				txt := td.GetText()
				if txt != "" {
					out.WriteString(txt)
					if onDelta != nil {
						onDelta(txt)
					}
				}
			}
		}
		if done := ev.GetDataInteractionCompleted(); done != nil {
			ix := done.GetInteraction()
			u := ix.GetUsage()
			if u != nil {
				inTok := 0
				cached := 0
				outTok := 0
				thought := 0
				if u.TotalInputTokens != nil {
					inTok = *u.TotalInputTokens
				}
				if u.TotalCachedTokens != nil {
					cached = *u.TotalCachedTokens
				}
				if u.TotalOutputTokens != nil {
					outTok = *u.TotalOutputTokens
				}
				if u.TotalThoughtTokens != nil {
					thought = *u.TotalThoughtTokens
				}
				fresh := inTok - cached
				if fresh < 0 {
					fresh = 0
				}
				res.InputTokens = fresh
				res.CachedTokens = cached
				res.OutputTokens = outTok + thought
				res.ReasoningTokens = thought
			}
		}
	}
	if err := stream.Err(); err != nil {
		res.Text = out.String()
		return res, err
	}
	res.Text = out.String()
	res.CostUSD = r.Loader.EstimateCostUSD(model.ID, res.InputTokens, res.CachedTokens, res.OutputTokens)
	return res, nil
}

const (
	maxOpenCodeArgBytes      = 120 * 1024
	maxConcurrentOpenCodeCLI = 2
)

const geminiThinkingHeadroomTokens = 8192
const openCodeGoThinkingHeadroomTokens = 8192

var defaultOpenCodeGoBody = map[string]map[string]any{
	"deepseek-v4.1-flash": {"reasoning_effort": "high"},
	"hy4-flash":           {"reasoning_effort": "none"},
	"kimi-k3.2-flash":     {"reasoning_effort": "high"},
	"minimax-m4":          {"reasoning_effort": "xhigh"},
}

var defaultOpenRouterBody = map[string]map[string]any{
	"anthropic/claude-sonnet-5.6": {"reasoning": map[string]any{"effort": "xhigh"}},
}

var defaultGeminiThinkingLevels = map[string]string{
	"gemini-4-neon": "high",
	"gemini-helium": "high",
}

func mergeDefaultBody(defaults, overrides map[string]any) map[string]any {
	if len(defaults) == 0 {
		return overrides
	}
	merged := make(map[string]any, len(defaults)+len(overrides))
	for k, v := range defaults {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	return merged
}

func openCodeGoExtraBody(model catalog.ModelSpec) map[string]any {
	return mergeDefaultBody(defaultOpenCodeGoBody[model.UpstreamID], model.ExtraBody)
}

func openRouterExtraBody(model catalog.ModelSpec) map[string]any {
	return mergeDefaultBody(defaultOpenRouterBody[model.UpstreamID], model.ExtraBody)
}

func geminiThinkingLevel(upstreamID string) *gaos_interactions.ThinkingLevel {
	level, ok := defaultGeminiThinkingLevels[upstreamID]
	if !ok {
		return nil
	}
	value := gaos_interactions.ThinkingLevel(level)
	return &value
}

func geminiMaxOutputTokens(maxTokens int) int {
	if maxTokens <= 0 {
		maxTokens = 1600
	}
	return maxTokens + geminiThinkingHeadroomTokens
}

func openCodeGoMaxTokens(maxTokens int) int {
	if maxTokens <= 0 {
		maxTokens = 1600
	}
	return maxTokens + openCodeGoThinkingHeadroomTokens
}

func (r *Router) acquireOpenCodeSlot(ctx context.Context) (func(), error) {
	r.cliMu.Lock()
	if r.cliSem == nil {
		r.cliSem = make(chan struct{}, maxConcurrentOpenCodeCLI)
	}
	sem := r.cliSem
	r.cliMu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *Router) streamOpenCodeZen(
	ctx context.Context,
	model catalog.ModelSpec,
	systemPrompt, userPrompt string,
	onDelta func(string),
) (CompletionResult, error) {
	return r.streamOpenCodeCLI(ctx, model, systemPrompt, userPrompt, onDelta)
}

func (r *Router) streamOpenCodeCLI(
	ctx context.Context,
	model catalog.ModelSpec,
	systemPrompt, userPrompt string,
	onDelta func(string),
) (CompletionResult, error) {
	combined := systemPrompt + "\n\n" + userPrompt
	if len(combined) > maxOpenCodeArgBytes {
		return CompletionResult{}, fmt.Errorf(
			"%s prompt exceeds %d byte argument limit (got %d bytes); shorten context or use a direct API model",
			model.Provider,
			maxOpenCodeArgBytes,
			len(combined),
		)
	}

	agent := strings.TrimSpace(os.Getenv("COUNCIL_OPENCODE_AGENT"))
	if agent == "" {
		agent = "council"
	}
	if !validOpenCodeAgentRe.MatchString(agent) {
		return CompletionResult{}, fmt.Errorf("invalid COUNCIL_OPENCODE_AGENT %q", agent)
	}

	release, err := r.acquireOpenCodeSlot(ctx)
	if err != nil {
		return CompletionResult{}, fmt.Errorf("wait for %s slot: %w", model.Provider, err)
	}
	defer release()

	reqCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		reqCtx,
		"opencode", "run",
		"--archived",
		"--agent", agent,
		"--format", "json",
		"--model", model.ID,
		"--auto",
		"--",
		combined,
	)
	cmd.Dir = "/tmp"
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return CompletionResult{}, err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return CompletionResult{}, fmt.Errorf("start opencode: %w", err)
	}

	var out strings.Builder
	var res CompletionResult

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev struct {
			Type string `json:"type"`
			Part struct {
				Text   string `json:"text"`
				Tokens struct {
					Input     int `json:"input"`
					Output    int `json:"output"`
					Reasoning int `json:"reasoning"`
					Cache     struct {
						Read  int `json:"read"`
						Write int `json:"write"`
					} `json:"cache"`
				} `json:"tokens"`
			} `json:"part"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "text":
			if ev.Part.Text != "" {
				out.WriteString(ev.Part.Text)
				if onDelta != nil {
					onDelta(ev.Part.Text)
				}
			}
		case "step_finish":
			res.InputTokens += ev.Part.Tokens.Input + ev.Part.Tokens.Cache.Write
			res.OutputTokens += ev.Part.Tokens.Output + ev.Part.Tokens.Reasoning
			res.ReasoningTokens += ev.Part.Tokens.Reasoning
			res.CachedTokens += ev.Part.Tokens.Cache.Read
		case "error":
			if ev.Error != nil && ev.Error.Message != "" {
				res.Error = ev.Error.Message
			}
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	res.Text = out.String()
	res.CostUSD = 0
	if scanErr != nil {
		return res, fmt.Errorf("%s stream read failed: %w", model.Provider, scanErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		return res, fmt.Errorf("%s failed: %s", model.Provider, msg)
	}
	if res.Error != "" {
		return res, fmt.Errorf("%s error: %s", model.Provider, res.Error)
	}
	return res, nil
}
