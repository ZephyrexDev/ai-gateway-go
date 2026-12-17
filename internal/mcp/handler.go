// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"net/http"
)

// Handler serves one stateless Streamable HTTP MCP endpoint (either the combined
// /mcp surface when serviceName == "" or a single /<service>/mcp surface).
type Handler struct {
	serverName  string
	router      *Router
	serviceName string
}

// NewHandler builds an HTTP handler for an MCP endpoint.
func NewHandler(serverName string, router *Router, serviceName string) *Handler {
	return &Handler{serverName: serverName, router: router, serviceName: serviceName}
}

type incomingRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": msg},
	})
}

// ServeHTTP handles MCP Streamable HTTP JSON-RPC POST requests.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req incomingRPC
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeRPCError(w, nil, -32700, "parse error: "+err.Error())
		return
	}
	// JSON-RPC notifications have no id -> 202 Accepted.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		writeRPCResult(w, req.ID, map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": h.serverName, "version": "0.1.0"},
		})
	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		var (
			tools []ToolDef
			err   error
		)
		if h.serviceName == "" {
			tools, err = h.router.ListAllTools(r.Context())
		} else {
			tools, err = h.router.ListServiceTools(r.Context(), h.serviceName)
		}
		if err != nil {
			writeRPCError(w, req.ID, -32603, err.Error())
			return
		}
		writeRPCResult(w, req.ID, map[string]any{"tools": tools})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeRPCError(w, req.ID, -32602, "invalid params: "+err.Error())
			return
		}
		var (
			parts []string
			err   error
		)
		if h.serviceName == "" {
			parts, err = h.router.CallAnyTool(r.Context(), params.Name, params.Arguments)
		} else {
			parts, err = h.router.CallServiceTool(r.Context(), h.serviceName, params.Name, params.Arguments)
		}
		if err != nil {
			writeRPCResult(w, req.ID, map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
			})
			return
		}
		content := make([]map[string]any, 0, len(parts))
		for _, p := range parts {
			content = append(content, map[string]any{"type": "text", "text": p})
		}
		writeRPCResult(w, req.ID, map[string]any{"content": content})
	default:
		writeRPCError(w, req.ID, -32601, "method not found: "+req.Method)
	}
}
