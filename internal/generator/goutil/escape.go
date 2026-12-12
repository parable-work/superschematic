package goutil

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Quote is s as a Go interpreted string literal, quotes included
// (strconv.Quote): a double quote, a backslash, every control character,
// U+2028 and U+2029 and each invalid UTF-8 byte are escaped, so the
// literal reads back as s and no text of s can close it.
func Quote(s string) string {
	return strconv.Quote(s)
}

// EscapeString is s escaped for the inside of a Go "..." literal whose
// quotes the template writes: Quote without its quotes. An ordinary
// string, printable text without a double quote or a backslash, comes
// back unchanged.
func EscapeString(s string) string {
	quoted := strconv.Quote(s)
	return quoted[1 : len(quoted)-1]
}

// EscapeFormat is EscapeString for text inside a fmt format literal, such
// as the "query %s orders by ..." of an fmt.Errorf: each % is doubled as
// well, so a % of s is printed rather than read as a verb.
func EscapeFormat(s string) string {
	return EscapeString(strings.ReplaceAll(s, "%", "%%"))
}

// RawString is s as a Go string literal that holds it as it is: a raw
// string, with each backquote s holds, which a raw string cannot, spliced
// in as an interpreted "`". A raw string drops a carriage return, and Go
// source holds no NUL, byte-order mark or invalid UTF-8, so s holding any
// of them is written as Quote instead.
func RawString(s string) string {
	if strings.ContainsAny(s, "\r\x00\ufeff") || !utf8.ValidString(s) {
		return Quote(s)
	}
	return "`" + strings.ReplaceAll(s, "`", "` + \"`\" + `") + "`"
}

// CommentText is text for the rest of one line of a // comment: each line
// break is a space, so the text cannot end the comment and start a line of
// code, and the characters CommentSource replaces are replaced. Text on
// one line comes back unchanged.
func CommentText(text string) string {
	return strings.ReplaceAll(CommentSource(text), "\n", " ")
}

// BlockCommentText is text inside a /* */ comment: CommentSource's, with
// each "*/", which would end the comment, written "* /". Text without one
// comes back unchanged.
func BlockCommentText(text string) string {
	return strings.ReplaceAll(CommentSource(text), "*/", "* /")
}

// CommentSource is a description or comment ready to be split into the
// lines of a // comment (codegen.FormatComment): a carriage return, alone
// or before a newline, is a newline, and a NUL, a byte-order mark or an
// invalid UTF-8 byte, which Go source cannot hold even in a comment, is
// U+FFFD. Text without them comes back unchanged.
func CommentSource(text string) string {
	if !strings.ContainsAny(text, "\r\x00\ufeff") && utf8.ValidString(text) {
		return text
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ToValidUTF8(text, "\ufffd")
	return strings.NewReplacer("\x00", "\ufffd", "\ufeff", "\ufffd").Replace(text)
}
