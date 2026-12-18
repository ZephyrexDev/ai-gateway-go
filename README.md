# ai-gateway-go

Unified, zero-dependency Go AI & MCP gateway with full headless Bifrost parity — combining multi-tenant MCP routing, TOON response compression, tiered/weighted failover scheduling across all model classes, virtual API keys with ACLs/rate-limits/budgets, durable per-key usage tracking, Prometheus metrics, and SIGHUP/API hot reload in a single static binary.

Supersedes:
- `mcp-gateway` (formerly `toon-proxy`)
- `comfyui-bifrost-shim`
- `systemone-bifrost-shim`

## Architecture

Zero external Go dependencies (`go.mod` is stdlib-only):

- **`internal/pool`**: Lock-free top-down tiered scheduler with weighted targets, per-target model overrides, ordered failover on transport/5xx errors, circuit-breaker cooldowns, bounded wait queueing (`queue_timeout_ms`), reservoir tie-breaking, and `max_in_flight` 503 `Retry-After` backpressure — shared across **all** model classes (`openai`, `decision`, `embeddings`, `comfyui`).
- **`internal/auth`**: Named virtual API keys (SHA-256 or env-var secret resolution), model ACLs (`allowed_models`), MCP service & `client[.site]` target ACLs (`allowed_mcp_services`, `allowed_mcp_targets`), sliding-window RPM & TPM rate limits (`429`), cumulative token budgets (`402`), and admin key protection.
- **`internal/usage`**: Per-key, per-client, and per-model token (sync + SSE streaming), image, and MCP call tracking with append-only JSONL ledger persistence (replayed on startup to restore budgets & totals) and Prometheus `/metrics`.
- **`internal/provider`**: Extensible `Provider` interface + `Registry`:
  - `openai` — generic OpenAI-compatible pass-through (Ollama, vLLM, llama-server, OpenAI) with SSE streaming & usage extraction
  - `decision` / `embeddings` — llama-server `/v1/systemone` and `/v1/embeddings` parity with `systemone-bifrost-shim`
  - `comfyui` — pooled OpenAI `/v1/images/generations` over ComfyUI workflow templates & node bindings
- **`internal/mcp`** + **`internal/toon`**: Streamable HTTP MCP gateway (`client[.site]` routing, `target` enum deduplication, cross-service canonical `mapped_tools`, tool filtering, pure-Go TOON v3.2 compression, `/mcp` + `/<service>/mcp` routes).
- **`internal/gateway`**: Atomic `Reloadable` wrapper (`SIGHUP` + `POST /admin/reload`) and admin endpoints:
  - `GET /health`, `GET /metrics`
  - `GET /admin/usage` (`?key_id=&client=&model=`), `GET /admin/pools`
  - `GET /admin/keys`, `POST /admin/keys`, `DELETE /admin/keys/{id}`
  - `POST /admin/reload`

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
