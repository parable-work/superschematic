// Package search holds the SQLite trigram search conventions shared by
// the SQL generator, generated repositories and the Go HTTP runtime.
package search

import (
	"strings"
	"unicode/utf8"
)

// FTSTrigramSuffix identifies a search field's virtual table on SQLite.
const FTSTrigramSuffix = "_search_fts"

// FTSTrigramTable is the SQLite FTS5 trigram virtual table name for a
// @searchField table's search_text column (D62, #642).
func FTSTrigramTable(table string) string {
	return table + FTSTrigramSuffix
}

// FTSTrigramQuery returns the FTS5 phrase-quoted MATCH query for term when
// SQLite's trigram tokenizer can index it (at least 3 Unicode code points
// and no NUL byte), or ("", false) when the caller must fall back to LIKE.
func FTSTrigramQuery(term string) (string, bool) {
	if utf8.RuneCountInString(term) < 3 || strings.ContainsRune(term, 0) {
		return "", false
	}
	return `"` + strings.ReplaceAll(term, `"`, `""`) + `"`, true
}

// UnescapeLikePattern reverses a LIKE pattern, returning the original term and
// true, or ("", false) when pattern is not a LikePattern output.
func UnescapeLikePattern(pattern string) (string, bool) {
	if len(pattern) < 2 || pattern[0] != '%' {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(pattern) - 2)
	for i := 1; i < len(pattern); i++ {
		ch := pattern[i]
		if ch == '\\' {
			if i+1 >= len(pattern) {
				return "", false
			}
			i++
			b.WriteByte(pattern[i])
			continue
		}
		if ch == '%' {
			if i == len(pattern)-1 {
				return b.String(), true
			}
			return "", false
		}
		if ch == '_' {
			return "", false
		}
		b.WriteByte(ch)
	}
	return "", false
}
