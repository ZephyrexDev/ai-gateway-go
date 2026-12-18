// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gateway composes the AI provider registry, MCP router, virtual-key
// auth manager, usage tracker, admin API, Prometheus metrics, and atomic hot
// reload into one HTTP handler (or subsystem-scoped handlers).
package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/auth"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/mcp"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/middleware"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/provider"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/usage"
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
}

// AllEnabled returns Options with every subsystem turned on.
func AllEnabled() Options {
	return Options{EnableLLM: true, EnableImages: true, EnableMCP: true}
}

// Server is one immutable assembled ai-gateway-go runtime snapshot.
type Server struct {
	Config    *config.GatewayConfig
	Auth      *auth.Manager
	Tracker   *usage.Tracker
	Registry  *provider.Registry
	MCPRouter *mcp.Router
	Handler   http.Handler
	reloadFn  func() error
}

// New validates and wires all enabled subsystems into an http.Handler.
func New(cfg *config.GatewayConfig, opts Options) (*Server, error) {
	authMgr, err := auth.NewManager(cfg.Auth.VirtualKeys, cfg.Auth.VirtualKeysEnv, cfg.Auth.AdminKeyEnv, nil)
	if err != nil {
		return nil, fmt.Errorf("init auth manager: %w", err)
	}
	tracker, err := usage.NewTracker(cfg.Usage.LogPath, authMgr.RecordTokens)
	if err != nil {
		return nil, fmt.Errorf("init usage tracker: %w", err)
	}
	authMgr.SeedTotalTokens(tracker.KeyTokenTotals())

	reg, err := provider.BuildRegistry(cfg, opts.HTTPClient, tracker)
	if err != nil {
		_ = tracker.Close()
		return nil, fmt.Errorf("build provider registry: %w", err)
	}
	mcpRouter := mcp.NewRouter(cfg.MCP, cfg.DefaultToon(), opts.MCPInvoker, tracker)

	mux := http.NewServeMux()
	s := &Server{
		Config:    cfg,
		Auth:      authMgr,
		Tracker:   tracker,
		Registry:  reg,
		MCPRouter: mcpRouter,
		reloadFn:  opts.ReloadFn,
	}

	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handleMetrics)

	// Admin control plane (protected by AdminKeyEnv).
	mux.HandleFunc("GET /admin/usage", s.requireAdmin(s.handleAdminUsage))
	mux.HandleFunc("GET /admin/pools", s.requireAdmin(s.handleAdminPools))
	mux.HandleFunc("GET /admin/keys", s.requireAdmin(s.handleAdminListKeys))
	mux.HandleFunc("POST /admin/keys", s.requireAdmin(s.handleAdminUpsertKey))
	mux.HandleFunc("DELETE /admin/keys/{id}", s.requireAdmin(s.handleAdminDeleteKey))
	mux.HandleFunc("POST /admin/reload", s.requireAdmin(s.handleAdminReload))

	if opts.EnableLLM || opts.EnableImages {
		mux.HandleFunc("GET /v1/models", s.handleModels)
	}
	if opts.EnableLLM {
		mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
		mux.HandleFunc("POST /v1/embeddings", s.handleEmbeddings)
		mux.HandleFunc("POST /v1/systemone", s.handleSystemOne)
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
		middleware.VirtualKeyAuth(authMgr),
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
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !s.Auth.AuthenticateAdmin(tok) {
			provider.WriteError(w, http.StatusUnauthorized, "admin authorization required")
			return
		}
		next(w, r)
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

func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	snap := s.Tracker.Snapshot(q.Get("key_id"), q.Get("client"), q.Get("model"))
	provider.WriteJSON(w, http.StatusOK, snap)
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

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	p := auth.FromContext(r.Context())
	all := s.Registry.List()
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
		provider.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	p, ok := s.Registry.Get(model)
	if !ok {
		provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
		return
	}
	p.HandleChat(w, r, raw)
}

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	p, ok := s.Registry.Get(model)
	if !ok {
		provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("model %q not found; see GET /v1/models", model))
		return
	}
	p.HandleEmbeddings(w, r, raw)
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if model == "" {
		model = s.Registry.DefaultImageModel()
	}
	if !checkModelAccess(w, r, model) {
		return
	}
	p, ok := s.Registry.Get(model)
	if !ok {
		provider.WriteError(w, http.StatusBadRequest, fmt.Sprintf("unknown model %q; see GET /v1/models", model))
		return
	}
	p.HandleImages(w, r, raw)
}

func (s *Server) handleSystemOne(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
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
