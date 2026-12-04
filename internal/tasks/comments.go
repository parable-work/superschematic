package tasks

import (
	"bytes"
	"path"
	"strings"
)

// isMarkdown reports whether filePath is a Markdown document. Markdown
// files name no service in the schema resolver (D203, #921), though they
// remain in their own service's input set.
func isMarkdown(filePath string) bool {
	switch strings.ToLower(path.Ext(filePath)) {
	case ".md", ".mdx":
		return true
	default:
		return false
	}
}

// stripComments strips comments from filePath's bytes according to its
// file type before scanning for service identifiers. Stripped comments
// become whitespace rather than empty bytes so adjacent tokens never
// merge across a comment.
func stripComments(filePath string, data []byte) []byte {
	ext := strings.ToLower(path.Ext(filePath))
	switch ext {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".jsonc":
		return stripJSComments(data)
	case ".json":
		if strings.HasPrefix(strings.ToLower(path.Base(filePath)), "tsconfig") {
			return stripJSComments(data)
		}
		return data
	case ".yaml", ".yml":
		return stripHashComments(data, true)
	case ".toml":
		return stripHashComments(data, false)
	default:
		return data
	}
}

// stripJSComments removes // line comments and /* ... */ block comments
// from TypeScript, JavaScript, and JSONC source while preserving string
// literals, template literals (stripping comments inside nested ${...}
// expressions), regular expression literals, and start-of-line
// TypeScript triple-slash directives (///).
//
// Block comments are replaced with a single space and line comments
// preserve their line ending, so tokens on either side of a comment
// never merge.
func stripJSComments(data []byte) []byte {
	n := len(data)
	out := make([]byte, 0, n)
	i := 0
	if n >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		out = append(out, data[:3]...)
		i = 3
	}

	lineStart := true
	regexAllowed := true
	afterDot := false
	inTemplate := false
	var braceStack []int

	for i < n {
		if inTemplate {
			c := data[i]
			switch {
			case c == '\\':
				out = append(out, '\\')
				i++
				if i < n {
					if data[i] == '\r' && i+1 < n && data[i+1] == '\n' {
						out = append(out, '\r', '\n')
						i += 2
					} else {
						out = append(out, data[i])
						i++
					}
				}
			case c == '`':
				out = append(out, '`')
				i++
				inTemplate = false
				lineStart = false
				regexAllowed = false
				afterDot = false
			case c == '$' && i+1 < n && data[i+1] == '{':
				out = append(out, '$', '{')
				i += 2
				braceStack = append(braceStack, 0)
				inTemplate = false
				lineStart = false
				regexAllowed = true
				afterDot = false
			default:
				out = append(out, c)
				i++
			}
			continue
		}

		c := data[i]
		switch {
		case c == '\n' || c == '\r':
			out = append(out, c)
			i++
			lineStart = true

		case c == ' ' || c == '\t':
			out = append(out, c)
			i++

		case c == '\f' || c == '\v':
			out = append(out, c)
			i++
			lineStart = false

		case c == '"' || c == '\'':
			quote := c
			out = append(out, quote)
			i++
			for i < n {
				b := data[i]
				if b == '\\' {
					out = append(out, '\\')
					i++
					if i < n {
						if data[i] == '\r' && i+1 < n && data[i+1] == '\n' {
							out = append(out, '\r', '\n')
							i += 2
						} else {
							out = append(out, data[i])
							i++
						}
					}
				} else if b == quote {
					out = append(out, b)
					i++
					break
				} else if b == '\n' || b == '\r' {
					// Stop at unescaped newline so malformed input cannot
					// swallow the remainder of the file.
					break
				} else {
					out = append(out, b)
					i++
				}
			}
			lineStart = false
			regexAllowed = false
			afterDot = false

		case c == '`':
			out = append(out, '`')
			i++
			inTemplate = true
			lineStart = false
			regexAllowed = false
			afterDot = false

		case c == '/':
			switch {
			case lineStart && i+2 < n && data[i+1] == '/' && data[i+2] == '/':
				// Preserve TypeScript triple-slash directives intact.
				start := i
				for i < n && data[i] != '\n' && data[i] != '\r' {
					i++
				}
				out = append(out, data[start:i]...)
				lineStart = false

			case i+1 < n && data[i+1] == '/':
				// Line comment: skip to line ending (preserved by outer loop).
				i += 2
				for i < n && data[i] != '\n' && data[i] != '\r' {
					i++
				}
				lineStart = false

			case i+1 < n && data[i+1] == '*':
				// Block comment: replace with a single space.
				i += 2
				for i < n {
					if data[i] == '*' && i+1 < n && data[i+1] == '/' {
						i += 2
						break
					}
					i++
				}
				out = append(out, ' ')
				lineStart = false

			case regexAllowed:
				// Regular expression literal: respect escapes and [...] classes.
				out = append(out, '/')
				i++
				inClass := false
				for i < n {
					b := data[i]
					if b == '\\' {
						out = append(out, '\\')
						i++
						if i < n && data[i] != '\n' && data[i] != '\r' {
							out = append(out, data[i])
							i++
						}
					} else if b == '[' {
						inClass = true
						out = append(out, '[')
						i++
					} else if b == ']' && inClass {
						inClass = false
						out = append(out, ']')
						i++
					} else if b == '/' && !inClass {
						out = append(out, '/')
						i++
						break
					} else if b == '\n' || b == '\r' {
						break
					} else {
						out = append(out, b)
						i++
					}
				}
				lineStart = false
				regexAllowed = false
				afterDot = false

			default:
				// Division operator.
				out = append(out, '/')
				i++
				lineStart = false
				regexAllowed = true
				afterDot = false
			}

		case c == '{':
			if len(braceStack) > 0 {
				braceStack[len(braceStack)-1]++
			}
			out = append(out, '{')
			i++
			lineStart = false
			regexAllowed = true
			afterDot = false

		case c == '}':
			out = append(out, '}')
			i++
			lineStart = false
			afterDot = false
			if len(braceStack) > 0 {
				top := len(braceStack) - 1
				if braceStack[top] == 0 {
					braceStack = braceStack[:top]
					inTemplate = true
				} else {
					braceStack[top]--
					regexAllowed = false
				}
			} else {
				regexAllowed = false
			}

		case c == '<':
			// Do not let a JSX closing tag (</div>, </>) start a regex literal.
			if i+1 < n && data[i+1] == '/' && i+2 < n && (isJSIdentStart(data[i+2]) || data[i+2] == '>') {
				out = append(out, '<', '/')
				i += 2
				lineStart = false
				regexAllowed = false
				afterDot = false
			} else {
				out = append(out, '<')
				i++
				lineStart = false
				regexAllowed = true
				afterDot = false
			}

		case (c == '+' || c == '-') && i+1 < n && data[i+1] == c:
			// A regex literal cannot immediately follow ++ or --.
			out = append(out, c, c)
			i += 2
			lineStart = false
			regexAllowed = false
			afterDot = false

		case c == '.':
			out = append(out, '.')
			i++
			lineStart = false
			regexAllowed = false
			afterDot = true

		case isJSIdentStart(c):
			start := i
			i++
			for i < n && isJSIdentPart(data[i]) {
				i++
			}
			word := data[start:i]
			out = append(out, word...)
			lineStart = false
			regexAllowed = !afterDot && isJSRegexKeyword(word)
			afterDot = false

		case c >= '0' && c <= '9':
			start := i
			i++
			for i < n && (isJSIdentPart(data[i])) {
				i++
			}
			out = append(out, data[start:i]...)
			lineStart = false
			regexAllowed = false
			afterDot = false

		case c == '(' || c == '[' || c == ',' || c == ';' || c == ':' ||
			c == '=' || c == '!' || c == '?' || c == '&' || c == '|' ||
			c == '^' || c == '~' || c == '+' || c == '-' || c == '*' ||
			c == '%' || c == '>':
			out = append(out, c)
			i++
			lineStart = false
			regexAllowed = true
			afterDot = false

		default:
			out = append(out, c)
			i++
			lineStart = false
			regexAllowed = false
			afterDot = false
		}
	}
	return out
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

// stripHashComments removes # line comments from YAML (isYAML=true) or
// TOML (isYAML=false) files. A # starts a comment only outside quoted
// strings and YAML block scalars, and only at the start of a line or
// immediately after horizontal whitespace (' ' or '\t').
func stripHashComments(data []byte, isYAML bool) []byte {
	if isYAML {
		return stripYAMLComments(data)
	}
	return stripTOMLComments(data)
}

func stripTOMLComments(data []byte) []byte {
	n := len(data)
	out := make([]byte, 0, n)
	i := 0
	if n >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		out = append(out, data[:3]...)
		i = 3
	}

	lineStart := true
	for i < n {
		c := data[i]
		switch {
		case c == '\n' || c == '\r':
			out = append(out, c)
			i++
			lineStart = true

		case c == '#' && (lineStart || data[i-1] == ' ' || data[i-1] == '\t'):
			for i < n && data[i] != '\n' && data[i] != '\r' {
				i++
			}
			lineStart = false

		case c == '"' && i+2 < n && data[i+1] == '"' && data[i+2] == '"':
			// Multi-line basic string: backslash escapes apply; 3..5
			// consecutive quotes close the string (per TOML 1.0).
			out = append(out, '"', '"', '"')
			i += 3
			for i < n {
				if data[i] == '\\' {
					out = append(out, '\\')
					i++
					if i < n {
						if data[i] == '\r' && i+1 < n && data[i+1] == '\n' {
							out = append(out, '\r', '\n')
							i += 2
						} else {
							out = append(out, data[i])
							i++
						}
					}
				} else if data[i] == '"' && i+2 < n && data[i+1] == '"' && data[i+2] == '"' {
					k := 3
					for k < 5 && i+k < n && data[i+k] == '"' {
						k++
					}
					out = append(out, data[i:i+k]...)
					i += k
					break
				} else {
					out = append(out, data[i])
					i++
				}
			}
			lineStart = false

		case c == '\'' && i+2 < n && data[i+1] == '\'' && data[i+2] == '\'':
			// Multi-line literal string: no escapes; 3..5 consecutive
			// single quotes close the string.
			out = append(out, '\'', '\'', '\'')
			i += 3
			for i < n {
				if data[i] == '\'' && i+2 < n && data[i+1] == '\'' && data[i+2] == '\'' {
					k := 3
					for k < 5 && i+k < n && data[i+k] == '\'' {
						k++
					}
					out = append(out, data[i:i+k]...)
					i += k
					break
				}
				out = append(out, data[i])
				i++
			}
			lineStart = false

		case c == '"':
			// Single-line basic string: backslash escapes apply.
			out = append(out, '"')
			i++
			for i < n {
				b := data[i]
				if b == '\\' {
					out = append(out, '\\')
					i++
					if i < n && data[i] != '\n' && data[i] != '\r' {
						out = append(out, data[i])
						i++
					}
				} else if b == '"' {
					out = append(out, '"')
					i++
					break
				} else if b == '\n' || b == '\r' {
					break
				} else {
					out = append(out, b)
					i++
				}
			}
			lineStart = false

		case c == '\'':
			// Single-line literal string: no backslash escapes.
			out = append(out, '\'')
			i++
			for i < n {
				b := data[i]
				if b == '\'' {
					out = append(out, '\'')
					i++
					break
				} else if b == '\n' || b == '\r' {
					break
				} else {
					out = append(out, b)
					i++
				}
			}
			lineStart = false

		default:
			out = append(out, c)
			i++
			lineStart = false
		}
	}
	return out
}

func stripYAMLComments(data []byte) []byte {
	const (
		yamlNormal = iota
		yamlSingleQuote
		yamlDoubleQuote
		yamlBlockScalar
	)

	out := make([]byte, 0, len(data))
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		out = append(out, data[:3]...)
		data = data[3:]
	}

	state := yamlNormal
	flowDepth := 0
	blockParentIndent := 0
	blockMinIndent := 0

	for pos := 0; pos < len(data); {
		lineStart := pos
		for pos < len(data) && data[pos] != '\n' && data[pos] != '\r' {
			pos++
		}
		line := data[lineStart:pos]
		eolStart := pos
		if pos < len(data) {
			if data[pos] == '\r' && pos+1 < len(data) && data[pos+1] == '\n' {
				pos += 2
			} else {
				pos++
			}
		}
		eol := data[eolStart:pos]

		if state == yamlBlockScalar {
			if isBlankYAML(line) {
				out = append(out, line...)
				out = append(out, eol...)
				continue
			}
			if blockParentIndent < 0 {
				if !isYAMLDocBoundary(line) {
					out = append(out, line...)
					out = append(out, eol...)
					continue
				}
				state = yamlNormal
			} else if leadingSpaces(line) >= blockMinIndent {
				out = append(out, line...)
				out = append(out, eol...)
				continue
			} else {
				state = yamlNormal
			}
		}

		for i := 0; i < len(line); {
			switch state {
			case yamlDoubleQuote:
				b := line[i]
				switch b {
				case '\\':
					out = append(out, '\\')
					i++
					if i < len(line) {
						out = append(out, line[i])
						i++
					}
				case '"':
					out = append(out, '"')
					i++
					state = yamlNormal
				default:
					out = append(out, b)
					i++
				}

			case yamlSingleQuote:
				b := line[i]
				if b == '\'' {
					if i+1 < len(line) && line[i+1] == '\'' {
						out = append(out, '\'', '\'')
						i += 2
					} else {
						out = append(out, '\'')
						i++
						state = yamlNormal
					}
				} else {
					out = append(out, b)
					i++
				}

			default: // yamlNormal
				c := line[i]
				if c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
					i = len(line)
					continue
				}
				if c == '"' && canStartYAMLQuote(line, i) {
					out = append(out, '"')
					i++
					state = yamlDoubleQuote
					continue
				}
				if c == '\'' && canStartYAMLQuote(line, i) {
					out = append(out, '\'')
					i++
					state = yamlSingleQuote
					continue
				}
				if c == '[' || c == '{' {
					flowDepth++
					out = append(out, c)
					i++
					continue
				}
				if c == ']' || c == '}' {
					if flowDepth > 0 {
						flowDepth--
					}
					out = append(out, c)
					i++
					continue
				}
				if (c == '|' || c == '>') && flowDepth == 0 {
					if parentIndent, standalone, ok := yamlBlockHeaderPrefix(line[:i]); ok {
						if explicitIndent, commentAt, ok := parseYAMLBlockHeader(line[i+1:]); ok {
							if commentAt >= 0 {
								out = append(out, line[i:i+1+commentAt]...)
							} else {
								out = append(out, line[i:]...)
							}
							state = yamlBlockScalar
							blockParentIndent = parentIndent
							switch {
							case parentIndent < 0:
								blockMinIndent = 0
							case standalone:
								blockMinIndent = parentIndent + 1
							case explicitIndent > 0:
								blockMinIndent = parentIndent + explicitIndent
							default:
								blockMinIndent = parentIndent + 1
							}
							i = len(line)
							continue
						}
					}
				}
				out = append(out, c)
				i++
			}
		}
		out = append(out, eol...)
	}
	return out
}

func canStartYAMLQuote(line []byte, i int) bool {
	if i == 0 {
		return true
	}
	switch line[i-1] {
	case ' ', '\t', '[', '{', ',', ':':
		return true
	default:
		return false
	}
}

func leadingSpaces(line []byte) int {
	n := 0
	for n < len(line) && line[n] == ' ' {
		n++
	}
	return n
}

func isBlankYAML(line []byte) bool {
	for _, b := range line {
		if b != ' ' && b != '\t' {
			return false
		}
	}
	return true
}

func isYAMLDocBoundary(line []byte) bool {
	if len(line) < 3 {
		return false
	}
	prefix := line[:3]
	if !bytes.Equal(prefix, []byte("---")) && !bytes.Equal(prefix, []byte("...")) {
		return false
	}
	return len(line) == 3 || line[3] == ' ' || line[3] == '\t'
}

// yamlBlockHeaderPrefix checks whether prefix (the bytes on a line before
// '|' or '>') can legally introduce a YAML block scalar, returning the
// owning parent indentation (-1 for a document-root block scalar) and
// whether the indicator stands alone on a continuation line.
func yamlBlockHeaderPrefix(prefix []byte) (parentIndent int, standalone bool, ok bool) {
	lead := leadingSpaces(prefix)
	rest := prefix[lead:]
	trimmed := bytes.TrimRight(rest, " \t")

	if len(trimmed) == 0 {
		if lead == 0 {
			return -1, true, true
		}
		return lead - 1, true, true
	}

	// Any non-empty prefix must be separated from '|' or '>' by whitespace.
	if len(rest) == len(trimmed) {
		return 0, false, false
	}

	// Strip optional trailing YAML anchors (&name) and tags (!tag).
	for len(trimmed) > 0 {
		j := bytes.LastIndexAny(trimmed, " \t")
		tok := trimmed[j+1:]
		if len(tok) > 0 && (tok[0] == '&' || tok[0] == '!') {
			if j < 0 {
				trimmed = nil
			} else {
				trimmed = bytes.TrimRight(trimmed[:j], " \t")
			}
			continue
		}
		break
	}

	if len(trimmed) == 0 {
		if lead == 0 {
			return -1, true, true
		}
		return lead - 1, true, true
	}

	if bytes.Equal(trimmed, []byte("---")) {
		return -1, false, true
	}

	// Mapping value: "key: |" or "  - key: |".
	if trimmed[len(trimmed)-1] == ':' {
		col := lead
		for col < len(prefix) && (prefix[col] == '-' || prefix[col] == '?') {
			if col+1 < len(prefix) && (prefix[col+1] == ' ' || prefix[col+1] == '\t') {
				col++
				for col < len(prefix) && (prefix[col] == ' ' || prefix[col] == '\t') {
					col++
				}
				continue
			}
			break
		}
		return col, false, true
	}

	// Sequence item or explicit key: "- |" or "  - - |".
	if offset, ok := yamlIndicatorChain(trimmed); ok {
		return lead + offset, false, true
	}

	return 0, false, false
}

// yamlIndicatorChain reports whether b consists solely of '-' or '?'
// block indicators separated by horizontal whitespace, returning the
// byte offset of the last indicator in b.
func yamlIndicatorChain(b []byte) (int, bool) {
	i := 0
	for i < len(b) {
		if b[i] != '-' && b[i] != '?' {
			return 0, false
		}
		lastOffset := i
		i++
		if i == len(b) {
			return lastOffset, true
		}
		if b[i] != ' ' && b[i] != '\t' {
			return 0, false
		}
		for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
			i++
		}
	}
	return 0, false
}

// parseYAMLBlockHeader validates the remainder of a line after '|' or '>':
// optional chomping ('-' or '+') and/or explicit indent ('1'..'9') in
// either order, followed by optional horizontal whitespace and an
// optional '# ...' comment (preceded by whitespace).
func parseYAMLBlockHeader(after []byte) (explicitIndent int, commentAt int, ok bool) {
	pos := 0
	hasChomp := false
	for pos < len(after) {
		b := after[pos]
		if (b == '-' || b == '+') && !hasChomp {
			hasChomp = true
			pos++
		} else if b >= '1' && b <= '9' && explicitIndent == 0 {
			explicitIndent = int(b - '0')
			pos++
		} else {
			break
		}
	}
	wsStart := pos
	for pos < len(after) && (after[pos] == ' ' || after[pos] == '\t') {
		pos++
	}
	if pos == len(after) {
		return explicitIndent, -1, true
	}
	if after[pos] == '#' && pos > wsStart {
		return explicitIndent, pos, true
	}
	return 0, -1, false
}
