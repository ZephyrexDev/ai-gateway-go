// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gateway composes the AI provider registry, MCP router, and middleware
// chain into one HTTP handler (or subsystem-scoped handlers for isolated units).
package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/mcp"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/middleware"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/provider"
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
}

// AllEnabled returns Options with every subsystem turned on.
func AllEnabled() Options {
	return Options{EnableLLM: true, EnableImages: true, EnableMCP: true}
}

// Server is the assembled ai-gateway-go HTTP service.
type Server struct {
	Config    *config.GatewayConfig
	Registry  *provider.Registry
	MCPRouter *mcp.Router
	Handler   http.Handler
}

// New validates and wires all enabled subsystems into an http.Handler.
func New(cfg *config.GatewayConfig, opts Options) (*Server, error) {
	reg, err := provider.BuildRegistry(cfg, opts.HTTPClient)
	if err != nil {
		return nil, err
	}
	mcpRouter := mcp.NewRouter(cfg.MCP, cfg.DefaultToon(), opts.MCPInvoker)

	mux := http.NewServeMux()
	s := &Server{Config: cfg, Registry: reg, MCPRouter: mcpRouter}

	mux.HandleFunc("GET /health", s.handleHealth)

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
		middleware.Logging(opts.Logger),
		middleware.VirtualKeyAuth(cfg.Auth.VirtualKeysEnv),
	}
	mws = append(mws, opts.ExtraMW...)
	s.Handler = middleware.Chain(mux, mws...)
	return s, nil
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

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	provider.WriteJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   s.Registry.List(),
	})
}

func readBodyAndModel(r *http.Request) ([]byte, string, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, "", err
	}
	var env struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", fmt.Errorf("invalid JSON body")
	}
	return raw, env.Model, nil
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	raw, model, err := readBodyAndModel(r)
	if err != nil {
		provider.WriteError(w, http.StatusBadRequest, err.Error())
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
	} else {
		p, ok = s.Registry.Get(model)
	}
	if !ok {
		provider.WriteError(w, http.StatusNotFound, fmt.Sprintf("decision model %q not found; see GET /v1/models", model))
		return
	}
	p.HandleSystemOne(w, r, raw)
}
