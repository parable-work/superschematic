package tasks

// A jsSpan is a half-open byte range in the original source. The scanner
// reports the tokens used for dependency discovery, comments and TypeScript
// directives. Bytes between spans are copied verbatim when stripping.
type jsSpan struct {
	kind       jsTokKind
	start, end int
}

// The comment and dependency scans historically disagree on a few slash
// boundaries, notably </tag> in JSX. Both outputs feed task inputs.
type jsScanMode uint8

const (
	jsForComments jsScanMode = iota
	jsForTokens
)

// scanJS skips literal text, including the text of nested templates, but
// scans the expressions in ${...}. A comment scan reports when the legacy
// tokenizer would have read a literal differently.
func scanJS(data []byte, mode jsScanMode, emit func(jsSpan)) (different bool) {
	n := len(data)
	i := 0
	if n >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		i = 3
	}
	lineStart, regexAllowed := true, true
	var afterDot, inTemplate, tokenRegex bool
	var braceStack []int
	for i < n {
		start := i
		c := data[i]
		i++
		if inTemplate {
			switch {
			case c == '\\':
				i = jsEscapeEnd(data, i, mode)
			case c == '`':
				inTemplate = false
				regexAllowed = false
			case c == '$' && i < n && data[i] == '{':
				i++
				braceStack = append(braceStack, 0)
				inTemplate = false
				regexAllowed = true
			}
			continue
		}

		switch {
		case c == '\n' || c == '\r':
			lineStart = true
			continue
		case c == ' ' || c == '\t':
			continue
		case c == '\f' || c == '\v':
			lineStart = false
			continue
		case c == '/' && i < n && data[i] == '/':
			kind := jsLineComment
			if lineStart && i+1 < n && data[i+1] == '/' {
				kind = jsDirective
			}
			for i < n && data[i] != '\n' && data[i] != '\r' {
				i++
			}
			emit(jsSpan{kind, start, i})
			lineStart = false
			continue
		case c == '/' && i < n && data[i] == '*':
			i++
			for i < n {
				if data[i] == '*' && i+1 < n && data[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			emit(jsSpan{jsBlockComment, start, i})
			lineStart = false
			continue
		}

		lineStart = false
		if c == '/' && tokenRegex {
			different = true
		}
		tokenRegex = false
		switch {
		case c == '"' || c == '\'':
			// Stop at an unescaped newline even in malformed source.
			for i < n && data[i] != '\n' && data[i] != '\r' {
				b := data[i]
				i++
				if b == '\\' {
					end := jsEscapeEnd(data, i, mode)
					if end == i+2 {
						different = true
					}
					i = end
				} else if b == c {
					emit(jsSpan{jsTokString, start, i})
					break
				}
			}
			regexAllowed = false
		case c == '`':
			inTemplate = true
			regexAllowed = false
		case c == '/' && regexAllowed:
			// An escaped slash or a slash within a character class does
			// not close a regular expression.
			inClass := false
			for i < n && data[i] != '\n' && data[i] != '\r' {
				b := data[i]
				i++
				if b == '\\' {
					if i < n && data[i] != '\n' && data[i] != '\r' {
						i++
					}
				} else if b == '[' {
					inClass = true
				} else if b == ']' {
					inClass = false
				} else if b == '/' && !inClass {
					break
				}
			}
			regexAllowed = false
		case c == '{':
			if len(braceStack) > 0 {
				braceStack[len(braceStack)-1]++
			}
			emit(jsSpan{jsTokPunct, start, i})
			regexAllowed = true
		case c == '}':
			if top := len(braceStack) - 1; top >= 0 {
				if braceStack[top] == 0 {
					braceStack = braceStack[:top]
					inTemplate = true
					afterDot = false
					continue
				}
				braceStack[top]--
			}
			emit(jsSpan{jsTokPunct, start, i})
			tokenRegex = len(braceStack) == 0
			regexAllowed = mode == jsForTokens && tokenRegex
		case mode == jsForComments && c == '<' && i+1 < n && data[i] == '/' && (isJSIdentStart(data[i+1]) || data[i+1] == '>'):
			// A JSX closing tag (</div>, </>) cannot open a regexp.
			different = true
			i++
			regexAllowed = false
		case mode == jsForComments && (c == '+' || c == '-') && i < n && data[i] == c:
			i++
			tokenRegex = true
			regexAllowed = false
		case isJSIdentStart(c):
			for i < n && isJSIdentPart(data[i]) {
				i++
			}
			emit(jsSpan{jsTokIdent, start, i})
			regexAllowed = !afterDot && isJSRegexKeyword(data[start:i])
		case c >= '0' && c <= '9':
			// The tokenizer reports the identifier in e.g. 0xFF.
			for i < n && data[i] >= '0' && data[i] <= '9' {
				i++
			}
			digits := i
			for i < n && isJSIdentPart(data[i]) {
				i++
			}
			if digits < i {
				emit(jsSpan{jsTokIdent, digits, i})
				tokenRegex = isJSRegexKeyword(data[digits:i])
			}
			regexAllowed = mode == jsForTokens && tokenRegex
		default:
			switch c {
			case '(', ')', '[', ']', ';', ',', '.', ':', '=', '*':
				emit(jsSpan{jsTokPunct, start, i})
			}
			switch c {
			case '/', '<', '(', '[', ',', ';', ':', '=', '!', '?', '&', '|',
				'^', '~', '+', '-', '*', '%', '>':
				regexAllowed = true
			case ')', ']':
				regexAllowed = false
			default:
				tokenRegex = true
				regexAllowed = mode == jsForTokens
			}
		}
		afterDot = c == '.'
	}
	return different
}

// The stripper preserves a CRLF continuation. The tokenizer escapes just
// the CR, so the LF still ends a quoted string.
func jsEscapeEnd(data []byte, i int, mode jsScanMode) int {
	if i == len(data) {
		return i
	}
	if mode == jsForComments && data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
		return i + 2
	}
	return i + 1
}

func isJSIdentStart(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_' || b == '$' || b >= 0x80
}

func isJSIdentPart(b byte) bool {
	return isJSIdentStart(b) || b >= '0' && b <= '9'
}

func isJSRegexKeyword(word []byte) bool {
	switch string(word) {
	case "return", "case", "throw", "in", "of", "typeof", "void",
		"delete", "await", "yield", "new", "else", "do",
		"instanceof", "default":
		return true
	default:
		return false
	}
}
