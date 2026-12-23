package sqlgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The references a table's documents hold (#1348). A table with both
// @references and a RichText field keeps the rows its documents link to,
// mention and hold in their blocks in its references sub-table, beside the
// ones an app adds, so a reader of a row finds the documents that name it
// as it finds any other holder (referencedBy).
//
// A trigger keeps them, after each insert and each update that sets a
// RichText column, so the references are the document's in the writer's own
// transaction whatever wrote it: a repository of any language, a
// Collaborative commit, a bulk write, a restore of a version. They are held
// under a role of their own, ir.RefDocumentRole, which no app's write takes
// or removes, so neither writes over the other.
//
// It keeps a reference only to a row that is there, of a table the
// declaration lists and, between two tenant-scoped tables, of the same
// tenant, and passes over any other in silence: a document may well name a
// row since gone. A row created later is found at the document's next
// write. A Collaborative document is written as people type, so a write
// that leaves its references as they were reads the document and writes no
// row.

// referencesDocumentSuffix ends the function's name, after the table; the
// trigger's is that name after trg_.
const referencesDocumentSuffix = "_references_document"

// ReferencesDocument is the trigger of one table whose documents'
// references are kept.
type ReferencesDocument struct {
	// Origin is the table's type.
	Origin string

	Table, QuotedTable string
	// Key is the table's key column, quoted.
	Key string

	FunctionName, TriggerName string

	// Refs is what the documents are read for.
	Refs sqlutil.DocumentRefs

	// Sub is the references sub-table, and Holder its columns.
	Sub    string
	Holder ReferencesHolder
	// Tenant is the table's tenant_id, quoted, when the table and the
	// sub-table carry one, else empty.
	Tenant string
}

// referencesDocumentOf is the trigger of holder's documents, nil for a
// table with none. targets are the types its declaration lists.
func referencesDocumentOf(holder *ir.TypeDef, h ReferencesHolder, sub *Table, targets []string, byType map[string]*Table) (*ReferencesDocument, error) {
	documents := holder.RichTextColumns()
	if len(documents) == 0 {
		return nil, nil
	}
	table := byType[holder.Name]
	if table == nil || table.PrimaryKey == "" {
		return nil, fmt.Errorf("sqlgen: @references on %s, which has no table with one key", holder.Name)
	}
	t := &ReferencesDocument{
		Origin:       holder.Name,
		Table:        table.Name,
		QuotedTable:  table.QuotedName,
		Key:          sqlutil.QuoteIdentifier(table.PrimaryKey),
		FunctionName: table.Name + referencesDocumentSuffix,
		TriggerName:  "trg_" + table.Name + referencesDocumentSuffix,
		Sub:          sub.Name,
		Holder:       h,
	}
	if table.TenantScoped && sub.TenantScoped {
		t.Tenant = tenantIDQuoted
	}
	if len(t.TriggerName) > sqlutil.PostgresIdentifierLimit {
		return nil, fmt.Errorf("sqlgen: @references on %s keeps its documents' references, and the trigger that does is %s, %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name (#1348)",
			holder.Name, t.TriggerName, len(t.TriggerName), sqlutil.PostgresIdentifierLimit)
	}
	listed := map[string]bool{}
	for _, name := range targets {
		target := byType[name]
		if target == nil || target.PrimaryKey == "" {
			return nil, fmt.Errorf("sqlgen: a reference may point at %s, which has no table with one key", name)
		}
		if listed[name] {
			continue
		}
		listed[name] = true
		var keyType string
		for _, c := range target.Columns {
			if c.Name == target.PrimaryKey {
				keyType = c.Type
			}
		}
		t.Refs.Targets = append(t.Refs.Targets, sqlutil.DocumentTarget{
			Type: name, Table: target.QuotedName, Key: sqlutil.QuoteIdentifier(target.PrimaryKey), KeyType: keyType, Tenant: target.TenantScoped,
		})
	}
	blocks := map[sqlutil.DocumentBlock]bool{}
	for _, document := range documents {
		column := ""
		for _, c := range table.Columns {
			if c.Origin == holder.Name+"."+document.Field.Name {
				column = c.QuotedName
			}
		}
		if column == "" {
			return nil, fmt.Errorf("sqlgen: table %s has no column of field %s", table.Name, document.Field.Name)
		}
		t.Refs.Columns = append(t.Refs.Columns, column)
		for _, ref := range document.Refs {
			block := sqlutil.DocumentBlock{Block: ref.Block, Attr: ref.Attr, Table: ref.Table}
			if listed[ref.Table] && !blocks[block] {
				blocks[block] = true
				t.Refs.Blocks = append(t.Refs.Blocks, block)
			}
		}
	}
	return t, nil
}

// Reads says what the trigger reads out of the documents. A plan that
// changes it reads the documents there are again.
func (t ReferencesDocument) Reads() string {
	var targets, blocks []string
	for _, target := range t.Refs.Targets {
		targets = append(targets, target.Type)
	}
	for _, b := range t.Refs.Blocks {
		blocks = append(blocks, b.Block+"."+b.Attr+" to "+b.Table)
	}
	return "document_references = " + sqlutil.QuoteLiteral(strings.Join(t.Refs.Columns, ",")+" of "+strings.Join(targets, ",")+" by "+strings.Join(blocks, ","))
}

// insertSQL inserts the references found selects, but those that are there.
func (t ReferencesDocument) insertSQL(found string) string {
	columns, values := []string{t.Holder.RowColumn, t.Holder.TargetTable, t.Holder.TargetKey, t.Holder.Role}, "holder, target, key, "+sqlutil.QuoteLiteral(ir.RefDocumentRole)
	if t.Tenant != "" {
		columns, values = append([]string{t.Tenant}, columns...), "tenant, "+values
	}
	// SQLite reads ON after a table as a join's, so the SELECT has a WHERE.
	return fmt.Sprintf("INSERT INTO %s (%s)\n  SELECT %s FROM %s WHERE true\n  ON CONFLICT DO NOTHING",
		t.Holder.QuotedTable, strings.Join(columns, ", "), values, found)
}

// Trigger is the row trigger that keeps a document's references.
func (t ReferencesDocument) Trigger() Trigger {
	return Trigger{Name: t.TriggerName, Timing: "AFTER INSERT OR UPDATE OF " + strings.Join(t.Refs.Columns, ", "), Table: t.Table, QuotedTable: t.QuotedTable, Function: t.FunctionName}
}

// FunctionSQL renders the trigger's function: the references the row's
// documents no longer hold deleted, and the new ones inserted.
func (t ReferencesDocument) FunctionSQL() string {
	body := fmt.Sprintf("BEGIN\n  -- The rows the documents of a row of %s point at (#1348), kept beside\n  -- the references an app adds, under a role of their own.\n", t.Origin) +
		"  WITH found AS MATERIALIZED (\n    " + t.Refs.PostgresSQL("", "NEW", t.Key, t.Tenant) + "\n  ), gone AS (\n" +
		fmt.Sprintf("    DELETE FROM %[1]s AS r WHERE r.%[2]s = NEW.%[3]s AND r.%[4]s = %[5]s\n      AND NOT EXISTS (SELECT 1 FROM found WHERE found.target = r.%[6]s AND found.key = r.%[7]s)\n  )\n",
			t.Holder.QuotedTable, t.Holder.RowColumn, t.Key, t.Holder.Role, sqlutil.QuoteLiteral(ir.RefDocumentRole), t.Holder.TargetTable, t.Holder.TargetKey) +
		"  " + t.insertSQL("found") + ";\n  RETURN NULL;\nEND;\n"
	tag := dollarQuote(body)
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS %s\n%s%s LANGUAGE plpgsql", sqlutil.QuoteIdentifier(t.FunctionName), tag, body, tag)
}

// BackfillSQL inserts the references of the documents there are, which a
// plan runs with the trigger's creation. It writes no row of the table
// itself, whose versions and history an update would add to.
func (t ReferencesDocument) BackfillSQL() string {
	return t.insertSQL("(\n    " + t.Refs.PostgresSQL(t.QuotedTable, "h", t.Key, t.Tenant) + "\n  ) AS found")
}

// StaleSQL deletes the references the trigger kept that the documents, as
// it reads them now, do not hold: of a document's column, a block or a
// table it no longer reads. A plan that changes what the trigger reads runs
// it before BackfillSQL, since a document may not be written again.
func (t ReferencesDocument) StaleSQL() string {
	return fmt.Sprintf("DELETE FROM %s AS r WHERE r.%s = %s AND NOT EXISTS (SELECT 1 FROM (\n    %s\n  ) AS found WHERE found.holder = r.%s AND found.target = r.%s AND found.key = r.%s)",
		t.Holder.QuotedTable, t.Holder.Role, sqlutil.QuoteLiteral(ir.RefDocumentRole), t.Refs.PostgresSQL(t.QuotedTable, "h", t.Key, t.Tenant), t.Holder.RowColumn, t.Holder.TargetTable, t.Holder.TargetKey)
}

// CleanupSQL deletes every reference the trigger kept, which a plan that
// drops it runs, since nothing else removes them.
func (t ReferencesDocument) CleanupSQL() string {
	return fmt.Sprintf("DELETE FROM %s WHERE %s = %s", t.Holder.QuotedTable, t.Holder.Role, sqlutil.QuoteLiteral(ir.RefDocumentRole))
}

// SQLiteTriggers renders the trigger on SQLite, one after an insert and one
// after an update that sets a document. SQLite has row triggers alone, so
// of the rows one statement inserts, a document that names a row inserted
// after it is found to at its next write.
func (t ReferencesDocument) SQLiteTriggers(quote func(string) string) []SQLiteTrigger {
	t = t.quotedBy(quote)
	found := "(\n    " + t.Refs.SQLiteSQL("", "NEW", t.Key, t.Tenant) + "\n  )"
	comment := fmt.Sprintf("  -- The rows the documents of a row of %s point at (#1348), kept beside\n  -- the references an app adds, under a role of their own.\n", t.Origin)
	insert := "  " + t.insertSQL(found) + ";\nEND"
	gone := fmt.Sprintf("  DELETE FROM %s WHERE %s = NEW.%s AND %s = %s\n    AND (%s, %s) NOT IN (SELECT target, key FROM %s);\n",
		t.Holder.QuotedTable, t.Holder.RowColumn, t.Key, t.Holder.Role, sqlutil.QuoteLiteral(ir.RefDocumentRole), t.Holder.TargetTable, t.Holder.TargetKey, found)
	trigger := func(event, on, body string) SQLiteTrigger {
		name := t.TriggerName + "_" + event
		return SQLiteTrigger{Name: name, Table: t.Table, Definition: fmt.Sprintf("CREATE TRIGGER %s AFTER %s ON %s FOR EACH ROW\nBEGIN\n", quote(name), on, quote(t.Table)) + comment + body}
	}
	return []SQLiteTrigger{
		trigger("insert", "INSERT", insert),
		trigger("update", "UPDATE OF "+strings.Join(t.Refs.Columns, ", "), gone+insert),
	}
}

// SQLiteBackfillSQL is BackfillSQL on SQLite.
func (t ReferencesDocument) SQLiteBackfillSQL(quote func(string) string) string {
	t = t.quotedBy(quote)
	return t.insertSQL("(\n    " + t.Refs.SQLiteSQL(t.QuotedTable, "h", t.Key, t.Tenant) + "\n  )")
}

// SQLiteStaleSQL is StaleSQL on SQLite.
func (t ReferencesDocument) SQLiteStaleSQL(quote func(string) string) string {
	t = t.quotedBy(quote)
	return fmt.Sprintf("DELETE FROM %s WHERE %s = %s AND (%s, %s, %s) NOT IN (SELECT holder, target, key FROM (\n    %s\n  ))",
		t.Holder.QuotedTable, t.Holder.Role, sqlutil.QuoteLiteral(ir.RefDocumentRole), t.Holder.RowColumn, t.Holder.TargetTable, t.Holder.TargetKey, t.Refs.SQLiteSQL(t.QuotedTable, "h", t.Key, t.Tenant))
}

// SQLiteCleanupSQL is CleanupSQL on SQLite.
func (t ReferencesDocument) SQLiteCleanupSQL(quote func(string) string) string {
	return t.quotedBy(quote).CleanupSQL()
}

// quotedBy is t with its identifiers quoted as a dialect does.
func (t ReferencesDocument) quotedBy(quote func(string) string) ReferencesDocument {
	q := func(s string) string {
		if s == "" {
			return ""
		}
		return quote(sqlutil.Unquote(s))
	}
	t.QuotedTable, t.Key, t.Tenant = q(t.QuotedTable), q(t.Key), q(t.Tenant)
	h := t.Holder
	h.QuotedTable, h.RowColumn, h.TargetTable, h.TargetKey, h.Role = q(h.QuotedTable), q(h.RowColumn), q(h.TargetTable), q(h.TargetKey), q(h.Role)
	t.Holder = h
	columns := make([]string, len(t.Refs.Columns))
	for i, c := range t.Refs.Columns {
		columns[i] = q(c)
	}
	targets := make([]sqlutil.DocumentTarget, len(t.Refs.Targets))
	for i, target := range t.Refs.Targets {
		target.Table, target.Key = q(target.Table), q(target.Key)
		targets[i] = target
	}
	t.Refs.Columns, t.Refs.Targets = columns, targets
	return t
}
