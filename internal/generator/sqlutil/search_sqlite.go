package sqlutil

import (
	"strings"
	"unicode/utf8"

	ir "github.com/parable-work/superschematic/ir"
)

// SearchFTSTable is the FTS5 table of the words of the search index whose
// table is index, on SQLite (D186): sqlgen writes it and the triggers that
// keep it, and a runtime's search matches and ranks it.
func SearchFTSTable(index string) string {
	return index + "_fts"
}

// SearchIndexOfFTS is the search index whose FTS5 table is table, or false
// for any other table.
func SearchIndexOfFTS(table string) (string, bool) {
	for _, index := range []string{ir.SearchIndexTable, ir.PublishedSearchIndexTable} {
		if table == SearchFTSTable(index) {
			return index, true
		}
	}
	return "", false
}

// SearchTextFTSSuffix is the suffix appended to a @searchField table's name
// for its FTS5 trigram virtual table on SQLite (D62, #642).
const SearchTextFTSSuffix = "_search_fts"

// SearchTextFTSTable is the FTS5 trigram virtual table of a @searchField
// table's search_text column on SQLite (D62, #642).
func SearchTextFTSTable(table string) string {
	return table + SearchTextFTSSuffix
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

// UnescapeLikePattern reverses search.LikePattern (%...% with \, % and _
// escaped by \), returning the original term and true, or ("", false) when
// pattern is not a LikePattern output.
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
