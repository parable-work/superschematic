package goutil

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// hostileStrings are schema strings that close or bend a Go literal or a
// comment written raw (#1223).
var hostileStrings = []string{
	``,
	`plain text`,
	`a "quoted" word`,
	`back\slash \n \x41 A`,
	"line\nbreak",
	"carriage\rreturn",
	"crlf\r\nline",
	"tab\there",
	"line\u2028separator and paragraph\u2029separator",
	"*/ closes a block comment /*",
	"back`quote`",
	"${template} %s %d %% %v",
	`it's single`,
	`"""triple"""`,
	"nul\x00byte and bom\ufeff",
	"invalid \xff utf-8",
	"\a\b\f\v\x7f bell and friends",
	"emoji \U0001F600 and \u00e9",
	"\"\nfunc init() { panic(\"injected\") }\nvar _ = \"",
}

// stringConstant parses src as a Go expression and returns the string
// constant it holds.
func stringConstant(t *testing.T, src string) string {
	t.Helper()
	expr, err := parser.ParseExpr(src)
	if err != nil {
		t.Fatalf("%s does not parse: %v", src, err)
	}
	value, ok := constantOf(expr)
	if !ok {
		t.Fatalf("%s is not a string constant expression", src)
	}
	return value
}

// constantOf folds a string literal or a + of string literals.
func constantOf(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		return constant.StringVal(constant.MakeFromLiteral(e.Value, e.Kind, 0)), true
	case *ast.BinaryExpr:
		left, ok := constantOf(e.X)
		if !ok || e.Op != token.ADD {
			return "", false
		}
		right, ok := constantOf(e.Y)
		return left + right, ok
	case *ast.ParenExpr:
		return constantOf(e.X)
	}
	return "", false
}

// TestQuoteAndEscapeStringRoundTrip: each hostile string written with
// Quote, or with EscapeString between quotes a template writes, parses
// back as one Go string literal holding the string.
func TestQuoteAndEscapeStringRoundTrip(t *testing.T) {
	for _, s := range hostileStrings {
		if got := stringConstant(t, Quote(s)); got != s {
			t.Errorf("Quote(%q) reads back as %q", s, got)
		}
		if got := stringConstant(t, `"`+EscapeString(s)+`"`); got != stringConstant(t, Quote(s)) {
			t.Errorf("EscapeString(%q) reads back as %q", s, got)
		}
	}
	for _, s := range []string{"plain text", "\u00e9 and \U0001F600", "tab\tand newline\n"} {
		if `"`+EscapeString(s)+`"` != Quote(s) {
			t.Errorf("EscapeString(%q) = %q, want Quote's body", s, EscapeString(s))
		}
	}
	if got := EscapeString("ordinary text, 3 words"); got != "ordinary text, 3 words" {
		t.Errorf("EscapeString changed ordinary text to %q", got)
	}
}

// TestEscapeFormatPrintsTheText: a fmt format whose literal is written
// with EscapeFormat prints the text as it is, its % among it.
func TestEscapeFormatPrintsTheText(t *testing.T) {
	for _, s := range hostileStrings {
		format := stringConstant(t, `"`+EscapeFormat(s)+`"`)
		want := stringConstant(t, Quote(s))
		var noArgs []any
		if got := fmt.Sprintf(format, noArgs...); got != want {
			t.Errorf("EscapeFormat(%q) prints %q", s, got)
		}
	}
}

// TestRawStringRoundTrip: RawString is a raw string, a backquote spliced
// in, for text a raw string keeps, and Quote otherwise; either way the
// literal reads back as the text.
func TestRawStringRoundTrip(t *testing.T) {
	for _, s := range hostileStrings {
		literal := RawString(s)
		got := stringConstant(t, literal)
		if want := stringConstant(t, Quote(s)); got != want {
			t.Errorf("RawString(%q) = %s, which reads back as %q", s, literal, got)
		}
	}
	if got, want := RawString(`{"a": "b"}`), "`{\"a\": \"b\"}`"; got != want {
		t.Errorf("RawString of ordinary JSON = %s, want %s", got, want)
	}
}

// TestCommentTextStaysInTheComment: a // comment line written with
// CommentText, the lines of a description through CommentSource, and a
// /* */ comment holding BlockCommentText leave a file with the one
// declaration that follows them.
func TestCommentTextStaysInTheComment(t *testing.T) {
	for _, s := range hostileStrings {
		var b strings.Builder
		b.WriteString("package p\n\n// One: " + CommentText(s) + "\n")
		for _, line := range strings.Split(CommentSource(s), "\n") {
			b.WriteString("// " + line + "\n")
		}
		b.WriteString("/*\n" + BlockCommentText(s) + "\n*/\n")
		b.WriteString("var X = 1\n")
		file, err := parser.ParseFile(token.NewFileSet(), "p.go", b.String(), parser.ParseComments)
		if err != nil {
			t.Fatalf("comment of %q does not parse: %v\n%s", s, err, b.String())
		}
		if len(file.Decls) != 1 {
			t.Errorf("comment of %q left %d declarations:\n%s", s, len(file.Decls), b.String())
		}
	}
	if got := CommentText("one line, as it is"); got != "one line, as it is" {
		t.Errorf("CommentText changed one line to %q", got)
	}
	if got := BlockCommentText("a /* b"); got != "a /* b" {
		t.Errorf("BlockCommentText changed ordinary text to %q", got)
	}
	if got := CommentSource("two\nlines"); got != "two\nlines" {
		t.Errorf("CommentSource changed ordinary text to %q", got)
	}
}
