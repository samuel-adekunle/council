package catalog

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStripJSONCAndLoadCatalog(t *testing.T) {
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.jsonc")
	pricingPath := filepath.Join(dir, "pricing.json")
	geminiKeyPath := filepath.Join(dir, "gemini-key")

	ocContent := `{
  // Line comment with URL https://example.com
  "providers": {
    "openrouter": {
      "body": { "provider": { "zdr": true } },
      "models": {
        "openai/gpt-6.1-terra": {
          "disabled": false,
          "body": { "provider": { "zdr": true, "only": ["azure"] } }
        },
        "mistralai/mistral-5-flash": { "disabled": false },
        "hidden/model": { "disabled": true }
      }
    },
    "opencode": {
      "models": {
        "deepseek-v4.1-flash-free": { "disabled": false },
        "mimo-v2.6-flash-free": { "disabled": false },
        "big-pickle": { "disabled": true }
      }
    },
    "vllm": {
      "settings": { "baseURL": "http://127.0.0.1:1/v1", "apiKey": "{file:/nonexistent}" },
      "models": {
        "gemma4-12b-w4a16": { "name": "Gemma 4 12B" }
      }
    }
  }
}`
	pricingContent := `{
  "exact": {
    "openai/gpt-6.1-terra": "gpt-6.1-terra",
    "mistralai/mistral-5-flash": "mistral-5-flash"
  },
  "models": {
    "gpt-6.1-terra": {
      "label": "GPT-6.1 Terra",
      "schedule": [{ "effective_from": "2026-01-01", "fresh_in": 1.0, "cache_read": 0.05, "output": 5.0 }]
    },
    "mistral-5-flash": {
      "label": "Mistral 5 Flash",
      "schedule": [{ "effective_from": "2026-01-01", "fresh_in": 0.084, "cache_read": 0.01, "output": 0.24 }]
    },
    "gemini-4-neon": {
      "label": "Gemini 4 Neon",
      "schedule": [{ "effective_from": "2026-01-01", "fresh_in": 3.0, "cache_read": 0.15, "output": 15.0 }]
    }
  }
}`
	if err := os.WriteFile(ocPath, []byte(ocContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pricingPath, []byte(pricingContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(geminiKeyPath, []byte("test-key-placeholder\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GEMINI_API_KEY", "")
	loader := &Loader{
		OpenCodeConfigPath: ocPath,
		PricingPath:        pricingPath,
		GeminiKeyPath:      geminiKeyPath,
		probeCache:         map[string]probeResult{},
	}

	cat, err := loader.Load(context.Background(), false)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	byID := map[string]ModelSpec{}
	for _, m := range cat.Models {
		byID[m.ID] = m
	}

	if _, ok := byID["openrouter/hidden/model"]; ok {
		t.Fatalf("disabled openrouter model leaked")
	}
	if _, ok := byID["opencode/big-pickle"]; ok {
		t.Fatalf("disabled zen model leaked")
	}
	terra, ok := byID["openrouter/openai/gpt-6.1-terra"]
	if !ok || !terra.AzurePinned || terra.Privacy != "strict-zdr" {
		t.Fatalf("expected Azure-pinned strict-zdr terra, got %+v", terra)
	}
	mimo, ok := byID["opencode/mimo-v2.6-flash-free"]
	if !ok || mimo.Privacy != "zen-zdr" || mimo.PrivacyNote == "" {
		t.Fatalf("expected zen-zdr mimo with privacy note, got %+v", mimo)
	}
	if _, ok := byID["gemini/gemini-4-neon"]; !ok || byID["gemini/gemini-4-neon"].Privacy != "55d-log" {
		t.Fatalf("expected gemini-4-neon with 55d-log privacy")
	}
	if _, ok := byID["vllm/gemma4-12b-w4a16"]; !ok {
		t.Fatalf("expected vllm model present")
	}

	cost := loader.EstimateCostUSD("openrouter/openai/gpt-6.1-terra", 100_000, 50_000, 10_000)
	want := (100_000*1.0 + 50_000*0.05 + 10_000*5.0) / 1_000_000.0
	if cost < want-1e-9 || cost > want+1e-9 {
		t.Fatalf("EstimateCostUSD got %f want %f", cost, want)
	}
	if loader.EstimateCostUSD("opencode/deepseek-v4.1-flash-free", 5000, 0, 500) != 0 {
		t.Fatalf("expected zero cost for zen free")
	}
}

func TestNewDefaultLoaderPricingPath(t *testing.T) {
	t.Setenv("COUNCIL_PRICING_PATH", "")
	t.Setenv("COUNCIL_OPENCODE_CONFIG", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	loader := NewDefaultLoader()
	if got := loader.PricingPath; got != "./pricing.json" {
		t.Fatalf("default PricingPath got %q want %q", got, "./pricing.json")
	}
	wantOC := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
	if got := loader.OpenCodeConfigPath; got != wantOC {
		t.Fatalf("default OpenCodeConfigPath got %q want %q", got, wantOC)
	}

	// Missing default pricing.json falls back cleanly; missing explicit COUNCIL_PRICING_PATH fails.
	loaderMissingDefault := &Loader{
		OpenCodeConfigPath: filepath.Join(t.TempDir(), "missing-oc.jsonc"),
		PricingPath:        filepath.Join(t.TempDir(), "missing-default.json"),
		GeminiKeyPath:      filepath.Join(t.TempDir(), "missing-gemini"),
	}
	if _, err := loaderMissingDefault.Load(context.Background(), false); err != nil {
		t.Fatalf("expected missing default paths to load cleanly, got %v", err)
	}

	override := filepath.Join(t.TempDir(), "custom-pricing.json")
	t.Setenv("COUNCIL_PRICING_PATH", "  "+override+"  ")
	if got := NewDefaultLoader().PricingPath; got != override {
		t.Fatalf("env override PricingPath got %q want %q", got, override)
	}
	if _, err := NewDefaultLoader().Load(context.Background(), false); err == nil {
		t.Fatalf("expected error for missing explicit COUNCIL_PRICING_PATH")
	}

	ocOverride := filepath.Join(t.TempDir(), "missing-explicit-oc.jsonc")
	t.Setenv("COUNCIL_PRICING_PATH", "")
	t.Setenv("COUNCIL_OPENCODE_CONFIG", ocOverride)
	if got := NewDefaultLoader().OpenCodeConfigPath; got != ocOverride {
		t.Fatalf("env override OpenCodeConfigPath got %q want %q", got, ocOverride)
	}
	if _, err := NewDefaultLoader().Load(context.Background(), false); err == nil {
		t.Fatalf("expected error for missing explicit COUNCIL_OPENCODE_CONFIG")
	}
}

func TestLoadPricingTokenUsageSchema(t *testing.T) {
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.jsonc")
	pricingPath := filepath.Join(dir, "pricing.json")
	geminiKeyPath := filepath.Join(dir, "gemini-key")

	ocContent := `{
  "providers": {
    "openrouter": {
      "models": {
        "anthropic/claude-haiku-5.5": { "disabled": false },
        "openai/gpt-6.1-terra": { "disabled": false },
        "x-ai/grok-4.7": { "disabled": false }
      }
    },
    "opencode-go": {
      "models": {
        "deepseek-v4.1-flash": { "disabled": false },
        "hy4-flash": { "disabled": false },
        "glm-5.4": { "disabled": true }
      }
    }
  }
}`
	pricingContent := `{
  "schema_version": 1,
  "currency": "USD",
  "unit": "per_1m_tokens",
  "exact": {
    "anthropic/claude-haiku-5.5": "claude-haiku-5-5",
    "openai/gpt-6.1-terra": "gpt-6.1-terra",
    "x-ai/grok-4.7": "grok-4.7",
    "opencode-go/deepseek-v4.1-flash": "go-deepseek-v4.1-flash",
    "opencode-go/hy4-flash": "go-hy4-flash"
  },
  "models": {
    "claude-haiku-5-5": {
      "label": "Claude Haiku 5.5",
      "upstream": { "provider": "models.dev", "id": "openrouter/anthropic/claude-haiku-5.5" },
      "schedule": [
        { "effective_from": "2026-01-01", "fresh_in": 0.1, "cache_write": 0.125, "cache_read": 0.01, "output": 0.5 }
      ]
    },
    "gpt-6.1-terra": {
      "label": "GPT-6.1 Terra",
      "upstream": { "provider": "models.dev", "id": "openrouter/openai/gpt-6.1-terra" },
      "schedule": [
        {
          "effective_from": "2026-01-01",
          "fresh_in": 1.0,
          "cache_write": 1.25,
          "cache_read": 0.05,
          "output": 5.0,
          "over_200k": { "fresh_in": 2.0, "cache_write": 2.5, "cache_read": 0.1, "output": 7.5 }
        }
      ]
    },
    "grok-4.7": {
      "label": "Grok 4.7",
      "upstream": { "provider": "models.dev", "id": "openrouter/x-ai/grok-4.7" },
      "schedule": [
        { "effective_from": "2026-01-01", "fresh_in": 2.0, "cache_read": 0.5, "output": 6.0 }
      ]
    },
    "go-deepseek-v4.1-flash": {
      "label": "DeepSeek V4.1 Flash (OpenCode Go)",
      "schedule": [
        { "effective_from": "2026-12-23", "fresh_in": 0.15, "cache_read": 0.003, "output": 0.6 }
      ]
    },
    "go-hy4-flash": {
      "label": "Tencent Hy4 Flash (OpenCode Go)",
      "schedule": [
        { "effective_from": "2026-12-23", "fresh_in": 0.07, "cache_read": 0.003, "output": 0.281 }
      ]
    },
    "claude-sonnet-5-6": {
      "label": "Claude Sonnet 5.6",
      "schedule": [
        { "effective_from": "2026-12-21", "fresh_in": 2.0, "cache_read": 0.1, "output": 10.0 }
      ]
    },
    "gemini-4-neon": {
      "label": "Gemini 4 Neon",
      "upstream": { "provider": "opencode", "id": "gemini-4-neon" },
      "schedule": [
        { "effective_from": "2026-01-01", "fresh_in": 3.0, "cache_read": 0.15, "output": 15.0 }
      ]
    },
    "gemini-helium": {
      "label": "Gemini Helium",
      "upstream": { "provider": "opencode", "id": "gemini-helium" },
      "schedule": [
        { "effective_from": "2026-01-01", "fresh_in": 1.5, "cache_read": 0.075, "output": 7.5 }
      ]
    }
  }
}`
	if err := os.WriteFile(ocPath, []byte(ocContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pricingPath, []byte(pricingContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(geminiKeyPath, []byte("test-key-placeholder\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GEMINI_API_KEY", "")
	loader := &Loader{
		OpenCodeConfigPath: ocPath,
		PricingPath:        pricingPath,
		GeminiKeyPath:      geminiKeyPath,
		probeCache:         map[string]probeResult{},
	}

	cat, err := loader.Load(context.Background(), false)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	byID := make(map[string]ModelSpec, len(cat.Models))
	for _, m := range cat.Models {
		byID[m.ID] = m
	}

	wantPaid := map[string]struct {
		in  float64
		out float64
	}{
		"openrouter/anthropic/claude-haiku-5.5": {0.1, 0.5},
		"openrouter/openai/gpt-6.1-terra":       {1.0, 5.0},
		"openrouter/x-ai/grok-4.7":              {2.0, 6.0},
		"opencode-go/deepseek-v4.1-flash":       {0.15, 0.6},
		"opencode-go/hy4-flash":                 {0.07, 0.281},
		"gemini/gemini-4-neon":                  {3.0, 15.0},
		"gemini/gemini-helium":                  {1.5, 7.5},
	}
	for id, want := range wantPaid {
		spec, ok := byID[id]
		if !ok {
			t.Fatalf("missing model %q in catalog", id)
		}
		if spec.InputPer1M != want.in || spec.OutputPer1M != want.out {
			t.Fatalf("%s prices got (in=%v, out=%v) want (in=%v, out=%v)", id, spec.InputPer1M, spec.OutputPer1M, want.in, want.out)
		}
	}
	for _, retired := range []string{"gemini/gemini-4-carbon", "gemini/gemini-4-hydrogen", "gemini/gemini-3.5-flash-lite"} {
		if _, ok := byID[retired]; ok {
			t.Fatalf("retired Gemini model %q should not be in catalog", retired)
		}
	}
	if _, ok := byID["opencode-go/glm-5.4"]; ok {
		t.Fatal("disabled OpenCode Go model leaked into catalog")
	}
	if byID["opencode-go/deepseek-v4.1-flash"].Label != "DeepSeek V4.1 Flash" {
		t.Fatalf("unexpected Go label: %q", byID["opencode-go/deepseek-v4.1-flash"].Label)
	}
	if byID["opencode-go/hy4-flash"].Label != "Hy4.1 Flash" {
		t.Fatalf("unexpected hy4-flash label: %q", byID["opencode-go/hy4-flash"].Label)
	}
	if byID["opencode-go/deepseek-v4.1-flash"].Privacy != "go-zdr" {
		t.Fatalf("unexpected Go privacy tier: %q", byID["opencode-go/deepseek-v4.1-flash"].Privacy)
	}
}

func TestLoadPricingMissingFileWarns(t *testing.T) {
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.jsonc")
	missingPricing := filepath.Join(dir, "does-not-exist.json")
	if err := os.WriteFile(ocPath, []byte(`{"providers":{"openrouter":{"models":{"x-ai/grok-4.7":{"disabled":false}}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = origStderr })

	t.Setenv("GEMINI_API_KEY", "")
	loader := &Loader{
		OpenCodeConfigPath: ocPath,
		PricingPath:        missingPricing,
		GeminiKeyPath:      filepath.Join(dir, "missing-key"),
		probeCache:         map[string]probeResult{},
	}

	cat, loadErr := loader.Load(context.Background(), false)
	_ = w.Close()
	os.Stderr = origStderr
	stderrBytes, readErr := io.ReadAll(r)
	_ = r.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if loadErr != nil {
		t.Fatalf("expected missing pricing file not to crash Load, got error: %v", loadErr)
	}
	if len(cat.Models) != 1 || cat.Models[0].InputPer1M != 0 || cat.Models[0].OutputPer1M != 0 {
		t.Fatalf("expected model loaded with $0 fallback rates, got %+v", cat.Models)
	}
	stderr := string(stderrBytes)
	if !strings.Contains(stderr, "warning") || !strings.Contains(stderr, missingPricing) {
		t.Fatalf("expected stderr warning mentioning %q, got %q", missingPricing, stderr)
	}
}

func TestStripJSONCTrailingCommasAndUnsortedSchedulesAndCache(t *testing.T) {
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.jsonc")
	pricingPath := filepath.Join(dir, "pricing.json")

	// Include trailing commas in objects/arrays while preserving ",}" inside strings.
	ocContent := `{
  // comment
  "providers": {
    "openrouter": {
      "models": {
        "acme/test-model": {
          "disabled": false,
          "name": "Keep ,} and ,]",
        },
      },
    },
  },
}`
	pricingV1 := `{
  "exact": {
    "acme/test-model": [
      { "effective_from": "2026-06-01", "family": "fam-new" },
      { "effective_from": "2026-01-01", "family": "fam-old" },
      { "effective_from": "2099-01-01", "family": "fam-future" },
    ],
  },
  "models": {
    "fam-old": {
      "label": "Old Fam",
      "schedule": [{ "effective_from": "2026-01-01", "fresh_in": 1.0, "cache_read": 0.1, "output": 2.0 }],
    },
    "fam-new": {
      "label": "New Fam",
      "schedule": [
        { "effective_from": "2026-08-01", "fresh_in": 4.0, "cache_read": 0.4, "output": 8.0 },
        { "effective_from": "2026-02-01", "fresh_in": 2.0, "cache_read": 0.2, "output": 4.0 },
        { "effective_from": "2099-01-01", "fresh_in": 9.0, "cache_read": 0.9, "output": 18.0 },
      ],
    },
    "fam-future": {
      "label": "Future Fam",
      "schedule": [{ "effective_from": "2099-01-01", "fresh_in": 99.0, "cache_read": 9.0, "output": 199.0 }],
    },
  },
}`
	// StripJSONC applies to opencode.jsonc; write standard JSON for pricing.json.
	if err := os.WriteFile(ocPath, []byte(ocContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pricingPath, StripJSONC([]byte(pricingV1)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "")
	loader := &Loader{
		OpenCodeConfigPath: ocPath,
		PricingPath:        pricingPath,
		GeminiKeyPath:      filepath.Join(dir, "missing"),
		probeCache:         map[string]probeResult{},
	}

	cat, err := loader.Load(context.Background(), false)
	if err != nil {
		t.Fatalf("Load failed with trailing commas: %v", err)
	}
	if len(cat.Models) != 1 || cat.Models[0].Label != "New Fam" || cat.Models[0].InputPer1M != 4.0 {
		t.Fatalf("expected unsorted schedule to pick 2026-08-01 rate 4.0, got %+v", cat.Models)
	}

	// Verify StripJSONC leaves string literals untouched.
	stripped := string(StripJSONC([]byte(`{"a": "x,}", "b": [1, 2,],}`)))
	if !strings.Contains(stripped, `"x,}"`) || strings.Contains(stripped, ",]") || strings.Contains(stripped, ",}") && !strings.Contains(stripped, `"x,}"`) {
		t.Fatalf("unexpected StripJSONC result: %q", stripped)
	}

	// Verify cache hits before update and invalidates when pricing.json changes size/mtime.
	pf1, err := loader.loadPricing()
	if err != nil {
		t.Fatal(err)
	}
	pf2, err := loader.loadPricing()
	if err != nil || pf1 != pf2 {
		t.Fatalf("expected cached *pricingFile pointer on unchanged file")
	}
	pricingV2 := strings.Replace(string(StripJSONC([]byte(pricingV1))), `"fresh_in": 4.0`, `"fresh_in": 5.5`, 1) + "\n"
	if err := os.WriteFile(pricingPath, []byte(pricingV2), 0o600); err != nil {
		t.Fatal(err)
	}
	pf3, err := loader.loadPricing()
	if err != nil || pf3 == pf1 {
		t.Fatalf("expected cache reload after file update")
	}
	if got := activeSchedule(pf3, "fam-new", "2026-12-20", 0); got == nil || got.FreshIn != 5.5 {
		t.Fatalf("expected updated fresh_in=5.5, got %+v", got)
	}
	if got := resolvePricingFamily(pf3, "openrouter/acme/test-model", "2025-01-01"); got != "fam-old" {
		t.Fatalf("expected earliest family before all effective dates, got %q", got)
	}
}

func TestGoogleCatalogFollowsOpenCodeConfig(t *testing.T) {
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.jsonc")
	geminiKeyPath := filepath.Join(dir, "gemini-key")
	ocContent := `{
  "providers": {
    "google": {
      "models": {
        "gemini-4-neon": { "disabled": false },
        "gemini-helium": { "disabled": true }
      }
    }
  }
}`
	if err := os.WriteFile(ocPath, []byte(ocContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(geminiKeyPath, []byte("test-key-placeholder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "")
	loader := &Loader{
		OpenCodeConfigPath: ocPath,
		PricingPath:        filepath.Join(dir, "missing-pricing.json"),
		GeminiKeyPath:      geminiKeyPath,
		probeCache:         map[string]probeResult{},
	}
	cat, err := loader.Load(context.Background(), false)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	seen := map[string]bool{}
	for _, m := range cat.Models {
		seen[m.ID] = true
	}
	if !seen["gemini/gemini-4-neon"] {
		t.Fatal("expected enabled gemini-4-neon")
	}
	if seen["gemini/gemini-helium"] {
		t.Fatal("disabled gemini-helium leaked into catalog")
	}
}

func TestEmbeddedFallbackSecretRefsNameFallbackAndSubsetPreset(t *testing.T) {
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.jsonc")
	missingPricing := filepath.Join(dir, "missing.json")
	ocContent := `{
  "providers": {
    "openrouter": {
      "settings": { "apiKey": "{env:MY_OR_KEY}" },
      "models": {
        "acme/custom-model": { "name": "Custom OR Model" },
        "mistralai/mistral-5-flash": { "name": "Mistral Override" },
        "z-ai/glm-5.3-flash": { "name": "GLM 5.3 Flash" }
      }
    },
    "opencode-go": {
      "models": {
        "deepseek-v4.1-flash": { "disabled": false },
        "kimi-k3.2-flash": { "disabled": false },
        "minimax-m4": { "disabled": false },
        "hy4-flash": { "disabled": false }
      }
    },
    "opencode": {
      "models": {
        "deepseek-v4.1-flash-free": { "name": "DeepSeek V4.1 Flash (Free)" }
      }
    },
    "vllm": {
      "settings": { "baseURL": "http://127.0.0.1:1/v1", "apiKey": "{env:BAD-VAR}" },
      "models": {
        "local-m": { "name": "Local M" }
      }
    }
  }
}`
	if err := os.WriteFile(ocPath, []byte(ocContent), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "dummy-key")
	loader := &Loader{
		OpenCodeConfigPath: ocPath,
		PricingPath:        missingPricing,
		GeminiKeyPath:      filepath.Join(dir, "missing-key"),
		probeCache:         map[string]probeResult{},
	}
	cat, err := loader.Load(context.Background(), false)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	byID := map[string]ModelSpec{}
	for _, m := range cat.Models {
		byID[m.ID] = m
	}
	if byID["gemini/gemini-4-neon"].InputPer1M != 3.0 || byID["gemini/gemini-4-neon"].OutputPer1M != 15.0 {
		t.Fatalf("expected embedded Gemini 4 Neon pricing, got %+v", byID["gemini/gemini-4-neon"])
	}
	if _, ok := byID["gemini/gemini-helium"]; !ok || byID["gemini/gemini-helium"].OutputPer1M != 7.5 {
		t.Fatalf("expected embedded Gemini Helium pricing, got %+v", byID["gemini/gemini-helium"])
	}
	if _, ok := byID["gemini/gemini-4-carbon"]; ok {
		t.Fatal("retired gemini-4-carbon should not be exposed")
	}
	if got := loader.EstimateCostUSD("opencode-go/deepseek-v4.1-flash", 1_000_000, 0, 1_000_000); got < 0.749999 || got > 0.750001 {
		t.Fatalf("expected embedded Go pricing 0.75, got %v", got)
	}
	if byID["openrouter/acme/custom-model"].Label != "Custom OR Model" {
		t.Fatalf("expected m.Name fallback label, got %q", byID["openrouter/acme/custom-model"].Label)
	}
	if byID["openrouter/acme/custom-model"].APIKeyEnv != "MY_OR_KEY" {
		t.Fatalf("expected APIKeyEnv=MY_OR_KEY, got %q", byID["openrouter/acme/custom-model"].APIKeyEnv)
	}
	if byID["openrouter/mistralai/mistral-5-flash"].Label != "Mistral 5 Flash" {
		t.Fatalf("expected pricing label for mistral, got %q", byID["openrouter/mistralai/mistral-5-flash"].Label)
	}
	if byID["opencode/deepseek-v4.1-flash-free"].Label != "DeepSeek V4.1 Flash (Free)" {
		t.Fatalf("unexpected duplicate free suffix: %q", byID["opencode/deepseek-v4.1-flash-free"].Label)
	}
	if byID["vllm/local-m"].APIKeyEnv != "" || byID["vllm/local-m"].APIKeyPath != "" {
		t.Fatalf("expected invalid env ref ignored, got %+v", byID["vllm/local-m"])
	}
	byPreset := map[string]Preset{}
	for _, p := range cat.Presets {
		byPreset[p.ID] = p
	}
	goPreset, ok := byPreset["go-cross-lab"]
	if !ok || len(goPreset.Models) != 4 || goPreset.ChairModel != "opencode-go/deepseek-v4.1-flash" {
		t.Fatalf("unexpected go-cross-lab preset: %+v", goPreset)
	}
	fastPreset, ok := byPreset["fast-panel"]
	if !ok || len(fastPreset.Models) != 4 || fastPreset.ChairModel != "gemini/gemini-helium" {
		t.Fatalf("unexpected fast-panel preset: %+v", fastPreset)
	}
	frontier, ok := byPreset["frontier-council"]
	if !ok {
		t.Fatalf("expected frontier-council subset preset present; got %+v", cat.Presets)
	}
	if !strings.Contains(frontier.Description, "3/4 available") {
		t.Fatalf("expected subset preset description, got %q", frontier.Description)
	}
	if frontier.ChairModel != "gemini/gemini-4-neon" {
		t.Fatalf("expected first available model as fallback chair, got %q", frontier.ChairModel)
	}
}
