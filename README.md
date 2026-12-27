# Council

Single-binary Go web application for multi-LLM structured debate and consensus.

## Features
- Dynamic model catalog loaded from an OpenCode config file (`COUNCIL_OPENCODE_CONFIG`, defaulting to `~/.config/opencode/opencode.jsonc`) covering strict-ZDR OpenRouter, 0-day ZDR OpenCode Go subscription models, ZDR-eligible OpenCode Zen free models, enabled Gemini API models from `providers.google` (defaulting to Gemini 4 Neon and Gemini Helium), and self-hosted vLLM endpoints (`google.golang.org/genai` Interactions API for Gemini). OpenCode Go panelists call `https://opencode.ai/inference/go/openai/v1/chat/completions` directly using `OPENCODE_API_KEY` or the stored OpenCode OAuth access token via `opencode auth export`; Zen panelists execute through the `opencode run --archived --agent council --format json` CLI path. Council relies on each provider's documented reasoning default and sends no explicit reasoning setting for DeepSeek V4.1 Flash, Kimi K3.2 Flash, Hy4.1 Flash, Claude Sonnet 5.6, or Gemini 4 Neon/Helium. MiniMax M4 is the sole exception: Council sends `reasoning_effort: medium` because its provider default is `max`, which exceeded the 180-second request timeout; an explicit model `body` override in `opencode.jsonc` still takes precedence.
- Privacy badge per model (`Strict ZDR`, `Zen ZDR`, `55d Log`, `Self-Hosted`).
- Blind Round 1 opening positions, anonymized cross-examination rounds (toggleable to Named mode), strict structured `council-vote` JSON parsing, anti-sycophancy prompts, consensus threshold, max-rounds and USD budget cap, live Chair interjection, and step-by-step pause controls.
- Parallel token-by-token SSE streaming, embedded SPA (`//go:embed`), pure-Go SQLite WAL persistence (`modernc.org/sqlite` at `~/.local/share/council/council.db`), and Markdown transcript export.

## Configuration
Copy the example configs in `config/` as starting points:
- `config/opencode.example.jsonc`: sample provider/model configuration (including the zero-tool `agents.council` V2 permissions array for OpenCode Zen).
- `config/pricing.example.json`: sample effective-dated pricing catalog (also embedded as the fallback when `./pricing.json` is absent and `COUNCIL_PRICING_PATH` is unset).

Environment variables:
- `COUNCIL_ALLOWED_ORIGINS`: comma-separated `https://host[:port]` origins allowed on `Host` checks and mutating `POST`/`DELETE` requests (loopback `127.0.0.1`, `localhost`, `::1` are always allowed).
- `COUNCIL_REFERER`: optional `HTTP-Referer` sent to OpenRouter (defaults to `https://github.com/samuel-adekunle/council`).
- `COUNCIL_PRICING_PATH`: path to a pricing JSON file (defaults to `./pricing.json`, falling back to embedded rates when unset; errors if explicitly set and unreadable).
- `COUNCIL_OPENCODE_CONFIG`: path to `opencode.jsonc` (defaults to `~/.config/opencode/opencode.jsonc`, optional when unset; errors if explicitly set and unreadable).
- `COUNCIL_OPENCODE_AGENT`: OpenCode agent name used for Zen CLI calls (defaults to `council`; validated against `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`).
- `OPENROUTER_API_KEY`: API key for OpenRouter models (also supports `{env:VAR}` / `{file:/path}` on provider `settings.apiKey` or `opencode auth export`).
- `GEMINI_API_KEY`: enables direct Gemini API models (also read from `~/.config/gemini/api-key` if present).

All requests validate the `Host` header against loopback and `COUNCIL_ALLOWED_ORIGINS` (blocking DNS-rebinding hosts with `403`) and set `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, and `Referrer-Policy: no-referrer`. All mutating `POST` and `DELETE` endpoints also check `Sec-Fetch-Site` (`same-origin` or `none`) and `Origin` (rejecting userinfo, paths, queries, fragments, or non-matching scheme/port). JSON `POST` bodies require `Content-Type: application/json`, `budget_usd` is capped at `(0, 50]`, and `threshold` must be in `(0, 1]`.

## Build & Test
```bash
# Frontend (Bun + strict TypeScript -> internal/server/static/app.js)
cd frontend
bun install
bun run typecheck
bun test
bun run build
cd ..

# Backend & binary (embeds internal/server/static/* including icon.svg)
go vet ./...
go test -race ./...
CGO_ENABLED=0 go build -trimpath -o bin/council ./cmd/council
./bin/council --addr 127.0.0.1:8789
```
