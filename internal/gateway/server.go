// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gateway composes the AI provider registry, Anthropic /v1/messages
// translator, MCP router, virtual-key auth & customer budgets, billing/usage
// tracker, admin API, Prometheus metrics, and atomic hot reload.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/adminui"
	"github.com/ZephyrexDev/ai-gateway-go/internal/auth"
	"github.com/ZephyrexDev/ai-gateway-go/internal/billing"
	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
	"github.com/ZephyrexDev/ai-gateway-go/internal/mcp"
	"github.com/ZephyrexDev/ai-gateway-go/internal/middleware"
	"github.com/ZephyrexDev/ai-gateway-go/internal/provider"
	"github.com/ZephyrexDev/ai-gateway-go/internal/tokenauth"
	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

// Options controls which subsystems and hooks are active on a gateway instance.
type Options struct {
	EnableLLM    bool
	EnableImages bool
	EnableMCP    bool
	HTTPClient   *http.Client
	MCPInvoker   mcp.Invoker
	Logger       *slog.Logger
	ExtraMW      []middleware.Middleware
	// ReloadFn is invoked by POST /admin/reload when running under a Reloadable wrapper.
	ReloadFn func() error
	// Getenv resolves environment references such as usage.postgres.dsn_env
	// (nil: os.Getenv).
	Getenv func(string) string
}

// AllEnabled returns Options with every subsystem turned on.
func AllEnabled() Options {
	return Options{EnableLLM: true, EnableImages: true, EnableMCP: true}
}

// Server is one immutable assembled ai-gateway-go runtime snapshot.
type Server struct {
	Config    *config.GatewayConfig
	Billing   *billing.Calculator
	Auth      *auth.Manager
	Tracker   *usage.Tracker
	Registry  *provider.Registry
	MCPRouter *mcp.Router
	Handler   http.Handler
	reloadFn  func() error
	adminUI   *adminui.OIDC // nil unless auth.oidc is configured
}

// New validates and wires all enabled subsystems into an http.Handler.
func New(cfg *config.GatewayConfig, opts Options) (*Server, error) {
	calc := billing.NewCalculator(cfg.Pricing, cfg.Customers)
	authMgr, err := auth.NewManager(cfg.Auth.VirtualKeys, cfg.Auth.VirtualKeysEnv, cfg.Auth.AdminKeyEnv, cfg.Customers, nil)
	if err != nil {
		return nil, fmt.Errorf("init auth manager: %w", err)
	}
	authMgr.ConfigureAnonymous(cfg.Auth.AllowAnonymous, cfg.Auth.AnonymousKeyID)
	var tokenVerifier middleware.TokenVerifier // stays a nil interface unless token_auth is set
	if ta := cfg.Auth.TokenAuth; ta != nil {
		if err := authMgr.ConfigureTokenGroups(ta.Groups); err != nil {
			return nil, fmt.Errorf("init token auth: %w", err)
		}
		v, err := tokenauth.New(tokenauth.Config{
			Issuer:          ta.Issuer,
			Audiences:       ta.Audiences,
			GroupsClaim:     ta.GroupsClaim,
			UserClaim:       ta.UserClaim,
			RefreshInterval: time.Duration(ta.KeysRefreshMinutes) * time.Minute,
		}, opts.HTTPClient)
		if err != nil {
			return nil, fmt.Errorf("init token auth: %w", err)
		}
		tokenVerifier = v
	}
	var ui *adminui.OIDC
	if cfg.Auth.OIDC != nil {
		if ui, err = adminui.New(*cfg.Auth.OIDC, opts.HTTPClient); err != nil {
			return nil, fmt.Errorf("init admin UI: %w", err)
		}
	}
	tracker, err := openTracker(context.Background(), cfg.Usage, calc, authMgr.RecordUsage, opts.Getenv)
	if err != nil {
		return nil, fmt.Errorf("init usage tracker: %w", err)
	}
	cycleSpend, err := tracker.CustomerCycleSpendTotals(context.Background(), time.Now())
	if err != nil {
		_ = tracker.Close() // the seed error is the one worth reporting
		return nil, fmt.Errorf("seed customer cycle spend: %w", err)
	}
	authMgr.SeedTotals(tracker.KeyTokenTotals(), tracker.KeySpendTotals(), cycleSpend)

	reg, err := provider.BuildRegistry(cfg, opts.HTTPClient, tracker)
	if err != nil {
		_ = tracker.Close()
		return nil, fmt.Errorf("build provider registry: %w", err)
	}
	mcpRouter := mcp.NewRouter(cfg.MCP, cfg.DefaultToon(), opts.MCPInvoker, tracker)

	mux := http.NewServeMux()
	s := &Server{
		Config:    cfg,
		Billing:   calc,
		Auth:      authMgr,
		Tracker:   tracker,
		Registry:  reg,
		MCPRouter: mcpRouter,
		reloadFn:  opts.ReloadFn,
		adminUI:   ui,
	}

	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handleMetrics)

	// Admin & billing control plane (protected by AdminKeyEnv).
	mux.HandleFunc("GET /admin/usage", s.requireAdmin(s.handleAdminUsage))
	mux.HandleFunc("GET /admin/billing/summary", s.requireAdmin(s.handleAdminBillingSummary))
	mux.HandleFunc("GET /admin/billing/export.csv", s.requireAdmin(s.handleAdminBillingCSV))
	mux.HandleFunc("GET /admin/customers", s.requireAdmin(s.handleAdminCustomers))
	mux.HandleFunc("GET /admin/pools", s.requireAdmin(s.handleAdminPools))
	mux.HandleFunc("GET /admin/keys", s.requireAdmin(s.handleAdminListKeys))
	mux.HandleFunc("POST /admin/keys", s.requireAdmin(s.handleAdminUpsertKey))
	mux.HandleFunc("DELETE /admin/keys/{id}", s.requireAdmin(s.handleAdminDeleteKey))
	mux.HandleFunc("POST /admin/reload", s.requireAdmin(s.handleAdminReload))
	if ui != nil {
		// Browser admin UI, signed in through OIDC (see internal/adminui).
		mux.HandleFunc("GET /admin/ui/{$}", ui.Page)
		mux.HandleFunc("GET /admin/ui/login", ui.Login)
		mux.HandleFunc("GET /admin/ui/callback", ui.Callback)
		mux.HandleFunc("GET /admin/ui/logout", ui.Logout)
		mux.HandleFunc("GET /admin/ui/me", ui.Me)
		mux.Handle("GET /admin/ui", http.RedirectHandler("/admin/ui/", http.StatusMovedPermanently))
	}

	if opts.EnableLLM || opts.EnableImages {
		mux.HandleFunc("GET /v1/models", s.handleModels)
	}
	if opts.EnableLLM {
		mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
		mux.HandleFunc("POST /v1/messages", s.handleAnthropicMessages)
		mux.HandleFunc("POST /v1/embeddings", s.handleEmbeddings)
		mux.HandleFunc("POST /v1/systemone", s.handleSystemOne)
		mux.HandleFunc("POST /v1/audio/speech", s.handleAudioSpeech)
		mux.HandleFunc("POST /v1/audio/transcriptions", s.handleAudioTranscriptions)
		mux.HandleFunc("POST /v1/audio/translations", s.handleAudioTranslations)
		mux.HandleFunc("GET /v1/audio/voices", s.handleAudioVoices)
	}
	if opts.EnableImages {
		mux.HandleFunc("POST /v1/images/generations", s.handleImages)
	}
	if opts.EnableMCP {
		mux.Handle("/mcp", mcp.NewHandler("ai-gateway-go", mcpRouter, ""))
		for svcName := range cfg.MCP.Services {
			mux.Handle("/"+svcName+"/mcp", mcp.NewHandler("ai-gateway-"+svcName, mcpRouter, svcName))
		}
	}

	mws := []middleware.Middleware{
		middleware.RequestID(),
		middleware.MaxBody(cfg.Server.MaxBodyMB << 20),
		middleware.VirtualKeyAuth(authMgr, tokenVerifier),
		middleware.Logging(opts.Logger),
	}
	mws = append(mws, opts.ExtraMW...)
	s.Handler = middleware.Chain(mux, mws...)
	return s, nil
}

// Close releases resources held by Server (such as the usage JSONL file).
func (s *Server) Close() error {
	if s.Tracker != nil {
		if err := s.Tracker.Close(); err != nil {
			return fmt.Errorf("close tracker: %w", err)
		}
	}
	return nil
}

// Reloadable wraps a Server behind an atomic pointer so SIGHUP or POST /admin/reload
// swaps in a freshly validated configuration with zero dropped connections.
type Reloadable struct {
	cfgPath string
	opts    Options
	current atomic.Pointer[Server]
}

// NewReloadable loads cfgPath and constructs a live-reloadable HTTP handler.
func NewReloadable(cfgPath string, opts Options) (*Reloadable, error) {
	r := &Reloadable{cfgPath: cfgPath, opts: opts}
	r.opts.ReloadFn = r.Reload
	if err := r.Reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// openTracker opens the configured usage backend and the tracker over it.
// A reload opens a fresh tracker before the previous one is closed, so with
// the postgres backend the new totals can miss the old writer's last unflushed
// batch (at most flush_interval_ms of traffic) until the next restart.
func openTracker(ctx context.Context, uc config.UsageConfig, calc *billing.Calculator, hook usage.Hook, getenv func(string) string) (*usage.Tracker, error) {
	if uc.UsageBackend() != "postgres" {
		var b usage.Backend // nil without a log path: memory only
		if uc.LogPath != "" {
			j, err := usage.OpenJSONL(uc.LogPath)
			if err != nil {
				return nil, fmt.Errorf("open jsonl usage ledger: %w", err)
			}
			b = j
		}
		t, err := usage.NewTrackerWithBackend(ctx, b, calc, hook)
		if err != nil {
			return nil, fmt.Errorf("open jsonl usage tracker: %w", err)
		}
		return t, nil
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	pc := uc.Postgres
	dsn := strings.TrimSpace(getenv(pc.DSNEnv))
	if dsn == "" {
		return nil, fmt.Errorf("usage.postgres.dsn_env %s is unset or empty", pc.DSNEnv)
	}
	b, err := usage.OpenPostgres(ctx, usage.PostgresOptions{
		DSN:           dsn,
		Table:         pc.Table,
		BatchSize:     pc.BatchSize,
		QueueSize:     pc.QueueSize,
		FlushInterval: time.Duration(pc.FlushIntervalMs) * time.Millisecond,
		SpoolPath:     pc.SpoolPath,
		MaxConns:      pc.MaxConns,
	})
	if err != nil {
		return nil, fmt.Errorf("open postgres usage backend: %w", err)
	}
	t, err := usage.NewTrackerWithBackend(ctx, b, calc, hook)
	if err != nil {
		return nil, fmt.Errorf("open postgres usage tracker: %w", err)
	}
	return t, nil
}

// Current returns the active Server snapshot.
func (r *Reloadable) Current() *Server { return r.current.Load() }

// Reload parses cfgPath, validates all subsystems, and atomically swaps the active server.
func (r *Reloadable) Reload() error {
	cfg, err := config.Load(r.cfgPath)
	if err != nil {
		return fmt.Errorf("reload config: %w", err)
	}
	next, err := New(cfg, r.opts)
	if err != nil {
		return err
	}
	prev := r.current.Swap(next)
	if prev != nil {
		_ = prev.Close()
	}
	return nil
}

// ServeHTTP delegates to the currently active Server snapshot.
func (r *Reloadable) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.current.Load().Handler.ServeHTTP(w, req)
}

// Close closes the active Server snapshot.
func (r *Reloadable) Close() error {
	if cur := r.current.Load(); cur != nil {
		return cur.Close()
	}
	return nil
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if hasBearer && s.Auth.AuthenticateAdmin(tok) {
			next(w, r)
			return
		}
		if s.adminUI != nil {
			if _, ok := s.adminUI.SessionFrom(r); ok {
				// A cookie rides along on cross-site requests; a state change
				// must also carry the header a cross-site page cannot send.
				safe := r.Method == http.MethodGet || r.Method == http.MethodHead
				if !safe && r.Header.Get(adminui.CSRFHeader) != adminui.CSRFValue {
					provider.WriteError(w, http.StatusForbidden, "missing "+adminui.CSRFHeader+" header")
					return
				}
				next(w, r)
				return
			}
		}
		if !hasBearer && s.Auth.AuthenticateAdmin("") {
			next(w, r) // no admin key and no virtual keys configured: admin is open
			return
		}
		provider.WriteError(w, http.StatusUnauthorized, "admin authorization required")
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	svcs := make([]string, 0, len(s.Config.MCP.Services))
	for k := range s.Config.MCP.Services {
		svcs = append(svcs, k)
	}
	sort.Strings(svcs)
	mapped := make([]string, 0, len(s.Config.MCP.MappedTools))
	for k := range s.Config.MCP.MappedTools {
		mapped = append(mapped, k)
	}
	sort.Strings(mapped)
	provider.WriteJSON(w, http.StatusOK, map[string]any{
		"status":       "ok",
		"models":       len(s.Config.Models),
		"providers":    s.Registry.PrefixNames(),
		"mcp_services": svcs,
		"mapped_tools": mapped,
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	var b strings.Builder
	b.WriteString(s.Tracker.RenderPrometheus())
	pools := s.Registry.PoolStatuses()
	models := make([]string, 0, len(pools))
	for m := range pools {
		models = append(models, m)
	}
	sort.Strings(models)
	if len(models) > 0 {
		b.WriteString("# TYPE ai_gateway_pool_in_flight gauge\n")
		b.WriteString("# TYPE ai_gateway_pool_healthy gauge\n")
		for _, m := range models {
			for _, u := range pools[m] {
				healthy := 0
				if u.Healthy {
					healthy = 1
				}
				fmt.Fprintf(&b, "ai_gateway_pool_in_flight{model=%q,upstream=%q} %d\n", m, u.URL, u.InFlight)
				fmt.Fprintf(&b, "ai_gateway_pool_healthy{model=%q,upstream=%q} %d\n", m, u.URL, healthy)
			}
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}

func parseTimeParam(raw string, endOfDay bool) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if d, err := time.Parse("2006-01-02", raw); err == nil {
		if endOfDay {
			return d.Add(24*time.Hour - time.Nanosecond).UTC(), nil
		}
		return d.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid date/timestamp %q (use YYYY-MM-DD or RFC3339)", raw)
}

func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	snap := s.Tracker.Snapshot(q.Get("key_id"), q.Get("client"), q.Get("model"))
	provider.WriteJSON(w, http.StatusOK, snap)
}

func (s *Server) handleAdminBillingSummary(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, err := parseTimeParam(q.Get("from"), false)
	if err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	to, err := parseTimeParam(q.Get("to"), true)
	if err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	rep, err := s.Tracker.BillingReport(r.Context(), q.Get("client"), from, to)
	if err != nil {
		provider.WriteError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	provider.WriteJSON(w, http.StatusOK, rep)
}

func (s *Server) handleAdminBillingCSV(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, err := parseTimeParam(q.Get("from"), false)
	if err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	to, err := parseTimeParam(q.Get("to"), true)
	if err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	rep, err := s.Tracker.BillingReport(r.Context(), q.Get("client"), from, to)
	if err != nil {
		provider.WriteError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="ai-gateway-billing.csv"`)
	w.WriteHeader(http.StatusOK)
	_ = billing.WriteCSV(w, rep)
}

func (s *Server) handleAdminCustomers(w http.ResponseWriter, _ *http.Request) {
	provider.WriteJSON(w, http.StatusOK, map[string]any{"customers": s.Billing.Customers()})
}

func (s *Server) handleAdminPools(w http.ResponseWriter, _ *http.Request) {
	provider.WriteJSON(w, http.StatusOK, map[string]any{"pools": s.Registry.PoolStatuses()})
}

func (s *Server) handleAdminListKeys(w http.ResponseWriter, _ *http.Request) {
	provider.WriteJSON(w, http.StatusOK, map[string]any{"keys": s.Auth.ListKeys()})
}

func (s *Server) handleAdminUpsertKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		auth.KeySpec
		Secret string `json:"secret,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		provider.WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := s.Auth.UpsertKey(body.KeySpec, body.Secret); err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	provider.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "id": body.ID})
}

func (s *Server) handleAdminDeleteKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.Auth.DeleteKey(id) {
		provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("key %q not found", id))
		return
	}
	provider.WriteJSON(w, http.StatusOK, map[string]any{"status": "deleted", "id": id})
}

func (s *Server) handleAdminReload(w http.ResponseWriter, _ *http.Request) {
	if s.reloadFn == nil {
		provider.WriteError(w, http.StatusNotImplemented, "hot reload not enabled for this server")
		return
	}
	if err := s.reloadFn(); err != nil {
		provider.WriteError(w, http.StatusBadRequest, fmt.Sprintf("reload failed: %v", err))
		return
	}
	provider.WriteJSON(w, http.StatusOK, map[string]any{"status": "reloaded"})
}

func (s *Server) resolveModelAlias(model string) string {
	if target, ok := s.Config.ModelAliases[model]; ok && target != "" {
		return target
	}
	return model
}

func (s *Server) modelChain(requested string) []string {
	primary := s.resolveModelAlias(requested)
	chain := []string{primary}
	for _, fb := range s.Config.FallbackModels[primary] {
		resolved := s.resolveModelAlias(fb)
		if resolved != "" && resolved != primary {
			chain = append(chain, resolved)
		}
	}
	return chain
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	p := auth.FromContext(r.Context())
	all := s.Registry.ListContext(r.Context())
	visible := make([]provider.ModelInfo, 0, len(all))
	for _, m := range all {
		if p.AllowsModel(m.ID) {
			visible = append(visible, m)
		}
	}
	provider.WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   visible,
	})
}

// writeBodyError answers a failed request-body read: 413 when the body ran
// past the server's max_body_mb (middleware.MaxBody), 400 for anything else.
func writeBodyError(w http.ResponseWriter, err error) {
	if middleware.IsBodyTooLarge(err) {
		provider.WriteError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	provider.WriteError(w, http.StatusBadRequest, err.Error())
}

func readBodyAndModel(r *http.Request) ([]byte, string, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read request body: %w", err)
	}
	var env struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", fmt.Errorf("invalid JSON body")
	}
	return raw, env.Model, nil
}

func checkModelAccess(w http.ResponseWriter, r *http.Request, model string) bool {
	if !auth.FromContext(r.Context()).AllowsModel(model) {
		provider.WriteError(w, http.StatusForbidden, fmt.Sprintf("key is not permitted to access model %q", model))
		return false
	}
	return true
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	chain := s.modelChain(model)
	if len(chain) == 1 {
		p, ok := s.Registry.Get(chain[0])
		if !ok {
			provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
			return
		}
		p.HandleChat(w, r, raw)
		return
	}

	var lastFail *fallbackWriter
	for _, candidate := range chain {
		if !auth.FromContext(r.Context()).AllowsModel(candidate) {
			continue
		}
		p, ok := s.Registry.Get(candidate)
		if !ok {
			continue
		}
		fw := newFallbackWriter(w)
		p.HandleChat(fw, r, raw)
		if !fw.failed() {
			return // answered (streamed through as it came), or the client left
		}
		lastFail = fw
	}
	if lastFail != nil {
		lastFail.replay()
		return
	}
	provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
}

func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	chain := s.modelChain(model)
	var lastFail *fallbackWriter
	for _, candidate := range chain {
		if !auth.FromContext(r.Context()).AllowsModel(candidate) {
			continue
		}
		p, ok := s.Registry.Get(candidate)
		if !ok {
			continue
		}
		fw := newFallbackWriter(w)
		provider.ServeAnthropicViaChat(fw, r, p, raw)
		if !fw.failed() {
			return
		}
		lastFail = fw
	}
	if lastFail != nil {
		lastFail.replay()
		return
	}
	provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
}

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	resolved := s.resolveModelAlias(model)
	p, ok := s.Registry.Get(resolved)
	if !ok {
		provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
		return
	}
	p.HandleEmbeddings(w, r, raw)
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	if model == "" {
		model = s.Registry.DefaultImageModel()
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	resolved := s.resolveModelAlias(model)
	p, ok := s.Registry.Get(resolved)
	if !ok {
		provider.WriteError(w, http.StatusBadRequest, fmt.Sprintf("unknown model %q; see GET /v1/models", model))
		return
	}
	p.HandleImages(w, r, raw)
}

func (s *Server) handleSystemOne(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var p provider.Provider
	var ok bool
	if model == "" {
		p, ok = s.Registry.SingleDecisionModel()
		if ok {
			model = p.Info().ID
		}
	} else {
		model = s.resolveModelAlias(model)
		p, ok = s.Registry.Get(model)
	}
	if !ok {
		provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("decision model %q not found; see GET /v1/models", model))
		return
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	p.HandleSystemOne(w, r, raw)
}

func (s *Server) handleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	if model == "" {
		provider.WriteError(w, http.StatusBadRequest, "missing required field \"model\"")
		return
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	chain := s.modelChain(model)
	if len(chain) == 1 {
		p, ok := s.Registry.Get(chain[0])
		if !ok {
			provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
			return
		}
		p.HandleAudioSpeech(w, r, raw)
		return
	}
	var lastFail *fallbackWriter
	for _, candidate := range chain {
		if !auth.FromContext(r.Context()).AllowsModel(candidate) {
			continue
		}
		p, ok := s.Registry.Get(candidate)
		if !ok {
			continue
		}
		fw := newFallbackWriter(w)
		p.HandleAudioSpeech(fw, r, raw)
		if !fw.failed() {
			return
		}
		lastFail = fw
	}
	if lastFail != nil {
		lastFail.replay()
		return
	}
	provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
}

func readMultipartBodyAndModel(r *http.Request) ([]byte, string, string, error) {
	ct := r.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		return nil, "", "", errors.New("expected multipart/form-data Content-Type")
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, "", "", errors.New("missing multipart boundary")
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, "", "", fmt.Errorf("read request body: %w", err)
	}
	mr := multipart.NewReader(bytes.NewReader(raw), boundary)
	var model string
	for {
		part, perr := mr.NextPart()
		if errors.Is(perr, io.EOF) {
			break
		}
		if perr != nil {
			return nil, "", "", fmt.Errorf("parse multipart form: %w", perr)
		}
		if part.FormName() == "model" {
			val, rerr := io.ReadAll(part)
			_ = part.Close()
			if rerr != nil {
				return nil, "", "", fmt.Errorf("read model field: %w", rerr)
			}
			model = strings.TrimSpace(string(val))
			break
		}
		_, _ = io.Copy(io.Discard, part)
		_ = part.Close()
	}
	return raw, ct, model, nil
}

func (s *Server) handleAudioMultipart(w http.ResponseWriter, r *http.Request, kind, path string) {
	raw, ct, model, err := readMultipartBodyAndModel(r)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	if model == "" {
		provider.WriteError(w, http.StatusBadRequest, "missing required form field \"model\"")
		return
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	chain := s.modelChain(model)
	if len(chain) == 1 {
		p, ok := s.Registry.Get(chain[0])
		if !ok {
			provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
			return
		}
		p.HandleAudioMultipart(w, r, kind, path, raw, ct)
		return
	}
	var lastFail *fallbackWriter
	for _, candidate := range chain {
		if !auth.FromContext(r.Context()).AllowsModel(candidate) {
			continue
		}
		p, ok := s.Registry.Get(candidate)
		if !ok {
			continue
		}
		fw := newFallbackWriter(w)
		p.HandleAudioMultipart(fw, r, kind, path, raw, ct)
		if !fw.failed() {
			return
		}
		lastFail = fw
	}
	if lastFail != nil {
		lastFail.replay()
		return
	}
	provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
}

func (s *Server) handleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	s.handleAudioMultipart(w, r, "audio_transcription", "/v1/audio/transcriptions")
}

func (s *Server) handleAudioTranslations(w http.ResponseWriter, r *http.Request) {
	s.handleAudioMultipart(w, r, "audio_translation", "/v1/audio/translations")
}

func (s *Server) handleAudioVoices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if provName := strings.TrimSpace(q.Get("provider")); provName != "" {
		pp, ok := s.Registry.Prefix(provName)
		if !ok {
			provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("provider %q not found", provName))
			return
		}
		body, ct, code, ok := pp.FetchVoices(r.Context())
		if !ok {
			provider.WriteError(w, http.StatusBadGateway, fmt.Sprintf("provider %q did not return voices", provName))
			return
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(code)
		_, _ = w.Write(body)
		return
	}
	if modelName := strings.TrimSpace(q.Get("model")); modelName != "" {
		resolved := s.resolveModelAlias(modelName)
		p, ok := s.Registry.Get(resolved)
		if !ok {
			provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found", modelName))
			return
		}
		if o, isOpenAI := p.(*provider.OpenAICompat); isOpenAI {
			if body, ct, code, ok := o.FetchVoices(r.Context()); ok {
				w.Header().Set("Content-Type", ct)
				w.WriteHeader(code)
				_, _ = w.Write(body)
				return
			}
		}
		provider.WriteError(w, http.StatusBadGateway, fmt.Sprintf("model %q does not expose /v1/audio/voices", modelName))
		return
	}
	// Fallback: probe dynamic providers in sorted order for the first responsive /v1/audio/voices.
	for _, pname := range s.Registry.PrefixNames() {
		if pp, ok := s.Registry.Prefix(pname); ok {
			if body, ct, code, ok := pp.FetchVoices(r.Context()); ok {
				w.Header().Set("Content-Type", ct)
				w.WriteHeader(code)
				_, _ = w.Write(body)
				return
			}
		}
	}
	provider.WriteJSON(w, http.StatusOK, map[string]any{"voices": []any{}})
}
