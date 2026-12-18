// SPDX-License-Identifier: AGPL-3.0-or-later

// Package auth implements Bifrost-style virtual API keys with model & MCP
// scoping, sliding-window RPM/TPM rate limiting, cumulative token budgets,
// and admin key authentication.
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
)

type ctxKey string

const principalKey ctxKey = "auth_principal"

var (
	// ErrUnauthorized is returned when a Bearer token is missing or unrecognized.
	ErrUnauthorized = errors.New("unauthorized")
	// ErrForbidden is returned when a key is not permitted to access a model/service/target.
	ErrForbidden = errors.New("forbidden")
	// ErrRateLimited is returned when a key exceeds its RPM or TPM limit.
	ErrRateLimited = errors.New("rate limit exceeded")
	// ErrBudgetExceeded is returned when a key exceeds its cumulative token budget.
	ErrBudgetExceeded = errors.New("token budget exceeded")
)

// KeySpec configures one named virtual API key (secret-free in config).
type KeySpec struct {
	ID                 string   `json:"id"`
	KeyEnv             string   `json:"key_env,omitempty"`
	KeySHA256          string   `json:"key_sha256,omitempty"`
	Client             string   `json:"client,omitempty"`
	AllowedModels      []string `json:"allowed_models,omitempty"`
	AllowedMCPServices []string `json:"allowed_mcp_services,omitempty"`
	AllowedMCPTargets  []string `json:"allowed_mcp_targets,omitempty"`
	RPMLimit           int      `json:"rpm_limit,omitempty"`
	TPMLimit           int64    `json:"tpm_limit,omitempty"`
	MaxTokensBudget    int64    `json:"max_tokens_budget,omitempty"`
	Disabled           bool     `json:"disabled,omitempty"`
}

// Principal is the authenticated caller attached to a request context.
type Principal struct {
	KeyID              string   `json:"id"`
	Client             string   `json:"client,omitempty"`
	AllowedModels      []string `json:"allowed_models,omitempty"`
	AllowedMCPServices []string `json:"allowed_mcp_services,omitempty"`
	AllowedMCPTargets  []string `json:"allowed_mcp_targets,omitempty"`
	RPMLimit           int      `json:"rpm_limit,omitempty"`
	TPMLimit           int64    `json:"tpm_limit,omitempty"`
	MaxTokensBudget    int64    `json:"max_tokens_budget,omitempty"`
	Disabled           bool     `json:"disabled,omitempty"`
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
// Patterns support exact match ("zephyrex.house"), client match ("zephyrex"),
// or client wildcard ("zephyrex.*").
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

	mu          sync.Mutex
	reqTimes    []time.Time
	tokenEvents []tokenEvent
	totalTokens int64
}

func hashSecret(secret string) [32]byte {
	return sha256.Sum256([]byte(secret))
}

func (e *keyEntry) checkAndRecordRequest(now time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.principal.MaxTokensBudget > 0 && e.totalTokens >= e.principal.MaxTokensBudget {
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

func (e *keyEntry) recordTokens(now time.Time, tokens int64) {
	if tokens <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.totalTokens += tokens
	if e.principal.TPMLimit > 0 {
		e.tokenEvents = append(e.tokenEvents, tokenEvent{at: now, tokens: tokens})
	}
}

// Manager holds active virtual keys, rate-limit windows, and the optional admin key.
type Manager struct {
	mu           sync.RWMutex
	entries      map[string]*keyEntry
	adminHash    [32]byte
	hasAdminHash bool
}

// NewManager builds a Manager from structured KeySpecs, legacy flat VirtualKeysEnv, and AdminKeyEnv.
func NewManager(specs []KeySpec, legacyEnv []string, adminKeyEnv string, getenv func(string) string) (*Manager, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	m := &Manager{entries: make(map[string]*keyEntry)}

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
	e := &keyEntry{
		principal: Principal{
			KeyID:              s.ID,
			Client:             s.Client,
			AllowedModels:      append([]string(nil), s.AllowedModels...),
			AllowedMCPServices: append([]string(nil), s.AllowedMCPServices...),
			AllowedMCPTargets:  append([]string(nil), s.AllowedMCPTargets...),
			RPMLimit:           s.RPMLimit,
			TPMLimit:           s.TPMLimit,
			MaxTokensBudget:    s.MaxTokensBudget,
			Disabled:           s.Disabled,
		},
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
	if e.hasHash {
		m.entries[s.ID] = e
	}
	return nil
}

// Enabled reports whether at least one virtual key is active (enforcing auth).
func (m *Manager) Enabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.entries) > 0
}

// HasAdminKey reports whether an admin key is configured.
func (m *Manager) HasAdminKey() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.hasAdminHash
}

// AuthenticateAdmin verifies a Bearer token against the configured admin key.
// If no admin key is configured and no virtual keys exist, admin is open on loopback;
// if virtual keys exist without an admin key, admin endpoints return unauthorized.
func (m *Manager) AuthenticateAdmin(bearer string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.hasAdminHash {
		return len(m.entries) == 0
	}
	h := hashSecret(strings.TrimSpace(bearer))
	return subtle.ConstantTimeCompare(h[:], m.adminHash[:]) == 1
}

// Authenticate verifies a Bearer token, checks RPM/TPM/budget, and returns the Principal.
func (m *Manager) Authenticate(bearer string) (*Principal, error) {
	m.mu.RLock()
	if len(m.entries) == 0 {
		m.mu.RUnlock()
		return nil, nil
	}
	h := hashSecret(strings.TrimSpace(bearer))
	var matched *keyEntry
	for _, e := range m.entries {
		if !e.hasHash || e.principal.Disabled {
			continue
		}
		if subtle.ConstantTimeCompare(h[:], e.hash[:]) == 1 {
			matched = e
			break
		}
	}
	m.mu.RUnlock()

	if matched == nil {
		return nil, ErrUnauthorized
	}
	if err := matched.checkAndRecordRequest(time.Now()); err != nil {
		return nil, err
	}
	pCopy := matched.principal
	return &pCopy, nil
}

// RecordTokens updates a key's TPM window and cumulative budget counter.
func (m *Manager) RecordTokens(keyID string, tokens int64) {
	if keyID == "" || tokens <= 0 {
		return
	}
	m.mu.RLock()
	e := m.entries[keyID]
	m.mu.RUnlock()
	if e != nil {
		e.recordTokens(time.Now(), tokens)
	}
}

// SeedTotalTokens initializes a key's cumulative token count from a durable usage ledger.
func (m *Manager) SeedTotalTokens(totals map[string]int64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id, total := range totals {
		if e, ok := m.entries[id]; ok {
			e.mu.Lock()
			e.totalTokens = total
			e.mu.Unlock()
		}
	}
}

// UpsertKey registers or replaces a virtual key at runtime (for POST /admin/keys).
func (m *Manager) UpsertKey(spec KeySpec, rawSecret string) error {
	if rawSecret != "" && spec.KeySHA256 == "" {
		sum := hashSecret(rawSecret)
		spec.KeySHA256 = hex.EncodeToString(sum[:])
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addLocked(spec, os.Getenv)
}

// DeleteKey removes a virtual key by ID at runtime (for DELETE /admin/keys/{id}).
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
