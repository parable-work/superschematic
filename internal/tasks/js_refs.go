package tasks

import (
	"path"
	"strings"
)

func isJSSourceFile(filePath string) bool {
	switch strings.ToLower(path.Ext(filePath)) {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return true
	default:
		return false
	}
}

// isJSTestFile reports whether filePath is a JS/TS test file excluded from
// schema compilation (matching tsreader's workspaceRootFileNames filter).
func isJSTestFile(filePath string) bool {
	base := strings.ToLower(path.Base(filePath))
	for _, suffix := range []string{
		".test.ts", ".test.tsx", ".test.mts", ".test.cts",
		".test.js", ".test.jsx", ".test.mjs", ".test.cjs",
		".spec.ts", ".spec.tsx", ".spec.mts", ".spec.cts",
		".spec.js", ".spec.jsx", ".spec.mjs", ".spec.cjs",
	} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}

// isSchemaManifestOrDataFile reports whether a non-JS/TS file can declare
// cross-service schema dependencies: package.json, tsconfig*.json, data-form
// schema.config.{json,yaml,yml}, *.schema.{json,yaml,yml}, and
// *.behavior.{json,yaml,yml}. Arbitrary data fixtures (such as fixtures/*.json)
// stay in the owning service's input digest without creating cross-service
// edges from prose or test payloads.
func isSchemaManifestOrDataFile(filePath string) bool {
	base := strings.ToLower(path.Base(filePath))
	switch base {
	case "package.json",
		"tsconfig.json",
		"schema.config.json",
		"schema.config.yaml",
		"schema.config.yml":
		return true
	}
	if strings.HasPrefix(base, "tsconfig.") && strings.HasSuffix(base, ".json") {
		return true
	}
	for _, suffix := range []string{
		".schema.json", ".schema.yaml", ".schema.yml",
		".behavior.json", ".behavior.yaml", ".behavior.yml",
	} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}

type jsTokKind uint8

const (
	jsTokIdent jsTokKind = iota
	jsTokString
	jsTokPunct
)

type jsToken struct {
	kind jsTokKind
	val  string
}

// extractJSRefs parses comment-stripped TypeScript/JavaScript source and
// returns:
//   - specifiers: module specifiers from ES import/export-from statements,
//     dynamic import(...), require(...)/require.resolve(...), and TypeScript
//     triple-slash /// <reference path/types="..." /> directives.
//   - serviceNames: literal name properties from inline service({ name: "..." })
//     sentinel constructor calls.
//
// Arbitrary string literals (such as enum values, validation strings, or
// domain constants) and unrelated identifiers are ignored.
func extractJSRefs(data []byte) (specifiers []string, serviceNames []string) {
	return extractJSRefTokens(tokenizeJS(data))
}

func extractJSRefTokens(tokens []jsToken, tripleSlash []string) (specifiers []string, serviceNames []string) {
	specSeen := map[string]bool{}
	addSpec := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !specSeen[s] {
			specSeen[s] = true
			specifiers = append(specifiers, s)
		}
	}
	svcSeen := map[string]bool{}
	addSvc := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !svcSeen[s] {
			svcSeen[s] = true
			serviceNames = append(serviceNames, s)
		}
	}

	for _, ref := range tripleSlash {
		addSpec(ref)
	}

	n := len(tokens)
	for i := 0; i < n; i++ {
		tok := tokens[i]
		if tok.kind != jsTokIdent {
			continue
		}
		if i > 0 && tokens[i-1].kind == jsTokPunct && tokens[i-1].val == "." {
			continue
		}
		switch tok.val {
		case "import":
			if i+2 < n && tokens[i+1].kind == jsTokPunct && tokens[i+1].val == "(" && tokens[i+2].kind == jsTokString {
				// Dynamic import("...")
				addSpec(tokens[i+2].val)
				continue
			}
			if i+1 < n && tokens[i+1].kind == jsTokString {
				// Side-effect import "..."
				addSpec(tokens[i+1].val)
				continue
			}
			if spec, end := scanImportFrom(tokens, i+1); spec != "" {
				addSpec(spec)
				i = end
			}

		case "export":
			if spec, end := scanExportFrom(tokens, i+1); spec != "" {
				addSpec(spec)
				i = end
			}

		case "require":
			if i+2 < n && tokens[i+1].kind == jsTokPunct && tokens[i+1].val == "(" && tokens[i+2].kind == jsTokString {
				addSpec(tokens[i+2].val)
			} else if i+4 < n &&
				tokens[i+1].kind == jsTokPunct && tokens[i+1].val == "." &&
				tokens[i+2].kind == jsTokIdent && tokens[i+2].val == "resolve" &&
				tokens[i+3].kind == jsTokPunct && tokens[i+3].val == "(" &&
				tokens[i+4].kind == jsTokString {
				addSpec(tokens[i+4].val)
			}

		case "service":
			if name, end := scanServiceHandleName(tokens, i+1); name != "" {
				addSvc(name)
				i = end
			}
		}
	}
	return specifiers, serviceNames
}

func scanImportFrom(tokens []jsToken, start int) (string, int) {
	braceDepth := 0
	for j := start; j < len(tokens); j++ {
		t := tokens[j]
		if t.kind == jsTokPunct {
			switch t.val {
			case "{":
				braceDepth++
			case "}":
				if braceDepth > 0 {
					braceDepth--
				}
			case ";":
				if braceDepth == 0 {
					return "", j
				}
			}
			continue
		}
		if braceDepth == 0 && t.kind == jsTokIdent {
			if t.val == "from" && j+1 < len(tokens) && tokens[j+1].kind == jsTokString {
				return tokens[j+1].val, j + 1
			}
			switch t.val {
			case "import", "export", "class", "function", "const", "let", "var", "enum", "interface":
				return "", j - 1
			}
		}
	}
	return "", start
}

func scanExportFrom(tokens []jsToken, start int) (string, int) {
	j := start
	if j < len(tokens) && tokens[j].kind == jsTokIdent && tokens[j].val == "type" {
		j++
	}
	if j >= len(tokens) || tokens[j].kind != jsTokPunct {
		return "", start
	}
	switch tokens[j].val {
	case "*":
		j++
		if j+1 < len(tokens) && tokens[j].kind == jsTokIdent && tokens[j].val == "as" && tokens[j+1].kind == jsTokIdent {
			j += 2
		}
	case "{":
		braceDepth := 1
		j++
		for j < len(tokens) && braceDepth > 0 {
			if tokens[j].kind == jsTokPunct {
				switch tokens[j].val {
				case "{":
					braceDepth++
				case "}":
					braceDepth--
				}
			}
			j++
		}
	default:
		return "", start
	}
	if j+1 < len(tokens) && tokens[j].kind == jsTokIdent && tokens[j].val == "from" && tokens[j+1].kind == jsTokString {
		return tokens[j+1].val, j + 1
	}
	return "", start
}

func scanServiceHandleName(tokens []jsToken, start int) (string, int) {
	if start+1 >= len(tokens) ||
		tokens[start].kind != jsTokPunct || tokens[start].val != "(" ||
		tokens[start+1].kind != jsTokPunct || tokens[start+1].val != "{" {
		return "", start
	}
	depth := 1
	for j := start + 2; j < len(tokens); j++ {
		t := tokens[j]
		if t.kind == jsTokPunct {
			switch t.val {
			case "{":
				depth++
			case "}":
				depth--
				if depth == 0 {
					return "", j
				}
			}
			continue
		}
		if depth == 1 && (t.kind == jsTokIdent || t.kind == jsTokString) && t.val == "name" {
			if j+2 < len(tokens) &&
				tokens[j+1].kind == jsTokPunct && tokens[j+1].val == ":" &&
				tokens[j+2].kind == jsTokString {
				return tokens[j+2].val, j + 2
			}
		}
	}
	return "", start
}

// tokenizeJS lexes comment-stripped TypeScript/JavaScript source into tokens
// while respecting string literals, template literals (including nested ${...}
// expressions), regular expression literals, and /// <reference ... /> lines.
func tokenizeJS(data []byte) ([]jsToken, []string) {
	n := len(data)
	var tokens []jsToken
	var tripleSlash []string
	i := 0
	if n >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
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
				i += 2
			case c == '`':
				i++
				inTemplate = false
				lineStart = false
				regexAllowed = false
				afterDot = false
			case c == '$' && i+1 < n && data[i+1] == '{':
				i += 2
				braceStack = append(braceStack, 0)
				inTemplate = false
				lineStart = false
				regexAllowed = true
				afterDot = false
			default:
				i++
			}
			continue
		}

		c := data[i]
		switch {
		case c == '\n' || c == '\r':
			i++
			lineStart = true

		case c == ' ' || c == '\t':
			i++

		case c == '\f' || c == '\v':
			i++
			lineStart = false

		case c == '"' || c == '\'':
			quote := c
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				b := data[i]
				if b == '\\' {
					i++
					if i < n {
						sb.WriteByte(data[i])
						i++
					}
				} else if b == quote {
					i++
					closed = true
					break
				} else if b == '\n' || b == '\r' {
					break
				} else {
					sb.WriteByte(b)
					i++
				}
			}
			if closed {
				tokens = append(tokens, jsToken{kind: jsTokString, val: sb.String()})
			}
			lineStart = false
			regexAllowed = false
			afterDot = false

		case c == '`':
			i++
			inTemplate = true
			lineStart = false
			regexAllowed = false
			afterDot = false

		case c == '/':
			switch {
			case lineStart && i+2 < n && data[i+1] == '/' && data[i+2] == '/':
				start := i
				for i < n && data[i] != '\n' && data[i] != '\r' {
					i++
				}
				if ref := parseTripleSlashRef(string(data[start:i])); ref != "" {
					tripleSlash = append(tripleSlash, ref)
				}
				lineStart = false

			case i+1 < n && data[i+1] == '/':
				i += 2
				for i < n && data[i] != '\n' && data[i] != '\r' {
					i++
				}
				lineStart = false

			case i+1 < n && data[i+1] == '*':
				i += 2
				for i < n {
					if data[i] == '*' && i+1 < n && data[i+1] == '/' {
						i += 2
						break
					}
					i++
				}
				lineStart = false

			case regexAllowed:
				i++
				inClass := false
				for i < n {
					b := data[i]
					if b == '\\' {
						i++
						if i < n && data[i] != '\n' && data[i] != '\r' {
							i++
						}
					} else if b == '[' {
						inClass = true
						i++
					} else if b == ']' && inClass {
						inClass = false
						i++
					} else if b == '/' && !inClass {
						i++
						break
					} else if b == '\n' || b == '\r' {
						break
					} else {
						i++
					}
				}
				lineStart = false
				regexAllowed = false
				afterDot = false

			default:
				i++
				lineStart = false
				regexAllowed = true
				afterDot = false
			}

		case c == '{':
			if len(braceStack) > 0 {
				braceStack[len(braceStack)-1]++
			}
			tokens = append(tokens, jsToken{kind: jsTokPunct, val: "{"})
			i++
			lineStart = false
			regexAllowed = true
			afterDot = false

		case c == '}':
			i++
			lineStart = false
			afterDot = false
			if len(braceStack) > 0 {
				top := len(braceStack) - 1
				if braceStack[top] == 0 {
					braceStack = braceStack[:top]
					inTemplate = true
					continue
				}
				braceStack[top]--
				regexAllowed = false
			} else {
				regexAllowed = true
			}
			tokens = append(tokens, jsToken{kind: jsTokPunct, val: "}"})

		case isJSIdentStart(c):
			start := i
			i++
			for i < n && isJSIdentPart(data[i]) {
				i++
			}
			word := data[start:i]
			tokens = append(tokens, jsToken{kind: jsTokIdent, val: string(word)})
			lineStart = false
			regexAllowed = !afterDot && isJSRegexKeyword(word)
			afterDot = false

		case c == '(' || c == ')' || c == '[' || c == ']' || c == ';' || c == ',' || c == '.' || c == ':' || c == '=' || c == '*':
			tokens = append(tokens, jsToken{kind: jsTokPunct, val: string(c)})
			i++
			lineStart = false
			afterDot = c == '.'
			regexAllowed = c != ')' && c != ']'

		default:
			i++
			lineStart = false
			afterDot = false
			regexAllowed = c < '0' || c > '9'
		}
	}
	return tokens, tripleSlash
}

// parseTripleSlashRef extracts the path or types attribute value from a
// TypeScript triple-slash directive line (/// <reference path="..." /> or
// /// <reference types="..." />).
func parseTripleSlashRef(line string) string {
	trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "///"))
	if !strings.HasPrefix(trimmed, "<reference") {
		return ""
	}
	for _, attr := range []string{"path=", "types="} {
		idx := strings.Index(trimmed, attr)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(trimmed[idx+len(attr):])
		if len(rest) < 2 {
			continue
		}
		q := rest[0]
		if q != '"' && q != '\'' {
			continue
		}
		if end := strings.IndexByte(rest[1:], q); end >= 0 {
			return rest[1 : 1+end]
		}
	}
	return ""
}

func serviceFromPath(rootDir, resolved string, known map[string][]string) string {
	resolved = strings.TrimSuffix(path.Clean(resolved), "/")
	servicesPrefix := path.Join(rootDir, "services") + "/"
	rest, ok := strings.CutPrefix(resolved, servicesPrefix)
	if !ok {
		return ""
	}
	svc, _, _ := strings.Cut(rest, "/")
	if svc == "" {
		return ""
	}
	if _, exists := known[svc]; exists {
		return svc
	}
	return ""
}
