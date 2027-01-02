// Package rustutil provides Rust naming and type helpers shared by the
// Rust-targeting generators (rustgen, and later rustrestgen / rustsdkgen).
package rustutil

import (
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/toolsenv"
)

// RustVersion is the rust-version of generated crates and the Rust toolchain
// used for server images and static archives.
const RustVersion = toolsenv.RustVersion

// IsRustKeyword reports whether value is a Rust keyword (strict or reserved).
func IsRustKeyword(value string) bool {
	switch value {
	case "as", "break", "const", "continue", "crate", "else", "enum", "extern", "false",
		"fn", "for", "if", "impl", "in", "let", "loop", "match", "mod", "move", "mut", "pub",
		"ref", "return", "self", "Self", "static", "struct", "super", "trait", "true", "type",
		"unsafe", "use", "where", "while", "async", "await", "dyn", "abstract", "become", "box",
		"do", "final", "macro", "override", "priv", "try", "typeof", "unsized", "virtual", "yield":
		return true
	default:
		return false
	}
}

// EscapeKeyword makes a snake_case identifier usable where Rust would read it
// as a keyword: a raw identifier (r#type) for most keywords, and a trailing
// underscore for crate, self, Self and super, which cannot be raw
// identifiers. Any other identifier is returned as it is.
func EscapeKeyword(identifier string) string {
	if !IsRustKeyword(identifier) {
		return identifier
	}
	switch identifier {
	case "crate", "self", "Self", "super":
		return identifier + "_"
	}
	return "r#" + identifier
}

// Identifier is name as a snake_case Rust identifier: letters and digits
// lowercased, anything else an underscore, runs of underscores collapsed, a
// leading digit prefixed with an underscore and a keyword escaped
// (EscapeKeyword). A name with nothing left is fallback. The Rust SDK names
// its methods and fields with it, and the Rust server its argument fields,
// so both spell an argument alike.
func Identifier(name, fallback string) string {
	base := codegen.ToSnakeCase(strings.TrimSpace(name))
	if base == "" {
		return fallback
	}

	var b strings.Builder
	for _, r := range base {
		switch {
		case r == '_':
			b.WriteRune(r)
		case unicode.IsLetter(r), unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteRune('_')
		}
	}

	identifier := CollapseUnderscores(strings.Trim(b.String(), "_"))
	if identifier == "" {
		identifier = fallback
	}
	if identifier[0] >= '0' && identifier[0] <= '9' {
		identifier = "_" + identifier
	}
	return EscapeKeyword(identifier)
}

// CollapseUnderscores normalizes consecutive underscores into a single underscore.
func CollapseUnderscores(value string) string {
	for strings.Contains(value, "__") {
		value = strings.ReplaceAll(value, "__", "_")
	}
	return value
}

// WrapOptionalType wraps typeName in Option<> unless it is already wrapped.
func WrapOptionalType(typeName string) string {
	if strings.HasPrefix(typeName, "Option<") {
		return typeName
	}
	return "Option<" + typeName + ">"
}

// CrateNameToModulePath converts a crate name to a safe Rust module identifier.
func CrateNameToModulePath(crateName string) string {
	crateName = strings.TrimSpace(crateName)
	if crateName == "" {
		return "dep"
	}

	var b strings.Builder
	for _, r := range crateName {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteRune('_')
		}
	}

	moduleName := strings.Trim(b.String(), "_")
	moduleName = CollapseUnderscores(moduleName)
	moduleName = strings.Trim(moduleName, "_")
	if moduleName == "" {
		moduleName = "dep"
	}
	if moduleName[0] >= '0' && moduleName[0] <= '9' {
		moduleName = "dep_" + moduleName
	}
	if IsRustKeyword(moduleName) {
		moduleName = moduleName + "_"
	}
	return moduleName
}

// PascalIdentifier joins identifier parts in PascalCase. Each part
// starting with a digit gets an N prefix, including interior parts.
func PascalIdentifier(parts []string, fallback string) string {
	var b strings.Builder
	for _, part := range parts {
		first := true
		for _, r := range part {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				continue
			}
			if first {
				if unicode.IsDigit(r) {
					b.WriteByte('N')
				}
				b.WriteRune(unicode.ToUpper(r))
				first = false
			} else {
				b.WriteRune(unicode.ToLower(r))
			}
		}
	}
	if b.Len() == 0 {
		return fallback
	}
	return b.String()
}

// ToPascalCase converts string input to PascalCase using codegen conventions.
func ToPascalCase(value string) string {
	return codegen.ToPascalCase(strings.ReplaceAll(strings.ReplaceAll(value, "-", "_"), " ", "_"))
}

// ToSnakeCase converts string input to snake_case using codegen conventions.
func ToSnakeCase(value string) string {
	return codegen.ToSnakeCase(value)
}

// ToPackageName converts a package name to lowercase snake_case.
func ToPackageName(value string) string {
	value = strings.ReplaceAll(value, "-", "_")
	return strings.ToLower(value)
}

// RawString writes s as a Rust raw string literal with enough #s that no
// "#... sequence in s ends it. A raw string holds no carriage return and
// no codepoint that changes the direction text flows (rustc refuses both
// there): s holding one is written as Quote writes it, a literal of the
// same value.
func RawString(s string) string {
	return RawStringHashes(s, 1)
}

// RawStringHashes is RawString with at least hashes #s, for a template
// whose literal has always been written with that many.
func RawStringHashes(s string, hashes int) string {
	if strings.ContainsRune(s, '\r') || strings.IndexFunc(s, IsBidiControl) >= 0 {
		return Quote(s)
	}
	marks := strings.Repeat("#", max(hashes, 1))
	for strings.Contains(s, `"`+marks) {
		marks += "#"
	}
	return "r" + marks + `"` + s + `"` + marks
}

// SplitLines trims and splits doc text into the lines of a Rust comment:
// DocText's text, split at its newlines.
func SplitLines(value string) []string {
	return strings.Split(strings.TrimSpace(DocText(value)), "\n")
}

// PrimitiveToRustType maps IR language primitive names to Rust primitive
// types. Integer-like refinement happens upstream via scalar traits; the
// bare "number" primitive maps to f64.
func PrimitiveToRustType(value string) (string, bool) {
	switch value {
	case codegen.PrimitiveString:
		return "String", true
	case codegen.PrimitiveNumber:
		return "f64", true
	case codegen.PrimitiveBoolean:
		return "bool", true
	default:
		return "", false
	}
}

// Use renders a generated import in a stable order. A single item
// needs braces only when the item is self.
func Use(path string, items []string) string {
	return useStatement(path, sortedUseItems(items))
}

func sortedUseItems(items []string) []string {
	items = append([]string(nil), items...)
	rank := func(item string) int {
		switch {
		case item == "self":
			return 0
		case item != "" && strings.ToLower(item[:1]) == item[:1]:
			return 1
		case item != "" && strings.ToUpper(item) == item:
			return 3
		}
		return 2
	}
	sort.SliceStable(items, func(i, j int) bool {
		if ri, rj := rank(items[i]), rank(items[j]); ri != rj {
			return ri < rj
		}
		return items[i] < items[j]
	})
	return items
}

func useStatement(path string, items []string) string {
	if len(items) == 1 && items[0] != "self" {
		return "use " + path + "::" + items[0] + ";"
	}
	return "use " + path + "::{" + strings.Join(items, ", ") + "};"
}

// UseLine keeps the wrapped imports of editable scaffolds and generators
// whose modules are still formatted by rustfmt.
func UseLine(path string, items []string) string {
	items = sortedUseItems(items)
	line := useStatement(path, items)
	// rustfmt keeps a braced list on the use's line up to 98 columns: a
	// line of 99 or 100 it breaks too.
	if len(items) == 1 || len(line) <= 98 {
		return line
	}
	var b strings.Builder
	b.WriteString("use " + path + "::{\n")
	row := ""
	for _, item := range items {
		next := item + ","
		if row != "" && 4+len(row)+1+len(next) > 100 {
			b.WriteString("    " + row + "\n")
			row = ""
		}
		if row != "" {
			row += " "
		}
		row += next
	}
	b.WriteString("    " + row + "\n};")
	return b.String()
}

// Quote writes s as a Rust string literal: a backslash, a double quote, a
// newline, a carriage return, a tab and NUL are escaped as \\, \", \n, \r,
// \t and \0, any other control character, DEL and a codepoint that changes
// the direction text flows (IsBidiControl, which rustc refuses unescaped in
// a literal) as \u{XX}.
func Quote(s string) string {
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
			if r < 0x20 || r == 0x7f || IsBidiControl(r) {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// Escape is s as the inside of a Rust string literal: Quote's text without
// its quotes, for a template that writes the quotes itself.
func Escape(s string) string {
	q := Quote(s)
	return q[1 : len(q)-1]
}

// EscapeFormat is s as literal text inside the format string of format!,
// write! or panic!: Escape's text of s with each of its braces doubled, so a
// brace in s is no placeholder (the braces of an escape Escape writes, such
// as \u{7}, stay single).
func EscapeFormat(s string) string {
	return Escape(strings.NewReplacer("{", "{{", "}", "}}").Replace(s))
}

// IsBidiControl reports whether r is a codepoint that changes the direction
// text flows (U+202A to U+202E, U+2066 to U+2069). rustc refuses one
// unescaped in a string literal or a comment (the deny-by-default lints
// text_direction_codepoint_in_literal and _in_comment).
func IsBidiControl(r rune) bool {
	return (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}

// DocText is text as a Rust comment can carry it, for a template that
// splits it into lines at "\n" and writes each after "///", "//!" or "//":
// a carriage return, alone or before a newline, is a newline, since rustc
// refuses a bare one in a doc comment and an editor shows one as a line
// break; and a codepoint that changes the direction text flows (IsBidiControl),
// which rustc refuses in any comment, is written as its \u{XX} escape.
// Any other text is kept as it is: a line comment holds any other
// character, "*/" and "/*" among them.
func DocText(s string) string {
	if !strings.ContainsAny(s, "\r\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069") {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	for _, r := range s {
		if IsBidiControl(r) {
			fmt.Fprintf(&b, `\u{%x}`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// DocLine is text as one line of a Rust comment can carry it, for a
// template that writes it inside a line it starts with "///", "//!" or
// "//": DocText's text with each line break a space.
func DocLine(s string) string {
	return strings.ReplaceAll(DocText(s), "\n", " ")
}

// Call renders a generated Rust call or signature. A list of three or
// more arguments puts each on a separate line, independent of the length
// of the generated identifiers. Tail follows the closing parenthesis.
func Call(indent, head string, args []string, tail string) string {
	if len(args) < 3 {
		return indent + head + "(" + strings.Join(args, ", ") + ")" + tail
	}
	next := "\n" + indent + "    "
	return indent + head + "(" + next + strings.Join(args, ","+next) + ",\n" + indent + ")" + tail
}
