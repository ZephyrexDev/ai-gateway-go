// SPDX-License-Identifier: AGPL-3.0-or-later

// Package auth implements Bifrost/LiteLLM-style virtual API keys with model &
// MCP scoping, sliding-window RPM/TPM rate limiting, cumulative token & USD
// spend budgets (per-key and per-customer), key expiry, and admin auth.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/billing"
)

type ctxKey string

const principalKey ctxKey = "auth_principal"

var (
	// ErrUnauthorized is returned when a Bearer token is missing or unrecognized.
	ErrUnauthorized = errors.New("unauthorized")
	// ErrKeyExpired is returned when a virtual key's expires_at timestamp has passed.
	ErrKeyExpired = errors.New("virtual key expired")
	// ErrForbidden is returned when a key is not permitted to access a model/service/target.
	ErrForbidden = errors.New("forbidden")
	// ErrRateLimited is returned when a key exceeds its RPM or TPM limit.
	ErrRateLimited = errors.New("rate limit exceeded")
	// ErrBudgetExceeded is returned when a key or customer exceeds its token or USD budget.
	ErrBudgetExceeded = errors.New("budget exceeded")
)

// KeySpec configures one named virtual API key (secret-free in config).
type KeySpec struct {
	ID                 string            `json:"id"`
	KeyEnv             string            `json:"key_env,omitempty"`
	KeySHA256          string            `json:"key_sha256,omitempty"`
	Client             string            `json:"client,omitempty"`
	Team               string            `json:"team,omitempty"`
	Tags               map[string]string `json:"tags,omitempty"`
	ExpiresAt          string            `json:"expires_at,omitempty"` // optional RFC3339 timestamp
	AllowedModels      []string          `json:"allowed_models,omitempty"`
	AllowedMCPServices []string          `json:"allowed_mcp_services,omitempty"`
	AllowedMCPTargets  []string          `json:"allowed_mcp_targets,omitempty"`
	AllowedMCPTools    []string          `json:"allowed_mcp_tools,omitempty"`
	DeniedMCPTools     []string          `json:"denied_mcp_tools,omitempty"`
	RPMLimit           int               `json:"rpm_limit,omitempty"`
	TPMLimit           int64             `json:"tpm_limit,omitempty"`
	MaxTokensBudget    int64             `json:"max_tokens_budget,omitempty"`
	MaxSpendUSD        float64           `json:"max_spend_usd,omitempty"`
	Disabled           bool              `json:"disabled,omitempty"`
	// TokenOnly marks a permission set with no secret of its own: it is used only
	// by callers whose identity-provider token maps to it through auth.token_auth.groups.
	TokenOnly bool `json:"token_only,omitempty"`
}

// Principal is the authenticated caller attached to a request context.
type Principal struct {
	KeyID              string            `json:"id"`
	Client             string            `json:"client,omitempty"`
	Team               string            `json:"team,omitempty"`
	Tags               map[string]string `json:"tags,omitempty"`
	ExpiresAt          string            `json:"expires_at,omitempty"`
	AllowedModels      []string          `json:"allowed_models,omitempty"`
	AllowedMCPServices []string          `json:"allowed_mcp_services,omitempty"`
	AllowedMCPTargets  []string          `json:"allowed_mcp_targets,omitempty"`
	AllowedMCPTools    []string          `json:"allowed_mcp_tools,omitempty"`
	DeniedMCPTools     []string          `json:"denied_mcp_tools,omitempty"`
	RPMLimit           int               `json:"rpm_limit,omitempty"`
	TPMLimit           int64             `json:"tpm_limit,omitempty"`
	MaxTokensBudget    int64             `json:"max_tokens_budget,omitempty"`
	MaxSpendUSD        float64           `json:"max_spend_usd,omitempty"`
	Disabled           bool              `json:"disabled,omitempty"`
	TokenOnly          bool              `json:"token_only,omitempty"`
	BudgetWarning      bool              `json:"budget_warning,omitempty"`
}

// WithPrincipal attaches p to ctx.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey, p)
}

// FromContext retrieves the authenticated Principal (nil if auth is disabled).
func FromContext(ctx context.Context) *Principal {
	p, _ := ctx.Value(principalKey).(*Principal)
	return p
}

// AllowsModel reports whether p may call model.
func (p *Principal) AllowsModel(model string) bool {
	if p == nil || len(p.AllowedModels) == 0 {
		return true
	}
	return matchList(p.AllowedModels, model)
}

// AllowsMCPService reports whether p may access serviceName.
func (p *Principal) AllowsMCPService(serviceName string) bool {
	if p == nil || len(p.AllowedMCPServices) == 0 {
		return true
	}
	return matchList(p.AllowedMCPServices, serviceName)
}

// AllowsMCPTarget reports whether p may route to a resolved "client.site" target.
func (p *Principal) AllowsMCPTarget(canonicalTarget string) bool {
	if p == nil || len(p.AllowedMCPTargets) == 0 {
		return true
	}
	client := canonicalTarget
	if idx := strings.IndexByte(canonicalTarget, '.'); idx >= 0 {
		client = canonicalTarget[:idx]
	}
	for _, pat := range p.AllowedMCPTargets {
		if pat == "*" || pat == canonicalTarget || pat == client {
			return true
		}
		if prefix, ok := strings.CutSuffix(pat, ".*"); ok && prefix == client {
			return true
		}
	}
	return false
}

// AllowsMCPTool reports whether p may call tool on service. Entries in
// AllowedMCPTools and DeniedMCPTools are "<service>:<tool>"; either part may be
// "*", and a tool part ending in "*" matches by prefix (e.g. "netbox:netbox_get_*",
// which holds a key to NetBox's read tools). A denied match always wins; an empty
// allow list allows every tool the key's services and targets already permit.
func (p *Principal) AllowsMCPTool(service, tool string) bool {
	if p == nil {
		return true
	}
	if matchToolList(p.DeniedMCPTools, service, tool) {
		return false
	}
	if len(p.AllowedMCPTools) == 0 {
		return true
	}
	return matchToolList(p.AllowedMCPTools, service, tool)
}

func matchToolList(patterns []string, service, tool string) bool {
	for _, pat := range patterns {
		svcPat, toolPat, ok := strings.Cut(pat, ":")
		if !ok {
			continue // malformed entries never match (addLocked refuses them)
		}
		if svcPat != "*" && svcPat != service {
			continue
		}
		if matchList([]string{toolPat}, tool) {
			return true
		}
	}
	return false
}

// validToolPatterns checks that every entry is "<service>:<tool>" with both parts
// non-empty, so a typo cannot silently allow or deny nothing.
func validToolPatterns(field string, patterns []string) error {
	for _, pat := range patterns {
		svcPat, toolPat, ok := strings.Cut(pat, ":")
		if !ok || strings.TrimSpace(svcPat) == "" || strings.TrimSpace(toolPat) == "" {
			return fmt.Errorf("%s entry %q must be \"<service>:<tool>\" (either part may be \"*\")", field, pat)
		}
	}
	return nil
}

func matchList(patterns []string, value string) bool {
	for _, pat := range patterns {
		if pat == "*" || pat == value {
			return true
		}
		if prefix, ok := strings.CutSuffix(pat, "*"); ok && strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

type tokenEvent struct {
	at     time.Time
	tokens int64
}

type keyEntry struct {
	principal Principal
	hash      [32]byte
	hasHash   bool
	expiresAt time.Time

	mu          sync.Mutex
	reqTimes    []time.Time
	tokenEvents []tokenEvent
	totalTokens int64
	totalSpend  float64
}

func hashSecret(secret string) [32]byte {
	return sha256.Sum256([]byte(secret))
}

func (e *keyEntry) checkAndRecordRequest(now time.Time) error {
	if !e.expiresAt.IsZero() && now.After(e.expiresAt) {
		return ErrKeyExpired
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.principal.MaxTokensBudget > 0 && e.totalTokens >= e.principal.MaxTokensBudget {
		return ErrBudgetExceeded
	}
	if e.principal.MaxSpendUSD > 0 && e.totalSpend >= e.principal.MaxSpendUSD {
		return ErrBudgetExceeded
	}
	cutoff := now.Add(-time.Minute)
	if e.principal.RPMLimit > 0 {
		kept := e.reqTimes[:0]
		for _, ts := range e.reqTimes {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		e.reqTimes = kept
		if len(e.reqTimes) >= e.principal.RPMLimit {
			return ErrRateLimited
		}
		e.reqTimes = append(e.reqTimes, now)
	}
	if e.principal.TPMLimit > 0 {
		var used int64
		kept := e.tokenEvents[:0]
		for _, ev := range e.tokenEvents {
			if ev.at.After(cutoff) {
				kept = append(kept, ev)
				used += ev.tokens
			}
		}
		e.tokenEvents = kept
		if used >= e.principal.TPMLimit {
			return ErrRateLimited
		}
	}
	return nil
}

func (e *keyEntry) recordUsage(now time.Time, tokens int64, billableUSD float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if tokens > 0 {
		e.totalTokens += tokens
		if e.principal.TPMLimit > 0 {
			e.tokenEvents = append(e.tokenEvents, tokenEvent{at: now, tokens: tokens})
		}
	}
	if billableUSD > 0 {
		e.totalSpend += billableUSD
	}
}

// Manager holds active virtual keys, rate-limit windows, customer budgets, and admin key.
type Manager struct {
	mu             sync.RWMutex
	entries        map[string]*keyEntry
	customers      map[string]billing.CustomerConfig
	customerSpend  map[string]float64
	adminHash      [32]byte
	hasAdminHash   bool
	allowAnonymous bool
	anonymousKeyID string
	groupKeys      []GroupKey
}

// GroupKey maps an identity-provider group to the virtual key whose permissions,
// rate limits and budgets a caller in that group gets.
type GroupKey struct {
	Group string `json:"group"`
	KeyID string `json:"key_id"`
}

// ConfigureTokenGroups sets the ordered group → key mapping used by
// AuthenticateGroups. Every key it names must exist.
func (m *Manager) ConfigureTokenGroups(mapping []GroupKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range mapping {
		if strings.TrimSpace(g.Group) == "" || strings.TrimSpace(g.KeyID) == "" {
			return errors.New("token group mapping needs both group and key_id")
		}
		if _, ok := m.entries[g.KeyID]; !ok {
			return fmt.Errorf("token group %q maps to unknown virtual key %q (a key with no secret needs token_only: true)", g.Group, g.KeyID)
		}
	}
	m.groupKeys = append([]GroupKey(nil), mapping...)
	return nil
}

// AuthenticateGroups admits a caller already verified by an identity provider.
// The first mapping (in configured order) whose group the caller holds decides
// the key; the caller gets that key's permissions, limits and budgets, and its
// usage is recorded under the key with the user in the "user" tag. A caller in
// no mapped group is refused.
func (m *Manager) AuthenticateGroups(user string, groups []string) (*Principal, error) {
	held := make(map[string]struct{}, len(groups))
	for _, g := range groups {
		held[g] = struct{}{}
	}
	m.mu.RLock()
	var matched *keyEntry
	for _, gk := range m.groupKeys {
		if _, ok := held[gk.Group]; !ok {
			continue
		}
		if e, ok := m.entries[gk.KeyID]; ok && !e.principal.Disabled {
			matched = e
			break
		}
	}
	m.mu.RUnlock()
	if matched == nil {
		return nil, fmt.Errorf("%w: no mapped group", ErrUnauthorized)
	}
	p, err := m.admit(matched)
	if err != nil {
		return nil, err
	}
	tags := make(map[string]string, len(p.Tags)+2)
	for k, v := range p.Tags {
		tags[k] = v
	}
	tags["auth"] = "token"
	if user != "" {
		tags["user"] = user
	}
	p.Tags = tags
	return p, nil
}

// ConfigureAnonymous enables or disables mixed anonymous + virtual-key mode.
// When allow is true, requests without a Bearer/API-key token are permitted (using
// anonymousKeyID if configured and present, else a synthetic "anonymous" principal),
// while requests that DO provide a token are still strictly validated.
func (m *Manager) ConfigureAnonymous(allow bool, anonymousKeyID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.allowAnonymous = allow
	m.anonymousKeyID = strings.TrimSpace(anonymousKeyID)
}

// NewManager builds a Manager from structured KeySpecs, legacy flat VirtualKeysEnv,
// customer budget policies, and AdminKeyEnv.
func NewManager(
	specs []KeySpec,
	legacyEnv []string,
	adminKeyEnv string,
	customers []billing.CustomerConfig,
	getenv func(string) string,
) (*Manager, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	m := &Manager{
		entries:       make(map[string]*keyEntry),
		customers:     make(map[string]billing.CustomerConfig, len(customers)),
		customerSpend: make(map[string]float64, len(customers)),
	}
	for _, c := range customers {
		if c.ID == "" {
			continue
		}
		if c.SoftBudgetPct <= 0 {
			c.SoftBudgetPct = 80
		}
		m.customers[c.ID] = c
	}

	if adminKeyEnv != "" {
		if tok := strings.TrimSpace(getenv(adminKeyEnv)); tok != "" {
			m.adminHash = hashSecret(tok)
			m.hasAdminHash = true
		}
	}

	for _, envName := range legacyEnv {
		if tok := strings.TrimSpace(getenv(envName)); tok != "" {
			e := &keyEntry{
				principal: Principal{KeyID: envName},
				hash:      hashSecret(tok),
				hasHash:   true,
			}
			m.entries[envName] = e
		}
	}

	for _, s := range specs {
		if err := m.addLocked(s, getenv); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *Manager) addLocked(s KeySpec, getenv func(string) string) error {
	if strings.TrimSpace(s.ID) == "" {
		return errors.New("virtual key requires non-empty id")
	}
	var exp time.Time
	if strings.TrimSpace(s.ExpiresAt) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(s.ExpiresAt))
		if err != nil {
			return fmt.Errorf("virtual key %q: invalid expires_at %q: %w", s.ID, s.ExpiresAt, err)
		}
		exp = parsed
	}
	if err := validToolPatterns("allowed_mcp_tools", s.AllowedMCPTools); err != nil {
		return fmt.Errorf("virtual key %q: %w", s.ID, err)
	}
	if err := validToolPatterns("denied_mcp_tools", s.DeniedMCPTools); err != nil {
		return fmt.Errorf("virtual key %q: %w", s.ID, err)
	}
	var tags map[string]string
	if len(s.Tags) > 0 {
		tags = make(map[string]string, len(s.Tags))
		for k, v := range s.Tags {
			tags[k] = v
		}
	}
	e := &keyEntry{
		principal: Principal{
			KeyID:              s.ID,
			Client:             s.Client,
			Team:               s.Team,
			Tags:               tags,
			ExpiresAt:          s.ExpiresAt,
			AllowedModels:      append([]string(nil), s.AllowedModels...),
			AllowedMCPServices: append([]string(nil), s.AllowedMCPServices...),
			AllowedMCPTargets:  append([]string(nil), s.AllowedMCPTargets...),
			AllowedMCPTools:    append([]string(nil), s.AllowedMCPTools...),
			DeniedMCPTools:     append([]string(nil), s.DeniedMCPTools...),
			RPMLimit:           s.RPMLimit,
			TPMLimit:           s.TPMLimit,
			MaxTokensBudget:    s.MaxTokensBudget,
			MaxSpendUSD:        s.MaxSpendUSD,
			Disabled:           s.Disabled,
			TokenOnly:          s.TokenOnly,
		},
		expiresAt: exp,
	}
	if s.KeySHA256 != "" {
		raw, err := hex.DecodeString(strings.TrimSpace(s.KeySHA256))
		if err != nil || len(raw) != 32 {
			return fmt.Errorf("virtual key %q: key_sha256 must be 64 hex chars", s.ID)
		}
		copy(e.hash[:], raw)
		e.hasHash = true
	} else if s.KeyEnv != "" {
		if tok := strings.TrimSpace(getenv(s.KeyEnv)); tok != "" {
			e.hash = hashSecret(tok)
			e.hasHash = true
		}
	}
	if e.hasHash || s.TokenOnly {
		m.entries[s.ID] = e
	}
	return nil
}

// Enabled reports whether at least one virtual key (token_only ones included) is active.
func (m *Manager) Enabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.entries) > 0
}

// AuthenticateAdmin verifies a Bearer token against the configured admin key.
func (m *Manager) AuthenticateAdmin(bearer string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.hasAdminHash {
		return len(m.entries) == 0
	}
	h := hashSecret(strings.TrimSpace(bearer))
	return subtle.ConstantTimeCompare(h[:], m.adminHash[:]) == 1
}

// Authenticate verifies a Bearer token, checks expiry, RPM/TPM, key & customer
// budgets, and returns the Principal.
func (m *Manager) Authenticate(bearer string) (*Principal, error) {
	trimmed := strings.TrimSpace(bearer)

	m.mu.RLock()
	if len(m.entries) == 0 {
		m.mu.RUnlock()
		return nil, nil
	}

	var matched *keyEntry
	if trimmed == "" {
		if !m.allowAnonymous {
			m.mu.RUnlock()
			return nil, ErrUnauthorized
		}
		if m.anonymousKeyID == "" {
			m.mu.RUnlock()
			return &Principal{KeyID: "anonymous"}, nil
		}
		if e, ok := m.entries[m.anonymousKeyID]; ok && !e.principal.Disabled {
			matched = e
		} else {
			m.mu.RUnlock()
			return &Principal{KeyID: "anonymous"}, nil
		}
	} else {
		h := hashSecret(trimmed)
		for _, e := range m.entries {
			if !e.hasHash || e.principal.Disabled {
				continue
			}
			if subtle.ConstantTimeCompare(h[:], e.hash[:]) == 1 {
				matched = e
				break
			}
		}
	}
	m.mu.RUnlock()

	if matched == nil {
		return nil, ErrUnauthorized
	}
	return m.admit(matched)
}

// admit applies customer budgets and the key's rate limits to a matched key and
// returns a copy of its principal.
func (m *Manager) admit(matched *keyEntry) (*Principal, error) {
	var custCfg billing.CustomerConfig
	var hasCust bool
	var custSpent float64
	m.mu.RLock()
	if matched.principal.Client != "" {
		custCfg, hasCust = m.customers[matched.principal.Client]
		custSpent = m.customerSpend[matched.principal.Client]
	}
	m.mu.RUnlock()
	if hasCust && custCfg.MonthlyBudgetUSD > 0 && custCfg.HardCap && custSpent >= custCfg.MonthlyBudgetUSD {
		return nil, fmt.Errorf("%w: customer %q reached monthly budget $%.2f", ErrBudgetExceeded, custCfg.ID, custCfg.MonthlyBudgetUSD)
	}
	if err := matched.checkAndRecordRequest(time.Now()); err != nil {
		return nil, err
	}
	pCopy := matched.principal
	if hasCust && custCfg.MonthlyBudgetUSD > 0 && custSpent >= custCfg.MonthlyBudgetUSD*(custCfg.SoftBudgetPct/100.0) {
		pCopy.BudgetWarning = true
	}
	return &pCopy, nil
}

// RecordUsage updates a key's TPM window, cumulative token/spend budgets, and customer monthly spend.
func (m *Manager) RecordUsage(keyID, clientID string, tokens int64, billableUSD float64) {
	if keyID == "" && clientID == "" {
		return
	}
	m.mu.Lock()
	e := m.entries[keyID]
	if clientID != "" && billableUSD > 0 {
		m.customerSpend[clientID] += billableUSD
	}
	m.mu.Unlock()
	if e != nil {
		e.recordUsage(time.Now(), tokens, billableUSD)
	}
}

// SeedTotals initializes cumulative token and USD spend counters from a durable ledger.
func (m *Manager) SeedTotals(keyTokens map[string]int64, keySpend, customerCycleSpend map[string]float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.entries {
		e.mu.Lock()
		if tok, ok := keyTokens[id]; ok {
			e.totalTokens = tok
		}
		if sp, ok := keySpend[id]; ok {
			e.totalSpend = sp
		}
		e.mu.Unlock()
	}
	for cid, sp := range customerCycleSpend {
		m.customerSpend[cid] = sp
	}
}

// UpsertKey registers or replaces a virtual key at runtime.
func (m *Manager) UpsertKey(spec KeySpec, rawSecret string) error {
	if rawSecret != "" && spec.KeySHA256 == "" {
		sum := hashSecret(rawSecret)
		spec.KeySHA256 = hex.EncodeToString(sum[:])
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addLocked(spec, os.Getenv)
}

// DeleteKey removes a virtual key by ID at runtime.
func (m *Manager) DeleteKey(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.entries[id]; !ok {
		return false
	}
	delete(m.entries, id)
	return true
}

// ListKeys returns non-secret metadata for all active virtual keys.
func (m *Manager) ListKeys() []Principal {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Principal, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, e.principal)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].KeyID < out[j].KeyID })
	return out
}
