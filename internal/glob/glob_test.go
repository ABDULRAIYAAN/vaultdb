package glob

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func mustCompile(t testing.TB, pattern string) *Pattern {
	t.Helper()
	p, err := Compile(pattern)
	if err != nil {
		t.Fatalf("Compile(%q): %v", pattern, err)
	}
	return p
}

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern string
		yes, no []string
	}{
		{"*", []string{"", "a", "user:1", "héllo"}, nil},
		{"user:*", []string{"user:", "user:1", "user:1:name"}, []string{"user", "users:1", "xuser:1"}},
		{"*:name", []string{":name", "user:1:name"}, []string{"user:1:names", "name"}},
		{"user:*:name", []string{"user:1:name", "user::name", "user:a:b:name"}, []string{"user:1:age", "user:name"}},
		{"h?llo", []string{"hello", "hallo", "héllo"}, []string{"hllo", "heello", "hello!"}},
		{"??", []string{"ab", "éé"}, []string{"a", "abc", ""}},
		{"h[ae]llo", []string{"hello", "hallo"}, []string{"hillo", "hllo", "heallo"}},
		{"h[^e]llo", []string{"hallo", "hxllo", "héllo"}, []string{"hello", "hllo"}},
		{"h[!e]llo", []string{"hallo"}, []string{"hello"}},
		{"[a-c]*", []string{"a", "banana", "c1"}, []string{"d", "A", ""}},
		{"[a-cx-z0-9]", []string{"b", "y", "5"}, []string{"d", "w", "-"}},
		{"[]]", []string{"]"}, []string{"[", ""}},
		{"[^]]", []string{"a", "["}, []string{"]"}},
		{"[a-]", []string{"a", "-"}, []string{"b"}},
		{"[-a]", []string{"a", "-"}, []string{"b"}},
		{`[\]\-]`, []string{"]", "-"}, []string{`\`, "a"}},
		{"[é-ë]", []string{"é", "ê", "ë"}, []string{"e", "è"}},
		{`\*`, []string{"*"}, []string{"a", `\*`, ""}},
		{`a\?b`, []string{"a?b"}, []string{"axb"}},
		{`\[x]`, []string{"[x]"}, []string{"x"}},
		{`a\\b`, []string{`a\b`}, []string{"ab", `a\\b`}},
		{`\a`, []string{"a"}, []string{`\a`}},
		{"plain", []string{"plain"}, []string{"plai", "plainer", "Plain"}},
		{"", []string{""}, []string{"a"}},
		{"a**b", []string{"ab", "axxb"}, []string{"a", "ba"}},
		{"*a*a*a*a*b", []string{"aaaab", "xaxaxaxab"}, []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
		{"*?", []string{"a", "ab"}, []string{""}},
		{"a*?c", []string{"abc", "abbc"}, []string{"ac"}},
	}
	for _, c := range cases {
		p := mustCompile(t, c.pattern)
		for _, s := range c.yes {
			if !p.Match(s) {
				t.Errorf("%q should match %q", c.pattern, s)
			}
		}
		for _, s := range c.no {
			if p.Match(s) {
				t.Errorf("%q should not match %q", c.pattern, s)
			}
		}
	}
}

// TestMatchBrokenUTF8 checks keys that aren't valid UTF-8: a literal byte
// matches itself, and ? takes one broken byte at a time.
func TestMatchBrokenUTF8(t *testing.T) {
	key := "k\xff\xfe"
	for pattern, want := range map[string]bool{
		"k\xff\xfe": true, "k\xff*": true, "k??": true, "k?": false, "k???": false, "k\xfe*": false,
	} {
		if got := mustCompile(t, pattern).Match(key); got != want {
			t.Errorf("%q on %q = %v, want %v", pattern, key, got, want)
		}
	}
}

func TestPrefixAndExact(t *testing.T) {
	cases := []struct {
		pattern, prefix string
		exact           bool
	}{
		{"user:*", "user:", false},
		{"user:1", "user:1", true},
		{`user:\*:*`, "user:*:", false},
		{`a\[b]`, "a[b]", true},
		{"*", "", false},
		{"?x", "", false},
		{"ab[cd]e", "ab", false},
		{"", "", true},
	}
	for _, c := range cases {
		p := mustCompile(t, c.pattern)
		if p.Prefix() != c.prefix || p.Exact() != c.exact {
			t.Errorf("%q: Prefix %q Exact %v, want %q %v", c.pattern, p.Prefix(), p.Exact(), c.prefix, c.exact)
		}
		if p.String() != c.pattern {
			t.Errorf("String() = %q, want %q", p.String(), c.pattern)
		}
	}
}

func TestCompileErrors(t *testing.T) {
	for pattern, why := range map[string]string{
		`abc\`:   "lone",
		"[abc":   "never closed",
		"[":      "never closed",
		"[]":     "never closed",
		"[^]":    "never closed",
		"a[b-":   "never closed",
		`[a\`:    "lone",
		`[a-\`:   "lone",
		"[z-a]":  "backwards",
		"x[9-0]": "backwards",
	} {
		_, err := Compile(pattern)
		if err == nil {
			t.Errorf("Compile(%q) should fail", pattern)
			continue
		}
		if !errors.Is(err, ErrBadPattern) || !strings.Contains(err.Error(), why) {
			t.Errorf("Compile(%q) = %v, want ErrBadPattern mentioning %q", pattern, err, why)
		}
	}
}

// TestLongPatternIsFast runs a pattern that takes exponential time with
// naive backtracking. The two-pointer matcher does it in a blink.
func TestLongPatternIsFast(t *testing.T) {
	p := mustCompile(t, strings.Repeat("*a", 30)+"*b")
	if p.Match(strings.Repeat("a", 5000)) {
		t.Fatal("should not match: there is no b")
	}
}

// reference builds a Go regexp from the compiled tokens, to check Match
// against. Parsing is covered by the tests above; this checks the matching.
func reference(p *Pattern) *regexp.Regexp {
	var b strings.Builder
	b.WriteString(`\A(?s:`)
	for _, t := range p.tokens {
		switch t.kind {
		case literal:
			b.WriteString(regexp.QuoteMeta(t.lit))
		case one:
			b.WriteString(".")
		case star:
			b.WriteString(".*")
		case class:
			b.WriteString("[")
			if t.negate {
				b.WriteString("^")
			}
			for _, sp := range t.spans {
				// Hex escapes, so a listed - or ] can't change the class.
				fmt.Fprintf(&b, `\x{%x}-\x{%x}`, sp.lo, sp.hi)
			}
			b.WriteString("]")
		}
	}
	b.WriteString(`)\z`)
	return regexp.MustCompile(b.String())
}

// FuzzMatch checks the matcher against Go's regexp on random keys and
// patterns, and that the prefix shortcut never changes an answer. Run
// longer with:
//
//	go test ./internal/glob -fuzz FuzzMatch
func FuzzMatch(f *testing.F) {
	for _, s := range [][2]string{
		{"user:1:name", "user:*:name"}, {"hello", "h[a-e]l?o"}, {"aaab", "*a*a*b"},
		{"]", "[]]"}, {"-", "[a-]"}, {"*", `\*`}, {"é", "[^a]"}, {"", "*"},
		{"ab", "a[^b]"}, {"x", "[z-a]"}, {`a\`, `a\\`}, {"abc", "[a-c][!a]*"},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, key, pattern string) {
		p, err := Compile(pattern)
		if err != nil {
			return
		}
		got := p.Match(key)
		if got && !strings.HasPrefix(key, p.Prefix()) {
			t.Fatalf("%q matched %q without its prefix %q", pattern, key, p.Prefix())
		}
		if p.Exact() && got != (key == p.Prefix()) {
			t.Fatalf("exact pattern %q on %q = %v", pattern, key, got)
		}
		if !utf8.ValidString(key) || !utf8.ValidString(pattern) {
			return // regexp reads broken bytes as U+FFFD; Match compares bytes
		}
		if want := reference(p).MatchString(key); got != want {
			t.Fatalf("Match(%q) with pattern %q = %v, regexp says %v", key, pattern, got, want)
		}
	})
}
