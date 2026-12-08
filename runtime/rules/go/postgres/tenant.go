package postgres

import (
	"context"
	"fmt"
	"strings"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
)

// TenantResolver extracts the active tenant from ctx for a tenant-scoped rules
// store. It returns (tenantID, true, false, nil) when a tenant is active,
// ("", false, true, nil) when system bypass is active without a tenant, or a
// non-nil error (such as ErrNoTenantInContext) when tenant context is missing.
type TenantResolver func(ctx context.Context) (tenantID string, hasTenant bool, bypass bool, err error)

// NewTenantStore is NewStore scoped for row-level multi-tenancy (#923): any
// statement touching a table in tenantTables stamps or filters by "tenant_id"
// using the tenant resolved from ctx, and fails closed when tenant context is
// missing. Non-tenant tables pass through unchanged.
func NewTenantStore(tx Querier, tenantTables map[string]bool, resolve TenantResolver) rules.Store {
	if len(tenantTables) == 0 || resolve == nil {
		return NewStore(tx)
	}
	return &tenantStore{
		base:    &store{tx: tx},
		tables:  tenantTables,
		resolve: resolve,
	}
}

type tenantStore struct {
	base    *store
	tables  map[string]bool
	resolve TenantResolver
}

func (s *tenantStore) Dialect() rules.Dialect { return s.base.Dialect() }

func (s *tenantStore) Locks() rules.LockMode { return s.base.Locks() }

func (s *tenantStore) Query(ctx context.Context, text string, values ...any) ([][]any, error) {
	rewritten, bound, err := s.rewrite(ctx, text, values, false)
	if err != nil {
		return nil, err
	}
	return s.base.Query(ctx, rewritten, bound...)
}

func (s *tenantStore) Apply(ctx context.Context, statements []rules.Statement) (bool, error) {
	if len(statements) == 0 {
		return true, nil
	}
	rewritten := make([]rules.Statement, len(statements))
	for i, st := range statements {
		text, values, err := s.rewrite(ctx, st.Text, st.Values, !st.Check)
		if err != nil {
			return false, err
		}
		st.Text = text
		st.Values = values
		rewritten[i] = st
	}
	return s.base.Apply(ctx, rewritten)
}

func (s *tenantStore) Lock(ctx context.Context, key string) error {
	tenantID, hasTenant, _, err := s.resolve(ctx)
	if err == nil && hasTenant && tenantID != "" {
		key = tenantID + ":" + key
	}
	return s.base.Lock(ctx, key)
}

func (s *tenantStore) rewrite(ctx context.Context, text string, values []any, isWrite bool) (string, []any, error) {
	return rewriteTenantSQL(ctx, text, values, s.tables, s.resolve, func(n int) string {
		return fmt.Sprintf("$%d::uuid", n)
	})
}

func rewriteTenantSQL(
	ctx context.Context,
	text string,
	values []any,
	tables map[string]bool,
	resolve TenantResolver,
	placeholder func(int) string,
) (string, []any, error) {
	trimmed := strings.TrimSpace(text)
	upper := strings.ToUpper(trimmed)

	outValues := append([]any(nil), values...)
	resolved := false
	var tenantID string
	var hasTenant, bypass bool
	var resolveErr error
	needTenant := func(forInsert bool) (string, bool, error) {
		if !resolved {
			tenantID, hasTenant, bypass, resolveErr = resolve(ctx)
			resolved = true
		}
		if hasTenant && tenantID != "" {
			return tenantID, true, nil
		}
		if !forInsert && bypass {
			return "", false, nil
		}
		if resolveErr != nil {
			return "", false, resolveErr
		}
		return "", false, fmt.Errorf("rules: tenant context is required")
	}

	switch {
	case strings.HasPrefix(upper, "INSERT INTO "):
		return rewriteTenantInsert(text, outValues, tables, needTenant, placeholder)
	case strings.HasPrefix(upper, "UPDATE "):
		return rewriteTenantUpdate(text, outValues, tables, needTenant, placeholder)
	case strings.HasPrefix(upper, "DELETE FROM "):
		return rewriteTenantDelete(text, outValues, tables, needTenant, placeholder)
	default:
		return rewriteTenantSelect(text, outValues, tables, needTenant, placeholder)
	}
}

func readQuotedIdent(s string, pos int) (name string, end int, ok bool) {
	for pos < len(s) && s[pos] == ' ' {
		pos++
	}
	if pos >= len(s) || s[pos] != '"' {
		return "", pos, false
	}
	var b strings.Builder
	i := pos + 1
	for i < len(s) {
		if s[i] == '"' {
			if i+1 < len(s) && s[i+1] == '"' {
				b.WriteByte('"')
				i += 2
				continue
			}
			return b.String(), i + 1, true
		}
		b.WriteByte(s[i])
		i++
	}
	return "", pos, false
}

func readPlainIdent(s string, pos int) (name string, end int, ok bool) {
	for pos < len(s) && s[pos] == ' ' {
		pos++
	}
	start := pos
	for pos < len(s) && ((s[pos] >= 'a' && s[pos] <= 'z') || (s[pos] >= 'A' && s[pos] <= 'Z') || (s[pos] >= '0' && s[pos] <= '9') || s[pos] == '_') {
		pos++
	}
	if pos == start {
		return "", start, false
	}
	return s[start:pos], pos, true
}

func findOutsideQuotes(s, needle string, start int) int {
	upperS := strings.ToUpper(s)
	upperN := strings.ToUpper(needle)
	inSingle := false
	inDouble := false
	for i := start; i <= len(s)-len(needle); i++ {
		c := s[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		if upperS[i:i+len(needle)] == upperN {
			return i
		}
	}
	return -1
}

func rewriteTenantInsert(
	text string,
	values []any,
	tables map[string]bool,
	needTenant func(forInsert bool) (string, bool, error),
	placeholder func(int) string,
) (string, []any, error) {
	prefixIdx := findOutsideQuotes(text, "INSERT INTO ", 0)
	if prefixIdx < 0 {
		return text, values, nil
	}
	table, afterTable, ok := readQuotedIdent(text, prefixIdx+len("INSERT INTO "))
	if !ok || !tables[table] {
		return text, values, nil
	}
	colOpen := strings.IndexByte(text[afterTable:], '(')
	if colOpen < 0 {
		return text, values, nil
	}
	colOpen += afterTable
	colClose := strings.IndexByte(text[colOpen:], ')')
	if colClose < 0 {
		return text, values, nil
	}
	colClose += colOpen
	colList := text[colOpen+1 : colClose]
	hasCol := strings.Contains(colList, `"tenant_id"`)

	out := text
	if !hasCol {
		tid, _, err := needTenant(true)
		if err != nil {
			return "", nil, err
		}
		values = append(values, tid)
		p := placeholder(len(values))

		valIdx := findOutsideQuotes(out, " VALUES (", colClose)
		if valIdx < 0 {
			return "", nil, fmt.Errorf("rules: unexpected INSERT form for tenant table %q", table)
		}
		valStart := valIdx + len(" VALUES (")
		out = out[:colOpen+1] + `"tenant_id", ` + out[colOpen+1:valStart] + p + ", " + out[valStart:]
	}

	if conflictIdx := findOutsideQuotes(out, " ON CONFLICT (", 0); conflictIdx >= 0 {
		ckStart := conflictIdx + len(" ON CONFLICT (")
		ckClose := strings.IndexByte(out[ckStart:], ')')
		if ckClose >= 0 {
			ckBody := out[ckStart : ckStart+ckClose]
			if !strings.Contains(ckBody, `"tenant_id"`) {
				out = out[:ckStart] + `"tenant_id", ` + out[ckStart:]
			}
		}
	}
	return out, values, nil
}

func rewriteTenantUpdate(
	text string,
	values []any,
	tables map[string]bool,
	needTenant func(forInsert bool) (string, bool, error),
	placeholder func(int) string,
) (string, []any, error) {
	prefixIdx := findOutsideQuotes(text, "UPDATE ", 0)
	if prefixIdx < 0 {
		return text, values, nil
	}
	table, afterTable, ok := readQuotedIdent(text, prefixIdx+len("UPDATE "))
	if !ok {
		return text, values, nil
	}
	out := text
	if tables[table] {
		tid, scoped, err := needTenant(false)
		if err != nil {
			return "", nil, err
		}
		if scoped {
			whereIdx := findTopLevelOutsideQuotes(out, " WHERE ", afterTable, len(out))
			values = append(values, tid)
			p := placeholder(len(values))
			if whereIdx < 0 {
				out = out + ` WHERE "tenant_id" = ` + p
			} else {
				insertAt := whereIdx + len(" WHERE ")
				out = prependWhereCondition(out, insertAt, findWhereInsertPos(out, insertAt, len(out)), `"tenant_id" = `+p)
			}
		}
	}
	return rewriteTenantSelectFrom(out, values, tables, needTenant, placeholder, afterTable)
}

func rewriteTenantDelete(
	text string,
	values []any,
	tables map[string]bool,
	needTenant func(forInsert bool) (string, bool, error),
	placeholder func(int) string,
) (string, []any, error) {
	prefixIdx := findOutsideQuotes(text, "DELETE FROM ", 0)
	if prefixIdx < 0 {
		return text, values, nil
	}
	table, afterTable, ok := readQuotedIdent(text, prefixIdx+len("DELETE FROM "))
	if !ok {
		return text, values, nil
	}
	out := text
	if tables[table] {
		tid, scoped, err := needTenant(false)
		if err != nil {
			return "", nil, err
		}
		if scoped {
			whereIdx := findTopLevelOutsideQuotes(out, " WHERE ", afterTable, len(out))
			values = append(values, tid)
			p := placeholder(len(values))
			if whereIdx < 0 {
				out = out + ` WHERE "tenant_id" = ` + p
			} else {
				insertAt := whereIdx + len(" WHERE ")
				out = prependWhereCondition(out, insertAt, findWhereInsertPos(out, insertAt, len(out)), `"tenant_id" = `+p)
			}
		}
	}
	return rewriteTenantSelectFrom(out, values, tables, needTenant, placeholder, afterTable)
}

func rewriteTenantSelect(
	text string,
	values []any,
	tables map[string]bool,
	needTenant func(forInsert bool) (string, bool, error),
	placeholder func(int) string,
) (string, []any, error) {
	return rewriteTenantSelectFrom(text, values, tables, needTenant, placeholder, 0)
}

func rewriteTenantSelectFrom(
	text string,
	values []any,
	tables map[string]bool,
	needTenant func(forInsert bool) (string, bool, error),
	placeholder func(int) string,
	startAt int,
) (string, []any, error) {
	out := text

	// Scope LEFT JOIN / JOIN "<tenant_table>" AS <alias> ON ...
	searchFrom := startAt
	for {
		idx := findOutsideQuotes(out, " JOIN ", searchFrom)
		if idx < 0 {
			break
		}
		table, afterTable, ok := readQuotedIdent(out, idx+len(" JOIN "))
		if !ok || !tables[table] {
			searchFrom = idx + len(" JOIN ")
			continue
		}
		alias := ""
		pos := afterTable
		if strings.HasPrefix(strings.ToUpper(out[pos:]), " AS ") {
			if a, end, ok := readPlainIdent(out, pos+4); ok {
				alias = a
				pos = end
			}
		}
		onIdx := findOutsideQuotes(out, " ON ", pos)
		if onIdx < 0 {
			searchFrom = pos
			continue
		}
		tid, scoped, err := needTenant(false)
		if err != nil {
			return "", nil, err
		}
		if !scoped {
			searchFrom = onIdx + len(" ON ")
			continue
		}
		values = append(values, tid)
		p := placeholder(len(values))
		qual := `"tenant_id"`
		if alias != "" {
			qual = alias + `."tenant_id"`
		}
		insertAt := onIdx + len(" ON ")
		addition := qual + " = " + p + " AND "
		out = out[:insertAt] + addition + out[insertAt:]
		searchFrom = insertAt + len(addition)
	}

	// Scope FROM "<tenant_table>" [AS <alias>] ...
	searchFrom = startAt
	for {
		idx := findOutsideQuotes(out, " FROM ", searchFrom)
		if idx < 0 {
			break
		}
		table, afterTable, ok := readTableIdent(out, idx+len(" FROM "))
		if !ok || !tables[table] {
			searchFrom = idx + len(" FROM ")
			continue
		}
		alias := ""
		pos := afterTable
		if strings.HasPrefix(strings.ToUpper(out[pos:]), " AS ") {
			if a, end, ok := readPlainIdent(out, pos+4); ok {
				alias = a
				pos = end
			}
		}
		tid, scoped, err := needTenant(false)
		if err != nil {
			return "", nil, err
		}
		if !scoped {
			searchFrom = pos
			continue
		}
		values = append(values, tid)
		p := placeholder(len(values))
		qual := `"tenant_id"`
		if alias != "" {
			qual = alias + `."tenant_id"`
		}

		clauseEnd := findClauseEnd(out, pos)
		whereIdx := findTopLevelOutsideQuotes(out, " WHERE ", pos, clauseEnd)
		if whereIdx >= 0 {
			insertAt := whereIdx + len(" WHERE ")
			condEnd := findWhereInsertPos(out, insertAt, clauseEnd)
			prevLen := len(out)
			out = prependWhereCondition(out, insertAt, condEnd, qual+" = "+p)
			searchFrom = insertAt + (len(out) - prevLen)
		} else {
			insertAt := findWhereInsertPos(out, pos, clauseEnd)
			addition := " WHERE " + qual + " = " + p
			out = out[:insertAt] + addition + out[insertAt:]
			searchFrom = insertAt + len(addition)
		}
	}
	return out, values, nil
}

func readTableIdent(s string, pos int) (name string, end int, ok bool) {
	if name, end, ok := readQuotedIdent(s, pos); ok {
		return name, end, true
	}
	return readPlainIdent(s, pos)
}

func findTopLevelOutsideQuotes(s, needle string, start, end int) int {
	upperS := strings.ToUpper(s)
	upperN := strings.ToUpper(needle)
	depth := 0
	inSingle := false
	inDouble := false
	for i := start; i <= end-len(needle); i++ {
		c := s[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		switch c {
		case '(':
			depth++
			continue
		case ')':
			if depth == 0 {
				return -1
			}
			depth--
			continue
		}
		if depth == 0 && upperS[i:i+len(needle)] == upperN {
			return i
		}
	}
	return -1
}

func prependWhereCondition(s string, condStart, condEnd int, cond string) string {
	if findTopLevelOutsideQuotes(s, " OR ", condStart, condEnd) >= 0 {
		return s[:condStart] + cond + " AND (" + s[condStart:condEnd] + ")" + s[condEnd:]
	}
	return s[:condStart] + cond + " AND " + s[condStart:]
}

// findClauseEnd returns the index where the current SELECT's FROM/WHERE clause
// ends (at an unmatched closing parenthesis or the end of s).
func findClauseEnd(s string, start int) int {
	depth := 0
	inSingle := false
	inDouble := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		switch c {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return len(s)
}

// findWhereInsertPos finds where to insert a WHERE clause before ORDER BY or
// LIMIT (or at clauseEnd if neither appears).
func findWhereInsertPos(s string, start, clauseEnd int) int {
	seg := s[:clauseEnd]
	pos := clauseEnd
	for _, kw := range []string{" ORDER BY ", " LIMIT ", " FOR UPDATE"} {
		if idx := findOutsideQuotes(seg, kw, start); idx >= 0 && idx < pos {
			pos = idx
		}
	}
	return pos
}
