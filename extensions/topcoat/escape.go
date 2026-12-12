package topcoat

import (
	"fmt"
	"strings"
)

// The crate's templates write schema text (titles, labels, descriptions,
// wire names) into Rust string literals, format strings and doc comments.
// An extension uses the public packages only, so these are the rules the
// core's Rust generators write such text by, kept here.

// rustString renders s as a Rust string literal: a backslash, a double
// quote, a newline, a carriage return, a tab and NUL are escaped as \\,
// \", \n, \r, \t and \0, any other control character, DEL and a codepoint
// that changes the direction text flows (isBidiControl, which rustc
// refuses unescaped in a literal) as \u{XX}.
func rustString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			if r < 0x20 || r == 0x7f || isBidiControl(r) {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// rustFormatText is s as literal text inside the format string of
// format!: s with each brace doubled, so it is no placeholder, then
// escaped as rustString escapes it, without the quotes.
func rustFormatText(s string) string {
	q := rustString(escapeBraces(s))
	return q[1 : len(q)-1]
}

// isBidiControl reports whether r changes the direction text flows
// (U+202A to U+202E, U+2066 to U+2069), which rustc refuses unescaped in
// a literal or a comment.
func isBidiControl(r rune) bool {
	return (r >= '‪' && r <= '‮') || (r >= '⁦' && r <= '⁩')
}

// docText is text as a Rust doc comment can carry it: a codepoint that
// changes the direction text flows, which rustc refuses in a comment, is
// written as its \u{XX} escape. doc and doc4 split the text into words, so
// no line break of it ends the comment.
func docText(s string) string {
	if strings.IndexFunc(s, isBidiControl) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if isBidiControl(r) {
			fmt.Fprintf(&b, `\u{%x}`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
