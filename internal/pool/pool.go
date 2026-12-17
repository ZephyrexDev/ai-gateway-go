// SPDX-License-Identifier: AGPL-3.0-or-later

// Package pool provides lock-free, top-down tiered upstream selection with
// reservoir-sampled tie breaking and max_in_flight admission control.
//
// Generalized from systemone-bifrost-shim so every gateway provider (decision
// models, embeddings, OpenAI-compatible LLMs, etc.) shares the same proven
// multi-GPU / multi-tier scheduling and overload backpressure.
package pool

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync/atomic"
)

// DefaultMaxInFlight caps per-upstream concurrency when a model leaves it unset.
const DefaultMaxInFlight int64 = 16

// ErrBusy is returned when every upstream in the pool is at MaxInFlight.
var ErrBusy = errors.New("all upstreams are at max_in_flight; retry shortly")

// TierConfig describes one priority tier in a Pool.
type TierConfig struct {
	Upstreams []string `json:"upstreams"`
	// FillBelow: this tier accepts requests while at least one member holds
	// fewer than FillBelow in-flight requests. 0 means unlimited (catch-all tier).
	FillBelow int64 `json:"fill_below,omitempty"`
}

// Spec configures a Pool via either Tiers or flat Upstream/Upstreams.
type Spec struct {
	Upstream         string       `json:"upstream,omitempty"`
	Upstreams        []string     `json:"upstreams,omitempty"`
	Tiers            []TierConfig `json:"tiers,omitempty"`
	PreferFirstBelow int64        `json:"prefer_first_below,omitempty"`
	MaxInFlight      int64        `json:"max_in_flight,omitempty"`
}

// Upstream is one concrete backend URL tracked with an atomic in-flight counter.
type Upstream struct {
	URL      string
	inFlight atomic.Int64
}

// InFlight returns the current number of active requests on this upstream.
func (u *Upstream) InFlight() int64 { return u.inFlight.Load() }

type tier struct {
	members   []*Upstream
	fillBelow int64
}

// Pool schedules requests across one or more ordered tiers of upstreams.
type Pool struct {
	all         []*Upstream
	tiers       []tier
	maxInFlight int64
}

// New validates and builds a Pool from spec.
func New(spec Spec) (*Pool, error) {
	p := &Pool{maxInFlight: spec.MaxInFlight}
	if p.maxInFlight <= 0 {
		p.maxInFlight = DefaultMaxInFlight
	}

	if len(spec.Tiers) > 0 {
		if spec.Upstream != "" || len(spec.Upstreams) > 0 {
			return nil, errors.New("set tiers or upstream(s), not both")
		}
		for i, tc := range spec.Tiers {
			if len(tc.Upstreams) == 0 {
				return nil, fmt.Errorf("tier %d has no upstreams", i)
			}
			t := tier{fillBelow: tc.FillBelow}
			for _, raw := range tc.Upstreams {
				u := &Upstream{URL: strings.TrimRight(strings.TrimSpace(raw), "/")}
				t.members = append(t.members, u)
				p.all = append(p.all, u)
			}
			p.tiers = append(p.tiers, t)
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
		p.all = append(p.all, &Upstream{URL: strings.TrimRight(strings.TrimSpace(raw), "/")})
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

func least(us []*Upstream) *Upstream {
	var best *Upstream
	var bestN int64
	tied := 0
	for i, c := range us {
		n := c.inFlight.Load()
		switch {
		case i == 0 || n < bestN:
			best, bestN, tied = c, n, 1
		case n == bestN:
			tied++
			if rand.IntN(tied) == 0 {
				best = c
			}
		}
	}
	return best
}

func claimBelow(us []*Upstream, limit int64) *Upstream {
	for {
		var best *Upstream
		var bestN int64
		tied := 0
		for _, c := range us {
			n := c.inFlight.Load()
			if n >= limit {
				continue
			}
			switch {
			case best == nil || n < bestN:
				best, bestN, tied = c, n, 1
			case n == bestN:
				tied++
				if rand.IntN(tied) == 0 {
					best = c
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

func (p *Pool) pick() (*Upstream, func()) {
	for _, t := range p.tiers {
		if t.fillBelow <= 0 {
			u := least(t.members)
			u.inFlight.Add(1)
			return u, func() { u.inFlight.Add(-1) }
		}
		if u := claimBelow(t.members, t.fillBelow); u != nil {
			return u, func() { u.inFlight.Add(-1) }
		}
	}
	u := least(p.all)
	u.inFlight.Add(1)
	return u, func() { u.inFlight.Add(-1) }
}

// Admit claims a slot on the best upstream or returns ErrBusy when saturated.
func (p *Pool) Admit() (*Upstream, func(), error) {
	u, done := p.pick()
	if u.inFlight.Load() > p.maxInFlight {
		done()
		return nil, nil, ErrBusy
	}
	return u, done, nil
}
