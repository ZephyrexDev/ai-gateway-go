# ai-gateway-go

Unified, zero-dependency Go AI & MCP gateway with full headless Bifrost parity — combining multi-tenant MCP routing, TOON response compression, tiered/weighted failover scheduling across all model classes, virtual API keys with ACLs/rate-limits/budgets, durable per-key usage tracking, Prometheus metrics, and SIGHUP/API hot reload in a single static binary.

Supersedes:
- `mcp-gateway` (formerly `toon-proxy`)
- `comfyui-bifrost-shim`
- `systemone-bifrost-shim`

## Architecture

Zero external Go dependencies (`go.mod` is stdlib-only):

- **`internal/pool`**: Lock-free top-down tiered scheduler with weighted targets, per-target model overrides, ordered failover on transport/5xx errors, circuit-breaker cooldowns, bounded wait queueing (`queue_timeout_ms`), reservoir tie-breaking, and `max_in_flight` 503 `Retry-After` backpressure — shared across **all** model classes (`openai`, `decision`, `embeddings`, `comfyui`).
- **`internal/billing`**: Multi-tenant pricing catalog (`input_per_1m_usd`, `cached_input_per_1m_usd`, `output_per_1m_usd`, `image_usd`, `mcp_call_usd`, retail overrides), per-customer `markup_pct`, monthly USD budgets (`monthly_budget_usd`, `soft_budget_pct`, `hard_cap`, `billing_cycle_day`), and invoice-ready JSON & CSV export.
- **`internal/auth`**: Named virtual API keys (`key_env` / `key_sha256`), `client`/`team`/`tags`, key expiration (`expires_at`), model ACLs, MCP service & `client[.site]` target ACLs, sliding-window RPM/TPM rate limits (`429`), per-key & per-customer USD/token budgets (`402`, `X-AI-Gateway-Budget-Warning`), and admin key protection.
- **`internal/usage`**: Per-key/client/team/model token (sync + SSE streaming), image, MCP call, cost, and billable USD tracking with durable append-only JSONL ledger persistence and Prometheus `/metrics`.
- **`internal/provider`**: Extensible `Provider` interface + `Registry`:
  - `openai` — generic OpenAI-compatible pass-through (Ollama, vLLM, llama-server, OpenAI) with SSE streaming, usage extraction, and `X-AI-Gateway-{Model,Upstream,Tokens,Cost-USD}` headers
  - **Anthropic Messages API** (`POST /v1/messages`) translated onto OpenAI-compatible backends (including `system`, `tools`, `tool_use`, `tool_result`) + `model_aliases` and cross-model `fallback_models` chains
  - `decision` / `embeddings` — llama-server `/v1/systemone` and `/v1/embeddings` parity with `systemone-bifrost-shim`
  - `comfyui` — pooled OpenAI `/v1/images/generations` over ComfyUI workflow templates & node bindings
- **`internal/mcp`** + **`internal/toon`**: Streamable HTTP MCP gateway (`client[.site]` routing, `target` enum deduplication, cross-service canonical `mapped_tools`, tool filtering, pure-Go TOON v3.2 compression, `/mcp` + `/<service>/mcp` routes).
- **`internal/gateway`**: Atomic `Reloadable` wrapper (`SIGHUP` + `POST /admin/reload`) and admin endpoints:
  - `GET /health`, `GET /metrics`
  - `GET /admin/usage` (`?key_id=&client=&model=`), `GET /admin/pools`, `GET /admin/customers`
  - `GET /admin/billing/summary` (`?client=&from=&to=`), `GET /admin/billing/export.csv` (`?client=&from=&to=`)
  - `GET /admin/keys`, `POST /admin/keys`, `DELETE /admin/keys/{id}`
  - `POST /admin/reload`

## Admin UI (OpenID Connect)

Set `auth.oidc` and the gateway serves a browser admin UI at `/admin/ui/`
(usage, billing with CSV export, keys, pools, customers, reload), signed in
through an OpenID Connect provider such as Authentik:

```json
"auth": {
  "admin_key_env": "AIGW_ADMIN_KEY",
  "oidc": {
    "issuer": "https://auth.example.com/application/o/ai-gateway/",
    "client_id": "ai-gateway",
    "client_secret_env": "AIGW_OIDC_CLIENT_SECRET",
    "redirect_url": "https://gateway.example.com/admin/ui/callback",
    "session_key_env": "AIGW_SESSION_KEY",
    "allowed_groups": ["ai-gateway-admins"]
  }
}
```

- Sign-in is the authorization code flow with PKCE, state and nonce; the ID
  token's issuer, audience, expiry and nonce are checked, and the user must be
  in `allowed_groups` or `allowed_emails` (one is required; nobody else gets in).
- The session is an HMAC-signed, HttpOnly cookie keyed by `session_key_env`
  (32+ bytes), so it survives a hot reload. `session_hours` defaults to 8.
- A cookie-authenticated request that changes state must send
  `X-Requested-With: aigw`, which a cross-site page cannot.
- The admin Bearer key keeps working for scripts.

## Usage

```bash
go build -o ai-gateway ./cmd/ai-gateway

# Validate configuration
./ai-gateway validate -c config.example.json

# Run all subsystems on one listener (SIGHUP hot-reloads config)
./ai-gateway serve -c config.json

# Or run isolated systemd units from the same binary
./ai-gateway mcp    -c config.json -addr 0.0.0.0:8600
./ai-gateway llm    -c config.json -addr 0.0.0.0:8190
./ai-gateway images -c config.json -addr 0.0.0.0:8189
```

## Development

```bash
go vet ./...
go test -race ./...
```
