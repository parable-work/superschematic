package sqlmigrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// model resolves the schema as sqlgen does for Postgres and stores each
// table in SQLite's types, with its defaults in SQLite's forms. A unique
// constraint keeps the name Postgres gives it and becomes a unique index of
// that name. A @searchField's search_text column keeps its expression,
// with each field quoted as SQLite quotes it, and gets an FTS5 trigram
// virtual table (<table_name>_search_fts) with sync triggers in place of
// Postgres's pg_trgm GIN index (D62, #642). SQLite keeps no
// comments, so the model has none. A table's @enqueueOnChange (D80) is a
// trigger per write, which holds its insert. An @optimistic table's bump,
// which a table whose fields are behaviors takes (D103), is an AFTER UPDATE
// trigger that gives the row it updated the next version, as Postgres's
// BEFORE UPDATE trigger does (sqliteBumpTrigger). A @stateMachine's guard
// (D118) is one trigger whose WHEN is the machine's rule and whose body
// fails the write, and a @fenced counter's (D119) is one of the same form.
// A @versioned table's history is a table its row triggers fill (D189,
// sqlite_history.go). The model refuses what SQLite has no form of (D27),
// naming the feature: a history's retention, pins and partitions,
// projections, GIN and GIST indexes, and types it has no storage for.
func (sqliteDialect) model(schema *ir.Schema, opts sqlgen.Options) (*Model, error) {
	m := &Model{Version: ModelVersion, Dialect: SQLite, Service: opts.SchemaName}
	out, err := sqlgen.Generate(schema, opts)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return m, nil
	}
	// A cascade a published service writes on a table it borrows reads the
	// table's own audience columns, which the service's output leaves out
	// (#1325).
	resolved := out.AudienceTriggers
	out = out.Owned(schema)
	types := map[string]string{} // table name -> type name
	searchIndex := ""
	for i := range out.Tables {
		types[out.Tables[i].Name] = out.Tables[i].OriginalName
		if out.Tables[i].OriginalName == ir.SearchIndexTypeName {
			// The search index's words and audience have GIN indexes on
			// Postgres; on SQLite its words are its FTS5 table, and its
			// audience a JSON array a search reads with json_each (D186).
			searchIndex = out.Tables[i].Name
			out.Tables[i].Indexes = slices.DeleteFunc(out.Tables[i].Indexes, func(idx sqlgen.Index) bool { return idx.Type == "GIN" })
		}
		if td := schema.Types[out.Tables[i].OriginalName]; td != nil && td.BehaviorTable != nil {
			// A behavior's sub-table's GIN index is Postgres's JSONB
			// containment's (Comments' blocks, #713); on SQLite a read
			// scans the table.
			out.Tables[i].Indexes = slices.DeleteFunc(out.Tables[i].Indexes, func(idx sqlgen.Index) bool { return idx.Type == "GIN" })
		}
		// A vector index is pgvector's; on SQLite a vector is the JSON text
		// of its numbers, which nearest scans (#662).
		out.Tables[i].Indexes = slices.DeleteFunc(out.Tables[i].Indexes, func(idx sqlgen.Index) bool {
			return idx.Type == "HNSW" || idx.Type == "IVFFLAT"
		})
		if td := schema.Types[out.Tables[i].OriginalName]; td != nil && td.Audience != nil {
			// An @audience table's effective audience has a GIN index on
			// Postgres; on SQLite it is a JSON array a read takes apart
			// with json_each, which no index serves (D182).
			// Each level's resolved list has one too (#1324).
			effective := []string{sqlutil.QuoteIdentifier(codegen.ToSnakeCase(ir.EffectiveAudienceField))}
			for _, level := range td.Audience.Levels {
				effective = append(effective, sqlutil.QuoteIdentifier(codegen.ToSnakeCase(ir.EffectiveField(level))))
			}
			out.Tables[i].Indexes = slices.DeleteFunc(out.Tables[i].Indexes, func(idx sqlgen.Index) bool {
				return idx.Type == "GIN" && len(idx.Columns) == 1 && slices.Contains(effective, idx.Columns[0])
			})
		}
	}
	if err := sqliteRefusals(out, types); err != nil {
		return nil, err
	}

	ns := newPGNamespace()
	var errs []error
	type searchTextTable struct {
		name, origin string
	}
	var searchTextTables []searchTextTable
	isKey := func(table, column string) bool {
		return slices.ContainsFunc(out.Tables, func(t sqlgen.Table) bool {
			return t.Name == table && slices.ContainsFunc(t.Columns, func(c sqlgen.Column) bool { return c.Name == column && c.IsPrimaryKey })
		})
	}
	for i := range out.Tables {
		table, err := entityTable(&out.Tables[i], ns)
		if err != nil {
			return nil, err
		}
		if fields := out.Tables[i].SearchFields; len(fields) > 0 {
			table.Indexes = slices.DeleteFunc(table.Indexes, func(idx *Index) bool {
				return idx.Name == sqlgen.SearchIndexName(table.Name)
			})
			// SQLite's keywords are not Postgres's, so every field is quoted.
			columnNamed(table, sqlgen.SearchTextColumn).Generated = sqlgen.SearchTextExprQuoted(fields, qs)
			searchTextTables = append(searchTextTables, searchTextTable{name: table.Name, origin: out.Tables[i].OriginalName})
		}
		table.Queue = queueKeyOf(schema, &out.Tables[i])
		errs = append(errs, sqliteTable(table))
		m.Triggers = append(m.Triggers, sqliteSetNullTriggers(table, isKey)...)
		m.Tables = append(m.Tables, table)
	}
	for _, jt := range out.JoinTables {
		table := joinTable(jt, types[jt.LeftTable], ns)
		errs = append(errs, sqliteTable(table))
		m.Triggers = append(m.Triggers, sqliteSetNullTriggers(table, isKey)...)
		m.Tables = append(m.Tables, table)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	// A @versioned table's history and the triggers that keep it (D189).
	for _, h := range out.HistoryTables {
		var source *Table
		for _, t := range m.Tables {
			if t.Name == h.SourceTableName {
				source = t
			}
		}
		if source == nil {
			return nil, fmt.Errorf("sqlmigrate: the history %s has no table %s", h.Name, h.SourceTableName)
		}
		source.History = h.Name
		source.HistoryExclude = append([]string(nil), h.ExcludedColumns...)
		history, err := sqliteHistoryTable(h, types[h.SourceTableName], ns)
		if err != nil {
			return nil, err
		}
		m.Tables = append(m.Tables, history)
		m.Triggers = append(m.Triggers, sqliteHistoryTriggers(h, source)...)
	}
	for _, o := range out.OptimisticTables {
		m.Triggers = append(m.Triggers, &Trigger{Name: o.TriggerName, Table: o.TableName, Definition: sqliteBumpTrigger(o), Origin: types[o.TableName]})
	}
	for _, e := range out.EnqueueTriggers {
		when := e.WhenSQL()
		for i, t := range e.SQLiteTriggers(qs) {
			trigger := &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: e.Origin, When: when}
			// The first trigger is the insert's or the update's, which
			// backfill needs one of (D88).
			if i == 0 {
				if e.Backfill {
					trigger.Backfill = e.SQLiteBackfillSQL(qs)
				}
				if e.BackfillOnWhenChange {
					trigger.BackfillOnWhenChange = e.SQLiteBackfillSQL(qs)
				}
			}
			m.Triggers = append(m.Triggers, trigger)
		}
	}
	// A hearing table's change trigger (D103): one trigger per write, two
	// when its image is empty, with no backfill.
	for _, c := range out.ChangeTriggers {
		for _, t := range c.SQLiteTriggers(qs) {
			m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: c.Origin})
		}
	}
	// A relative recurrence's target trigger (#626): one update trigger.
	for _, c := range out.TargetChangeTriggers {
		t := c.SQLiteTrigger(qs)
		m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: c.Origin})
	}
	// A @stateMachine's guard (D118): one trigger, which holds the rule and
	// refuses a move the machine does not list.
	for _, g := range out.StateGuards {
		t := g.SQLiteTrigger(qs)
		m.Triggers = append(m.Triggers, &Trigger{
			Name:       t.Name,
			Table:      t.Table,
			Definition: t.Definition,
			Origin:     g.Origin,
			Refuses:    t.Refuses,
			StateGuard: modelStateGuard(g),
		})
	}
	// A @fenced counter (D119): one trigger, which holds the rule and
	// refuses an update that does not advance the fence.
	for _, f := range out.Fences {
		t := f.SQLiteTrigger(qs)
		m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: f.Origin, Refuses: t.Refuses})
	}
	// Cross-store erasure fence triggers on SQLite (#926).
	for _, ef := range out.ErasureFenceTriggers {
		for _, t := range ef.SQLiteTriggers(qs) {
			m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: ef.Origin, Refuses: t.Refuses})
		}
	}
	// An @audience table's insert and update triggers, which refuse an
	// audience they do not know and resolve the row's, and a parent's
	// cascade (D156, D182). The update's trigger resolves a table's rows
	// once when it is created on one that holds rows.
	for _, a := range out.AudienceTriggers {
		for _, t := range a.SQLiteTriggers(qs) {
			trigger := &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: a.Origin, Refuses: t.Refuses, Audience: modelAudience(a)}
			if strings.HasSuffix(t.Name, "_update") {
				trigger.Backfill = a.SQLiteBackfillSQL(qs)
				trigger.BackfillNote = fmt.Sprintf("Backfilling %s resolves the audience of every row of %s.", t.Name, a.Table)
			}
			m.Triggers = append(m.Triggers, trigger)
		}
	}
	for _, c := range out.AudienceCascades {
		t, err := c.SQLiteTrigger(resolved, qs)
		if err != nil {
			return nil, err
		}
		m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: c.Origin})
	}
	// Team membership triggers (#809): insert/update member validation
	// (Refuses: true) on @teamMembers, and delete cleanup on User and @team.
	for _, c := range out.TeamMemberChecks {
		for _, t := range c.SQLiteTriggers(qs) {
			m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: c.Origin, Refuses: t.Refuses})
		}
	}
	for _, c := range out.TeamMemberClears {
		t := c.SQLiteTrigger(qs)
		m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: c.Origin})
	}
	// The guards on the teams an issuer's directory keeps (#1323).
	for _, g := range out.DirectoryGuards {
		for _, t := range g.SQLiteTriggers(qs) {
			m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: g.Origin, Refuses: t.Refuses})
		}
	}
	for _, imm := range out.AuditImmutabilities {
		for _, t := range imm.SQLiteTriggers(qs) {
			m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: imm.Origin, Refuses: t.Refuses})
		}
	}
	// Search's row triggers (D155, D186): each @searchable table's after
	// each write, which delete its index row with it, copy its audience and
	// enqueue it, and its sub-tables', which enqueue the row they belong to.
	for _, s := range out.SearchTriggers {
		for _, t := range s.SQLiteTriggers(qs) {
			m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: s.Origin})
		}
	}
	for _, c := range out.SearchChildTriggers {
		for _, t := range c.SQLiteTriggers(qs) {
			m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: c.Origin})
		}
	}
	// References' and attachments' row triggers (D154, D182): a target's
	// clear and a file's release.
	for _, c := range out.ReferencesClears {
		t := c.SQLiteTrigger(qs)
		m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: c.Origin})
	}
	for _, r := range out.AttachmentsReleases {
		t := r.SQLiteTrigger(qs)
		m.Triggers = append(m.Triggers, &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: r.Origin})
	}

	// The triggers that keep the references a table's documents hold
	// (#1348). The update's holds the backfill, as an audience's does.
	for _, d := range out.ReferencesDocuments {
		for _, t := range d.SQLiteTriggers(qs) {
			trigger := &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: d.Origin}
			if strings.HasSuffix(t.Name, "_update") {
				trigger.Backfill = d.SQLiteBackfillSQL(qs)
				trigger.BackfillNote = fmt.Sprintf("Backfilling %s reads the documents of every row of %s.", t.Name, d.Table)
				trigger.When, trigger.BackfillOnWhenChange = d.Reads(), trigger.Backfill
				trigger.StaleOnWhenChange = d.SQLiteStaleSQL(qs)
				trigger.Cleanup, trigger.CleanupTable = d.SQLiteCleanupSQL(qs), d.Sub
			}
			m.Triggers = append(m.Triggers, trigger)
		}
	}

	// The triggers that keep whom a table's documents mention (#1348).
	for _, d := range out.MentionsTriggers {
		for _, t := range d.SQLiteTriggers(qs) {
			trigger := &Trigger{Name: t.Name, Table: t.Table, Definition: t.Definition, Origin: d.Origin}
			if strings.HasSuffix(t.Name, "_update") {
				trigger.Backfill = d.SQLiteBackfillSQL(qs)
				trigger.BackfillNote = fmt.Sprintf("Backfilling %s reads the documents of every row of %s; nobody is told of a mention that is there already.", t.Name, d.Table)
				trigger.When, trigger.BackfillOnWhenChange = d.Reads(), trigger.Backfill
				trigger.StaleOnWhenChange = d.SQLiteStaleSQL(qs)
				trigger.Cleanup, trigger.CleanupTable = d.SQLiteCleanupSQL(qs), d.Sub
			}
			m.Triggers = append(m.Triggers, trigger)
		}
	}

	graphs, err := modelGraphs(schema, m)
	if err != nil {
		return nil, err
	}
	m.Graphs = graphs
	pieces, err := sqlutil.OrderRawSQL(schema, string(SQLite))
	if err != nil {
		return nil, err
	}
	m.RawSQL = modelRawSQL(pieces, m.Tables)
	if searchIndex != "" {
		fts := searchFTSPiece(searchIndex, schema.SearchConfig() == ir.SearchFoldedConfig)
		fts.Reads = resolveRawSQLReads(fts.Statements, nil, m.Tables)
		m.RawSQL = append(m.RawSQL, fts)
	}
	slices.SortFunc(searchTextTables, func(a, b searchTextTable) int {
		return strings.Compare(a.name, b.name)
	})
	for _, st := range searchTextTables {
		fts := searchTextFTSPiece(st.name, st.origin)
		fts.Reads = resolveRawSQLReads(fts.Statements, nil, m.Tables)
		m.RawSQL = append(m.RawSQL, fts)
	}
	for _, s := range out.RoleSeeds {
		m.Roles = append(m.Roles, modelRole(s, s.SQLiteInsertSQL(qs), s.SQLiteUpdateSQL(qs)))
	}
	for _, s := range out.SeedRows {
		m.Rows = append(m.Rows, &SeedRow{Table: s.Table, Key: s.Key, Origin: s.Origin, Insert: s.SQLiteInsertSQL(qs)})
	}
	m.Enums = modelEnums(schema, opts.Dependencies, out, SQLite)
	m.sort()
	return m, nil
}

// searchFTSPiece is the search index's words on SQLite (D186): its FTS5
// table and the triggers on the index table that keep it, which the model
// carries as a piece of SQL of its own, named after the FTS5 table, after every object, since it has
// no form of a virtual table: a file that holds them reads back as having
// run it, and a plan to a schema that adds the index runs it. Its down
// drops them. A table made @searchable with rows needs reindexSearch once,
// as on Postgres. fold removes diacritics (#740).
func searchFTSPiece(index string, fold bool) *RawSQL {
	up, down := sqlgen.SearchFTS(index, qs, fold)
	return &RawSQL{ID: sqlutil.SearchFTSTable(index), Origin: ir.SearchIndexTypeName, Position: ir.RawSQLAfterIndexes, Statements: up, Down: down, Checksum: sqlutil.StatementsChecksum(up)}
}

// searchTextFTSPiece is a @searchField table's FTS5 trigram index on SQLite
// (D62, #642): its external-content FTS5 virtual table, the triggers on the
// table that keep it in sync, and an initial rebuild statement.
func searchTextFTSPiece(table, origin string) *RawSQL {
	up, down := sqlgen.SearchTextFTS(table, qs)
	return &RawSQL{
		ID:         sqlutil.SearchTextFTSTable(table),
		Origin:     origin,
		Position:   ir.RawSQLAfterIndexes,
		Statements: up,
		Down:       down,
		Checksum:   sqlutil.StatementsChecksum(up),
	}
}

// sqliteRefusals lists the features of a schema the SQLite dialect does
// not support, each naming the schema element that uses it.
func sqliteRefusals(out *sqlgen.DDLOutput, types map[string]string) error {
	var errs []error
	refuse := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("sqlmigrate: "+format+", which the sqlite dialect does not support", args...))
	}
	for _, t := range out.Tables {
		for _, idx := range t.Indexes {
			if idx.Type != "BTREE" {
				refuse("the index %s of %s is a %s index", idx.Name, t.OriginalName, idx.Type)
			}
			var opclasses []string
			for _, key := range idx.KeyList() {
				if key.Opclass != "" && !slices.Contains(opclasses, key.Opclass) {
					opclasses = append(opclasses, key.Opclass)
					refuse("the index %s of %s names the operator class %s", idx.Name, t.OriginalName, key.Opclass)
				}
				if key.Expression == "" {
					continue
				}
				expression, err := sqlutil.ParseIndexExpression(key.Expression)
				if err != nil {
					errs = append(errs, fmt.Errorf("sqlmigrate: the index %s of %s is over %s, which %w", idx.Name, t.OriginalName, key.Expression, err))
				} else if why := expression.SQLiteRefusal(); why != "" {
					errs = append(errs, fmt.Errorf("sqlmigrate: the sqlite dialect takes no index over %s, as the index %s of %s is: it %s", key.Expression, idx.Name, t.OriginalName, why))
				}
			}
			if len(idx.Include) > 0 {
				refuse("the index %s of %s keeps columns beside its keys (include)", idx.Name, t.OriginalName)
			}
			if idx.NullsNotDistinct {
				refuse("the index %s of %s makes nulls collide (nullsNotDistinct)", idx.Name, t.OriginalName)
			}
		}
		for _, check := range t.Checks {
			// SQLite keeps fifteen digits of a decimal.
			if row := check.Spec.Row; row != nil && len(row.Decimals()) > 0 {
				refuse("the @check %s of %s compares decimals (%s)", row.Name, t.OriginalName, strings.Join(row.Decimals(), ", "))
			}
		}
	}
	for _, h := range out.HistoryTables {
		sqliteHistoryRefusals(h, types[h.SourceTableName], refuse)
	}
	for _, view := range out.Projections {
		refuse("%s is a projection (%s.%s)", view.TypeName, view.Pool, view.Name)
	}
	return errors.Join(errs...)
}

// sqliteBumpTrigger is an @optimistic table's version bump on SQLite, whose
// triggers cannot set NEW: after an update that leaves _version as it was,
// it sets the row's _version to the next one, so a write fenced on the
// version a read saw changes no row once another write has moved it. An
// update that sets _version itself keeps what it set, and the trigger's
// own update, which moves it, does not fire it again.
func sqliteBumpTrigger(o sqlgen.OptimisticTable) string {
	table := qs(o.TableName)
	return "CREATE TRIGGER " + qs(o.TriggerName) + " AFTER UPDATE ON " + table +
		" FOR EACH ROW WHEN NEW._version = OLD._version BEGIN UPDATE " + table +
		" SET _version = OLD._version + 1 WHERE rowid = NEW.rowid; END"
}

// sqliteTable stores a table the Postgres model built in SQLite's types and
// default forms, and records what a column that holds JSON holds, with a
// list's element. It refuses a column whose type SQLite has no storage for.
//
// SQLite has no vector type (#662): a vector(n) or halfvec(n) column is
// TEXT that holds the JSON array of its numbers, [0.5,-1,2], the vector's
// JSON form and pgvector's text form alike, and a CHECK holds it to its n
// numbers, as vector(n) holds a Postgres column; a list of vectors is the
// JSON array of them. halfvec's half precision is pgvector's storage
// choice, so on SQLite it is a vector as any other.
func sqliteTable(t *Table) error {
	t.Comment = ""
	// SQLite has no native Row-Level Security.
	t.RLS = false
	t.ForceRLS = false
	t.Policies = nil
	var errs []error
	for _, col := range t.Columns {
		pg := col.Type
		if sqlutil.IsVectorType(pg) || sqlutil.IsVectorArrayType(pg) {
			def, err := sqliteDefault(col.Default, pg)
			if err != nil {
				errs = append(errs, fmt.Errorf("sqlmigrate: column %s.%s%s: %w", t.Name, col.Name, originNote(col), err))
				continue
			}
			col.Type, col.Default, col.Holds, col.Element = sqliteText, def, holdsList, sqliteReal
			if sqlutil.IsVectorArrayType(pg) {
				col.Element = elementJSON
				continue
			}
			n := sqlutil.VectorDimensions(pg)
			t.Checks = append(t.Checks, &Check{Name: sqlutil.CheckName(t.Name, col.Name), Column: col.Name, ListMin: &n, ListMax: &n})
			continue
		}
		sqlite, err := sqliteType(pg)
		if err != nil {
			errs = append(errs, fmt.Errorf("sqlmigrate: column %s.%s%s is %s, which the sqlite dialect has no storage for",
				t.Name, col.Name, originNote(col), pg))
			continue
		}
		def, err := sqliteDefault(col.Default, pg)
		if err != nil {
			errs = append(errs, fmt.Errorf("sqlmigrate: column %s.%s%s: %w", t.Name, col.Name, originNote(col), err))
			continue
		}
		col.Type, col.Default, col.Holds, col.Element = sqlite, def, sqliteHolds(pg), sqliteElement(pg)
	}
	// A descending key ends with the rows that have no value by itself, and
	// SQLite takes no NULLS LAST in an index.
	for _, idx := range t.Indexes {
		for i := range idx.Keys {
			idx.Keys[i].NullsLast = false
		}
	}
	// Drop Postgres-only check predicates (patterns and enum-list membership)
	// and any check left empty after dropping them.
	if len(t.Checks) > 0 {
		kept := t.Checks[:0]
		for _, ck := range t.Checks {
			ck.Pattern = ""
			ck.ElementsIn = nil
			if ck.spec().SQLiteExpression(qs) != "" {
				kept = append(kept, ck)
			}
		}
		if len(kept) == 0 {
			t.Checks = nil
		} else {
			t.Checks = kept
		}
	}
	return errors.Join(errs...)
}

// sqliteSetNullName is the name of the trigger that empties the column of
// table that a link holds, once the row it names is gone.
func sqliteSetNullName(table, column string) string {
	return "trg_" + table + "_" + column + "_set_null"
}

// sqliteSetNullTrigger is that trigger, called name, for the foreign key fk of
// table. The link's own column is the last of the key, after its pairs.
func sqliteSetNullTrigger(name, table string, fk *ForeignKey) *Trigger {
	same := make([]string, len(fk.Columns))
	for i, own := range fk.Columns {
		same[i] = qs(own) + " = OLD." + qs(fk.RefColumns[i])
	}
	return &Trigger{
		Name:  name,
		Table: fk.RefTable,
		Definition: fmt.Sprintf("CREATE TRIGGER %s AFTER DELETE ON %s FOR EACH ROW\nBEGIN\n  UPDATE %s SET %s = NULL\n    WHERE %s;\nEND",
			qs(name), qs(fk.RefTable), qs(table), qs(fk.Columns[len(fk.Columns)-1]), strings.Join(same, " AND ")),
	}
}

// sqliteSetNullTriggers rewrites each foreign key of several columns that is
// ON DELETE SET NULL, which on SQLite empties every column of the key, where
// Postgres empties the ones it is given (ON DELETE SET NULL (<col>)).
//
// One over the tenant and the reference becomes a single-column SET NULL
// foreign key plus BEFORE INSERT and BEFORE UPDATE triggers that enforce
// same-tenant integrity (#923). One that holds a link's pairs too (within), or
// names a row by a value that each tenant may have once and not by its key,
// keeps its columns and takes no action, and a trigger empties the reference
// once the row it names is gone, in the same statement, at whose end SQLite
// checks the key. isKey says whether a column is the key of a table.
func sqliteSetNullTriggers(t *Table, isKey func(table, column string) bool) []*Trigger {
	var out []*Trigger
	for _, fk := range t.ForeignKeys {
		fk.Deferrable = false
		if fk.OnDelete == "SET NULL" && len(fk.Columns) > 1 && len(fk.SetNullColumns) == 1 &&
			(len(fk.Columns) > 2 || fk.Columns[0] != ir.TenantIDColumn || !isKey(fk.RefTable, fk.RefColumns[1])) {
			trigger := sqliteSetNullTrigger(sqliteSetNullName(t.Name, fk.SetNullColumns[0]), t.Name, fk)
			trigger.Origin = t.Origin
			fk.OnDelete, fk.SetNullColumns = "NO ACTION", nil
			out = append(out, trigger)
			continue
		}
		if fk.OnDelete == "SET NULL" &&
			len(fk.Columns) == 2 && fk.Columns[0] == ir.TenantIDColumn &&
			len(fk.RefColumns) == 2 && fk.RefColumns[0] == ir.TenantIDColumn {
			col := fk.Columns[1]
			refCol := fk.RefColumns[1]
			fk.Columns = []string{col}
			fk.RefColumns = []string{refCol}
			fk.SetNullColumns = nil

			qTable := qs(t.Name)
			qCol := qs(col)
			qRef := qs(fk.RefTable)
			qRefCol := qs(refCol)
			qTenant := qs(ir.TenantIDColumn)
			body := fmt.Sprintf(
				"  SELECT RAISE(ABORT, 'cross-tenant foreign key violation')\n    WHERE NEW.%s IS NOT NULL\n      AND NOT EXISTS (SELECT 1 FROM %s WHERE %s.%s = NEW.%s AND %s.%s = NEW.%s);\n",
				qCol, qRef, qRef, qRefCol, qCol, qRef, qTenant, qTenant,
			)
			for _, ev := range []struct{ suffix, timing string }{
				{"insert", "BEFORE INSERT"},
				{"update", "BEFORE UPDATE"},
			} {
				name := fmt.Sprintf("trg_%s_%s_same_tenant_%s", t.Name, col, ev.suffix)
				def := fmt.Sprintf("CREATE TRIGGER %s %s ON %s FOR EACH ROW\nBEGIN\n%sEND",
					qs(name), ev.timing, qTable, body)
				out = append(out, &Trigger{
					Name:       name,
					Table:      t.Name,
					Definition: def,
					Origin:     t.Origin,
					Refuses:    true,
				})
			}
			continue
		}
		fk.SetNullColumns = nil
	}
	return out
}
