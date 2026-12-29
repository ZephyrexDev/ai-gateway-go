// SPDX-License-Identifier: AGPL-3.0-or-later

// Package config loads and validates the unified ai-gateway-go configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ZephyrexDev/ai-gateway-go/internal/auth"
	"github.com/ZephyrexDev/ai-gateway-go/internal/billing"
	"github.com/ZephyrexDev/ai-gateway-go/internal/pool"
)

// ServerConfig controls HTTP listener settings.
type ServerConfig struct {
	Addr        string `json:"addr,omitempty"`         // default "127.0.0.1:8600"
	DefaultToon *bool  `json:"default_toon,omitempty"` // default true
	// MaxBodyMB caps every request body in MiB (0 uses 64); a larger body gets 413.
	MaxBodyMB int64 `json:"max_body_mb,omitempty"`
}

// AuthConfig configures virtual API keys and admin authentication.
type AuthConfig struct {
	// VirtualKeys defines named, scoped virtual API keys with ACLs, rate limits, and budgets.
	VirtualKeys []auth.KeySpec `json:"virtual_keys,omitempty"`
	// VirtualKeysEnv is the legacy flat list of env vars accepted as unscoped Bearer keys.
	VirtualKeysEnv []string `json:"virtual_keys_env,omitempty"`
	// AdminKeyEnv names the env var holding the Bearer token for /admin/* endpoints.
	AdminKeyEnv string `json:"admin_key_env,omitempty"`
	// AllowAnonymous permits unauthenticated requests when virtual keys are configured
	// (matching Bifrost's enforce_auth_on_inference=false); tokens that ARE sent are still strictly validated.
	AllowAnonymous bool `json:"allow_anonymous,omitempty"`
	// AnonymousKeyID optionally attributes unauthenticated callers to a configured KeySpec
	// for rate limits, model ACLs, and usage/billing attribution.
	AnonymousKeyID string `json:"anonymous_key_id,omitempty"`
	// OIDC, when set, serves the browser admin UI at /admin/ui/ behind an
	// OpenID Connect sign-in (Authentik). The admin Bearer key keeps working.
	OIDC *OIDCConfig `json:"oidc,omitempty"`
	// TokenAuth, when set, also admits callers on /v1 and /mcp that present an
	// access token (JWT) signed by an OpenID Connect provider such as Authentik.
	// The caller's groups pick a virtual key from Groups, whose permissions apply.
	TokenAuth *TokenAuthConfig `json:"token_auth,omitempty"`
}

// TokenAuthConfig accepts identity-provider access tokens as API credentials.
type TokenAuthConfig struct {
	// Issuer is the token's iss and the discovery base; for Authentik
	// https://<authentik>/application/o/<application slug>/ (trailing slash included).
	Issuer string `json:"issuer"`
	// Audiences lists accepted aud values: the OAuth2 providers' client ids.
	Audiences []string `json:"audiences"`
	// GroupsClaim names the groups claim (default "groups").
	GroupsClaim string `json:"groups_claim,omitempty"`
	// UserClaim names the claim recorded as the usage "user" tag
	// (default "preferred_username", falling back to "sub").
	UserClaim string `json:"user_claim,omitempty"`
	// Groups maps provider groups to virtual keys, first match wins; a caller in
	// none of them is refused.
	Groups []auth.GroupKey `json:"groups"`
	// KeysRefreshMinutes re-reads the provider's signing keys (default 60).
	KeysRefreshMinutes int `json:"keys_refresh_minutes,omitempty"`
}

func (t *TokenAuthConfig) validate(keys []auth.KeySpec) error {
	switch {
	case strings.TrimSpace(t.Issuer) == "":
		return errors.New("auth.token_auth.issuer is required")
	case len(t.Audiences) == 0:
		return errors.New("auth.token_auth.audiences needs at least one client id")
	case len(t.Groups) == 0:
		return errors.New("auth.token_auth.groups needs at least one group → key_id mapping")
	}
	ids := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		ids[k.ID] = struct{}{}
	}
	for _, g := range t.Groups {
		if strings.TrimSpace(g.Group) == "" || strings.TrimSpace(g.KeyID) == "" {
			return errors.New("auth.token_auth.groups entries need group and key_id")
		}
		if _, ok := ids[g.KeyID]; !ok {
			return fmt.Errorf("auth.token_auth.groups: group %q maps to key_id %q, which is not in auth.virtual_keys", g.Group, g.KeyID)
		}
	}
	return nil
}

// OIDCConfig configures the admin UI's OpenID Connect sign-in.
type OIDCConfig struct {
	// Issuer is the provider's issuer URL; discovery is read from
	// <issuer>/.well-known/openid-configuration.
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	// ClientSecretEnv names the env var holding the client secret (empty for a public client).
	ClientSecretEnv string `json:"client_secret_env,omitempty"`
	// RedirectURL is this gateway's callback, ending in /admin/ui/callback.
	RedirectURL string `json:"redirect_url"`
	// SessionKeyEnv names the env var holding the session signing key (32+ bytes).
	SessionKeyEnv string `json:"session_key_env"`
	// AllowedGroups and AllowedEmails admit a signed-in user by the ID token's
	// groups or email claim. At least one must be set: nobody else gets in.
	AllowedGroups []string `json:"allowed_groups,omitempty"`
	AllowedEmails []string `json:"allowed_emails,omitempty"`
	// SessionHours is the admin session's lifetime (default 8).
	SessionHours int `json:"session_hours,omitempty"`
}

func (o *OIDCConfig) validate() error {
	switch {
	case strings.TrimSpace(o.Issuer) == "":
		return errors.New("auth.oidc.issuer is required")
	case strings.TrimSpace(o.ClientID) == "":
		return errors.New("auth.oidc.client_id is required")
	case strings.TrimSpace(o.RedirectURL) == "":
		return errors.New("auth.oidc.redirect_url is required")
	case strings.TrimSpace(o.SessionKeyEnv) == "":
		return errors.New("auth.oidc.session_key_env is required")
	case len(o.AllowedGroups) == 0 && len(o.AllowedEmails) == 0:
		return errors.New("auth.oidc needs allowed_groups or allowed_emails")
	}
	return nil
}

// UsageConfig configures per-key usage tracking and persistence.
type UsageConfig struct {
	// Backend selects where usage records persist: "jsonl" (the default; LogPath,
	// replayed into memory at start) or "postgres" (Postgres answers reports
	// itself, for high volume; needs a binary built with -tags postgres).
	Backend string `json:"backend,omitempty"`
	// LogPath is an optional append-only JSONL file for durable usage & budget persistence.
	LogPath string `json:"log_path,omitempty"`
	// Postgres configures the "postgres" backend.
	Postgres *PostgresUsageConfig `json:"postgres,omitempty"`
}

// PostgresUsageConfig configures the optional Postgres usage backend.
type PostgresUsageConfig struct {
	// DSNEnv names the environment variable holding the connection string
	// (libpq key=value or postgres:// URL). The DSN itself never sits in config.
	DSNEnv string `json:"dsn_env"`
	// Table is the raw record table (default "usage_records"); the daily
	// rollup is Table+"_daily".
	Table string `json:"table,omitempty"`
	// BatchSize is the most records written in one COPY (default 1000).
	BatchSize int `json:"batch_size,omitempty"`
	// QueueSize is the buffer between requests and the writer (default 65536).
	QueueSize int `json:"queue_size,omitempty"`
	// FlushIntervalMs bounds how long a record waits to be written (default 250).
	FlushIntervalMs int `json:"flush_interval_ms,omitempty"`
	// SpoolPath is a JSONL file batches spill to while Postgres refuses them;
	// they are re-imported once it answers. Empty: batches are retried, then dropped
	// and counted.
	SpoolPath string `json:"spool_path,omitempty"`
	// MaxConns caps the connection pool (default 4).
	MaxConns int `json:"max_conns,omitempty"`
}

// usageTableRE keeps the table a plain lower-case identifier with room for the
// "_daily" rollup suffix and index names inside Postgres's 63-byte limit.
var usageTableRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,39}$`)

func (u UsageConfig) validate() error {
	switch u.UsageBackend() {
	case "jsonl":
		return nil
	case "postgres":
	default:
		return fmt.Errorf("usage.backend %q: expected jsonl or postgres", u.Backend)
	}
	if u.Postgres == nil || strings.TrimSpace(u.Postgres.DSNEnv) == "" {
		return errors.New(`usage.backend "postgres" requires usage.postgres.dsn_env`)
	}
	if t := u.Postgres.Table; t != "" && !usageTableRE.MatchString(t) {
		return fmt.Errorf("usage.postgres.table %q must match %s", t, usageTableRE)
	}
	if u.Postgres.BatchSize < 0 || u.Postgres.QueueSize < 0 || u.Postgres.FlushIntervalMs < 0 || u.Postgres.MaxConns < 0 {
		return errors.New("usage.postgres sizes and intervals must not be negative")
	}
	return nil
}

// UsageBackend returns the effective backend name ("jsonl" or "postgres").
func (u UsageConfig) UsageBackend() string {
	if strings.TrimSpace(u.Backend) == "" {
		return "jsonl"
	}
	return strings.ToLower(strings.TrimSpace(u.Backend))
}

// ModelConfig defines one OpenAI-surface model routed by the gateway.
// Kind selects the backend adapter:
//   - "openai"     : generic OpenAI-compatible chat/embeddings/audio upstream (vLLM, llama-server, Ollama, OpenAI)
//   - "audio"      : OpenAI-compatible audio upstream (/v1/audio/{speech,transcriptions,translations,voices})
//   - "decision"   : llama-server /v1/systemone decision model (systemone-bifrost-shim)
//   - "embeddings" : llama-server --embedding /v1/embeddings pass-through
//   - "comfyui"    : ComfyUI workflow image generation (comfyui-bifrost-shim)
type ModelConfig struct {
	Kind string `json:"kind"`
	// Upstream pool (used by openai, decision, embeddings)
	pool.Spec
	// UpstreamModel optionally rewrites the "model" field sent to the upstream.
	UpstreamModel string `json:"upstream_model,omitempty"`
	// APIKeyEnv optionally resolves a Bearer token from env for upstream auth.
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// TimeoutSec overrides the upstream timeout (0 uses the provider default).
	// For openai/embeddings models it bounds only the wait for response
	// headers, so a long streamed completion is never cut off mid-stream; for
	// decision and comfyui models it bounds the whole request.
	TimeoutSec float64 `json:"timeout_sec,omitempty"`

	// Audio fields (when Kind == "audio"). AudioAPI names the upstream's own API:
	//   - "openai" (default): OpenAI /v1/audio/* as is (Speaches, faster-whisper-server,
	//     LocalAI, Kokoro-FastAPI, openedai-speech, Chatterbox, Orpheus-FastAPI, vLLM)
	//   - "whisper_cpp": whisper.cpp's server (POST /inference), speech to text
	//   - "piper": Piper's HTTP server (POST / with JSON), text to speech
	//   - "coqui": Coqui TTS's tts-server (GET /api/tts), text to speech
	//   - "xtts": xtts-api-server (POST /tts_to_audio/), text to speech
	//   - "wyoming": the Wyoming protocol over tcp://host:port (Home Assistant's
	//     faster-whisper and piper add-ons), both directions
	AudioAPI string `json:"audio_api,omitempty"`
	// Voice is the voice or speaker used when a speech request names none.
	Voice string `json:"voice,omitempty"`
	// Language is the language sent when a request names none (coqui, xtts, wyoming).
	Language string `json:"language,omitempty"`
	// FFmpeg is the ffmpeg binary used for audio formats an upstream cannot produce
	// or read (default "ffmpeg" on PATH; without it only wav and pcm are served).
	FFmpeg string `json:"ffmpeg,omitempty"`

	// ComfyUI-specific fields (when Kind == "comfyui")
	ComfyUIURL string              `json:"comfyui_url,omitempty"`
	Workflow   string              `json:"workflow,omitempty"`
	Checkpoint string              `json:"checkpoint,omitempty"`
	Bindings   map[string][]string `json:"bindings,omitempty"`
	Defaults   map[string]any      `json:"defaults,omitempty"`
}

// ProviderConfig defines a dynamic OpenAI-compatible provider namespace
// (Bifrost-style "<provider>/<model>" prefix routing with live /v1/models discovery).
type ProviderConfig struct {
	pool.Spec
	// APIKeyEnv optionally resolves a Bearer token from env for upstream auth.
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// TimeoutSec bounds the wait for the upstream's response headers (0 uses
	// the default 120s). A streamed body that has started is never cut off by it.
	TimeoutSec float64 `json:"timeout_sec,omitempty"`
	// DiscoveryTTLSec caches GET /v1/models discovery per provider (default 30s; <0 disables discovery).
	DiscoveryTTLSec float64 `json:"discovery_ttl_sec,omitempty"`
	// StripPrefix strips "<provider>/" from the model name sent upstream (default true).
	StripPrefix *bool `json:"strip_prefix,omitempty"`
}

// ShouldStripPrefix returns whether "<provider>/" should be stripped before forwarding (default true).
func (p ProviderConfig) ShouldStripPrefix() bool {
	if p.StripPrefix == nil {
		return true
	}
	return *p.StripPrefix
}

// MCPSiteConfig is one concrete upstream MCP endpoint belonging to a client.
type MCPSiteConfig struct {
	URL        string            `json:"url"`
	TokenEnv   string            `json:"token_env,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	TimeoutSec float64           `json:"timeout_sec,omitempty"`
}

// ResolvedHeaders returns HTTP headers including any Bearer token resolved from TokenEnv.
func (s MCPSiteConfig) ResolvedHeaders(getenv func(string) string) map[string]string {
	if getenv == nil {
		getenv = os.Getenv
	}
	out := make(map[string]string, len(s.Headers)+1)
	for k, v := range s.Headers {
		out[k] = v
	}
	if s.TokenEnv != "" {
		if tok := strings.TrimSpace(getenv(s.TokenEnv)); tok != "" {
			if _, exists := out["Authorization"]; !exists {
				out["Authorization"] = "Bearer " + tok
			}
		}
	}
	return out
}

// MCPClientConfig groups one or more sites under a client/tenant with a primary site.
type MCPClientConfig struct {
	Primary string                   `json:"primary,omitempty"`
	Sites   map[string]MCPSiteConfig `json:"sites,omitempty"`
	// Shorthand for single-site clients (url/token_env/headers/timeout_sec directly on client).
	URL        string            `json:"url,omitempty"`
	TokenEnv   string            `json:"token_env,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	TimeoutSec float64           `json:"timeout_sec,omitempty"`
}

// Normalize expands single-site shorthand into Sites["main"] and validates Primary.
func (c *MCPClientConfig) Normalize(clientName string) error {
	if len(c.Sites) == 0 {
		if strings.TrimSpace(c.URL) == "" {
			return fmt.Errorf("client %q must define either sites or url", clientName)
		}
		siteName := c.Primary
		if siteName == "" {
			siteName = "main"
		}
		c.Primary = siteName
		c.Sites = map[string]MCPSiteConfig{
			siteName: {
				URL:        strings.TrimSpace(c.URL),
				TokenEnv:   c.TokenEnv,
				Headers:    c.Headers,
				TimeoutSec: c.TimeoutSec,
			},
		}
	}
	if c.Primary == "" {
		keys := make([]string, 0, len(c.Sites))
		for k := range c.Sites {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		c.Primary = keys[0]
	}
	if _, ok := c.Sites[c.Primary]; !ok {
		return fmt.Errorf("client %q primary site %q not found in sites", clientName, c.Primary)
	}
	for sname, s := range c.Sites {
		if strings.TrimSpace(s.URL) == "" {
			return fmt.Errorf("client %q site %q requires non-empty url", clientName, sname)
		}
		if s.TimeoutSec <= 0 {
			s.TimeoutSec = 30
			c.Sites[sname] = s
		}
	}
	return nil
}

// MCPServiceConfig is one logical MCP service multiplexed across client[.site] endpoints.
type MCPServiceConfig struct {
	DefaultClient    string                     `json:"default_client,omitempty"`
	Clients          map[string]MCPClientConfig `json:"clients,omitempty"`
	Toon             *bool                      `json:"toon,omitempty"`
	EnabledTools     []string                   `json:"enabled_tools,omitempty"`
	DisabledTools    []string                   `json:"disabled_tools,omitempty"`
	DisabledPrefixes []string                   `json:"disabled_prefixes,omitempty"`

	// Single-target shorthand (e.g. netbox, semaphore).
	URL        string            `json:"url,omitempty"`
	TokenEnv   string            `json:"token_env,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	TimeoutSec float64           `json:"timeout_sec,omitempty"`
}

// Normalize expands single-target shorthand and validates all clients/sites.
func (s *MCPServiceConfig) Normalize(name string, defaultToon bool) error {
	if s.Toon == nil {
		v := defaultToon
		s.Toon = &v
	}
	if len(s.Clients) == 0 {
		if strings.TrimSpace(s.URL) == "" {
			return fmt.Errorf("mcp service %q must define either clients or url", name)
		}
		cname := s.DefaultClient
		if cname == "" {
			cname = "default"
		}
		s.DefaultClient = cname
		s.Clients = map[string]MCPClientConfig{
			cname: {
				URL:        s.URL,
				TokenEnv:   s.TokenEnv,
				Headers:    s.Headers,
				TimeoutSec: s.TimeoutSec,
			},
		}
	}
	for cname, c := range s.Clients {
		if err := c.Normalize(cname); err != nil {
			return fmt.Errorf("mcp service %q: %w", name, err)
		}
		s.Clients[cname] = c
	}
	if s.DefaultClient == "" && len(s.Clients) == 1 {
		for cname := range s.Clients {
			s.DefaultClient = cname
		}
	}
	if s.DefaultClient != "" {
		if _, ok := s.Clients[s.DefaultClient]; !ok {
			return fmt.Errorf("mcp service %q default_client %q not in clients", name, s.DefaultClient)
		}
	}
	return nil
}

// IsMultiTarget reports whether the service spans multiple clients or sites.
func (s MCPServiceConfig) IsMultiTarget() bool {
	if len(s.Clients) > 1 {
		return true
	}
	for _, c := range s.Clients {
		if len(c.Sites) > 1 {
			return true
		}
	}
	return false
}

// PrimarySite returns the site used for tool schema discovery.
func (s MCPServiceConfig) PrimarySite() MCPSiteConfig {
	cname := s.DefaultClient
	if cname == "" {
		keys := make([]string, 0, len(s.Clients))
		for k := range s.Clients {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		cname = keys[0]
	}
	c := s.Clients[cname]
	return c.Sites[c.Primary]
}

// ValidSelectors returns sorted client and client.site selectors.
func (s MCPServiceConfig) ValidSelectors() []string {
	cnames := make([]string, 0, len(s.Clients))
	for k := range s.Clients {
		cnames = append(cnames, k)
	}
	sort.Strings(cnames)
	var out []string
	for _, cname := range cnames {
		out = append(out, cname)
		c := s.Clients[cname]
		if len(c.Sites) > 1 {
			snames := make([]string, 0, len(c.Sites))
			for sk := range c.Sites {
				snames = append(snames, sk)
			}
			sort.Strings(snames)
			for _, sname := range snames {
				out = append(out, cname+"."+sname)
			}
		}
	}
	return out
}

// Resolve maps a client or client.site selector (or empty -> default_client primary)
// to its canonical key ("client.site") and MCPSiteConfig.
func (s MCPServiceConfig) Resolve(target string) (string, MCPSiteConfig, error) {
	raw := strings.TrimSpace(target)
	if raw == "" {
		if s.DefaultClient == "" {
			return "", MCPSiteConfig{}, fmt.Errorf("target required (valid: %s)", strings.Join(s.ValidSelectors(), ", "))
		}
		c := s.Clients[s.DefaultClient]
		return c.PrimaryKey(s.DefaultClient), c.Sites[c.Primary], nil
	}
	var cname, sname string
	if idx := strings.IndexByte(raw, '.'); idx >= 0 {
		cname, sname = raw[:idx], raw[idx+1:]
		if cname == "" || sname == "" || strings.ContainsRune(sname, '.') {
			return "", MCPSiteConfig{}, fmt.Errorf("invalid target %q: expected 'client' or 'client.site'", raw)
		}
	} else {
		cname = raw
	}
	c, ok := s.Clients[cname]
	if !ok {
		return "", MCPSiteConfig{}, fmt.Errorf("unknown client %q (valid: %s)", cname, strings.Join(s.ValidSelectors(), ", "))
	}
	if sname == "" {
		sname = c.Primary
	}
	site, ok := c.Sites[sname]
	if !ok {
		snames := make([]string, 0, len(c.Sites))
		for k := range c.Sites {
			snames = append(snames, k)
		}
		sort.Strings(snames)
		return "", MCPSiteConfig{}, fmt.Errorf("unknown site %q for client %q (valid: %s)", sname, cname, strings.Join(snames, ", "))
	}
	return cname + "." + sname, site, nil
}

// PrimaryKey returns "<client>.<primary>".
func (c MCPClientConfig) PrimaryKey(clientName string) string {
	return clientName + "." + c.Primary
}

// AllowsTool checks enabled/disabled tool filters.
func (s MCPServiceConfig) AllowsTool(name string) bool {
	if len(s.EnabledTools) > 0 {
		found := false
		for _, allowed := range s.EnabledTools {
			if allowed == name {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for _, blocked := range s.DisabledTools {
		if blocked == name {
			return false
		}
	}
	for _, prefix := range s.DisabledPrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// MappedTargetRoute binds one selector of a canonical mapped tool to a backend MCP tool.
type MappedTargetRoute struct {
	Service      string            `json:"service"`
	Target       string            `json:"target,omitempty"`
	UpstreamTool string            `json:"upstream_tool"`
	ArgMap       map[string]string `json:"arg_map,omitempty"`
	Defaults     map[string]any    `json:"defaults,omitempty"`
}

// MappedToolConfig exposes one canonical tool across heterogeneous upstream services.
type MappedToolConfig struct {
	Description   string                       `json:"description"`
	InputSchema   map[string]any               `json:"input_schema,omitempty"`
	DefaultTarget string                       `json:"default_target,omitempty"`
	Toon          *bool                        `json:"toon,omitempty"`
	Routes        map[string]MappedTargetRoute `json:"routes"`
}

// ResolveRoute resolves a selector (or bare client prefix when unambiguous) to a route.
func (m MappedToolConfig) ResolveRoute(target string) (string, MappedTargetRoute, error) {
	raw := strings.TrimSpace(target)
	if raw == "" {
		if m.DefaultTarget == "" {
			return "", MappedTargetRoute{}, fmt.Errorf("target required (valid: %s)", strings.Join(m.ValidSelectors(), ", "))
		}
		return m.DefaultTarget, m.Routes[m.DefaultTarget], nil
	}
	if r, ok := m.Routes[raw]; ok {
		return raw, r, nil
	}
	if !strings.ContainsRune(raw, '.') {
		prefix := raw + "."
		var matches []string
		for k := range m.Routes {
			if strings.HasPrefix(k, prefix) {
				matches = append(matches, k)
			}
		}
		if len(matches) == 1 {
			return matches[0], m.Routes[matches[0]], nil
		}
	}
	return "", MappedTargetRoute{}, fmt.Errorf("unknown target %q (valid: %s)", raw, strings.Join(m.ValidSelectors(), ", "))
}

// ValidSelectors returns sorted route keys.
func (m MappedToolConfig) ValidSelectors() []string {
	out := make([]string, 0, len(m.Routes))
	for k := range m.Routes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// MCPConfig holds all MCP services and cross-service mapped tools.
type MCPConfig struct {
	Services    map[string]MCPServiceConfig `json:"services,omitempty"`
	MappedTools map[string]MappedToolConfig `json:"mapped_tools,omitempty"`
}

// GatewayConfig is the top-level ai-gateway-go configuration.
type GatewayConfig struct {
	Server         ServerConfig                  `json:"server,omitempty"`
	Auth           AuthConfig                    `json:"auth,omitempty"`
	Usage          UsageConfig                   `json:"usage,omitempty"`
	Customers      []billing.CustomerConfig      `json:"customers,omitempty"`
	Pricing        map[string]billing.ModelPrice `json:"pricing,omitempty"`
	ModelAliases   map[string]string             `json:"model_aliases,omitempty"`
	FallbackModels map[string][]string           `json:"fallback_models,omitempty"`
	DefaultImage   string                        `json:"default_image_model,omitempty"`
	WorkflowsDir   string                        `json:"workflows_dir,omitempty"`
	Models         map[string]ModelConfig        `json:"models,omitempty"`
	Providers      map[string]ProviderConfig     `json:"providers,omitempty"`
	MCP            MCPConfig                     `json:"mcp,omitempty"`
	BaseDir        string                        `json:"-"` // directory of the loaded config file
}

// DefaultToon returns the global TOON default (true if unset).
func (g GatewayConfig) DefaultToon() bool {
	if g.Server.DefaultToon == nil {
		return true
	}
	return *g.Server.DefaultToon
}

// Load parses and validates a JSON configuration file.
func Load(path string) (*GatewayConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := Parse(raw, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates raw JSON config bytes.
func Parse(raw []byte, baseDir string) (*GatewayConfig, error) {
	var cfg GatewayConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode config JSON: %w", err)
	}
	cfg.BaseDir = baseDir
	if cfg.Server.Addr == "" {
		cfg.Server.Addr = "127.0.0.1:8600"
	}
	defaultToon := cfg.DefaultToon()

	for name, svc := range cfg.MCP.Services {
		if err := svc.Normalize(name, defaultToon); err != nil {
			return nil, err
		}
		cfg.MCP.Services[name] = svc
	}
	for tname, mt := range cfg.MCP.MappedTools {
		if len(mt.Routes) == 0 {
			return nil, fmt.Errorf("mapped tool %q must define at least one route", tname)
		}
		if mt.DefaultTarget != "" {
			if _, ok := mt.Routes[mt.DefaultTarget]; !ok {
				return nil, fmt.Errorf("mapped tool %q default_target %q not in routes", tname, mt.DefaultTarget)
			}
		}
		for sel, r := range mt.Routes {
			if _, ok := cfg.MCP.Services[r.Service]; !ok {
				return nil, fmt.Errorf("mapped tool %q route %q references unknown service %q", tname, sel, r.Service)
			}
			if strings.TrimSpace(r.UpstreamTool) == "" {
				return nil, fmt.Errorf("mapped tool %q route %q requires upstream_tool", tname, sel)
			}
		}
	}
	if cfg.Auth.OIDC != nil {
		if err := cfg.Auth.OIDC.validate(); err != nil {
			return nil, err
		}
	}
	if cfg.Auth.TokenAuth != nil {
		if err := cfg.Auth.TokenAuth.validate(cfg.Auth.VirtualKeys); err != nil {
			return nil, err
		}
	}
	if err := cfg.Usage.validate(); err != nil {
		return nil, err
	}
	if len(cfg.Models) == 0 && len(cfg.Providers) == 0 && len(cfg.MCP.Services) == 0 {
		return nil, errors.New("config must define at least one model, provider, or mcp service")
	}
	return &cfg, nil
}
