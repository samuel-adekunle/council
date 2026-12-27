package catalog

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed default_pricing.json
var embeddedDefaultPricingJSON []byte

var validEnvVarRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

const (
	DefaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	DefaultOpenCodeGoBaseURL = "https://opencode.ai/inference/go/openai/v1"
)

// ModelSpec describes a selectable LLM panelist or chair.
type ModelSpec struct {
	ID            string         `json:"id"`
	Provider      string         `json:"provider"` // openrouter | opencode-go | opencode | vllm | gemini
	UpstreamID    string         `json:"upstream_id"`
	Label         string         `json:"label"`
	Vendor        string         `json:"vendor"`
	Privacy       string         `json:"privacy"` // strict-zdr | zen-zdr | 55d-log | self-hosted
	PrivacyNote   string         `json:"privacy_note,omitempty"`
	InputPer1M    float64        `json:"input_per_1m"`
	CachedPer1M   float64        `json:"cached_per_1m"`
	OutputPer1M   float64        `json:"output_per_1m"`
	Online        bool           `json:"online"`
	BaseURL       string         `json:"-"`
	APIKeyPath    string         `json:"-"`
	APIKeyEnv     string         `json:"-"`
	ExtraBody     map[string]any `json:"-"`
	AzurePinned   bool           `json:"azure_pinned,omitempty"`
	PricingFamily string         `json:"-"`
}

// Preset is a one-click council roster.
type Preset struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Models      []string `json:"models"`
	ChairModel  string   `json:"chair_model"`
}

// CatalogResponse is returned by GET /api/models.
type CatalogResponse struct {
	Models  []ModelSpec `json:"models"`
	Presets []Preset    `json:"presets"`
}

type pricingScheduleEntry struct {
	EffectiveFrom string                `json:"effective_from"`
	FreshIn       float64               `json:"fresh_in"`
	CacheRead     float64               `json:"cache_read"`
	Output        float64               `json:"output"`
	Over200k      *pricingScheduleEntry `json:"over_200k,omitempty"`
}

type pricingModelDef struct {
	Label    string                 `json:"label"`
	Schedule []pricingScheduleEntry `json:"schedule"`
}

type pricingFile struct {
	Exact  map[string]json.RawMessage `json:"exact"`
	Models map[string]pricingModelDef `json:"models"`
}

// Loader dynamically loads models from opencode.jsonc, pricing.json, and Gemini API credentials.
type Loader struct {
	OpenCodeConfigPath string
	openCodeExplicit   bool
	PricingPath        string
	pricingExplicit    bool
	pricingWarnOnce    sync.Once
	GeminiKeyPath      string

	probeMu       sync.Mutex
	probeCache    map[string]probeResult
	probeClient   *http.Client
	probeInterval time.Duration

	pricingMu           sync.Mutex
	pricingCachePath    string
	pricingCacheModTime time.Time
	pricingCacheSize    int64
	pricingCache        *pricingFile
}

type probeResult struct {
	online    bool
	checkedAt time.Time
}

// NewDefaultLoader constructs a loader pointing at the host's canonical config paths.
func NewDefaultLoader() *Loader {
	home, _ := os.UserHomeDir()
	pricingPath := strings.TrimSpace(os.Getenv("COUNCIL_PRICING_PATH"))
	pricingExplicit := pricingPath != ""
	if !pricingExplicit {
		pricingPath = "./pricing.json"
	}
	openCodePath := strings.TrimSpace(os.Getenv("COUNCIL_OPENCODE_CONFIG"))
	openCodeExplicit := openCodePath != ""
	if !openCodeExplicit {
		openCodePath = filepath.Join(home, ".config", "opencode", "opencode.jsonc")
	}
	return &Loader{
		OpenCodeConfigPath: openCodePath,
		openCodeExplicit:   openCodeExplicit,
		PricingPath:        pricingPath,
		pricingExplicit:    pricingExplicit,
		GeminiKeyPath:      filepath.Join(home, ".config", "gemini", "api-key"),
		probeCache:         make(map[string]probeResult),
		probeClient:        &http.Client{Timeout: 1500 * time.Millisecond},
		probeInterval:      15 * time.Second,
	}
}

type openCodeConfig struct {
	Providers map[string]openCodeProvider `json:"providers"`
}

type openCodeProvider struct {
	Settings struct {
		BaseURL string `json:"baseURL"`
		APIKey  string `json:"apiKey"`
	} `json:"settings"`
	Body   map[string]any           `json:"body"`
	Models map[string]openCodeModel `json:"models"`
}

type openCodeModel struct {
	Name     string         `json:"name"`
	Disabled bool           `json:"disabled"`
	Body     map[string]any `json:"body"`
}

// StripJSONC removes // and /* */ comments and trailing commas outside JSON strings.
func StripJSONC(input []byte) []byte {
	noComments := make([]byte, 0, len(input))
	inString := false
	escaped := false
	n := len(input)

	for i := 0; i < n; i++ {
		c := input[i]
		if inString {
			noComments = append(noComments, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			noComments = append(noComments, c)
			continue
		}
		if c == '/' && i+1 < n && input[i+1] == '/' {
			i += 2
			for i < n && input[i] != '\n' {
				i++
			}
			if i < n {
				noComments = append(noComments, '\n')
			}
			continue
		}
		if c == '/' && i+1 < n && input[i+1] == '*' {
			i += 2
			for i+1 < n && !(input[i] == '*' && input[i+1] == '/') {
				if input[i] == '\n' {
					noComments = append(noComments, '\n')
				}
				i++
			}
			i++
			continue
		}
		noComments = append(noComments, c)
	}

	out := make([]byte, 0, len(noComments))
	inString = false
	escaped = false
	m := len(noComments)
	for i := 0; i < m; i++ {
		c := noComments[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < m && (noComments[j] == ' ' || noComments[j] == '\t' || noComments[j] == '\r' || noComments[j] == '\n') {
				j++
			}
			if j < m && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func deepMerge(base, override map[string]any) map[string]any {
	res := make(map[string]any, len(base)+len(override))
	for k, v := range base {
		res[k] = cloneValue(v)
	}
	for k, v := range override {
		if existingMap, ok := res[k].(map[string]any); ok {
			if overMap, ok2 := v.(map[string]any); ok2 {
				res[k] = deepMerge(existingMap, overMap)
				continue
			}
		}
		res[k] = cloneValue(v)
	}
	return res
}

func cloneValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(t))
		for k, val := range t {
			cp[k] = cloneValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(t))
		for i, val := range t {
			cp[i] = cloneValue(val)
		}
		return cp
	default:
		return v
	}
}

func hasAzurePin(extra map[string]any) bool {
	if extra == nil {
		return false
	}
	prov, ok := extra["provider"].(map[string]any)
	if !ok {
		return false
	}
	only, ok := prov["only"].([]any)
	if !ok {
		return false
	}
	for _, item := range only {
		if s, ok := item.(string); ok && strings.EqualFold(s, "azure") {
			return true
		}
	}
	return false
}

func parseSecretRef(s string) (path string, envName string) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "{file:") && strings.HasSuffix(s, "}") {
		p := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "{file:"), "}"))
		return p, ""
	}
	if strings.HasPrefix(s, "{env:") && strings.HasSuffix(s, "}") {
		name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "{env:"), "}"))
		if validEnvVarRe.MatchString(name) {
			return "", name
		}
	}
	return "", ""
}

func parseEmbeddedDefaultPricing() *pricingFile {
	var pf pricingFile
	if err := json.Unmarshal(embeddedDefaultPricingJSON, &pf); err != nil {
		return &pricingFile{
			Exact:  map[string]json.RawMessage{},
			Models: map[string]pricingModelDef{},
		}
	}
	if pf.Exact == nil {
		pf.Exact = map[string]json.RawMessage{}
	}
	if pf.Models == nil {
		pf.Models = map[string]pricingModelDef{}
	}
	return &pf
}

func (l *Loader) loadPricing() (*pricingFile, error) {
	info, err := os.Stat(l.PricingPath)
	if err != nil {
		l.pricingMu.Lock()
		if l.pricingCachePath == l.PricingPath {
			l.pricingCache = nil
			l.pricingCachePath = ""
		}
		l.pricingMu.Unlock()
		if l.pricingExplicit {
			return nil, fmt.Errorf("read pricing file %q: %w", l.PricingPath, err)
		}
		if errors.Is(err, os.ErrNotExist) {
			l.pricingWarnOnce.Do(func() {
				fmt.Fprintf(os.Stderr, "catalog: warning: default pricing file %q not found; using embedded fallback rates (set COUNCIL_PRICING_PATH to override)\n", l.PricingPath)
			})
		} else {
			fmt.Fprintf(os.Stderr, "catalog: warning: failed to read pricing file %q: %v; using embedded fallback rates\n", l.PricingPath, err)
		}
		return parseEmbeddedDefaultPricing(), nil
	}

	l.pricingMu.Lock()
	if l.pricingCache != nil &&
		l.pricingCachePath == l.PricingPath &&
		l.pricingCacheModTime.Equal(info.ModTime()) &&
		l.pricingCacheSize == info.Size() {
		cached := l.pricingCache
		l.pricingMu.Unlock()
		return cached, nil
	}
	l.pricingMu.Unlock()

	data, err := os.ReadFile(l.PricingPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "catalog: warning: failed to read pricing file %q: %v; model prices will default to $0\n", l.PricingPath, err)
		return &pricingFile{
			Exact:  map[string]json.RawMessage{},
			Models: map[string]pricingModelDef{},
		}, nil
	}
	var pf pricingFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return nil, fmt.Errorf("parse pricing.json: %w", err)
	}
	if pf.Exact == nil {
		pf.Exact = map[string]json.RawMessage{}
	}
	if pf.Models == nil {
		pf.Models = map[string]pricingModelDef{}
	}

	l.pricingMu.Lock()
	l.pricingCache = &pf
	l.pricingCachePath = l.PricingPath
	l.pricingCacheModTime = info.ModTime()
	l.pricingCacheSize = info.Size()
	l.pricingMu.Unlock()
	return &pf, nil
}

func resolvePricingFamily(pf *pricingFile, modelID string, dayISO string) string {
	if pf == nil || modelID == "" {
		return ""
	}
	candidates := []string{modelID}
	if idx := strings.IndexByte(modelID, '/'); idx >= 0 && idx+1 < len(modelID) {
		candidates = append(candidates, modelID[idx+1:])
	}
	for _, cand := range candidates {
		if raw, ok := pf.Exact[cand]; ok {
			var strTarget string
			if err := json.Unmarshal(raw, &strTarget); err == nil && strTarget != "" {
				if _, exists := pf.Models[strTarget]; exists {
					return strTarget
				}
			}
			var arr []struct {
				EffectiveFrom string `json:"effective_from"`
				Family        string `json:"family"`
			}
			if err := json.Unmarshal(raw, &arr); err == nil && len(arr) > 0 {
				chosen := arr[0].Family
				earliestDate := arr[0].EffectiveFrom
				hasMatch := false
				bestDate := ""
				for _, e := range arr {
					if e.EffectiveFrom <= dayISO {
						if !hasMatch || e.EffectiveFrom >= bestDate {
							chosen = e.Family
							bestDate = e.EffectiveFrom
							hasMatch = true
						}
					} else if !hasMatch && e.EffectiveFrom < earliestDate {
						chosen = e.Family
						earliestDate = e.EffectiveFrom
					}
				}
				if _, exists := pf.Models[chosen]; exists {
					return chosen
				}
			}
		}
	}
	// Longest prefix match.
	keys := make([]string, 0, len(pf.Models))
	for k := range pf.Models {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, cand := range candidates {
		for _, k := range keys {
			if strings.HasSuffix(k, "/") {
				if strings.HasPrefix(cand, k) && len(cand) > len(k) {
					return k
				}
			} else if cand == k || strings.HasPrefix(cand, k+"-") {
				return k
			}
		}
	}
	return ""
}

func activeSchedule(pf *pricingFile, family string, dayISO string, promptTokens int) *pricingScheduleEntry {
	if pf == nil || family == "" {
		return nil
	}
	def, ok := pf.Models[family]
	if !ok || len(def.Schedule) == 0 {
		return nil
	}
	chosen := def.Schedule[0]
	earliestDate := def.Schedule[0].EffectiveFrom
	hasMatch := false
	bestDate := ""
	for _, s := range def.Schedule {
		if s.EffectiveFrom <= dayISO {
			if !hasMatch || s.EffectiveFrom >= bestDate {
				chosen = s
				bestDate = s.EffectiveFrom
				hasMatch = true
			}
		} else if !hasMatch && s.EffectiveFrom < earliestDate {
			chosen = s
			earliestDate = s.EffectiveFrom
		}
	}
	if promptTokens > 200_000 && chosen.Over200k != nil {
		return chosen.Over200k
	}
	return &chosen
}

// EstimateCostUSD calculates estimated USD cost from pricing.json.
// Zen free models and self-hosted vLLM always return 0.
func (l *Loader) EstimateCostUSD(modelID string, inputTokens, cachedTokens, outputTokens int) float64 {
	if strings.HasPrefix(modelID, "opencode/") || strings.HasPrefix(modelID, "vllm/") {
		return 0.0
	}
	pf, err := l.loadPricing()
	if err != nil {
		return 0.0
	}
	dayISO := time.Now().UTC().Format("2006-01-02")
	fam := resolvePricingFamily(pf, modelID, dayISO)
	entry := activeSchedule(pf, fam, dayISO, inputTokens+cachedTokens)
	if entry == nil {
		return 0.0
	}
	// If provider reports total prompt_tokens including cached, guard against negative fresh count.
	fresh := inputTokens
	if fresh < 0 {
		fresh = 0
	}
	return (float64(fresh)*entry.FreshIn +
		float64(cachedTokens)*entry.CacheRead +
		float64(outputTokens)*entry.Output) / 1_000_000.0
}

func humanLabel(pf *pricingFile, family, configuredName, fallback string) string {
	if pf != nil && family != "" {
		if def, ok := pf.Models[family]; ok && def.Label != "" {
			return def.Label
		}
	}
	if name := strings.TrimSpace(configuredName); name != "" {
		return name
	}
	parts := strings.Split(fallback, "/")
	return parts[len(parts)-1]
}

// GeminiKeyAvailable reports whether a Gemini API key is configured without returning its value.
func (l *Loader) GeminiKeyAvailable() bool {
	if strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) != "" {
		return true
	}
	if l.GeminiKeyPath == "" {
		return false
	}
	b, err := os.ReadFile(l.GeminiKeyPath)
	return err == nil && len(strings.TrimSpace(string(b))) > 0
}

// ReadGeminiKey loads the Gemini API key at runtime (never log this return value).
func (l *Loader) ReadGeminiKey() (string, error) {
	if env := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")); env != "" {
		return env, nil
	}
	b, err := os.ReadFile(l.GeminiKeyPath)
	if err != nil {
		return "", fmt.Errorf("read gemini key file: %w", err)
	}
	k := strings.TrimSpace(string(b))
	if k == "" {
		return "", fmt.Errorf("gemini api key is empty")
	}
	return k, nil
}

func (l *Loader) probeVLLM(ctx context.Context, baseURL, keyPath, keyEnv string) bool {
	if baseURL == "" {
		return false
	}
	l.probeMu.Lock()
	if res, ok := l.probeCache[baseURL]; ok && time.Since(res.checkedAt) < l.probeInterval {
		l.probeMu.Unlock()
		return res.online
	}
	l.probeMu.Unlock()

	pctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	url := strings.TrimRight(baseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	tok := ""
	if keyEnv != "" {
		tok = strings.TrimSpace(os.Getenv(keyEnv))
	}
	if tok == "" && keyPath != "" {
		if b, err := os.ReadFile(keyPath); err == nil {
			tok = strings.TrimSpace(string(b))
		}
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	online := false
	resp, err := l.probeClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		online = resp.StatusCode >= 200 && resp.StatusCode < 300
	}

	l.probeMu.Lock()
	l.probeCache[baseURL] = probeResult{online: online, checkedAt: time.Now()}
	l.probeMu.Unlock()
	return online
}

// Load returns the live catalog of selectable models and curated presets.
func (l *Loader) Load(ctx context.Context, probeVLLM bool) (*CatalogResponse, error) {
	pf, err := l.loadPricing()
	if err != nil {
		return nil, err
	}
	dayISO := time.Now().UTC().Format("2006-01-02")

	var cfg openCodeConfig
	raw, err := os.ReadFile(l.OpenCodeConfigPath)
	if err != nil {
		if l.openCodeExplicit || !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read opencode config %q: %w", l.OpenCodeConfigPath, err)
		}
	} else {
		clean := StripJSONC(raw)
		if err := json.Unmarshal(clean, &cfg); err != nil {
			return nil, fmt.Errorf("parse opencode.jsonc: %w", err)
		}
	}

	models := make([]ModelSpec, 0, 24)

	// 1. OpenRouter strict-ZDR models
	if prov, ok := cfg.Providers["openrouter"]; ok {
		orBase := DefaultOpenRouterBaseURL
		if prov.Settings.BaseURL != "" {
			orBase = strings.TrimRight(prov.Settings.BaseURL, "/")
		}
		orKeyPath, orKeyEnv := parseSecretRef(prov.Settings.APIKey)
		ids := make([]string, 0, len(prov.Models))
		for mid, m := range prov.Models {
			if !m.Disabled {
				ids = append(ids, mid)
			}
		}
		sort.Strings(ids)
		for _, mid := range ids {
			m := prov.Models[mid]
			merged := deepMerge(prov.Body, m.Body)
			// Always guarantee provider.zdr=true even if config omits it.
			provMap, _ := merged["provider"].(map[string]any)
			if provMap == nil {
				provMap = map[string]any{}
				merged["provider"] = provMap
			}
			provMap["zdr"] = true

			fullID := "openrouter/" + mid
			fam := resolvePricingFamily(pf, fullID, dayISO)
			sched := activeSchedule(pf, fam, dayISO, 0)
			vendor := "openrouter"
			if slash := strings.IndexByte(mid, '/'); slash > 0 {
				vendor = mid[:slash]
			}
			note := "OpenRouter strict ZDR (provider.zdr: true)"
			azurePinned := hasAzurePin(merged)
			if azurePinned {
				note = "Strict ZDR, pinned to Azure endpoint"
			}
			spec := ModelSpec{
				ID:            fullID,
				Provider:      "openrouter",
				UpstreamID:    mid,
				Label:         humanLabel(pf, fam, m.Name, mid),
				Vendor:        vendor,
				Privacy:       "strict-zdr",
				PrivacyNote:   note,
				Online:        true,
				BaseURL:       orBase,
				APIKeyPath:    orKeyPath,
				APIKeyEnv:     orKeyEnv,
				ExtraBody:     merged,
				AzurePinned:   azurePinned,
				PricingFamily: fam,
			}
			if sched != nil {
				spec.InputPer1M = sched.FreshIn
				spec.CachedPer1M = sched.CacheRead
				spec.OutputPer1M = sched.Output
			}
			models = append(models, spec)
		}
	}

	// 2. OpenCode Go subscription models (0-day ZDR)
	if prov, ok := cfg.Providers["opencode-go"]; ok {
		goBase := DefaultOpenCodeGoBaseURL
		if prov.Settings.BaseURL != "" {
			goBase = strings.TrimRight(prov.Settings.BaseURL, "/")
		}
		goKeyPath, goKeyEnv := parseSecretRef(prov.Settings.APIKey)
		ids := make([]string, 0, len(prov.Models))
		for mid, m := range prov.Models {
			if !m.Disabled {
				ids = append(ids, mid)
			}
		}
		sort.Strings(ids)
		for _, mid := range ids {
			fullID := "opencode-go/" + mid
			fam := resolvePricingFamily(pf, fullID, dayISO)
			sched := activeSchedule(pf, fam, dayISO, 0)
			label := strings.TrimSuffix(humanLabel(pf, fam, prov.Models[mid].Name, mid), " (OpenCode Go)")
			if mid == "hy4-flash" {
				label = "Hy4.1 Flash"
			}
			spec := ModelSpec{
				ID:            fullID,
				Provider:      "opencode-go",
				UpstreamID:    mid,
				Label:         label,
				Vendor:        "opencode-go",
				Privacy:       "go-zdr",
				PrivacyNote:   "OpenCode Go 0-day ZDR (subscription)",
				Online:        true,
				BaseURL:       goBase,
				APIKeyPath:    goKeyPath,
				APIKeyEnv:     goKeyEnv,
				ExtraBody:     deepMerge(prov.Body, prov.Models[mid].Body),
				PricingFamily: fam,
			}
			if sched != nil {
				spec.InputPer1M = sched.FreshIn
				spec.CachedPer1M = sched.CacheRead
				spec.OutputPer1M = sched.Output
			}
			models = append(models, spec)
		}
	}

	// 3. OpenCode Zen ZDR-eligible free models
	if prov, ok := cfg.Providers["opencode"]; ok {
		ids := make([]string, 0, len(prov.Models))
		for mid, m := range prov.Models {
			if !m.Disabled {
				ids = append(ids, mid)
			}
		}
		sort.Strings(ids)
		for _, mid := range ids {
			m := prov.Models[mid]
			fullID := "opencode/" + mid
			fam := resolvePricingFamily(pf, fullID, dayISO)
			note := "OpenCode Zen 0-day ZDR free endpoint"
			if mid == "mimo-v2.6-flash-free" {
				note = "ZDR by omission from privacy exceptions"
			}
			label := humanLabel(pf, fam, m.Name, mid)
			if !strings.HasSuffix(strings.ToLower(label), "(free)") {
				label += " (Free)"
			}
			models = append(models, ModelSpec{
				ID:            fullID,
				Provider:      "opencode",
				UpstreamID:    mid,
				Label:         label,
				Vendor:        "opencode-zen",
				Privacy:       "zen-zdr",
				PrivacyNote:   note,
				InputPer1M:    0,
				CachedPer1M:   0,
				OutputPer1M:   0,
				Online:        true,
				PricingFamily: fam,
			})
		}
	}

	// 4. Google Gemini API models (when key is present)
	if l.GeminiKeyAvailable() {
		geminiIDs := []string{"gemini-4-neon", "gemini-helium"}
		if prov, ok := cfg.Providers["google"]; ok {
			geminiIDs = geminiIDs[:0]
			for mid, m := range prov.Models {
				if !m.Disabled {
					geminiIDs = append(geminiIDs, mid)
				}
			}
			sort.Strings(geminiIDs)
		}
		for _, id := range geminiIDs {
			fullID := "gemini/" + id
			fam := resolvePricingFamily(pf, id, dayISO)
			sched := activeSchedule(pf, fam, dayISO, 0)
			spec := ModelSpec{
				ID:            fullID,
				Provider:      "gemini",
				UpstreamID:    id,
				Label:         humanLabel(pf, fam, "", id),
				Vendor:        "google",
				Privacy:       "55d-log",
				PrivacyNote:   "Paid Gemini API (up to 55d abuse-monitoring retention)",
				Online:        true,
				PricingFamily: fam,
			}
			if sched != nil {
				spec.InputPer1M = sched.FreshIn
				spec.CachedPer1M = sched.CacheRead
				spec.OutputPer1M = sched.Output
			}
			models = append(models, spec)
		}
	}

	// 5. Local / ephemeral vLLM models
	if prov, ok := cfg.Providers["vllm"]; ok {
		baseURL := strings.TrimRight(prov.Settings.BaseURL, "/")
		keyPath, keyEnv := parseSecretRef(prov.Settings.APIKey)
		online := false
		if probeVLLM {
			online = l.probeVLLM(ctx, baseURL, keyPath, keyEnv)
		}
		ids := make([]string, 0, len(prov.Models))
		for mid, m := range prov.Models {
			if !m.Disabled {
				ids = append(ids, mid)
			}
		}
		sort.Strings(ids)
		for _, mid := range ids {
			m := prov.Models[mid]
			label := m.Name
			if label == "" {
				label = mid
			}
			models = append(models, ModelSpec{
				ID:          "vllm/" + mid,
				Provider:    "vllm",
				UpstreamID:  mid,
				Label:       label,
				Vendor:      "self-hosted",
				Privacy:     "self-hosted",
				PrivacyNote: "Self-hosted OpenAI-compatible vLLM endpoint",
				InputPer1M:  0,
				CachedPer1M: 0,
				OutputPer1M: 0,
				Online:      online,
				BaseURL:     baseURL,
				APIKeyPath:  keyPath,
				APIKeyEnv:   keyEnv,
			})
		}
	}

	present := make(map[string]bool, len(models))
	for _, m := range models {
		present[m.ID] = true
	}

	presets := filterPresets(defaultPresets(), present)
	return &CatalogResponse{Models: models, Presets: presets}, nil
}

// ResolveMap loads models without probing vLLM and returns them keyed by ID.
func (l *Loader) ResolveMap(ctx context.Context) (map[string]ModelSpec, error) {
	cat, err := l.Load(ctx, false)
	if err != nil {
		return nil, err
	}
	res := make(map[string]ModelSpec, len(cat.Models))
	for _, m := range cat.Models {
		res[m.ID] = m
	}
	return res, nil
}

func defaultPresets() []Preset {
	return []Preset{
		{
			ID:          "everyday",
			Name:        "Everyday Council",
			Description: "Default 5-lab panel: four OpenCode Go models plus Gemini Helium.",
			Models: []string{
				"opencode-go/deepseek-v4.1-flash",
				"opencode-go/kimi-k3.2-flash",
				"opencode-go/minimax-m4",
				"opencode-go/hy4-flash",
				"gemini/gemini-helium",
			},
			ChairModel: "gemini/gemini-helium",
		},
		{
			ID:          "frontier",
			Name:        "Frontier Council",
			Description: "Top-tier 4-lab panel: Claude Sonnet 5.6, Gemini 4 Neon, Kimi K3.2 Flash, and MiniMax M4.",
			Models: []string{
				"openrouter/anthropic/claude-sonnet-5.6",
				"gemini/gemini-4-neon",
				"opencode-go/kimi-k3.2-flash",
				"opencode-go/minimax-m4",
			},
			ChairModel: "gemini/gemini-4-neon",
		},
	}
}

func filterPresets(presets []Preset, present map[string]bool) []Preset {
	out := make([]Preset, 0, len(presets))
	for _, p := range presets {
		avail := make([]string, 0, len(p.Models))
		for _, id := range p.Models {
			if present[id] {
				avail = append(avail, id)
			}
		}
		if len(avail) < 2 {
			continue
		}
		chair := p.ChairModel
		if !present[chair] {
			chair = avail[0]
		}
		desc := p.Description
		if len(avail) < len(p.Models) {
			desc = fmt.Sprintf("Subset of %s (%d/%d available).", p.Name, len(avail), len(p.Models))
		}
		out = append(out, Preset{
			ID:          p.ID,
			Name:        p.Name,
			Description: desc,
			Models:      avail,
			ChairModel:  chair,
		})
	}
	return out
}
