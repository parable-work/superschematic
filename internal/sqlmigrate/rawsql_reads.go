package sqlmigrate

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// resolveRawSQLReads computes the sorted, deduplicated table columns a piece
// of raw SQL depends on: any explicit "table.column" entries from @rawSql's
// reads option unioned with the references scanned from Statements.
func resolveRawSQLReads(statements []string, explicit []string, tables []*Table) []*ColumnRef {
	tableNames, tableCols, _ := indexTableColumns(tables)
	seen := map[string]bool{}
	var out []*ColumnRef
	add := func(table, column string) {
		key := table + "\x00" + column
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, &ColumnRef{Table: table, Column: column})
	}
	for _, r := range explicit {
		t, c, ok := strings.Cut(r, ".")
		if !ok || t == "" || c == "" {
			continue
		}
		lt, lc := strings.ToLower(t), strings.ToLower(c)
		if name, ok := tableNames[lt]; ok {
			t = name
			if col, ok := tableCols[lt][lc]; ok {
				c = col
			}
		}
		add(t, c)
	}
	for _, r := range scanRawSQLReads(statements, tables) {
		add(r.Table, r.Column)
	}
	sortColumnRefs(out)
	return out
}

// rawSQLReads returns p.Reads when populated, otherwise scans p.Statements
// against tables so legacy JSON models without recorded reads still detect
// column dependencies around a retype.
func rawSQLReads(p *RawSQL, tables []*Table) []*ColumnRef {
	if len(p.Reads) > 0 {
		return p.Reads
	}
	return scanRawSQLReads(p.Statements, tables)
}

// rawSQLReadsColumn reports whether p depends on table.column.
func rawSQLReadsColumn(p *RawSQL, tables []*Table, table, column string) bool {
	for _, r := range rawSQLReads(p, tables) {
		if r.Table == table && r.Column == column {
			return true
		}
	}
	return false
}

// rawSQLBlocksSQLiteRebuild reports whether p creates a SQLite view
// referencing any table in rebuilt (or a trigger on a table outside rebuilt
// referencing one). SQLite drops indexes and triggers attached to a rebuilt
// table when DROP TABLE runs, but refuses ALTER TABLE ... RENAME TO while a
// view references the dropped table.
func rawSQLBlocksSQLiteRebuild(p *RawSQL, tables []*Table, rebuilt map[string]bool) bool {
	tableNames, _, _ := indexTableColumns(tables)
	for _, stmt := range p.Statements {
		kind, _, _, ok := createdBy(stmt)
		if !ok {
			continue
		}
		switch kind {
		case objectView:
			for _, tbl := range scanStatementTables(stmt, tableNames) {
				if rebuilt[tbl] {
					return true
				}
			}
		case objectTrigger:
			trigTable, refs := scanTriggerTables(stmt, tableNames)
			if trigTable != "" && rebuilt[trigTable] {
				continue
			}
			for _, tbl := range refs {
				if rebuilt[tbl] {
					return true
				}
			}
		}
	}
	// Explicit reads on a piece that creates a view also count.
	for _, stmt := range p.Statements {
		if kind, _, _, ok := createdBy(stmt); ok && kind == objectView {
			for _, r := range p.Reads {
				if rebuilt[r.Table] {
					return true
				}
			}
		}
	}
	return false
}

func indexTableColumns(tables []*Table) (names map[string]string, cols map[string]map[string]string, order map[string][]string) {
	names = make(map[string]string, len(tables))
	cols = make(map[string]map[string]string, len(tables))
	order = make(map[string][]string, len(tables))
	for _, t := range tables {
		lt := strings.ToLower(t.Name)
		names[lt] = t.Name
		m := make(map[string]string, len(t.Columns))
		var list []string
		for _, c := range t.Columns {
			m[strings.ToLower(c.Name)] = c.Name
			list = append(list, c.Name)
		}
		cols[lt] = m
		order[lt] = list
	}
	return names, cols, order
}

func sortColumnRefs(refs []*ColumnRef) {
	slices.SortFunc(refs, func(a, b *ColumnRef) int {
		if a.Table != b.Table {
			return strings.Compare(a.Table, b.Table)
		}
		return strings.Compare(a.Column, b.Column)
	})
}

// scanRawSQLReads scans CREATE statements in statements for references to
// columns of tables.
func scanRawSQLReads(statements []string, tables []*Table) []*ColumnRef {
	if len(statements) == 0 || len(tables) == 0 {
		return nil
	}
	tableNames, tableCols, tableOrder := indexTableColumns(tables)
	seen := map[string]bool{}
	var out []*ColumnRef
	add := func(lt, col string) {
		tbl := tableNames[lt]
		key := tbl + "\x00" + col
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, &ColumnRef{Table: tbl, Column: col})
	}
	for _, stmt := range statements {
		toks := lexRawSQL(stmt)
		if len(toks) == 0 || !toks[0].is("CREATE") {
			continue
		}
		refTables, aliases, skipIdx := scanCreateTables(toks, tableNames)
		if len(refTables) == 0 {
			continue
		}
		for i := 0; i < len(toks); i++ {
			t := toks[i]
			// Qualified reference: qualifier.column or qualifier.*
			if t.kind == rawIdent && i+2 < len(toks) && toks[i+1].punct(".") {
				next := toks[i+2]
				if tbl, ok := aliases[strings.ToLower(t.value)]; ok {
					switch {
					case next.punct("*"):
						for _, col := range tableOrder[tbl] {
							add(tbl, col)
						}
					case next.kind == rawIdent:
						if col, ok := tableCols[tbl][strings.ToLower(next.value)]; ok {
							add(tbl, col)
						}
					}
				}
				i += 2
				continue
			}
			// SELECT * or SELECT DISTINCT * or SELECT a, *
			if t.punct("*") && i > 0 && (toks[i-1].is("SELECT") || toks[i-1].is("DISTINCT") || toks[i-1].punct(",")) {
				for _, tbl := range refTables {
					for _, col := range tableOrder[tbl] {
						add(tbl, col)
					}
				}
				continue
			}
			if t.kind != rawIdent || skipIdx[i] {
				continue
			}
			// Skip function calls (followed by "(") and qualified prefixes.
			if i+1 < len(toks) && (toks[i+1].punct("(") || toks[i+1].punct(".")) {
				continue
			}
			if i > 0 && (toks[i-1].punct(".") || isNonColumnPrefix(toks[i-1])) {
				continue
			}
			if !t.quoted && isRawSQLKeyword(t.value) {
				continue
			}
			lc := strings.ToLower(t.value)
			for _, tbl := range refTables {
				if col, ok := tableCols[tbl][lc]; ok {
					add(tbl, col)
				}
			}
		}
	}
	sortColumnRefs(out)
	return out
}

func scanStatementTables(stmt string, tableNames map[string]string) []string {
	toks := lexRawSQL(stmt)
	if len(toks) == 0 || !toks[0].is("CREATE") {
		return nil
	}
	refs, _, _ := scanCreateTables(toks, tableNames)
	out := make([]string, 0, len(refs))
	for _, lt := range refs {
		out = append(out, tableNames[lt])
	}
	return out
}

func scanTriggerTables(stmt string, tableNames map[string]string) (onTable string, refs []string) {
	toks := lexRawSQL(stmt)
	if len(toks) == 0 || !toks[0].is("CREATE") {
		return "", nil
	}
	for i := 0; i < len(toks); i++ {
		if toks[i].is("ON") {
			lt, _, ok := readTableIdent(toks, i+1, tableNames)
			if ok {
				onTable = tableNames[lt]
			}
			break
		}
	}
	refSet, _, _ := scanCreateTables(toks, tableNames)
	for _, lt := range refSet {
		refs = append(refs, tableNames[lt])
	}
	return onTable, refs
}

// scanCreateTables finds every model table referenced via FROM, JOIN, ON, or
// comma-separated FROM items in a CREATE statement, builds the alias map
// (lower alias -> lower table name), and marks token positions that name the
// created object itself or table names/aliases so Pass 2 skips them.
func scanCreateTables(toks []rawToken, tableNames map[string]string) (refTables []string, aliases map[string]string, skipIdx map[int]bool) {
	aliases = map[string]string{}
	skipIdx = map[int]bool{}
	seenTable := map[string]bool{}
	addTable := func(lt string) {
		if !seenTable[lt] {
			seenTable[lt] = true
			refTables = append(refTables, lt)
		}
		aliases[lt] = lt
	}

	isTrigger := false
	// Skip the created object's name after CREATE ... <kind> [IF NOT EXISTS] [schema.]name.
	for i := 1; i < len(toks) && i < 10; i++ {
		if toks[i].is("TRIGGER") {
			isTrigger = true
		}
		if toks[i].is("VIEW") || toks[i].is("INDEX") || toks[i].is("TRIGGER") ||
			toks[i].is("TABLE") || toks[i].is("POLICY") || toks[i].is("RULE") ||
			toks[i].is("FUNCTION") || toks[i].is("PROCEDURE") {
			j := i + 1
			if j+2 < len(toks) && toks[j].is("IF") && toks[j+1].is("NOT") && toks[j+2].is("EXISTS") {
				j += 3
			}
			if j < len(toks) && toks[j].kind == rawIdent {
				skipIdx[j] = true
				if j+2 < len(toks) && toks[j+1].punct(".") && toks[j+2].kind == rawIdent {
					skipIdx[j+2] = true
				}
			}
			break
		}
	}

	// Track whether we are scanning a FROM clause at the current paren depth
	// to pick up comma-joined tables (FROM a t1, b t2).
	fromDepth := -1
	depth := 0
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t.punct("("):
			depth++
			continue
		case t.punct(")"):
			if depth == fromDepth {
				fromDepth = -1
			}
			depth--
			continue
		}
		if fromDepth == depth && !t.quoted && isFromEndKeyword(t.value) {
			fromDepth = -1
		}
		isFrom := t.is("FROM")
		isJoin := t.is("JOIN")
		isOn := t.is("ON")
		isTriggerWrite := isTrigger && (t.is("INTO") || t.is("UPDATE"))
		isFromComma := fromDepth == depth && t.punct(",")
		if !isFrom && !isJoin && !isOn && !isTriggerWrite && !isFromComma {
			continue
		}
		if isFrom {
			fromDepth = depth
		}
		lt, end, ok := readTableIdent(toks, i+1, tableNames)
		if !ok {
			continue
		}
		addTable(lt)
		for k := i + 1; k <= end; k++ {
			skipIdx[k] = true
		}
		if isOn && isTrigger {
			aliases["new"] = lt
			aliases["old"] = lt
		}
		if isFrom || isJoin || isFromComma {
			next := end + 1
			if next+1 < len(toks) && toks[next].is("AS") && toks[next+1].kind == rawIdent {
				aliases[strings.ToLower(toks[next+1].value)] = lt
				skipIdx[next+1] = true
				i = next + 1
				continue
			}
			if next < len(toks) && toks[next].kind == rawIdent && (toks[next].quoted || !isAliasStopKeyword(toks[next].value)) {
				aliases[strings.ToLower(toks[next].value)] = lt
				skipIdx[next] = true
				i = next
				continue
			}
		}
		i = end
	}
	return refTables, aliases, skipIdx
}

// readTableIdent reads [ONLY] [schema.]table at toks[start], returning the
// lowercased model table name and the index of the table token when it
// matches tableNames.
func readTableIdent(toks []rawToken, start int, tableNames map[string]string) (lowerTable string, endIdx int, ok bool) {
	j := start
	if j < len(toks) && toks[j].is("ONLY") {
		j++
	}
	if j >= len(toks) || toks[j].kind != rawIdent {
		return "", 0, false
	}
	if j+2 < len(toks) && toks[j+1].punct(".") && toks[j+2].kind == rawIdent {
		j += 2
	}
	lt := strings.ToLower(toks[j].value)
	if _, exists := tableNames[lt]; !exists {
		return "", 0, false
	}
	return lt, j, true
}

type rawTokenKind int

const (
	rawIdent rawTokenKind = iota
	rawString
	rawNumber
	rawPunct
)

type rawToken struct {
	kind   rawTokenKind
	text   string
	value  string
	quoted bool
}

func (t rawToken) is(word string) bool {
	return t.kind == rawIdent && !t.quoted && strings.EqualFold(t.text, word)
}

func (t rawToken) punct(p string) bool {
	return t.kind == rawPunct && t.text == p
}

// lexRawSQL splits a SQL statement into tokens, discarding whitespace,
// comments, and dollar-quoted function bodies ($$...$$ / $tag$...$tag$).
func lexRawSQL(sql string) []rawToken {
	var out []rawToken
	isIdent := func(ch byte) bool {
		return ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch >= 0x80
	}
	for i := 0; i < len(sql); {
		ch := sql[i]
		switch {
		case strings.IndexByte(" \t\n\r\f", ch) >= 0:
			i++
		case ch == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < len(sql) && sql[i+1] == '*':
			depth := 0
			for i+1 < len(sql) {
				if sql[i] == '/' && sql[i+1] == '*' {
					depth++
					i += 2
				} else if sql[i] == '*' && sql[i+1] == '/' {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
		case ch == '\'':
			start := i
			backslash := i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i < 2 || !isIdent(sql[i-2]))
			i++
			for i < len(sql) {
				if backslash && sql[i] == '\\' {
					i += 2
					continue
				}
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			out = append(out, rawToken{kind: rawString, text: sql[start:i]})
		case ch == '$' && (i == 0 || !isIdent(sql[i-1])):
			if tag := rawDollarTag(sql[i:]); tag != "" {
				end := strings.Index(sql[i+len(tag):], tag)
				if end < 0 {
					return out
				}
				i += len(tag) + end + len(tag)
				out = append(out, rawToken{kind: rawString, text: tag})
				continue
			}
			i++
			out = append(out, rawToken{kind: rawPunct, text: "$"})
		case ch == '"' || ch == '`':
			start := i
			closeCh := ch
			i++
			for i < len(sql) {
				if sql[i] == closeCh {
					if i+1 < len(sql) && sql[i+1] == closeCh {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			val := sqlutil.Unquote(sql[start:i])
			if closeCh == '`' && len(sql[start:i]) >= 2 {
				val = strings.ReplaceAll(sql[start+1:i-1], "``", "`")
			}
			out = append(out, rawToken{kind: rawIdent, text: sql[start:i], value: val, quoted: true})
		case ch == '[':
			start := i
			end := strings.IndexByte(sql[i+1:], ']')
			if end < 0 {
				i++
				out = append(out, rawToken{kind: rawPunct, text: "["})
				continue
			}
			val := sql[i+1 : i+1+end]
			i = i + 1 + end + 1
			out = append(out, rawToken{kind: rawIdent, text: sql[start:i], value: val, quoted: true})
		case ch >= '0' && ch <= '9':
			start := i
			for i < len(sql) && (isIdent(sql[i]) || sql[i] == '.') {
				i++
			}
			out = append(out, rawToken{kind: rawNumber, text: sql[start:i], value: sql[start:i]})
		case isIdent(ch):
			start := i
			for i < len(sql) && isIdent(sql[i]) {
				i++
			}
			w := sql[start:i]
			out = append(out, rawToken{kind: rawIdent, text: w, value: w})
		default:
			i++
			out = append(out, rawToken{kind: rawPunct, text: string(ch)})
		}
	}
	return out
}

func rawDollarTag(s string) string {
	for j := 1; j < len(s); j++ {
		ch := s[j]
		if ch == '$' {
			return s[:j+1]
		}
		ident := ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9'
		if !ident || (j == 1 && ch >= '0' && ch <= '9') {
			return ""
		}
	}
	return ""
}

func isNonColumnPrefix(t rawToken) bool {
	if t.kind != rawIdent || t.quoted {
		return false
	}
	switch strings.ToUpper(t.value) {
	case "AS", "FROM", "JOIN", "ONLY", "ON", "INTO", "VIEW", "INDEX", "TRIGGER",
		"TABLE", "POLICY", "RULE", "TYPE", "SCHEMA", "EXTENSION", "FUNCTION", "PROCEDURE":
		return true
	}
	return false
}

func isFromEndKeyword(word string) bool {
	switch strings.ToUpper(word) {
	case "WHERE", "GROUP", "HAVING", "WINDOW", "ORDER", "LIMIT", "OFFSET", "FETCH",
		"UNION", "INTERSECT", "EXCEPT", "FOR", "SET", "VALUES", "RETURNING", "END":
		return true
	}
	return false
}

func isAliasStopKeyword(word string) bool {
	switch strings.ToUpper(word) {
	case "WHERE", "JOIN", "INNER", "LEFT", "RIGHT", "FULL", "CROSS", "NATURAL", "OUTER",
		"ON", "USING", "GROUP", "ORDER", "HAVING", "LIMIT", "OFFSET", "FETCH", "WINDOW",
		"UNION", "INTERSECT", "EXCEPT", "FOR", "SET", "VALUES", "RETURNING", "WITH",
		"BEGIN", "END", "WHEN", "THEN", "ELSE", "AND", "OR", "NOT", "SELECT", "FROM",
		"INTO", "AS", "AFTER", "BEFORE", "INSTEAD", "EACH", "ROW", "STATEMENT",
		"EXECUTE", "FUNCTION", "PROCEDURE", "IF", "EXISTS":
		return true
	}
	return false
}

func isRawSQLKeyword(word string) bool {
	switch strings.ToUpper(word) {
	case "SELECT", "FROM", "WHERE", "GROUP", "ORDER", "BY", "HAVING", "LIMIT", "OFFSET",
		"JOIN", "ON", "AS", "AND", "OR", "NOT", "IS", "NULL", "IN", "CASE", "WHEN",
		"THEN", "ELSE", "END", "TRUE", "FALSE", "ASC", "DESC", "DISTINCT", "UNION",
		"INTERSECT", "EXCEPT", "WITH", "RECURSIVE", "BEGIN", "FOR", "EACH", "ROW",
		"STATEMENT", "AFTER", "BEFORE", "INSTEAD", "OF", "INSERT", "INTO", "UPDATE",
		"DELETE", "SET", "VALUES", "CREATE", "REPLACE", "VIEW", "MATERIALIZED", "INDEX",
		"TRIGGER", "TABLE", "VIRTUAL", "UNIQUE", "IF", "EXISTS", "USING", "CAST", "OVER",
		"PARTITION", "FILTER", "BETWEEN", "LIKE", "ILIKE", "COLLATE", "CONFLICT", "DO",
		"NOTHING", "RETURNING", "INNER", "LEFT", "RIGHT", "FULL", "OUTER", "CROSS",
		"NATURAL", "TEMP", "TEMPORARY", "EXECUTE", "FUNCTION", "PROCEDURE", "ONLY",
		"NULLS", "FIRST", "LAST", "FETCH", "NEXT", "ROWS", "RANGE", "GROUPS", "WINDOW",
		"POLICY", "RULE", "TO", "ALL", "ANY", "SOME":
		return true
	}
	return false
}
