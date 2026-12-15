package tsutil

// reservedWords are the ECMAScript and TypeScript words that cannot name a
// standalone declaration: a const, a function, a parameter or an import.
var reservedWords = map[string]bool{
	"break": true, "case": true, "catch": true, "class": true, "const": true, "continue": true, "debugger": true,
	"default": true, "delete": true, "do": true, "else": true, "enum": true, "export": true, "extends": true,
	"false": true, "finally": true, "for": true, "function": true, "if": true, "import": true, "in": true,
	"instanceof": true, "new": true, "null": true, "return": true, "super": true, "switch": true, "this": true,
	"throw": true, "true": true, "try": true, "typeof": true, "var": true, "void": true, "while": true,
	"with": true, "yield": true, "let": true, "static": true, "implements": true, "interface": true,
	"package": true, "private": true, "protected": true, "public": true, "await": true, "arguments": true,
	"eval": true,
}

// IsReservedWord reports whether name cannot name a standalone declaration
// in TypeScript.
func IsReservedWord(name string) bool {
	return reservedWords[name]
}
