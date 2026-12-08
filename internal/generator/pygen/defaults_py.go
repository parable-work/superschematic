package pygen

import (
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// pythonFieldDefaultExpr renders the raw @default value as a Python literal
// expression suitable for use as `Field(default=<expr>, ...)`. The second
// return value reports whether the field has a usable default.
//
// Booleans are translated to Python's True/False capitalization. Strings are
// double-quoted with escaping. Enums are emitted as the raw string value (the
// generated pydantic enum classes accept the string form via
// use_enum_values). An empty array becomes the [] literal and an empty map
// the {} literal, which are safe as a pydantic Field default: pydantic
// deep-copies mutable defaults per instance.
func pythonFieldDefaultExpr(field codegen.FieldInfo, enumLookup codegen.EnumLookup) (string, bool) {
	kind := codegen.ClassifyDefault(field, enumLookup)
	if kind == codegen.DefaultLiteralUnknown {
		return "", false
	}

	raw := *field.Default
	trimmed := strings.TrimSpace(raw)
	switch kind {
	case codegen.DefaultLiteralBool:
		switch strings.ToLower(trimmed) {
		case "true":
			return "True", true
		case "false":
			return "False", true
		}
		return "", false
	case codegen.DefaultLiteralInt:
		if _, err := strconv.ParseInt(trimmed, 10, 64); err != nil {
			return "", false
		}
		return trimmed, true
	case codegen.DefaultLiteralFloat:
		if _, err := strconv.ParseFloat(trimmed, 64); err != nil {
			return "", false
		}
		return trimmed, true
	case codegen.DefaultLiteralString, codegen.DefaultLiteralEnum:
		return pythonQuote(raw), true
	case codegen.DefaultLiteralEmptyArray:
		return "[]", true
	case codegen.DefaultLiteralEmptyMap:
		return "{}", true
	case codegen.DefaultLiteralJSON:
		// The value the text parses to, as a Python literal: a list or a
		// dict is safe as a Field default, as the empty ones are.
		compact, ok := codegen.JSONDefault(raw)
		if !ok {
			return "", false
		}
		literal, err := pythonJSONLiteral(compact)
		return literal, err == nil
	}
	return "", false
}

// pythonQuote produces a double-quoted Python string literal
// (pythonEscape).
func pythonQuote(s string) string {
	return `"` + pythonEscape(s) + `"`
}
