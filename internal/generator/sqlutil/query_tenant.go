package sqlutil

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// Tenancy in a declared query (#923): a query that reads a @tenantScoped
// table (or a projection view over one) marks where the tenant filter goes
// with :tenant(alias) for the alias it reads the table through (or the
// table's own name when it has none). Each mark is stored in QueryModel.Text
// as the directive %T{n}, n its index in QueryModel.Tenant, alongside %A{n},
// %s, and %d; FillTenantMarks replaces them before order and page formatting.
//
// Both load-time verification (verify.checkQueries) and queryverify refuse a
// query that reads a @tenantScoped table or projection view with no :tenant
// mark (QueryModel.TenantUnmarked), and QueriesOf refuses a mark whose alias
// is no reference of the query to a @tenantScoped table or view.

// QueryTenantUse is one :tenant(alias) mark in a query's SQL and the bytes it
// spans.
type QueryTenantUse struct {
	// Alias is the alias as Postgres reads it: unquoted in lower case, a
	// quoted one as it is.
	Alias      string
	Start, End int
}

// QueryTenantMark is a :tenant(alias) mark of a query as the ORMs fill it:
// the alias, the @tenantScoped table's (or view's) type name, Column
// qualified by the alias (or the source table for a view), and Probe, the
// view's key in the keys of its source's rows of the WHERE %s (empty for a
// direct table reference).
type QueryTenantMark struct {
	Alias  string
	Table  string
	Column string
	Probe  string
}

// Directive returns the mark's directive placeholder in QueryModel.Text.
func (m QueryTenantMark) Directive(i int) string {
	return "%T{" + strconv.Itoa(i) + "}"
}

// PrepareCondition is the condition verification prepares in place of the
// mark: it references the alias and its tenant_id column so Postgres and
// SQLite check both, while binding zero extra parameters.
func (m QueryTenantMark) PrepareCondition() string {
	text := m.Column + " IS NOT NULL"
	if m.Probe != "" {
		return fmt.Sprintf(m.Probe, " WHERE "+text)
	}
	return "(" + text + ")"
}

// FillTenantMarks returns text, a query's format string, with each %T{n}
// directive replaced by fill(n), its % doubled so the text stays a format
// string; %% and every other directive are left as they are.
func FillTenantMarks(text string, fill func(int) string) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '%' || i+1 >= len(text) {
			b.WriteByte(text[i])
			continue
		}
		if text[i+1] == '%' {
			b.WriteString("%%")
			i++
			continue
		}
		if text[i+1] == 'T' && i+2 < len(text) && text[i+2] == '{' {
			if end := strings.IndexByte(text[i+3:], '}'); end >= 0 {
				if n, err := strconv.Atoi(text[i+3 : i+3+end]); err == nil {
					b.WriteString(strings.ReplaceAll(fill(n), "%", "%%"))
					i += 3 + end
					continue
				}
			}
		}
		b.WriteByte(text[i])
	}
	return b.String()
}

// scanTenantMark reads a :tenant mark whose name ends at i, the byte after
// "tenant": its alias, between parentheses, and the byte past the closing
// one. ok is false where no parenthesis follows, leaving :tenant as a normal
// parameter.
func scanTenantMark(sql string, i int) (alias string, end int, ok bool, err error) {
	j := i
	for j < len(sql) && (sql[j] == ' ' || sql[j] == '\t') {
		j++
	}
	if j >= len(sql) || sql[j] != '(' {
		return "", i, false, nil
	}
	j++
	for j < len(sql) && isQuerySpace(sql[j]) {
		j++
	}
	switch {
	case j < len(sql) && sql[j] == '"':
		k := j + 1
		var name strings.Builder
		for ; k < len(sql); k++ {
			if sql[k] == '"' {
				if k+1 < len(sql) && sql[k+1] == '"' {
					name.WriteByte('"')
					k++
					continue
				}
				break
			}
			name.WriteByte(sql[k])
		}
		if k >= len(sql) {
			return "", i, true, fmt.Errorf("the :tenant mark at byte %d has an unclosed quoted alias", i-len("tenant")-1)
		}
		alias, j = name.String(), k+1
	case j < len(sql) && isQueryIdentStart(sql[j]):
		k := j
		for k < len(sql) && isSQLIdentByte(sql[k]) {
			k++
		}
		alias, j = strings.ToLower(sql[j:k]), k
	}
	for j < len(sql) && isQuerySpace(sql[j]) {
		j++
	}
	if alias == "" || j >= len(sql) || sql[j] != ')' {
		return "", i, true, fmt.Errorf("the :tenant mark at byte %d names no alias; write :tenant(d) for the alias d of a @tenantScoped table the query reads", i-len("tenant")-1)
	}
	return alias, j + 1, true, nil
}

// tenantRead describes a @tenantScoped table or a projection view over one,
// keyed by the SQL table or view name a query reads it by.
type tenantRead struct {
	Table       string
	SourceTable string
	SourceKey   string
	SourceRef   string
	ViewKey     string
	Through     string
}

// tenantReadsOf collects every @tenantScoped table of schema and every
// projection view that reads a @tenantScoped table, keyed by SQL name.
func tenantReadsOf(schema *ir.Schema, tables []TableModel) map[string]tenantRead {
	out := map[string]tenantRead{}
	tableTypes := map[string]string{}
	for _, t := range tables {
		tableTypes[t.Type] = t.Name
		if td := schema.Types[t.Type]; td != nil && td.TenantScoped {
			out[t.Name] = tenantRead{Table: t.Type}
		}
	}
	if len(out) == 0 {
		return out
	}
	viewed := map[string]bool{}
	for _, td := range schema.Projections() {
		def := td.Projection
		if def == nil {
			continue
		}
		source := schema.Types[def.Source]
		if source != nil && source.TenantScoped {
			if keyField, ofSource := ViewKeyOfSource(schema, td); ofSource && keyField != "" {
				sourceTable := TableName(source)
				viewed[def.Name] = true
				out[def.Name] = tenantRead{
					Table:       td.Name,
					SourceTable: sourceTable,
					SourceKey:   KeyColumnOf(source),
					SourceRef:   viewTableRef(def, source),
					ViewKey:     codegen.ToSnakeCase(keyField),
				}
				continue
			}
		}
		if viewed[def.Name] {
			continue
		}
		for _, typ := range append([]string{def.Source}, joinTypes(def)...) {
			if read, ok := out[tableTypes[typ]]; ok && read.ViewKey == "" && read.Through == "" {
				out[def.Name] = tenantRead{Through: tableTypes[typ]}
				break
			}
		}
	}
	return out
}

// tenantMarksOf resolves scan's :tenant marks against the query's references
// to reads, and lists the @tenantScoped references no mark holds.
func tenantMarksOf(scan QueryScan, reads map[string]tenantRead) ([]QueryTenantMark, []string, error) {
	aliases := map[string]tenantRead{}
	for _, ref := range scan.TableRefs {
		if read, ok := reads[ref.Name]; ok {
			aliases[ref.Alias] = read
		}
	}
	var marks []QueryTenantMark
	marked := map[string]bool{}
	for _, use := range scan.Tenant {
		read, ok := aliases[use.Alias]
		if !ok {
			return nil, nil, fmt.Errorf(":tenant(%s) names %s, which is no alias of a @tenantScoped table the query reads in a FROM or a JOIN", use.Alias, use.Alias)
		}
		if read.Through != "" {
			return nil, nil, fmt.Errorf(":tenant(%s) names a view that reads the @tenantScoped table %s without its source key or through a join, which no mark holds; read %s itself and mark it", use.Alias, read.Through, read.Through)
		}
		mark := QueryTenantMark{Alias: use.Alias, Table: read.Table}
		if read.ViewKey == "" {
			mark.Column = QuoteIdentifier(use.Alias) + `."` + ir.TenantIDColumn + `"`
		} else {
			mark.Column = QuoteIdentifier(read.SourceTable) + `."` + ir.TenantIDColumn + `"`
			mark.Probe = QuoteIdentifier(use.Alias) + "." + QuoteIdentifier(read.ViewKey) +
				" IN (SELECT " + Qualify(read.SourceTable, read.SourceKey) + " FROM " + read.SourceRef + "%s)"
		}
		marks = append(marks, mark)
		marked[use.Alias] = true
	}
	var unmarked []string
	for _, ref := range scan.TableRefs {
		read, ok := reads[ref.Name]
		if !ok || marked[ref.Alias] {
			continue
		}
		what := ref.Name
		if ref.Alias != ref.Name {
			what += " (as " + ref.Alias + ")"
		}
		if read.Through != "" {
			what += ", a view of the @tenantScoped table " + read.Through + " no mark can hold"
		}
		unmarked = append(unmarked, what)
	}
	return marks, unmarked, nil
}
