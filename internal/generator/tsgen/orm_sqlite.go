package tsgen

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/ormdef"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The repositories of a DB schema on SQLite and D1 in TypeScript (D182):
// orm-sqlite.ts, which package.json exports as "./orm/sqlite", holds each
// table as data again, its statements in SQLite's words as sqlutil writes
// them for the Rust repositories on SQLite (sqlutil.SQLiteTableStatementsOf,
// D116), and createOrm(db), which the HTTP runtime's sqliteOrm runs over a
// SqlDatabase: a D1 binding in a Worker, or openSqlite's file under Bun. It
// imports the row and repository types from ./orm, as types alone, and the
// runtime from its ./d1 entry, so a Worker bundles it without pg. A
// database that lists sqlite and not postgres gets an orm.ts of types alone.

// ORMSQLiteFile is the file of a types package that holds its repositories
// on SQLite, and ORMSQLiteEntry the entry that exports it.
const (
	ORMSQLiteFile  = "orm-sqlite.ts"
	ORMSQLiteEntry = "/orm/sqlite"
)

// ORMSQLite is what orm-sqlite.ts writes.
type ORMSQLite struct {
	// Clauses are sqlutil.SQLiteClauses by name, and JSONClauses
	// sqlutil.SQLiteJSONClauses: the conditions of a Generic.JSON column's
	// filter, which compare the nodes json_tree reads of each value, as
	// Postgres's JSONB compares its values (D116).
	Clauses     []sqlutil.NamedStatement
	JSONClauses []sqlutil.NamedStatement
	// Tables are the tables on SQLite: each ORMTable with its statements,
	// unique keys and columns as SQLite holds them.
	Tables []ORMTable
	// Queries are the declared queries that run on SQLite, with SQLite
	// positional statements and jsonText row codecs.
	Queries []ORMQuery
	// LeftOut are the tables the SQLite repositories do not hold yet, each
	// with why (sqlutil.SQLiteTableRefusal); orm-sqlite.ts names them.
	LeftOut []ORMRefusal
}

// ORMRefusal is a table left out of orm-sqlite.ts, and why.
type ORMRefusal struct {
	Type   string
	Reason string
}

// sqliteORMTable is table as orm-sqlite.ts writes it, from t, its model:
// its statements, merge plan (sqlutil.SQLiteMergePlanOf, D147) and unique
// keys in SQLite's words, its JSON columns read as the text SQLite holds
// them in, its audience compared through json_each, and no history actor,
// which SQLite has no form of. The reason is SQLite's refusal of the table,
// "" for none; err is a build-time refusal of the table's SQLite merge plan
// (e.g. a merge that deletes rows of a @versioned table).
func sqliteORMTable(schema *ir.Schema, models []sqlutil.TableModel, t *sqlutil.TableModel, tables []ORMTable, table ORMTable) (ORMTable, string, error) {
	if reason := sqlutil.SQLiteTableRefusal(t); reason != "" {
		return ORMTable{}, reason, nil
	}
	out := table
	out.SQLite = true
	out.Merge, out.HistoryActor = nil, false
	out.TableOrder = t.SQLiteTableOrderSQL()
	if table.History != nil {
		history := *table.History
		history.KeySQLType = ""
		history.PruneFunction = ""
		out.History = &history
	}
	if td := schema.Types[t.Type]; td != nil && td.Mergeable {
		plan, err := sqlutil.SQLiteMergePlanOf(schema, models, t.Type)
		if err != nil {
			return ORMTable{}, "", err
		}
		out.Merge = ormMergeOf(plan, tables)
	}
	statements := map[string]string{}
	for _, st := range sqlutil.SQLiteTableStatementsOf(t).AllStatements() {
		statements[st.Name] = st.SQL
	}
	out.Statements = nil
	for _, st := range table.Statements {
		// nearest on SQLite scans the rows, each with its vector's JSON
		// text, which the repository orders by the distance it computes
		// (#662).
		if slices.Contains(tenantStatements, st.Name) && statements[st.Name] == "" {
			continue
		}
		out.Statements = append(out.Statements, sqlutil.NamedStatement{Name: st.Name, SQL: statements[st.Name]})
	}
	out.UniqueKeys = nil
	for _, k := range t.UniqueKeys {
		k = k.SQLite()
		out.UniqueKeys = append(out.UniqueKeys, ORMUniqueKey{Name: k.Name, Fields: k.Fields, Conflict: k.Conflict, Keep: k.Keep, Rows: k.Rows, Held: k.Held, Expression: k.Expression, Batch: k.Batch()})
	}
	out.Columns = make([]ORMColumn, len(table.Columns))
	for i, c := range table.Columns {
		// SQLite holds every JSON value as its text (D116).
		if c.JSON {
			c.JSON, c.JSONText = false, true
		}
		// A vector is the JSON text of its numbers on SQLite (#662), which
		// is pgvector's text form too, so a vector's codec reads and writes
		// it as it does on Postgres; a list of vectors is a JSON array of
		// them, JSON text, not a list of vector texts.
		if c.Vector && c.List {
			c.Vector, c.List, c.JSONText = false, false, true
		}
		out.Columns[i] = c
	}
	if table.Audience != nil {
		audience := *table.Audience
		audience.Probe = ""
		// resolveAudience runs the statement in SQLite's words (#734).
		audience.Resolve, audience.SQLiteResolve = audience.SQLiteResolve, ""
		out.Audience = &audience
	}
	if table.Teams != "" {
		teams, err := sqlutil.SQLiteTeamsSQL(*t)
		if err != nil {
			return ORMTable{}, err.Error(), nil
		}
		out.Teams = teams
	}
	if table.Searchable != "" {
		body, err := sqlutil.SearchBody(schema.Types[t.Type], t, true)
		if err != nil {
			return ORMTable{}, "", err
		}
		searchable, err := sqliteSearchable(table.Searchable, body)
		if err != nil {
			return ORMTable{}, err.Error(), nil
		}
		out.Searchable = searchable
	}
	return out, "", nil
}

// sqliteSearchable is a @searchable table's definition on SQLite (D186):
// Postgres's, its words the FTS5 table beside the index in place of the
// weighed document, and its key's type SQLite's. body is its Body there.
func sqliteSearchable(postgres string, body []string) (string, error) {
	var s ormdef.Searchable
	if err := json.Unmarshal([]byte(postgres), &s); err != nil {
		return "", fmt.Errorf("its search definition does not read: %v", err)
	}
	out := s.SQLite(body, ormdef.TypeScript)
	// TypeScript has always emitted the FTS5 members before the source columns.
	data, err := json.Marshal(struct {
		ormdef.SearchIndex
		ormdef.SQLiteIndex
		ormdef.SearchColumns
		ormdef.SearchTenant
	}{out.SearchIndex, out.SQLiteIndex, out.SearchColumns, out.SearchTenant})
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// AudienceContains and AudiencePlaceholder are the formats of an
// @audience table's condition on SQLite (sqlutil.SQLiteAudienceContains),
// which orm-sqlite.ts writes into its audience.
func (ORMTable) AudienceContains() string    { return sqlutil.SQLiteAudienceContains }
func (ORMTable) AudiencePlaceholder() string { return sqlutil.SQLiteAudiencePlaceholder }

// SQLiteRuntimeTypes are the types orm-sqlite.ts imports from the HTTP
// runtime's ./d1 entry, sorted.
func (o *ORMInfo) SQLiteRuntimeTypes() []string {
	if o.Rules != nil {
		return []string{"OrmDefinition", "OrmOptions", "RulesLayout", "SqlDatabase", "TableDefinition"}
	}
	return []string{"OrmDefinition", "OrmOptions", "SqlDatabase", "TableDefinition"}
}

// sqliteORMQueries adapts schema's declared queries for orm-sqlite.ts: keeps
// those that run on SQLite, uses their SQLite positional statements, and
// switches JSON row fields to jsonText.
func sqliteORMQueries(queries []ORMQuery) []ORMQuery {
	var out []ORMQuery
	for _, q := range queries {
		if !q.RunsSQLite {
			continue
		}
		sq := q
		sq.SQLite = true
		sq.Text = q.SQLiteText
		sq.Row = make([]ORMColumn, len(q.Row))
		for i, c := range q.Row {
			if c.JSON {
				c.JSON, c.JSONText = false, true
			}
			sq.Row[i] = c
		}
		if q.Page != nil {
			page := *q.Page
			page.First = q.Page.SQLiteFirst
			page.After = q.Page.SQLiteAfter
			if len(q.Page.Options) > 0 {
				page.Options = make([]ORMQueryPageOrder, len(q.Page.Options))
				for i, opt := range q.Page.Options {
					opt.First = opt.SQLiteFirst
					opt.After = opt.SQLiteAfter
					page.Options[i] = opt
				}
			}
			sq.Page = &page
		}
		out = append(out, sq)
	}
	return out
}

// LeftOutNames are the tables orm-sqlite.ts leaves out, joined.
func (s *ORMSQLite) LeftOutNames() string {
	names := make([]string, len(s.LeftOut))
	for i, r := range s.LeftOut {
		names[i] = r.Type
	}
	return strings.Join(names, ", ")
}
