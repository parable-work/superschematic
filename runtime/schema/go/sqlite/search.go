package sqlite

import (
	"context"
	"strconv"
	"strings"

	irsearch "github.com/parable-work/superschematic/ir/search"
)

// RewriteSearch rewrites `<tbl>.search_text LIKE ?n ESCAPE '\'`
// conditions to query the table's FTS5 trigram virtual table
// (`"<tbl>_search_fts"`) when the unescaped term has at least 3 Unicode
// code points (and no NUL byte) and the virtual table exists in
// sqlite_schema (D62, #642). Shorter terms, synthetic projection aliases
// (`_search`), and tables without an FTS5 index stay on LIKE.
func RewriteSearch(ctx context.Context, q Querier, query string, args []any) (string, []any) {
	if !strings.Contains(query, "search_text") || !strings.Contains(query, " LIKE ?") {
		return query, args
	}
	var b strings.Builder
	var outArgs []any
	checked := map[string]bool{}
	rewrote := false
	last := 0
	for i := 0; i < len(query); {
		if query[i] == '\'' {
			i = skipSingleQuoted(query, i)
			continue
		}
		var rawTable, tableName string
		var afterTable int
		var ok bool
		if query[i] == '"' {
			rawTable, tableName, afterTable, ok = readQuotedIdent(query, i)
			if !ok {
				i++
				continue
			}
			if i > 0 && (query[i-1] == '.' || query[i-1] == '"' || isIdentChar(query[i-1])) {
				i = afterTable
				continue
			}
		} else {
			rawTable, tableName, afterTable, ok = readBareIdent(query, i)
			if !ok {
				i++
				continue
			}
		}
		paramNum, afterClause, ok := readSearchLikeClause(query, afterTable)
		if !ok {
			i = afterTable
			continue
		}
		if tableName == "_search" || paramNum < 1 || paramNum > len(args) {
			i = afterClause
			continue
		}
		pattern, ok := args[paramNum-1].(string)
		if !ok {
			i = afterClause
			continue
		}
		term, ok := irsearch.UnescapeLikePattern(pattern)
		if !ok {
			i = afterClause
			continue
		}
		ftsQuery, ok := irsearch.FTSTrigramQuery(term)
		if !ok {
			i = afterClause
			continue
		}
		ftsName := irsearch.FTSTrigramTable(tableName)
		hasFTS, seen := checked[ftsName]
		if !seen {
			hasFTS = hasFTSTable(ctx, q, ftsName)
			checked[ftsName] = hasFTS
		}
		if !hasFTS {
			i = afterClause
			continue
		}
		if !rewrote {
			b.Grow(len(query) + 64)
			outArgs = append([]any(nil), args...)
			rewrote = true
		}
		bindNum := paramNum
		if countParamRefs(query, paramNum) == 1 {
			outArgs[paramNum-1] = ftsQuery
		} else {
			outArgs = append(outArgs, ftsQuery)
			bindNum = len(outArgs)
		}
		quotedFTS := `"` + strings.ReplaceAll(ftsName, `"`, `""`) + `"`
		b.WriteString(query[last:i])
		b.WriteString(rawTable)
		b.WriteString(".rowid IN (SELECT rowid FROM ")
		b.WriteString(quotedFTS)
		b.WriteString(" WHERE ")
		b.WriteString(quotedFTS)
		b.WriteString(" MATCH ?")
		b.WriteString(strconv.Itoa(bindNum))
		b.WriteByte(')')
		last = afterClause
		i = afterClause
	}
	if !rewrote {
		return query, args
	}
	b.WriteString(query[last:])
	return b.String(), outArgs
}

func skipSingleQuoted(query string, i int) int {
	i++
	for i < len(query) {
		if query[i] == '\'' {
			i++
			if i < len(query) && query[i] == '\'' {
				i++
				continue
			}
			break
		}
		i++
	}
	return i
}

func isIdentChar(ch byte) bool {
	return ch == '_' || ch == '$' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
}

func readQuotedIdent(query string, i int) (raw, name string, end int, ok bool) {
	var b strings.Builder
	j := i + 1
	for j < len(query) {
		if query[j] == '"' {
			if j+1 < len(query) && query[j+1] == '"' {
				b.WriteByte('"')
				j += 2
				continue
			}
			return query[i : j+1], b.String(), j + 1, b.Len() > 0
		}
		b.WriteByte(query[j])
		j++
	}
	return "", "", i, false
}

func readBareIdent(query string, i int) (raw, name string, end int, ok bool) {
	if i > 0 && (query[i-1] == '.' || query[i-1] == '"' || isIdentChar(query[i-1])) {
		return "", "", i, false
	}
	ch := query[i]
	if ch != '_' && (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') {
		return "", "", i, false
	}
	j := i + 1
	for j < len(query) && isIdentChar(query[j]) {
		j++
	}
	ident := query[i:j]
	return ident, ident, j, true
}

func readSearchLikeClause(query string, pos int) (paramNum int, end int, ok bool) {
	rest := query[pos:]
	switch {
	case strings.HasPrefix(rest, `.search_text LIKE ?`):
		pos += len(`.search_text LIKE ?`)
	case strings.HasPrefix(rest, `."search_text" LIKE ?`):
		pos += len(`."search_text" LIKE ?`)
	default:
		return 0, pos, false
	}
	digitsStart := pos
	for pos < len(query) && query[pos] >= '0' && query[pos] <= '9' {
		pos++
	}
	if pos == digitsStart {
		return 0, pos, false
	}
	n, err := strconv.Atoi(query[digitsStart:pos])
	if err != nil {
		return 0, pos, false
	}
	const suffix = ` ESCAPE '\'`
	if !strings.HasPrefix(query[pos:], suffix) {
		return 0, pos, false
	}
	return n, pos + len(suffix), true
}

func countParamRefs(query string, paramNum int) int {
	needle := "?" + strconv.Itoa(paramNum)
	count := 0
	for i := 0; i < len(query); {
		if query[i] == '\'' {
			i = skipSingleQuoted(query, i)
			continue
		}
		if query[i] == '"' {
			if _, _, end, ok := readQuotedIdent(query, i); ok {
				i = end
				continue
			}
		}
		if strings.HasPrefix(query[i:], needle) {
			after := i + len(needle)
			if after == len(query) || query[after] < '0' || query[after] > '9' {
				count++
				i = after
				continue
			}
		}
		i++
	}
	return count
}

func hasFTSTable(ctx context.Context, q Querier, ftsName string) bool {
	rows, err := q.QueryContext(ctx, "SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ?1", ftsName)
	if err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()
	return rows.Next()
}
