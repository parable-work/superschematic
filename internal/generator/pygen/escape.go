package pygen

import "strings"

// Quote writes s as a double-quoted Python string literal: Escape's text
// in quotes. The Python SDK writes schema text with it.
func Quote(s string) string {
	return pythonQuote(s)
}

// Escape is s as the inside of a double-quoted Python string literal: a
// backslash, a double quote, a newline, a carriage return and a tab
// escaped as \\, \", \n, \r and \t, any other control character and DEL as
// \xXX (pythonEscape).
func Escape(s string) string {
	return pythonEscape(s)
}

// EscapeFString is s as literal text inside a double-quoted f-string:
// Escape's text with each brace doubled, so a brace in s is no
// replacement field.
func EscapeFString(s string) string {
	return strings.NewReplacer("{", "{{", "}", "}}").Replace(pythonEscape(s))
}

// pythonRegex writes a regex pattern as a Python string literal whose value
// is the pattern re reads: the raw string r"..." pythonRawString writes, as
// the generated code has always held it, when that literal holds the
// pattern; otherwise, for a pattern that holds a control character (a
// newline ends a raw string), a quote after a backslash or a trailing
// backslash (each of which ends or runs past a raw string), a plain literal
// of the same text (pythonQuote).
func pythonRegex(pattern string) string {
	if raw, ok := rawPythonString(pattern); ok {
		return `r"` + raw + `"`
	}
	return pythonQuote(asciiArrows(pattern))
}

// pythonRegexValue is the value of the literal pythonRegex writes.
func pythonRegexValue(pattern string) string {
	if raw, ok := rawPythonString(pattern); ok {
		return raw
	}
	return asciiArrows(pattern)
}

// rawPythonString is the inside of the raw string r"..." pythonRawString
// writes for s, and whether that literal ends at its closing quote: no
// control character, and no quote or end that a backslash escapes.
func rawPythonString(s string) (string, bool) {
	raw := pythonRawString(s)
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c < 0x20 || c == 0x7f:
			return "", false
		case c == '\\':
			if i+1 == len(raw) {
				return "", false
			}
			i++
			if raw[i] < 0x20 || raw[i] == 0x7f {
				return "", false
			}
		case c == '"':
			return "", false
		}
	}
	return raw, true
}
