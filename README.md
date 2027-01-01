# ai-gateway-go

Unified, dependency-free (optional Postgres) Go AI & MCP gateway with full headless Bifrost parity — combining multi-tenant MCP routing, TOON response compression, tiered/weighted failover scheduling across all model classes, virtual API keys with ACLs/rate-limits/budgets, durable per-key usage tracking, Prometheus metrics, and SIGHUP/API hot reload in a single static binary.

Supersedes:
- `mcp-gateway` (formerly `toon-proxy`)
- `comfyui-bifrost-shim`
- `systemone-bifrost-shim`

## Architecture

The default build has zero external Go dependencies. The one optional
dependency, `pgx`, is linked only into binaries built with `-tags postgres`,
which add the Postgres usage backend (`internal/usage/pgusage`) for high volume:

- **`internal/pool`**: Lock-free top-down tiered scheduler with weighted targets, per-target model overrides, ordered failover on transport/5xx errors, circuit-breaker cooldowns, bounded wait queueing (`queue_timeout_ms`), reservoir tie-breaking, `max_in_flight` 503 `Retry-After` backpressure (pool-wide, and per target: a target's own `max_in_flight` caps that endpoint alone), and optional prefix affinity (`prefix_affinity_chars`: requests whose prompts share their first N bytes pin to the same upstream by rendezvous hashing, so its prompt/KV cache is reused; a full, cooling or already-tried pin falls back to least-loaded) — shared across **all** model classes (`openai`, `decision`, `embeddings`, `comfyui`).
- **`internal/billing`**: Multi-tenant pricing catalog (`input_per_1m_usd`, `cached_input_per_1m_usd`, `output_per_1m_usd`, `image_usd`, `mcp_call_usd`, retail overrides), per-customer `markup_pct`, monthly USD budgets (`monthly_budget_usd`, `soft_budget_pct`, `hard_cap`, `billing_cycle_day`), and invoice-ready JSON & CSV export.
- **`internal/auth`**: Named virtual API keys (`key_env` / `key_sha256`), `client`/`team`/`tags`, key expiration (`expires_at`), model ACLs, MCP service & `client[.site]` target ACLs, identity-provider (Authentik) access tokens mapped by group to a key's permissions, per-key MCP tool ACLs (`allowed_mcp_tools` / `denied_mcp_tools` as `<service>:<tool>`, `*` and `prefix*` patterns, deny wins; a key's `tools/list` shows only what it may call, so a key can be held to an MCP server's read tools), sliding-window RPM/TPM rate limits (`429`), per-key & per-customer USD/token budgets (`402`, `X-AI-Gateway-Budget-Warning`), and admin key protection.
- **`internal/usage`**: Per-key/client/team/model token (sync + SSE streaming), image, MCP call, cost, and billable USD tracking with Prometheus `/metrics`, persisted through a backend:
  - `jsonl` (default) — an append-only ledger replayed into memory at start; simple, for modest volume.
  - `postgres` (`-tags postgres`) — records queue in memory and one writer `COPY`s them in batches, upserting a daily rollup in the same transaction. Totals and budgets seed from the rollup and billing reports run as SQL, so memory never holds the record history. While Postgres refuses writes, batches spill to a JSONL spool (`spool_path`) and are re-imported when it answers. `/metrics` adds `ai_gateway_usage_pg_{written,spooled,dropped,write_errors}_total` and `ai_gateway_usage_pg_queue_depth`.
- **`internal/provider`**: Extensible `Provider` interface + `Registry`:
  - `openai` — generic OpenAI-compatible pass-through (Ollama, vLLM, llama-server, OpenAI) with SSE streaming, usage extraction, and `X-AI-Gateway-{Model,Upstream,Tokens,Cost-USD}` headers
  - **Anthropic Messages API** (`POST /v1/messages`) translated onto OpenAI-compatible backends (including `system`, `tools`, `tool_use`, `tool_result`) + `model_aliases` and cross-model `fallback_models` chains
  - `decision` / `embeddings` — llama-server `/v1/systemone` and `/v1/embeddings` parity with `systemone-bifrost-shim`
  - `comfyui` — pooled OpenAI `/v1/images/generations` over ComfyUI workflow templates & node bindings
  - `audio` — the OpenAI audio surface (`/v1/audio/speech`, `/transcriptions`, `/translations`, `/voices`). With the default `audio_api` (`openai`) it passes through to OpenAI-compatible speech servers: Speaches, faster-whisper-server, LocalAI, Kokoro-FastAPI, openedai-speech, Chatterbox, Orpheus-FastAPI and vLLM. `audio_api` bridges the servers with an API of their own: `whisper_cpp` (whisper.cpp's `/inference`, transcribe and translate), `piper` (Piper's HTTP server), `coqui` (Coqui TTS `tts-server`), `xtts` (xtts-api-server) and `wyoming` (the Wyoming protocol at `tcp://host:port`: Home Assistant's faster-whisper and piper, both directions). `voice` and `language` set the defaults. Bridged speech arrives as WAV; `wav` is always served and `pcm` from 24 kHz mono voices, while `mp3`, `opus`, `aac` and `flac`, and non-WAV uploads to a Wyoming server, need `ffmpeg` on the host (`ffmpeg` names another binary). A request the upstream cannot serve, such as timestamps from Wyoming, gets a 400 that says so.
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

## Identity-provider tokens on /v1 and /mcp

Set `auth.token_auth` and callers may present an access token from an OpenID
Connect provider such as Authentik instead of a virtual key. The caller's groups
pick a virtual key, and that key's model, MCP service, target and tool limits,
rate limits and budgets apply:

```json
"auth": {
  "virtual_keys": [
    {"id": "netbox-reader", "token_only": true,
     "allowed_mcp_services": ["netbox"],
     "allowed_mcp_tools": ["netbox:netbox_get_*", "netbox:netbox_search_objects"]},
    {"id": "ai-users", "token_only": true, "allowed_models": ["*"], "rpm_limit": 60}
  ],
  "token_auth": {
    "issuer": "https://auth.example.com/application/o/ai-gateway/",
    "audiences": ["ai-gateway"],
    "groups": [
      {"group": "AI Users", "key_id": "ai-users"},
      {"group": "NetBox Readers", "key_id": "netbox-reader"}
    ]
  }
}
```

- A Bearer value shaped like a JWT is checked as a token; anything else is a
  virtual key, so both kinds of caller work side by side.
- Only RS256/384/512 and ES256/384/512 signatures are accepted, against the keys
  the issuer publishes (`jwks_uri` from its discovery document). In Authentik,
  give the OAuth2 provider a signing key: without one it signs with HS256, which
  the gateway refuses. The issuer, audience (`audiences`: the client ids whose
  tokens are accepted), `exp` and `nbf` are checked, with 60 s of clock skew.
  Authentik gives each application its own issuer unless the provider's issuer
  mode is global, so tokens from one `issuer` only are accepted.
- `groups` is ordered: the first group the caller holds decides the key. A
  caller in none of them gets 401. `groups_claim` (default `groups`) and
  `user_claim` (default `preferred_username`, then `sub`) name the claims.
- `token_only: true` declares a key with no secret of its own, used only through
  `groups`. Usage is recorded under the key, with tags `auth=token` and
  `user=<user>`; the key's rate limits and budgets are shared by everyone mapped
  to it.
- Signing keys are read on first use and every `keys_refresh_minutes` (default
  60), and again (at most once a minute) when a token names an unknown key id.
  While the provider is unreachable the keys already held keep working; before
  any are held, token callers get 503.
- For a machine caller, use an Authentik service account with the client
  credentials grant; with the `profile` scope its groups are in the token like
  a person's.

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

### Postgres usage backend

```bash
go build -tags postgres -o ai-gateway ./cmd/ai-gateway
```

```json
"usage": {
  "backend": "postgres",
  "postgres": {
    "dsn_env": "AI_GATEWAY_USAGE_DSN",
    "table": "usage_records",
    "batch_size": 1000,
    "flush_interval_ms": 250,
    "queue_size": 65536,
    "spool_path": "/var/lib/ai-gateway/usage-spool.jsonl",
    "max_conns": 4
  }
}
```

The connection string comes from the environment variable `dsn_env` names
(libpq `key=value` or a `postgres://` URL), never from the config file. The
gateway creates `<table>` and `<table>_daily` if they are missing, so its role
needs `CREATE` on the schema. A binary built without the tag refuses
`"backend": "postgres"` at start and in `validate`.

### Importing Bifrost's request log

A gateway replacing Bifrost can take over its history. The postgres build's
`import-bifrost` subcommand reads Bifrost's logstore table (`logs`) and writes
each completed request into the usage store the config names, through the same
transaction as live records (raw rows and the daily rollup together):

```bash
BIFROST_PG_DSN=postgres://… ai-gateway import-bifrost --config config.json --dry-run
BIFROST_PG_DSN=postgres://… ai-gateway import-bifrost --config config.json
```

- Each row keeps Bifrost's id as `request_id` `bifrost:<id>`, its virtual key as
  `key_id` (`anonymous` without one), and `<provider>/<model>` as the model.
  Tags record `source=bifrost`, the virtual key's name, a fallback attempt's
  parent and streaming.
- Chat, text, responses, embeddings, image and audio calls are imported; model
  lists, files, batches and rows still `processing` are skipped.
- Rows are read oldest first in batches; a re-run resumes after the last row
  written and never counts one twice. Run it after Bifrost stops taking
  traffic. `--source-dsn-env` and `--source-table` override the defaults.
- On Bifrost's own host, `--source-config <bifrost data dir>/.config/bifrost/config.json`
  takes the DSN from its `logs_store` instead, so no copy of Bifrost's database
  password is needed (the environment variable wins when set).

## Agent message hub

`ai-gateway bus-router` runs the central router of the
[ai-bus-go](https://github.com/ZephyrexDev/ai-bus-go) agent message bus. Each host's
`ai-bus` broker keeps one TLS connection to it, and the router carries messages
between agents on different hosts by name, holding mail for a host that is offline.
It enforces the bus's loop-safety rules.

It runs as its own process and unit, apart from `serve`, so a bus fault never takes LLM
routing with it. It reads no gateway config; its settings are ai-bus-go's:

| Setting | Meaning |
|---|---|
| `AI_BUS_ROUTER_LISTEN` | `host:port` to listen on (TLS 1.3 only) |
| `AI_BUS_ROUTER_STATE` | state file: names, queued mail, counters (written 0600) |
| `AI_BUS_ROUTER_CERT_FILE`, `AI_BUS_ROUTER_KEY_FILE` | server certificate and key; the key must not be readable by group or others |
| `AI_BUS_ROUTER_HOSTS_FILE` | one `<host-id> <sha256 hex of its token>` line per host; the router never holds a token |
| `AI_BUS_ROUTER_DISABLED` | off-switch file (default `router.disabled` beside the state file) |
| `AI_BUS_ROUTER_RETENTION_SECONDS`, `AI_BUS_ROUTER_RETENTION_COUNT` | optional expiry of held mail; unset holds it indefinitely |

A missing or bad setting exits 64, and an unreadable state file exits 2.

## Development

```bash
make check   # tidy, gofmt, vet, golangci-lint, race tests + coverage ratchet, build
```

`make` vets, lints and tests with `-tags postgres` (a superset of the default
build) and builds both variants. The Postgres integration test runs only when
`AI_GATEWAY_PG_TEST_DSN` names a disposable database.
