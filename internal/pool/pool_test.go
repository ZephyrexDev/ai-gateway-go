// SPDX-License-Identifier: AGPL-3.0-or-later

package pool

import (
	"errors"
	"testing"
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

	// First two claims fill fast-1 (fill_below=2).
	u1, d1, err := p.Admit()
	if err != nil || u1.URL != "http://fast-1" {
		t.Fatalf("claim 1 = (%v, %v), want fast-1", u1, err)
	}
	u2, d2, err := p.Admit()
	if err != nil || u2.URL != "http://fast-1" {
		t.Fatalf("claim 2 = (%v, %v), want fast-1", u2, err)
	}

	// Next three overflow to slow-1 (up to max_in_flight=3).
	var dones []func()
	for i := range 3 {
		u, d, err := p.Admit()
		if err != nil || u.URL != "http://slow-1" {
			t.Fatalf("overflow %d = (%v, %v), want slow-1", i, u, err)
		}
		dones = append(dones, d)
	}

	// slow-1 is at 3 (max), so next claim hits fast-1 (now 3) -> still allowed!
	// Wait: tier 2 has fillBelow=0 so it picks slow-1 which is at 3 -> Admit rejects with ErrBusy!
	if _, _, err := p.Admit(); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy, got %v", err)
	}

	d1()
	d2()
	for _, d := range dones {
		d()
	}
}

func TestPreferFirstBelowShorthand(t *testing.T) {
	p, err := New(Spec{
		Upstreams:        []string{"http://gpu0", "http://gpu1"},
		PreferFirstBelow: 1,
		MaxInFlight:      4,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	u1, d1, err := p.Admit()
	if err != nil || u1.URL != "http://gpu0" {
		t.Fatalf("got %v, %v", u1, err)
	}
	u2, d2, err := p.Admit()
	if err != nil || u2.URL != "http://gpu1" {
		t.Fatalf("got %v, %v", u2, err)
	}
	d1()
	d2()
}
