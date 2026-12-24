// SPDX-License-Identifier: AGPL-3.0-or-later

// Package pool provides lock-free, top-down tiered upstream selection with
// weighted routing, ordered failover, circuit-breaker cooldowns, bounded wait
// queueing, reservoir-sampled tie breaking, and max_in_flight admission control.
//
// Shared across every gateway provider (OpenAI-compatible LLMs, SystemOne
// decision models, embeddings, and ComfyUI image nodes).
package pool

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultMaxInFlight caps per-upstream concurrency when a model leaves it unset.
const DefaultMaxInFlight int64 = 16

// DefaultCooldown is how long an upstream is skipped after hitting FailureThreshold.
const DefaultCooldown = 15 * time.Second

// DefaultFailureThreshold is consecutive transport/5xx errors before cooldown.
const DefaultFailureThreshold int64 = 3

// ErrBusy is returned when every upstream in the pool is at MaxInFlight (and any
// configured queue_timeout_ms elapsed without a slot opening).
var ErrBusy = errors.New("all upstreams are at max_in_flight; retry shortly")

// UpstreamTarget configures one weighted upstream endpoint inside a tier.
type UpstreamTarget struct {
	URL    string `json:"url"`
	Weight int    `json:"weight,omitempty"` // default 1
	Model  string `json:"model,omitempty"`  // optional per-target model name override
	// MaxInFlight caps this endpoint alone (0 = the pool's max_in_flight). A
	// tier's fill_below and the pool cap still apply; the smallest limit wins.
	MaxInFlight int64 `json:"max_in_flight,omitempty"`
}

// TierConfig describes one priority tier in a Pool.
type TierConfig struct {
	Upstreams []string         `json:"upstreams,omitempty"`
	Targets   []UpstreamTarget `json:"targets,omitempty"`
	// FillBelow: this tier accepts requests while at least one healthy member
	// holds fewer than FillBelow in-flight requests. 0 means unlimited.
	FillBelow int64 `json:"fill_below,omitempty"`
}

// Spec configures a Pool via either Tiers or flat Upstream/Upstreams.
type Spec struct {
	Upstream         string       `json:"upstream,omitempty"`
	Upstreams        []string     `json:"upstreams,omitempty"`
	Tiers            []TierConfig `json:"tiers,omitempty"`
	PreferFirstBelow int64        `json:"prefer_first_below,omitempty"`
	MaxInFlight      int64        `json:"max_in_flight,omitempty"`
	// QueueTimeoutMs waits up to this many ms for a slot before returning ErrBusy (0 = immediate 503).
	QueueTimeoutMs int64 `json:"queue_timeout_ms,omitempty"`
	// Failover enables trying subsequent healthy upstreams on transport/5xx errors.
	Failover *bool `json:"failover,omitempty"`
	// CooldownSec is the circuit-breaker cooldown after FailureThreshold consecutive failures.
	CooldownSec float64 `json:"cooldown_sec,omitempty"`
	// FailureThreshold is consecutive errors before tripping cooldown (0 = default 3).
	FailureThreshold int64 `json:"failure_threshold,omitempty"`
	// PrefixAffinityChars pins requests whose prompts share their first N
	// characters to the same upstream (rendezvous hashing), so a backend's
	// prompt/KV cache is reused. 0 = off. A pinned upstream that is full,
	// cooling down or already tried falls back to least-loaded selection.
	PrefixAffinityChars int `json:"prefix_affinity_chars,omitempty"`
}

// Upstream is one concrete backend URL tracked with atomic concurrency & health state.
type Upstream struct {
	URL           string
	Weight        int
	ModelOverride string
	maxInFlight   int64 // 0 = no endpoint-specific cap

	inFlight        atomic.Int64
	consecutiveFail atomic.Int64
	cooldownUntil   atomic.Int64 // unix nanos
}

// InFlight returns the current number of active requests on this upstream.
func (u *Upstream) InFlight() int64 { return u.inFlight.Load() }

// Healthy reports whether the upstream is not currently in circuit-breaker cooldown.
func (u *Upstream) Healthy(now time.Time) bool {
	until := u.cooldownUntil.Load()
	return until == 0 || now.UnixNano() >= until
}

// RecordSuccess resets the upstream's failure streak and clears any cooldown.
func (u *Upstream) RecordSuccess() {
	u.consecutiveFail.Store(0)
	u.cooldownUntil.Store(0)
}

// RecordFailure increments the failure streak and trips cooldown if threshold is reached.
func (u *Upstream) RecordFailure(threshold int64, cooldown time.Duration) {
	if threshold <= 0 {
		threshold = DefaultFailureThreshold
	}
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	if u.consecutiveFail.Add(1) >= threshold {
		u.cooldownUntil.Store(time.Now().Add(cooldown).UnixNano())
	}
}

// UpstreamStatus is a read-only snapshot for /admin/pools and /metrics.
type UpstreamStatus struct {
	URL           string `json:"url"`
	Weight        int    `json:"weight"`
	ModelOverride string `json:"model_override,omitempty"`
	InFlight      int64  `json:"in_flight"`
	Healthy       bool   `json:"healthy"`
	Failures      int64  `json:"consecutive_failures"`
}

type tier struct {
	members   []*Upstream
	fillBelow int64
}

// Pool schedules requests across ordered tiers of weighted upstreams.
type Pool struct {
	all              []*Upstream
	tiers            []tier
	maxInFlight      int64
	queueTimeout     time.Duration
	failover         bool
	cooldown         time.Duration
	failureThreshold int64
	affinityChars    int

	notifyMu sync.Mutex
	notifyCh chan struct{}
}

// New validates and builds a Pool from spec.
func New(spec Spec) (*Pool, error) {
	p := &Pool{
		maxInFlight:      spec.MaxInFlight,
		queueTimeout:     time.Duration(spec.QueueTimeoutMs) * time.Millisecond,
		failover:         spec.Failover == nil || *spec.Failover,
		cooldown:         DefaultCooldown,
		failureThreshold: spec.FailureThreshold,
		affinityChars:    spec.PrefixAffinityChars,
		notifyCh:         make(chan struct{}),
	}
	if p.maxInFlight <= 0 {
		p.maxInFlight = DefaultMaxInFlight
	}
	if spec.CooldownSec > 0 {
		p.cooldown = time.Duration(spec.CooldownSec * float64(time.Second))
	}
	if p.failureThreshold <= 0 {
		p.failureThreshold = DefaultFailureThreshold
	}

	if len(spec.Tiers) > 0 {
		if spec.Upstream != "" || len(spec.Upstreams) > 0 {
			return nil, errors.New("set tiers or upstream(s), not both")
		}
		for i, tc := range spec.Tiers {
			var members []*Upstream
			for _, raw := range tc.Upstreams {
				members = append(members, &Upstream{URL: strings.TrimRight(strings.TrimSpace(raw), "/"), Weight: 1})
			}
			for _, tgt := range tc.Targets {
				w := tgt.Weight
				if w <= 0 {
					w = 1
				}
				if tgt.MaxInFlight < 0 {
					return nil, fmt.Errorf("tier %d target %q: max_in_flight must not be negative", i, tgt.URL)
				}
				members = append(members, &Upstream{
					URL:           strings.TrimRight(strings.TrimSpace(tgt.URL), "/"),
					Weight:        w,
					ModelOverride: tgt.Model,
					maxInFlight:   tgt.MaxInFlight,
				})
			}
			if len(members) == 0 {
				return nil, fmt.Errorf("tier %d has no upstreams", i)
			}
			p.all = append(p.all, members...)
			p.tiers = append(p.tiers, tier{members: members, fillBelow: tc.FillBelow})
		}
		return p, nil
	}

	urls := make([]string, 0, len(spec.Upstreams)+1)
	if spec.Upstream != "" {
		urls = append(urls, spec.Upstream)
	}
	urls = append(urls, spec.Upstreams...)
	if len(urls) == 0 {
		return nil, errors.New("pool requires at least one upstream")
	}
	for _, raw := range urls {
		p.all = append(p.all, &Upstream{URL: strings.TrimRight(strings.TrimSpace(raw), "/"), Weight: 1})
	}
	if spec.PreferFirstBelow > 0 && len(p.all) > 1 {
		p.tiers = []tier{
			{members: p.all[:1], fillBelow: spec.PreferFirstBelow},
			{members: p.all[1:]},
		}
	} else {
		p.tiers = []tier{{members: p.all}}
	}
	return p, nil
}

// URLs returns all configured upstream URLs in order.
func (p *Pool) URLs() []string {
	out := make([]string, len(p.all))
	for i, u := range p.all {
		out[i] = u.URL
	}
	return out
}

// FailoverEnabled reports whether callers should retry on subsequent upstreams.
func (p *Pool) FailoverEnabled() bool { return p.failover && len(p.all) > 1 }

// MaxAttempts returns how many distinct upstreams a failover loop should try.
func (p *Pool) MaxAttempts() int {
	if !p.FailoverEnabled() {
		return 1
	}
	return len(p.all)
}

// RecordSuccess marks u healthy.
func (p *Pool) RecordSuccess(u *Upstream) { u.RecordSuccess() }

// RecordFailure records a transport/5xx failure on u using this pool's cooldown policy.
func (p *Pool) RecordFailure(u *Upstream) { u.RecordFailure(p.failureThreshold, p.cooldown) }

// Status returns a snapshot of all upstreams for observability.
func (p *Pool) Status() []UpstreamStatus {
	now := time.Now()
	out := make([]UpstreamStatus, len(p.all))
	for i, u := range p.all {
		out[i] = UpstreamStatus{
			URL:           u.URL,
			Weight:        u.Weight,
			ModelOverride: u.ModelOverride,
			InFlight:      u.inFlight.Load(),
			Healthy:       u.Healthy(now),
			Failures:      u.consecutiveFail.Load(),
		}
	}
	return out
}

func (p *Pool) broadcastSlotFree() {
	p.notifyMu.Lock()
	close(p.notifyCh)
	p.notifyCh = make(chan struct{})
	p.notifyMu.Unlock()
}

func (p *Pool) waitCh() <-chan struct{} {
	p.notifyMu.Lock()
	ch := p.notifyCh
	p.notifyMu.Unlock()
	return ch
}

// weightedScore compares load/weight (smaller is better). Uses integer cross-multiplication.
func lessLoaded(nA int64, wA int, nB int64, wB int) int {
	lhs := nA * int64(wB)
	rhs := nB * int64(wA)
	switch {
	case lhs < rhs:
		return -1
	case lhs > rhs:
		return 1
	default:
		return 0
	}
}

func filterEligible(us []*Upstream, exclude map[*Upstream]struct{}, requireHealthy bool, now time.Time) []*Upstream {
	out := make([]*Upstream, 0, len(us))
	for _, u := range us {
		if exclude != nil {
			if _, skip := exclude[u]; skip {
				continue
			}
		}
		if requireHealthy && !u.Healthy(now) {
			continue
		}
		out = append(out, u)
	}
	return out
}

// limitFor is the in-flight cap for u under a tier/pool limit: the smaller of
// the two when u has its own max_in_flight.
func limitFor(u *Upstream, limit int64) int64 {
	if u.maxInFlight > 0 && u.maxInFlight < limit {
		return u.maxInFlight
	}
	return limit
}

// claimOne takes a slot on u if it is below its limit.
func claimOne(u *Upstream, limit int64) bool {
	lim := limitFor(u, limit)
	for {
		n := u.inFlight.Load()
		if n >= lim {
			return false
		}
		if u.inFlight.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// pinned is the rendezvous-hash winner for key among us (highest score of
// key mixed with the upstream URL), so a key keeps its upstream while that
// upstream stays eligible and moves only when the member set changes.
func pinned(us []*Upstream, key uint64) *Upstream {
	var best *Upstream
	var bestScore uint64
	for _, u := range us {
		h := fnv.New64a()
		_, _ = h.Write([]byte(u.URL))
		s := mix64(h.Sum64() ^ key)
		if best == nil || s > bestScore {
			best, bestScore = u, s
		}
	}
	return best
}

// mix64 is the splitmix64 finalizer, spreading close inputs apart.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func claimBelow(us []*Upstream, limit int64) *Upstream {
	for {
		var best *Upstream
		var bestN int64
		tied := 0
		for _, c := range us {
			n := c.inFlight.Load()
			if n >= limitFor(c, limit) {
				continue
			}
			if best == nil {
				best, bestN, tied = c, n, 1
				continue
			}
			switch lessLoaded(n, c.Weight, bestN, best.Weight) {
			case -1:
				best, bestN, tied = c, n, 1
			case 0:
				tied++
				if rand.IntN(tied) == 0 {
					best, bestN = c, n
				}
			}
		}
		if best == nil {
			return nil
		}
		if best.inFlight.CompareAndSwap(bestN, bestN+1) {
			return best
		}
	}
}

func (p *Pool) tryAdmit(exclude map[*Upstream]struct{}, key uint64) (*Upstream, func(), error) {
	now := time.Now()
	release := func(u *Upstream) func() {
		return func() {
			u.inFlight.Add(-1)
			p.broadcastSlotFree()
		}
	}

	// Pass 1: healthy upstreams only; Pass 2: fallback to cooled-down upstreams if all are in cooldown.
	for _, requireHealthy := range []bool{true, false} {
		for _, t := range p.tiers {
			elig := filterEligible(t.members, exclude, requireHealthy, now)
			if len(elig) == 0 {
				continue
			}
			limit := t.fillBelow
			if limit <= 0 || limit > p.maxInFlight {
				limit = p.maxInFlight
			}
			if key != 0 {
				if u := pinned(elig, key); claimOne(u, limit) {
					return u, release(u), nil
				}
			}
			if u := claimBelow(elig, limit); u != nil {
				return u, release(u), nil
			}
		}
		eligAll := filterEligible(p.all, exclude, requireHealthy, now)
		if len(eligAll) > 0 {
			if u := claimBelow(eligAll, p.maxInFlight); u != nil {
				return u, release(u), nil
			}
		}
	}
	return nil, nil, ErrBusy
}

// Admit claims a slot on the best available upstream immediately (no wait).
func (p *Pool) Admit() (*Upstream, func(), error) {
	return p.tryAdmit(nil, 0)
}

// AdmitContext claims a slot on the best eligible upstream (excluding already-tried
// upstreams during failover), waiting up to queue_timeout_ms if saturated.
func (p *Pool) AdmitContext(ctx context.Context, exclude map[*Upstream]struct{}) (*Upstream, func(), error) {
	return p.AdmitKey(ctx, exclude, 0)
}

// AdmitKey is AdmitContext with a prefix-affinity key (from AffinityKey): a
// non-zero key first tries the upstream the key pins to in each tier. Key 0
// is plain least-loaded admission.
func (p *Pool) AdmitKey(ctx context.Context, exclude map[*Upstream]struct{}, key uint64) (*Upstream, func(), error) {
	u, done, err := p.tryAdmit(exclude, key)
	if err == nil || p.queueTimeout <= 0 {
		return u, done, err
	}
	timer := time.NewTimer(p.queueTimeout)
	defer timer.Stop()
	for {
		ch := p.waitCh()
		// Re-check after grabbing channel to avoid lost wakeups.
		if u, done, err = p.tryAdmit(exclude, key); err == nil {
			return u, done, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("pool wait cancelled: %w", ctx.Err())
		case <-timer.C:
			return nil, nil, ErrBusy
		case <-ch:
		}
	}
}
