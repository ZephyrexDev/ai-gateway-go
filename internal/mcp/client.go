// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mcp implements the Streamable HTTP MCP reverse proxy, two-level
// client[.site] multiplexer, cross-service canonical tool mapper, and TOON
// response compression layer.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
)

// ToolDef represents one MCP tool declaration (JSON-RPC 2.0 wire shape).
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Invoker abstracts upstream MCP calls for easy testing and future transports (stdio, etc.).
type Invoker interface {
	ListTools(ctx context.Context, site config.MCPSiteConfig) ([]ToolDef, error)
	CallTool(ctx context.Context, site config.MCPSiteConfig, toolName string, args map[string]any) ([]string, error)
}

// HTTPInvoker speaks Streamable HTTP MCP (JSON-RPC 2.0 over HTTP POST,
// handling both application/json and text/event-stream responses).
type HTTPInvoker struct {
	nextID atomic.Int64
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (h *HTTPInvoker) rpc(
	ctx context.Context,
	client *http.Client,
	site config.MCPSiteConfig,
	sessionID string,
	method string,
	params any,
	notify bool,
) (json.RawMessage, string, error) {
	reqBody := rpcRequest{JSONRPC: "2.0", Method: method, Params: params}
	if !notify {
		reqBody.ID = h.nextID.Add(1)
	}
	payload, _ := json.Marshal(reqBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, site.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, sessionID, fmt.Errorf("build mcp request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	for k, v := range site.ResolvedHeaders(nil) {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, sessionID, fmt.Errorf("mcp %s request: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		sessionID = sid
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, sessionID, fmt.Errorf("mcp %s %s -> %d: %s", site.URL, method, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if notify || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, sessionID, nil
	}

	var raw []byte
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "text/event-stream") {
		raw, err = readLastSSEData(resp.Body)
		if err != nil {
			return nil, sessionID, err
		}
	} else {
		raw, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, sessionID, fmt.Errorf("read mcp %s response: %w", method, err)
		}
	}

	var envelope rpcResponse
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, sessionID, fmt.Errorf("mcp %s invalid JSON-RPC response: %w", method, err)
	}
	if envelope.Error != nil {
		return nil, sessionID, fmt.Errorf("mcp %s error %d: %s", method, envelope.Error.Code, envelope.Error.Message)
	}
	return envelope.Result, sessionID, nil
}

func readLastSSEData(r io.Reader) ([]byte, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	var last []byte
	for scanner.Scan() {
		line := scanner.Text()
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			trimmed := strings.TrimSpace(data)
			if trimmed != "" && strings.HasPrefix(trimmed, "{") {
				last = []byte(trimmed)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan mcp SSE stream: %w", err)
	}
	if len(last) == 0 {
		return nil, fmt.Errorf("empty SSE stream from upstream MCP")
	}
	return last, nil
}

func (h *HTTPInvoker) initialize(ctx context.Context, client *http.Client, site config.MCPSiteConfig) (string, error) {
	params := map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "ai-gateway-go", "version": "0.1.0"},
	}
	_, sid, err := h.rpc(ctx, client, site, "", "initialize", params, false)
	if err != nil {
		return "", err
	}
	_, sid, _ = h.rpc(ctx, client, site, sid, "notifications/initialized", map[string]any{}, true)
	return sid, nil
}

// ListTools connects to site and returns its declared MCP tools.
func (h *HTTPInvoker) ListTools(ctx context.Context, site config.MCPSiteConfig) ([]ToolDef, error) {
	timeout := time.Duration(site.TimeoutSec * float64(time.Second))
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	sid, err := h.initialize(ctx, client, site)
	if err != nil {
		return nil, err
	}
	res, _, err := h.rpc(ctx, client, site, sid, "tools/list", map[string]any{}, false)
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []ToolDef `json:"tools"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, fmt.Errorf("decode mcp tools/list: %w", err)
	}
	return out.Tools, nil
}

// CallTool invokes toolName on site with args and returns text content parts.
func (h *HTTPInvoker) CallTool(ctx context.Context, site config.MCPSiteConfig, toolName string, args map[string]any) ([]string, error) {
	timeout := time.Duration(site.TimeoutSec * float64(time.Second))
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	sid, err := h.initialize(ctx, client, site)
	if err != nil {
		return nil, err
	}
	res, _, err := h.rpc(ctx, client, site, sid, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	}, false)
	if err != nil {
		return nil, err
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, fmt.Errorf("decode mcp tools/call: %w", err)
	}
	parts := make([]string, 0, len(out.Content))
	for _, c := range out.Content {
		parts = append(parts, c.Text)
	}
	return parts, nil
}
