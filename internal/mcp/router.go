// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/auth"
	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
	"github.com/ZephyrexDev/ai-gateway-go/internal/middleware"
	"github.com/ZephyrexDev/ai-gateway-go/internal/toon"
	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

const targetParam = "target"

// Router manages tool discovery caching, client[.site] multiplexing,
// cross-service canonical tool mapping, per-key ACLs, usage recording, and TOON.
type Router struct {
	cfg     config.MCPConfig
	defToon bool
	invoker Invoker
	tracker *usage.Tracker

	mu        sync.RWMutex
	toolCache map[string][]ToolDef
	toolOwner map[string]string
}

// NewRouter creates a Router backed by invoker (defaults to HTTPInvoker).
func NewRouter(cfg config.MCPConfig, defaultToon bool, invoker Invoker, tracker *usage.Tracker) *Router {
	if invoker == nil {
		invoker = &HTTPInvoker{}
	}
	return &Router{
		cfg:       cfg,
		defToon:   defaultToon,
		invoker:   invoker,
		tracker:   tracker,
		toolCache: make(map[string][]ToolDef),
		toolOwner: make(map[string]string),
	}
}

func (r *Router) recordMCP(ctx context.Context, service, toolName, target, upURL string, status int, start time.Time) {
	if r.tracker == nil {
		return
	}
	var keyID, client, team string
	var tags map[string]string
	if p := auth.FromContext(ctx); p != nil {
		keyID = p.KeyID
		client = p.Client
		team = p.Team
		tags = p.Tags
	}
	r.tracker.Record(usage.Record{
		RequestID:      middleware.RequestIDFromContext(ctx),
		KeyID:          keyID,
		Client:         client,
		Team:           team,
		Tags:           tags,
		Kind:           "mcp",
		ModelOrService: service,
		ToolName:       toolName,
		Target:         target,
		UpstreamURL:    upURL,
		Status:         status,
		LatencyMs:      time.Since(start).Milliseconds(),
	})
}

func deepCopySchema(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	b, _ := json.Marshal(in)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return out
}

func augmentSchemaWithTarget(schema map[string]any, selectors []string, defaultSel string, required bool) map[string]any {
	out := deepCopySchema(schema)
	if _, ok := out["type"]; !ok {
		out["type"] = "object"
	}
	props, ok := out["properties"].(map[string]any)
	if !ok {
		props = map[string]any{}
		out["properties"] = props
	}
	desc := "Target 'client' (resolves to primary site) or 'client.site'."
	if defaultSel != "" {
		desc += fmt.Sprintf(" Defaults to '%s'.", defaultSel)
	}
	tProp := map[string]any{
		"type":        "string",
		"description": desc,
		"enum":        selectors,
	}
	if defaultSel != "" {
		tProp["default"] = defaultSel
	}
	props[targetParam] = tProp

	if required {
		var reqList []any
		if existing, ok := out["required"].([]any); ok {
			reqList = append(reqList, existing...)
		}
		found := false
		for _, r := range reqList {
			if s, _ := r.(string); s == targetParam {
				found = true
				break
			}
		}
		if !found {
			reqList = append(reqList, targetParam)
		}
		out["required"] = reqList
	}
	return out
}

func extractTarget(args map[string]any) (string, map[string]any) {
	cleaned := make(map[string]any, len(args))
	var target string
	for k, v := range args {
		if k == targetParam {
			if s, ok := v.(string); ok {
				target = s
			} else if v != nil {
				target = fmt.Sprint(v)
			}
			continue
		}
		cleaned[k] = v
	}
	return target, cleaned
}

// ListServiceTools returns serviceName's tools that the caller's key may call:
// the service's own enabled/disabled filters, then the key's service and tool
// permissions. A key not permitted for the service sees none of its tools.
func (r *Router) ListServiceTools(ctx context.Context, serviceName string) ([]ToolDef, error) {
	tools, err := r.serviceTools(ctx, serviceName)
	if err != nil {
		return nil, err
	}
	return r.visibleServiceTools(auth.FromContext(ctx), serviceName, tools), nil
}

// visibleServiceTools keeps the tools p may call on serviceName.
func (r *Router) visibleServiceTools(p *auth.Principal, serviceName string, tools []ToolDef) []ToolDef {
	if !p.AllowsMCPService(serviceName) {
		return nil
	}
	out := make([]ToolDef, 0, len(tools))
	for _, t := range tools {
		if p.AllowsMCPTool(serviceName, t.Name) {
			out = append(out, t)
		}
	}
	return out
}

// serviceTools fetches (and caches) the service-filtered, target-augmented tools
// for serviceName, the same for every caller.
func (r *Router) serviceTools(ctx context.Context, serviceName string) ([]ToolDef, error) {
	r.mu.RLock()
	if cached, ok := r.toolCache[serviceName]; ok {
		r.mu.RUnlock()
		return cached, nil
	}
	r.mu.RUnlock()

	svc, ok := r.cfg.Services[serviceName]
	if !ok {
		return nil, fmt.Errorf("unknown mcp service %q", serviceName)
	}
	raw, err := r.invoker.ListTools(ctx, svc.PrimarySite())
	if err != nil {
		return nil, fmt.Errorf("list tools for %q: %w", serviceName, err)
	}

	multi := svc.IsMultiTarget()
	var selectors []string
	if multi {
		selectors = svc.ValidSelectors()
	}
	toonOn := svc.Toon != nil && *svc.Toon

	out := make([]ToolDef, 0, len(raw))
	for _, t := range raw {
		if !svc.AllowsTool(t.Name) {
			continue
		}
		desc := t.Description
		if toonOn && !strings.Contains(desc, "[TOON]") {
			desc = strings.TrimSpace(desc + " [TOON]")
		}
		schema := deepCopySchema(t.InputSchema)
		if multi {
			schema = augmentSchemaWithTarget(schema, selectors, svc.DefaultClient, svc.DefaultClient == "")
		}
		out = append(out, ToolDef{Name: t.Name, Description: desc, InputSchema: schema})
	}

	r.mu.Lock()
	r.toolCache[serviceName] = out
	for _, t := range out {
		r.toolOwner[t.Name] = serviceName
	}
	r.mu.Unlock()
	return out, nil
}

// ListMappedTools returns the cross-service canonical mapped tools the caller's
// key may call through at least one of their routes.
func (r *Router) ListMappedTools(ctx context.Context) []ToolDef {
	p := auth.FromContext(ctx)
	all := r.allMappedTools()
	out := make([]ToolDef, 0, len(all))
	for _, t := range all {
		if r.mappedToolVisible(p, r.cfg.MappedTools[t.Name]) {
			out = append(out, t)
		}
	}
	return out
}

// mappedToolVisible reports whether p may call mt through any route: the route's
// service and upstream tool are both permitted.
func (r *Router) mappedToolVisible(p *auth.Principal, mt config.MappedToolConfig) bool {
	for _, route := range mt.Routes {
		if p.AllowsMCPService(route.Service) && p.AllowsMCPTool(route.Service, route.UpstreamTool) {
			return true
		}
	}
	return false
}

// allMappedTools returns every cross-service canonical mapped tool.
func (r *Router) allMappedTools() []ToolDef {
	names := make([]string, 0, len(r.cfg.MappedTools))
	for k := range r.cfg.MappedTools {
		names = append(names, k)
	}
	sort.Strings(names)

	out := make([]ToolDef, 0, len(names))
	for _, name := range names {
		mt := r.cfg.MappedTools[name]
		toonOn := r.defToon
		if mt.Toon != nil {
			toonOn = *mt.Toon
		}
		desc := mt.Description
		if toonOn && !strings.Contains(desc, "[TOON]") {
			desc = strings.TrimSpace(desc + " [TOON]")
		}
		schema := augmentSchemaWithTarget(mt.InputSchema, mt.ValidSelectors(), mt.DefaultTarget, mt.DefaultTarget == "")
		out = append(out, ToolDef{Name: name, Description: desc, InputSchema: schema})
	}
	return out
}

// ListAllTools returns all mapped tools plus all service tools, deduplicated by name.
func (r *Router) ListAllTools(ctx context.Context) ([]ToolDef, error) {
	seen := make(map[string]struct{})
	var combined []ToolDef
	for _, t := range r.ListMappedTools(ctx) {
		seen[t.Name] = struct{}{}
		combined = append(combined, t)
	}
	svcNames := make([]string, 0, len(r.cfg.Services))
	for k := range r.cfg.Services {
		svcNames = append(svcNames, k)
	}
	sort.Strings(svcNames)
	for _, sname := range svcNames {
		tools, err := r.ListServiceTools(ctx, sname)
		if err != nil {
			return nil, err
		}
		for _, t := range tools {
			if _, dup := seen[t.Name]; !dup {
				seen[t.Name] = struct{}{}
				combined = append(combined, t)
			}
		}
	}
	return combined, nil
}

// CallServiceTool dispatches toolName on serviceName to the resolved client[.site].
func (r *Router) CallServiceTool(ctx context.Context, serviceName, toolName string, args map[string]any) ([]string, error) {
	start := time.Now()
	p := auth.FromContext(ctx)
	if !p.AllowsMCPService(serviceName) {
		r.recordMCP(ctx, serviceName, toolName, "", "", 403, start)
		return nil, fmt.Errorf("%w: key not permitted for mcp service %q", auth.ErrForbidden, serviceName)
	}
	svc, ok := r.cfg.Services[serviceName]
	if !ok {
		return nil, fmt.Errorf("unknown mcp service %q", serviceName)
	}
	if !svc.AllowsTool(toolName) {
		return nil, fmt.Errorf("tool %q is disabled on service %q", toolName, serviceName)
	}
	if !p.AllowsMCPTool(serviceName, toolName) {
		r.recordMCP(ctx, serviceName, toolName, "", "", 403, start)
		return nil, fmt.Errorf("%w: key not permitted for mcp tool %q on service %q", auth.ErrForbidden, toolName, serviceName)
	}
	target, forwardArgs := extractTarget(args)
	canonicalTarget, site, err := svc.Resolve(target)
	if err != nil {
		r.recordMCP(ctx, serviceName, toolName, target, "", 400, start)
		return nil, fmt.Errorf("resolve target for %q: %w", serviceName, err)
	}
	if !p.AllowsMCPTarget(canonicalTarget) {
		r.recordMCP(ctx, serviceName, toolName, canonicalTarget, site.URL, 403, start)
		return nil, fmt.Errorf("%w: key not permitted for mcp target %q", auth.ErrForbidden, canonicalTarget)
	}
	parts, err := r.invoker.CallTool(ctx, site, toolName, forwardArgs)
	if err != nil {
		r.recordMCP(ctx, serviceName, toolName, canonicalTarget, site.URL, 502, start)
		return nil, fmt.Errorf("call %s/%s: %w", serviceName, toolName, err)
	}
	r.recordMCP(ctx, serviceName, toolName, canonicalTarget, site.URL, 200, start)
	toonOn := svc.Toon != nil && *svc.Toon
	for i, pt := range parts {
		parts[i] = toon.MaybeEncodeJSON(pt, toonOn)
	}
	return parts, nil
}

// CallMappedTool translates canonical args and dispatches to the mapped upstream tool.
func (r *Router) CallMappedTool(ctx context.Context, toolName string, args map[string]any) ([]string, error) {
	start := time.Now()
	p := auth.FromContext(ctx)
	mt, ok := r.cfg.MappedTools[toolName]
	if !ok {
		return nil, fmt.Errorf("unknown mapped tool %q", toolName)
	}
	target, cleanArgs := extractTarget(args)
	_, route, err := mt.ResolveRoute(target)
	if err != nil {
		r.recordMCP(ctx, "mapped", toolName, target, "", 400, start)
		return nil, fmt.Errorf("resolve mapped route for %q: %w", toolName, err)
	}
	if !p.AllowsMCPService(route.Service) {
		r.recordMCP(ctx, route.Service, toolName, target, "", 403, start)
		return nil, fmt.Errorf("%w: key not permitted for mcp service %q", auth.ErrForbidden, route.Service)
	}
	if !p.AllowsMCPTool(route.Service, route.UpstreamTool) {
		r.recordMCP(ctx, route.Service, toolName, target, "", 403, start)
		return nil, fmt.Errorf("%w: key not permitted for mcp tool %q on service %q", auth.ErrForbidden, route.UpstreamTool, route.Service)
	}
	svc := r.cfg.Services[route.Service]
	canonicalTarget, site, err := svc.Resolve(route.Target)
	if err != nil {
		r.recordMCP(ctx, route.Service, toolName, route.Target, "", 400, start)
		return nil, fmt.Errorf("resolve mapped service target: %w", err)
	}
	if !p.AllowsMCPTarget(canonicalTarget) {
		r.recordMCP(ctx, route.Service, toolName, canonicalTarget, site.URL, 403, start)
		return nil, fmt.Errorf("%w: key not permitted for mcp target %q", auth.ErrForbidden, canonicalTarget)
	}
	upstreamArgs := make(map[string]any, len(route.Defaults)+len(cleanArgs))
	for k, v := range route.Defaults {
		upstreamArgs[k] = v
	}
	for k, v := range cleanArgs {
		mappedKey := k
		if mk, ok := route.ArgMap[k]; ok {
			mappedKey = mk
		}
		upstreamArgs[mappedKey] = v
	}
	parts, err := r.invoker.CallTool(ctx, site, route.UpstreamTool, upstreamArgs)
	if err != nil {
		r.recordMCP(ctx, route.Service, toolName, canonicalTarget, site.URL, 502, start)
		return nil, fmt.Errorf("call mapped tool %s -> %s: %w", toolName, route.UpstreamTool, err)
	}
	r.recordMCP(ctx, route.Service, toolName, canonicalTarget, site.URL, 200, start)
	toonOn := svc.Toon != nil && *svc.Toon
	if mt.Toon != nil {
		toonOn = *mt.Toon
	}
	for i, pt := range parts {
		parts[i] = toon.MaybeEncodeJSON(pt, toonOn)
	}
	return parts, nil
}

// CallAnyTool dispatches on the combined /mcp endpoint (mapped tools first, then services).
func (r *Router) CallAnyTool(ctx context.Context, toolName string, args map[string]any) ([]string, error) {
	if _, ok := r.cfg.MappedTools[toolName]; ok {
		return r.CallMappedTool(ctx, toolName, args)
	}
	r.mu.RLock()
	owner, ok := r.toolOwner[toolName]
	r.mu.RUnlock()
	if !ok {
		if _, err := r.ListAllTools(ctx); err != nil {
			return nil, err
		}
		r.mu.RLock()
		owner, ok = r.toolOwner[toolName]
		r.mu.RUnlock()
	}
	if !ok {
		return nil, fmt.Errorf("unknown tool %q", toolName)
	}
	return r.CallServiceTool(ctx, owner, toolName, args)
}
