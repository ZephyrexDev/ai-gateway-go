# ai-gateway-go

Unified, zero-dependency Go AI & MCP gateway — combining multi-tenant MCP routing, TOON response compression, tiered LLM/decision/embedding scheduling, and ComfyUI image generation into one extensible single static binary.

Supersedes:
- `mcp-gateway` (formerly `toon-proxy`)
- `comfyui-bifrost-shim`
- `systemone-bifrost-shim`

## Architecture

Designed as a clean, extensible foundation (Bifrost-class gateway) with zero external Go dependencies:

- **`internal/pool`**: Lock-free, top-down tiered upstream scheduler with atomic `claimBelow`, reservoir-sampled tie breaking, and `max_in_flight` 503 `Retry-After` backpressure — shared across all model providers.
- **`internal/provider`**: Extensible `Provider` interface (`HandleChat`, `HandleEmbeddings`, `HandleImages`, `HandleSystemOne`) + `Registry`:
  - `openai` — generic OpenAI-compatible pass-through (vLLM, llama-server, Ollama, OpenAI) with SSE streaming and tiered pool routing
  - `decision` / `embeddings` — llama-server `/v1/systemone` and `/v1/embeddings` parity with `systemone-bifrost-shim`
  - `comfyui` — OpenAI `/v1/images/generations` over ComfyUI workflow templates & node bindings with caller-cancellation awareness
- **`internal/mcp`**: Streamable HTTP MCP reverse proxy & gateway:
  - Two-level `client[.site]` resolution (`zephyrex` -> `zephyrex.house`, `zephyrex.shop`, `globex`, `initech`)
  - Schema deduplication with injected `target` enum
  - Declarative cross-service canonical tool mapping (`mapped_tools` with `arg_map` + `defaults`, e.g. unified kanban across Nextcloud Deck and ERPNext)
  - Per-service tool filtering (`enabled_tools`, `disabled_tools`, `disabled_prefixes`)
  - Combined `/mcp` and per-service `/<service>/mcp` routes
- **`internal/toon`**: Pure-Go TOON v3.2 encoder for JSON tool-response compression.
- **`internal/middleware`**: Composable HTTP middleware chain (`RequestID`, structured `slog` access logs, `VirtualKeyAuth`, ready for rate-limiting, budgets, and OTel).

## Usage

```bash
go build -o ai-gateway ./cmd/ai-gateway

# Validate configuration
./ai-gateway validate -c config.example.json

# Run all subsystems on one listener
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
