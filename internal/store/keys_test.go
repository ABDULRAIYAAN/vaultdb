package store

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/ABDULRAIYAAN/vaultdb/internal/glob"
)

func keysMatching(t *testing.T, s *Store, pattern string) []string {
	t.Helper()
	p, err := glob.Compile(pattern)
	if err != nil {
		t.Fatalf("Compile(%q): %v", pattern, err)
	}
	return s.KeysMatching(p)
}

func TestKeysMatching(t *testing.T) {
	c := newClock()
	s := memStore(c)
	for _, k := range []string{"user:1:name", "user:1:age", "user:2:name", "user:10:name", "users", "order:7", "a*b", "ab"} {
		if err := s.Set(k, "v"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Expire("user:2:name", time.Second); err != nil {
		t.Fatal(err)
	}
	c.advance(2 * time.Second) // user:2:name has expired but not been freed yet

	cases := map[string][]string{
		"*":           {"a*b", "ab", "order:7", "user:10:name", "user:1:age", "user:1:name", "users"},
		"user:*:name": {"user:10:name", "user:1:name"},
		"user:?:*":    {"user:1:age", "user:1:name"},
		"user*":       {"user:10:name", "user:1:age", "user:1:name", "users"},
		"user:2:name": nil, // exact, but expired
		"user:1:age":  {"user:1:age"},
		"nope":        nil,
		"nope*":       nil,
		`a\*b`:        {"a*b"},
		"a*b":         {"a*b", "ab"},
		"[ou]*[0-9]":  {"order:7"},
		"*:name":      {"user:10:name", "user:1:name"},
	}
	for pattern, want := range cases {
		if got := keysMatching(t, s, pattern); !slices.Equal(got, want) {
			t.Errorf("KEYS %s = %q, want %q", pattern, got, want)
		}
	}
}

// TestKeysMatchingAgreesWithFilter checks the prefix walk against the slow
// way, Keys() filtered with Match, on random keys and patterns. A walk that
// starts or stops in the wrong place would lose keys here.
func TestKeysMatchingAgreesWithFilter(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	c := newClock()
	s := memStore(c)
	alphabet := []string{"a", "b", ":", "*", "é", "z"}
	word := func(n int) string {
		w := ""
		for i := 0; i < n; i++ {
			w += alphabet[rng.Intn(len(alphabet))]
		}
		return w
	}
	for i := 0; i < 2000; i++ {
		k := word(1 + rng.Intn(6))
		if err := s.Set(k, "v"); err != nil {
			t.Fatal(err)
		}
		if rng.Intn(5) == 0 {
			if _, err := s.Expire(k, time.Second); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.advance(2 * time.Second)

	parts := []string{"a", "b", ":", "é", `\*`, "*", "?", "[ab]", "[^a]", "[a-z]"}
	all := s.Keys()
	for i := 0; i < 2000; i++ {
		pattern := ""
		for n := rng.Intn(5); n >= 0; n-- {
			pattern += parts[rng.Intn(len(parts))]
		}
		p, err := glob.Compile(pattern)
		if err != nil {
			t.Fatalf("Compile(%q): %v", pattern, err)
		}
		var want []string
		for _, k := range all {
			if p.Match(k) {
				want = append(want, k)
			}
		}
		if got := s.KeysMatching(p); !slices.Equal(got, want) {
			t.Fatalf("KEYS %s = %d keys %q, want %d keys %q", pattern, len(got), got, len(want), want)
		}
	}
}

// BenchmarkKeysMatching compares a pattern with a literal prefix, which
// walks only the keys under it, with one that starts with a wildcard and
// has to check all 100,003 keys for the same 3 answers.
func BenchmarkKeysMatching(b *testing.B) {
	s := New()
	for i := 0; i < 100000; i++ {
		if err := s.Set(fmt.Sprintf("other:%06d", i), "v"); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := s.Set(fmt.Sprintf("user:%d", i), "v"); err != nil {
			b.Fatal(err)
		}
	}
	for _, pattern := range []string{"user:*", "*user:*"} {
		p, err := glob.Compile(pattern)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(pattern, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if n := len(s.KeysMatching(p)); n != 3 {
					b.Fatalf("got %d keys", n)
				}
			}
		})
	}
}
