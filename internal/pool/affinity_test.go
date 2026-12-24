package pool

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func affinityPool(t *testing.T, chars int, targets ...UpstreamTarget) *Pool {
	t.Helper()
	p, err := New(Spec{Tiers: []TierConfig{{Targets: targets}}, PrefixAffinityChars: chars, MaxInFlight: 8})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func chatBody(system, user string) []byte {
	return fmt.Appendf(nil, `{"model":"m","messages":[{"role":"system","content":%q},{"role":"user","content":%q}]}`, system, user)
}

func TestAffinityKeyUsesOnlyThePrefix(t *testing.T) {
	t.Parallel()
	p := affinityPool(t, 32, UpstreamTarget{URL: "http://a"}, UpstreamTarget{URL: "http://b"})
	long := "You are a careful assistant who answers briefly."
	cases := []struct {
		name string
		a, b []byte
		same bool
	}{
		{"same system prompt, different question", chatBody(long, "one"), chatBody(long, "two"), true},
		{"different system prompt", chatBody(long, "one"), chatBody("Other rules entirely, not the same.", "one"), false},
		{"content parts equal plain text", chatBody(long, "x"),
			[]byte(`{"messages":[{"role":"system","content":[{"type":"text","text":"` + long + `"}]},{"role":"user","content":"y"}]}`), true},
		{"prompt field", []byte(`{"prompt":"` + long + ` A"}`), []byte(`{"prompt":"` + long + ` B"}`), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ka, kb := p.AffinityKey(tc.a), p.AffinityKey(tc.b)
			if ka == 0 || kb == 0 {
				t.Fatalf("zero key: %d %d", ka, kb)
			}
			if (ka == kb) != tc.same {
				t.Fatalf("keys equal = %v, want %v", ka == kb, tc.same)
			}
		})
	}
}

func TestAffinityKeyOffCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		p    *Pool
		body []byte
	}{
		{"affinity off", affinityPool(t, 0, UpstreamTarget{URL: "http://a"}, UpstreamTarget{URL: "http://b"}), chatBody("s", "u")},
		{"one upstream", affinityPool(t, 64, UpstreamTarget{URL: "http://a"}), chatBody("s", "u")},
		{"not json", affinityPool(t, 64, UpstreamTarget{URL: "http://a"}, UpstreamTarget{URL: "http://b"}), []byte("nope")},
		{"no prompt", affinityPool(t, 64, UpstreamTarget{URL: "http://a"}, UpstreamTarget{URL: "http://b"}), []byte(`{"model":"m"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if k := tc.p.AffinityKey(tc.body); k != 0 {
				t.Fatalf("key = %d, want 0", k)
			}
		})
	}
}

func TestAdmitKeyPinsAndFallsBack(t *testing.T) {
	t.Parallel()
	p := affinityPool(t, 64,
		UpstreamTarget{URL: "http://a", MaxInFlight: 1},
		UpstreamTarget{URL: "http://b", MaxInFlight: 1},
		UpstreamTarget{URL: "http://c", MaxInFlight: 1})
	key := p.AffinityKey(chatBody("shared system prompt", "q"))
	ctx := context.Background()

	first, done, err := p.AdmitKey(ctx, nil, key)
	if err != nil {
		t.Fatal(err)
	}
	done()
	for range 20 { // the same key keeps its upstream while it has room
		u, d, err := p.AdmitKey(ctx, nil, key)
		if err != nil {
			t.Fatal(err)
		}
		if u != first {
			t.Fatalf("pinned to %s, then %s", first.URL, u.URL)
		}
		d()
	}

	_, hold, err := p.AdmitKey(ctx, nil, key) // fill the pinned upstream (cap 1)
	if err != nil {
		t.Fatal(err)
	}
	u, d, err := p.AdmitKey(ctx, nil, key)
	if err != nil {
		t.Fatal(err)
	}
	if u == first {
		t.Fatalf("full upstream %s was chosen again", u.URL)
	}
	d()
	hold()

	u, d, err = p.AdmitKey(ctx, map[*Upstream]struct{}{first: {}}, key)
	if err != nil {
		t.Fatal(err)
	}
	if u == first {
		t.Fatal("an excluded (already tried) upstream was chosen")
	}
	d()
}

func TestAdmitKeySpreadsDistinctPrefixes(t *testing.T) {
	t.Parallel()
	p := affinityPool(t, 64, UpstreamTarget{URL: "http://a"}, UpstreamTarget{URL: "http://b"}, UpstreamTarget{URL: "http://c"})
	seen := map[string]int{}
	for i := range 300 {
		u, d, err := p.AdmitKey(context.Background(), nil, p.AffinityKey(chatBody(fmt.Sprintf("system prompt %d", i), "q")))
		if err != nil {
			t.Fatal(err)
		}
		seen[u.URL]++
		d()
	}
	for _, url := range []string{"http://a", "http://b", "http://c"} {
		if seen[url] < 50 {
			t.Fatalf("distinct prefixes are not spread: %v", seen)
		}
	}
}

func TestTargetMaxInFlight(t *testing.T) {
	t.Parallel()
	p := affinityPool(t, 0,
		UpstreamTarget{URL: "http://small", MaxInFlight: 1},
		UpstreamTarget{URL: "http://big"})
	var holds []func()
	counts := map[string]int{}
	for range 9 { // pool cap 8 for big, 1 for small
		u, d, err := p.Admit()
		if err != nil {
			t.Fatal(err)
		}
		counts[u.URL]++
		holds = append(holds, d)
	}
	if counts["http://small"] != 1 || counts["http://big"] != 8 {
		t.Fatalf("admitted %v, want small 1 and big 8", counts)
	}
	if _, _, err := p.Admit(); !errors.Is(err, ErrBusy) {
		t.Fatalf("10th admit err = %v, want ErrBusy", err)
	}
	for _, d := range holds {
		d()
	}
	if _, err := New(Spec{Tiers: []TierConfig{{Targets: []UpstreamTarget{{URL: "http://x", MaxInFlight: -1}}}}}); err == nil {
		t.Fatal("a negative target max_in_flight must be rejected")
	}
}
