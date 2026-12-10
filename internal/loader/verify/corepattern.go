package verify

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// corePatternRuns says whether the behaviors' core runs pattern: whether it
// is in the subset of ECMAScript patterns the core's matcher parses
// (runtime/engine/rust/rules-behaviors/src/ajv.rs, matches). The core holds
// a merged Collaborative field to its schema with that matcher, and a
// pattern outside the subset matches no text there, so the field's drafts
// would never commit (#1168). The subset: ^ and $, ., literal characters,
// classes with ranges, groups with alternatives ((a|b), (?:a|b)), the
// quantifiers ?, *, +, {n}, {n,} and {m,n}, and the escapes \d \w \s \D \W
// \S \t \n \v \f \r \0 \xHH \uHHHH and an escaped mark, inside a class and
// outside one. An escaped letter or digit the list does not name is outside
// it. This copy only parses; the cases of
// runtime/engine/rust/rules-behaviors/tests/patterns.json hold it and the
// core's to one subset.
func corePatternRuns(pattern string) bool {
	p := &corePattern{chars: []rune(pattern)}
	return p.alternatives() && p.at == len(p.chars)
}

// corePatternSubset names the subset in a refusal.
const corePatternSubset = `^ and $, ., literal characters, classes, groups, the quantifiers ? * + {n} {n,} {m,n}, and the escapes \d \w \s \D \W \S \t \n \v \f \r \0 \xHH \uHHHH and escaped marks`

type corePattern struct {
	chars []rune
	at    int
}

// is says whether the character off places past the parser's is c.
func (p *corePattern) is(off int, c rune) bool {
	return p.at+off < len(p.chars) && p.chars[p.at+off] == c
}

func (p *corePattern) alternatives() bool {
	if !p.sequence() {
		return false
	}
	for p.is(0, '|') {
		p.at++
		if !p.sequence() {
			return false
		}
	}
	return true
}

func (p *corePattern) sequence() bool {
	for p.at < len(p.chars) {
		if c := p.chars[p.at]; c == '|' || c == ')' {
			break
		}
		if !p.atom() || !p.quantified() {
			return false
		}
	}
	return true
}

func (p *corePattern) atom() bool {
	c := p.chars[p.at]
	p.at++
	switch c {
	case '(':
		if p.is(0, '?') && p.is(1, ':') {
			p.at += 2
		}
		if !p.alternatives() || !p.is(0, ')') {
			return false
		}
		p.at++
		return true
	case '[':
		return p.class()
	case '\\':
		_, _, ok := p.escaped()
		return ok
	case '?', '*', '+', '{', ')':
		return false
	}
	return true
}

// escaped reads an escape after its backslash: the character it stands for,
// or set true for \d, \D, \w, \W, \s and \S; ok false for an escape outside
// the subset.
func (p *corePattern) escaped() (c rune, set, ok bool) {
	if p.at >= len(p.chars) {
		return 0, false, false
	}
	c = p.chars[p.at]
	p.at++
	switch c {
	case 'd', 'D', 'w', 'W', 's', 'S':
		return 0, true, true
	case 't':
		return '\t', false, true
	case 'n':
		return '\n', false, true
	case 'v':
		return '\v', false, true
	case 'f':
		return '\f', false, true
	case 'r':
		return '\r', false, true
	case 'x':
		return p.hex(2)
	case 'u':
		return p.hex(4)
	case '0':
		if p.at < len(p.chars) && isASCIIDigit(p.chars[p.at]) {
			return 0, false, false
		}
		return 0, false, true
	}
	if isASCIIDigit(c) || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') {
		return 0, false, false
	}
	return c, false, true
}

// hex reads a character of exactly digits hex digits.
func (p *corePattern) hex(digits int) (rune, bool, bool) {
	if p.at+digits > len(p.chars) {
		return 0, false, false
	}
	text := string(p.chars[p.at : p.at+digits])
	n, err := strconv.ParseUint(text, 16, 32)
	if err != nil || !utf8.ValidRune(rune(n)) {
		return 0, false, false
	}
	p.at += digits
	return rune(n), false, true
}

func (p *corePattern) class() bool {
	if p.is(0, '^') {
		p.at++
	}
	for {
		if p.at >= len(p.chars) {
			return false
		}
		c := p.chars[p.at]
		p.at++
		if c == ']' {
			return true
		}
		lo, loSet, ok := p.classAtom(c)
		if !ok {
			return false
		}
		if p.is(0, '-') && p.at+1 < len(p.chars) && p.chars[p.at+1] != ']' {
			next := p.chars[p.at+1]
			p.at += 2
			hi, hiSet, ok := p.classAtom(next)
			if !ok || loSet || hiSet || lo > hi {
				return false
			}
		}
	}
}

// classAtom reads a class's member that begins with c, read already.
func (p *corePattern) classAtom(c rune) (rune, bool, bool) {
	if c == '\\' {
		return p.escaped()
	}
	return c, false, true
}

func (p *corePattern) quantified() bool {
	if p.at >= len(p.chars) {
		return true
	}
	switch p.chars[p.at] {
	case '?', '*', '+':
		p.at++
	case '{':
		end := -1
		for i := p.at; i < len(p.chars); i++ {
			if p.chars[i] == '}' {
				end = i
				break
			}
		}
		if end < 0 {
			return false
		}
		inner := string(p.chars[p.at+1 : end])
		if lo, hi, comma := strings.Cut(inner, ","); comma {
			if !isCount(lo) || (hi != "" && !isCount(hi)) {
				return false
			}
		} else if !isCount(inner) {
			return false
		}
		p.at = end + 1
	}
	return true
}

// isCount says whether text is a count Rust's usize parses: digits, after
// an optional +.
func isCount(text string) bool {
	text = strings.TrimPrefix(text, "+")
	if text == "" {
		return false
	}
	_, err := strconv.ParseUint(text, 10, 64)
	return err == nil
}

func isASCIIDigit(c rune) bool {
	return '0' <= c && c <= '9'
}
