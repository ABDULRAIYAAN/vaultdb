// Package glob matches keys against Redis-style glob patterns, the kind
// KEYS takes:
//
//	pattern  matches
//	*        any run of characters, including none
//	?        exactly one character
//	[abc]    one of a, b or c
//	[a-z]    one character from a to z
//	[^a-z]   one character that is not from a to z (also [!a-z])
//	\x       the character x itself, so \* is a literal star
//
// Patterns work on characters (runes), not bytes, so ? matches one 'é'
// rather than half of it. Everything else in a pattern is compared byte for
// byte, so a key that isn't valid UTF-8 still matches itself.
//
// Unlike Redis, which guesses at broken patterns, Compile rejects them: an
// unclosed [, a backslash with nothing after it, or a range
// written backwards like [z-a]. A typo then gets an error instead of a
// silently empty answer.
package glob

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// kind is what one token of a compiled pattern matches.
type kind byte

const (
	literal kind = iota // one exact character, kept as its bytes
	one                 // ?: one character
	star                // *: any run of characters
	class               // [...]: one character in (or not in) a set
)

// span is an inclusive range of characters inside a class: [a-z] is one
// span from 'a' to 'z', and a single character c is the span c..c.
type span struct{ lo, hi rune }

type token struct {
	kind   kind
	lit    string // literal: the character's bytes
	spans  []span // class: the characters it lists
	negate bool   // class: match characters NOT in spans
}

// Pattern is a compiled glob pattern. The zero value matches only "".
type Pattern struct {
	src    string
	tokens []token
	prefix string // the literal characters before the first wildcard
	exact  bool   // no wildcards at all: the pattern is one exact key
}

// ErrBadPattern is wrapped by every error Compile returns.
var ErrBadPattern = errors.New("bad pattern")

// Compile parses a pattern. Runs of * are merged into one, since "a**b" and
// "a*b" match the same keys and one star is cheaper to backtrack over.
func Compile(pattern string) (*Pattern, error) {
	p := &Pattern{src: pattern}
	var prefix strings.Builder
	wild := false
	for i := 0; i < len(pattern); {
		c := pattern[i]
		switch c {
		case '*':
			if n := len(p.tokens); n == 0 || p.tokens[n-1].kind != star {
				p.tokens = append(p.tokens, token{kind: star})
			}
			wild = true
			i++
		case '?':
			p.tokens = append(p.tokens, token{kind: one})
			wild = true
			i++
		case '[':
			t, n, err := compileClass(pattern, i)
			if err != nil {
				return nil, err
			}
			p.tokens = append(p.tokens, t)
			wild = true
			i += n
		default:
			if c == '\\' {
				if i+1 == len(pattern) {
					return nil, fmt.Errorf("%w %q: it ends with a lone \\", ErrBadPattern, pattern)
				}
				i++
			}
			_, size := utf8.DecodeRuneInString(pattern[i:])
			lit := pattern[i : i+size]
			p.tokens = append(p.tokens, token{kind: literal, lit: lit})
			if !wild {
				prefix.WriteString(lit)
			}
			i += size
		}
	}
	p.prefix = prefix.String()
	p.exact = !wild
	return p, nil
}

// compileClass parses the class that starts at pattern[start] == '['. It
// returns the token and how many bytes of pattern it used.
//
// Inside a class, ^ or ! first negates it, a ] right at the start (after any
// ^) is a literal ], a - first or last is a literal -, and \ makes the next
// character literal, so [\]\-] is the set of ] and -.
func compileClass(pattern string, start int) (token, int, error) {
	t := token{kind: class}
	i := start + 1
	if i < len(pattern) && (pattern[i] == '^' || pattern[i] == '!') {
		t.negate = true
		i++
	}
	first := i
	// next reads one possibly-escaped character of the class.
	next := func() (rune, error) {
		if pattern[i] == '\\' {
			if i+1 == len(pattern) {
				return 0, fmt.Errorf("%w %q: it ends with a lone \\", ErrBadPattern, pattern)
			}
			i++
		}
		r, size := utf8.DecodeRuneInString(pattern[i:])
		i += size
		return r, nil
	}
	for {
		if i >= len(pattern) {
			return token{}, 0, fmt.Errorf("%w %q: [ is never closed with ]", ErrBadPattern, pattern)
		}
		if pattern[i] == ']' && i > first {
			i++
			break
		}
		lo, err := next()
		if err != nil {
			return token{}, 0, err
		}
		hi := lo
		// A - with something other than the closing ] after it makes a range.
		if i+1 < len(pattern) && pattern[i] == '-' && pattern[i+1] != ']' {
			i++
			if hi, err = next(); err != nil {
				return token{}, 0, err
			}
			if hi < lo {
				return token{}, 0, fmt.Errorf("%w %q: range %c-%c is backwards, write %c-%c", ErrBadPattern, pattern, lo, hi, hi, lo)
			}
		}
		t.spans = append(t.spans, span{lo, hi})
	}
	return t, i - start, nil
}

// String returns the pattern as it was written.
func (p *Pattern) String() string { return p.src }

// Prefix returns the literal text every matching key starts with: the part
// of the pattern before its first wildcard, with escapes removed. For
// "user:\*:*" it is "user:*:". All keys with a given prefix sit next to each
// other in sorted order, so a caller can walk just that run instead of
// every key.
func (p *Pattern) Prefix() string { return p.prefix }

// Exact reports whether the pattern has no wildcards, so the only key it
// can match is Prefix() itself.
func (p *Pattern) Exact() bool { return p.exact }

// matchOne reports whether token t matches the start of s, and how many
// bytes of s it used. It is never called with a star or an empty s.
func (t *token) matchOne(s string) (int, bool) {
	switch t.kind {
	case literal:
		return len(t.lit), strings.HasPrefix(s, t.lit)
	case one:
		_, size := utf8.DecodeRuneInString(s)
		return size, true
	default: // class
		r, size := utf8.DecodeRuneInString(s)
		in := false
		for _, sp := range t.spans {
			if sp.lo <= r && r <= sp.hi {
				in = true
				break
			}
		}
		return size, in != t.negate
	}
}

// Match reports whether s matches the whole pattern.
//
// It is the same two-pointer matcher as LIKE in the SQL package: walk the
// key and the pattern together, and at a * remember where it was. On a
// mismatch, go back to just after the last *, let it swallow one more
// character, and try again. Only the latest * ever needs revisiting, so a
// match takes at most len(s) * len(tokens) steps, even for patterns like
// *a*a*a*a*b that make naive recursion take exponential time.
func (p *Pattern) Match(s string) bool {
	if p.exact {
		return s == p.prefix
	}
	if !strings.HasPrefix(s, p.prefix) {
		return false
	}
	toks := p.tokens
	ti, si := 0, 0
	starTok, starPos := -1, 0 // the last * seen, and where in s it resumes
	for si < len(s) {
		if ti < len(toks) && toks[ti].kind == star {
			starTok, starPos = ti, si
			ti++
			continue
		}
		if ti < len(toks) {
			if n, ok := toks[ti].matchOne(s[si:]); ok {
				ti++
				si += n
				continue
			}
		}
		if starTok < 0 {
			return false
		}
		// Let the last * take one more character and retry after it.
		_, size := utf8.DecodeRuneInString(s[starPos:])
		starPos += size
		ti, si = starTok+1, starPos
	}
	// The key is used up; only stars may be left in the pattern.
	for ; ti < len(toks); ti++ {
		if toks[ti].kind != star {
			return false
		}
	}
	return true
}
