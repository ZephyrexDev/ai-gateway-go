// SPDX-License-Identifier: AGPL-3.0-or-later

package pool

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTopDownTierFillAndSaturation(t *testing.T) {
	p, err := New(Spec{
		MaxInFlight: 3,
		Tiers: []TierConfig{
			{Upstreams: []string{"http://fast-1"}, FillBelow: 2},
			{Upstreams: []string{"http://slow-1"}},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	u1, d1, err := p.Admit()
	if err != nil || u1.URL != "http://fast-1" {
		t.Fatalf("claim 1 = (%v, %v), want fast-1", u1, err)
	}
	u2, d2, err := p.Admit()
	if err != nil || u2.URL != "http://fast-1" {
		t.Fatalf("claim 2 = (%v, %v), want fast-1", u2, err)
	}

	var dones []func()
	for i := range 3 {
		u, d, err := p.Admit()
		if err != nil || u.URL != "http://slow-1" {
			t.Fatalf("overflow %d = (%v, %v), want slow-1", i, u, err)
		}
		dones = append(dones, d)
	}

	// fast-1 still has 1 slot left (inFlight=2 < maxInFlight=3), so global fallback fills it.
	uLast, dLast, err := p.Admit()
	if err != nil || uLast.URL != "http://fast-1" {
		t.Fatalf("final slot = (%v, %v), want fast-1", uLast, err)
	}

	// Now every upstream is at maxInFlight=3 -> ErrBusy.
	if _, _, err := p.Admit(); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy, got %v", err)
	}

	d1()
	d2()
	dLast()
	for _, d := range dones {
		d()
	}
}

func TestWeightedTargetsCooldownAndQueueWait(t *testing.T) {
	p, err := New(Spec{
		MaxInFlight:      1,
		QueueTimeoutMs:   200,
		FailureThreshold: 1,
		CooldownSec:      5,
		Tiers: []TierConfig{
			{Targets: []UpstreamTarget{
				{URL: "http://primary", Weight: 2, Model: "ollama-m"},
				{URL: "http://backup", Weight: 1, Model: "vllm-m"},
			}},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Trip primary into cooldown -> backup gets picked immediately.
	u1, d1, err := p.Admit()
	if err != nil {
		t.Fatalf("Admit 1: %v", err)
	}
	p.RecordFailure(u1)
	d1()

	u2, d2, err := p.Admit()
	if err != nil || u2.URL == u1.URL {
		t.Fatalf("expected healthy peer, got %v (err=%v)", u2, err)
	}

	// Occupy both slots and verify AdmitContext waits until a slot is released.
	_, d3, err := p.AdmitContext(context.Background(), map[*Upstream]struct{}{u2: {}})
	if err != nil {
		t.Fatalf("Admit 3: %v", err)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		d2()
	}()
	u4, d4, err := p.AdmitContext(context.Background(), nil)
	if err != nil || u4.URL != u2.URL {
		t.Fatalf("queued admit got (%v, %v), want %s", u4, err, u2.URL)
	}
	d3()
	d4()
}
