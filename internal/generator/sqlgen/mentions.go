package sqlgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The people a table's documents mention (#1348). A table marked @mentions
// keeps, in a sub-table of its own, one row for each person its documents
// mention, and enqueues one message for each write that adds some, which
// the queue's worker hands the notifier.
//
// A trigger does both, after each insert and each update that sets a
// RichText column, beside the one that keeps the documents' references
// (rowrefs_document.go), so whatever writes a document tells whom it
// mentions: a repository of any language, a Collaborative commit, a bulk
// write, a restore of a version. A person another of the row's documents
// mentions already is not told again, and neither is one whose mention was
// taken out and put back within ir.MentionQuietHours, for which the row of a
// mention taken out stays that long. The writer, whom the row's updatedBy or
// createdBy names, is never told of their own.
//
// It enqueues whoever is mentioned, whether they may read the row or not:
// what they may read is for the worker to ask, when it tells them.

// mentionsSuffix ends the function's name, after the table; the trigger's
// is that name after trg_.
const mentionsSuffix = "_mentions"

// MentionsTrigger is the trigger of one @mentions table.
type MentionsTrigger struct {
	// Origin is the table's type.
	Origin string

	Table, QuotedTable string
	// Key is the table's key column, quoted, and CreatedBy and UpdatedBy
	// those that say who wrote the row.
	Key, CreatedBy, UpdatedBy string

	FunctionName, TriggerName string

	// Refs is what the documents are read for: mentions of the people.
	Refs sqlutil.DocumentRefs

	// Sub is the sub-table that keeps them, unquoted, QuotedSub the same
	// quoted, and the rest its columns, quoted.
	Sub, QuotedSub                          string
	RowColumn, Person, MentionedAt, Removed string
	Queue                                   SearchQueue
	// Tenant is the table's tenant_id, quoted, when it, the sub-table and
	// the queue carry one, else empty.
	Tenant string
}

// buildMentions are the triggers of the schema's @mentions tables, sorted by
// table.
func buildMentions(schema *ir.Schema, tableTypes []*ir.TypeDef, tables []Table) ([]MentionsTrigger, error) {
	byType := map[string]*Table{}
	for i := range tables {
		if td := typeNamed(tableTypes, tables[i].OriginalName); td != nil && tables[i].Name == sqlutil.TableName(td) {
			byType[tables[i].OriginalName] = &tables[i]
		}
	}
	var out []MentionsTrigger
	for _, td := range schema.MentionsTables() {
		fail := func(format string, args ...any) error {
			return fmt.Errorf("sqlgen: @mentions on %s: %s", td.Name, fmt.Sprintf(format, args...))
		}
		sub := ir.MentionsTypeName(td.Name)
		table, subTable, people := byType[td.Name], byType[sub], byType[td.Mentions.People]
		if table == nil || table.PrimaryKey == "" || subTable == nil || people == nil || people.PrimaryKey == "" {
			return nil, fail("%s, %s and %s are not each a table with one key", td.Name, sub, td.Mentions.People)
		}
		t := MentionsTrigger{
			Origin:       td.Name,
			Table:        table.Name,
			QuotedTable:  table.QuotedName,
			Key:          sqlutil.QuoteIdentifier(table.PrimaryKey),
			FunctionName: table.Name + mentionsSuffix,
			TriggerName:  "trg_" + table.Name + mentionsSuffix,
			Sub:          subTable.Name,
			QuotedSub:    subTable.QuotedName,
		}
		if len(t.TriggerName) > sqlutil.PostgresIdentifierLimit {
			return nil, fail("the trigger that keeps whom its documents mention is %s, %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name (#1348)",
				t.TriggerName, len(t.TriggerName), sqlutil.PostgresIdentifierLimit)
		}
		column := func(table *Table, typeName, field string) string {
			for i := range table.Columns {
				if table.Columns[i].Origin == typeName+"."+field {
					return table.Columns[i].QuotedName
				}
			}
			return ""
		}
		for _, c := range []struct {
			table      *Table
			typ, field string
			into       *string
		}{
			{table, td.Name, sqlutil.AuditCreatedBy, &t.CreatedBy},
			{table, td.Name, sqlutil.AuditUpdatedBy, &t.UpdatedBy},
			{subTable, sub, schema.Types[sub].RowTable.RowField, &t.RowColumn},
			{subTable, sub, ir.MentionPersonField, &t.Person},
			{subTable, sub, ir.MentionAtField, &t.MentionedAt},
			{subTable, sub, ir.MentionRemovedAtField, &t.Removed},
		} {
			if *c.into = column(c.table, c.typ, c.field); *c.into == "" {
				return nil, fail("table %s has no column of field %s", c.table.Name, c.field)
			}
		}
		for _, document := range td.RichTextColumns() {
			name := column(table, td.Name, document.Field.Name)
			if name == "" {
				return nil, fail("table %s has no column of field %s", table.Name, document.Field.Name)
			}
			t.Refs.Columns = append(t.Refs.Columns, name)
		}
		if len(t.Refs.Columns) == 0 {
			return nil, fail("%s has no RichText field", td.Name)
		}
		t.Refs.MentionsOnly = true
		t.Refs.Targets = []sqlutil.DocumentTarget{{
			Type: td.Mentions.People, Table: people.QuotedName, Key: sqlutil.QuoteIdentifier(people.PrimaryKey), KeyType: "UUID", Tenant: people.TenantScoped,
		}}
		var err error
		if t.Queue, err = messageQueueOf(schema, td.Mentions.Queue, ir.MentionQueueFields); err != nil {
			return nil, err
		}
		scoped := []bool{table.TenantScoped, subTable.TenantScoped, t.Queue.TenantScoped}
		if slices.Contains(scoped, true) && slices.Contains(scoped, false) {
			// The worker could not tell whose tenant a message is of.
			return nil, fail("%s, its people's sub-table and its queue are not all of a tenant, or all of none", td.Name)
		}
		if table.TenantScoped {
			t.Tenant = tenantIDQuoted
		}
		out = append(out, t)
	}
	slices.SortStableFunc(out, func(a, b MentionsTrigger) int { return strings.Compare(a.Table, b.Table) })
	return out, nil
}

// Reads says what the trigger reads out of the documents. A plan that
// changes it reads the documents there are again.
func (t MentionsTrigger) Reads() string {
	return "document_mentions = " + sqlutil.QuoteLiteral(strings.Join(t.Refs.Columns, ",")+" of "+t.Refs.Targets[0].Type)
}

// Trigger is the row trigger that keeps whom a row's documents mention.
func (t MentionsTrigger) Trigger() Trigger {
	return Trigger{Name: t.TriggerName, Timing: "AFTER INSERT OR UPDATE OF " + strings.Join(t.Refs.Columns, ", "), Table: t.Table, QuotedTable: t.QuotedTable, Function: t.FunctionName}
}

// ofRow is the condition of the sub-table's rows of the row NEW.
func (t MentionsTrigger) ofRow(alias string) string {
	where := fmt.Sprintf("%s%s = NEW.%s", alias, t.RowColumn, t.Key)
	if t.Tenant != "" {
		where = fmt.Sprintf("%s%s = NEW.%s AND ", alias, t.Tenant, t.Tenant) + where
	}
	return where
}

// writer is who wrote the row NEW.
func (t MentionsTrigger) writer() string {
	return fmt.Sprintf("COALESCE(NEW.%s, NEW.%s)", t.UpdatedBy, t.CreatedBy)
}

// inserted are the sub-table's columns an insert sets, and their values:
// the row's key and its tenant from row, then person and now.
func (t MentionsTrigger) inserted(row, person, now string) (columns, values string) {
	c, v := []string{t.RowColumn, t.Person, t.MentionedAt}, []string{row + "." + t.Key, person, now}
	if t.Tenant != "" {
		c, v = append([]string{t.Tenant}, c...), append([]string{row + "." + t.Tenant}, v...)
	}
	return strings.Join(c, ", "), strings.Join(v, ", ")
}

// messageColumns are the queue's columns an enqueue sets, and the values of
// the row NEW for people.
func (t MentionsTrigger) message(key, people, writer string) (columns, values string) {
	c, v := t.Queue.Columns, []string{sqlutil.QuoteLiteral(t.Origin), key, people, writer}
	if t.Tenant != "" {
		c, v = append([]string{t.Tenant}, c...), append([]string{"NEW." + t.Tenant}, v...)
	}
	return strings.Join(c, ", "), strings.Join(v, ", ")
}

// FunctionSQL renders the trigger's function.
func (t MentionsTrigger) FunctionSQL() string {
	quiet := fmt.Sprintf("CURRENT_TIMESTAMP - INTERVAL '%d hours'", ir.MentionQuietHours)
	columns, values := t.inserted("NEW", "m.id", "CURRENT_TIMESTAMP")
	queueColumns, message := t.message("NEW."+t.Key+"::text", "told", "wrote")
	var b strings.Builder
	fmt.Fprintf(&b, "DECLARE\n  mentioned UUID[];\n  told UUID[];\n  wrote UUID := %s;\n", t.writer())
	fmt.Fprintf(&b, "BEGIN\n  -- The people the documents of a row of %s mention (#1348). One the row\n  -- did not mention before the write is told, but its writer, and but one\n  -- whose mention was taken out within %d hours.\n", t.Origin, ir.MentionQuietHours)
	fmt.Fprintf(&b, "  SELECT COALESCE(array_agg(found.key::uuid ORDER BY found.key), '{}') INTO mentioned FROM (\n    %s\n  ) AS found;\n", t.Refs.PostgresSQL("", "NEW", t.Key, ""))
	fmt.Fprintf(&b, "  SELECT COALESCE(array_agg(m.id ORDER BY m.id), '{}') INTO told FROM unnest(mentioned) AS m(id)\n    WHERE m.id IS DISTINCT FROM wrote AND NOT EXISTS (SELECT 1 FROM %s AS held\n      WHERE %s AND held.%s = m.id AND (held.%s IS NULL OR held.%s > %s));\n",
		t.QuotedSub, t.ofRow("held."), t.Person, t.Removed, t.Removed, quiet)
	fmt.Fprintf(&b, "  DELETE FROM %s WHERE %s AND %s <= %s AND %s <> ALL (mentioned);\n", t.QuotedSub, t.ofRow(""), t.Removed, quiet, t.Person)
	fmt.Fprintf(&b, "  UPDATE %s SET %s = CURRENT_TIMESTAMP WHERE %s AND %s IS NULL AND %s <> ALL (mentioned);\n", t.QuotedSub, t.Removed, t.ofRow(""), t.Removed, t.Person)
	fmt.Fprintf(&b, "  UPDATE %s SET %s = NULL, %s = CURRENT_TIMESTAMP WHERE %s AND %s IS NOT NULL AND %s = ANY (mentioned);\n", t.QuotedSub, t.Removed, t.MentionedAt, t.ofRow(""), t.Removed, t.Person)
	fmt.Fprintf(&b, "  INSERT INTO %s (%s)\n    SELECT %s FROM unnest(mentioned) AS m(id)\n    ON CONFLICT DO NOTHING;\n", t.QuotedSub, columns, values)
	fmt.Fprintf(&b, "  IF cardinality(told) > 0 THEN\n    INSERT INTO %s (%s)\n    VALUES (%s);\n  END IF;\n  RETURN NULL;\nEND;\n", t.Queue.Table, queueColumns, message)
	body := b.String()
	tag := dollarQuote(body)
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS %s\n%s%s LANGUAGE plpgsql", sqlutil.QuoteIdentifier(t.FunctionName), tag, body, tag)
}

// adopted inserts whom the documents there are mention, and enqueues
// nothing: a plan that adds @mentions tells nobody of what was written
// before it.
func (t MentionsTrigger) adopted(found, now string) string {
	columns := []string{t.RowColumn, t.Person, t.MentionedAt}
	values := []string{"found.holder", "found.key", now}
	if t.Tenant != "" {
		columns, values = append([]string{t.Tenant}, columns...), append([]string{"found.tenant"}, values...)
	}
	return fmt.Sprintf("INSERT INTO %s (%s)\n  SELECT %s FROM (\n    %s\n  ) AS found WHERE true\n  ON CONFLICT DO NOTHING", t.QuotedSub, strings.Join(columns, ", "), strings.Join(values, ", "), found)
}

// stale marks taken out the mentions the trigger kept that the documents,
// as it reads them now, do not hold.
func (t MentionsTrigger) stale(found, now string) string {
	return fmt.Sprintf("UPDATE %s SET %s = %s WHERE %s IS NULL AND NOT EXISTS (SELECT 1 FROM (\n    %s\n  ) AS found WHERE found.holder = %s.%s AND found.key = %s.%s)",
		t.QuotedSub, t.Removed, now, t.Removed, found, t.QuotedSub, t.RowColumn, t.QuotedSub, t.Person)
}

// BackfillSQL keeps whom the documents there are mention, which a plan runs
// with the trigger's creation, and tells nobody.
func (t MentionsTrigger) BackfillSQL() string {
	return strings.Replace(t.adopted(t.Refs.PostgresSQL(t.QuotedTable, "h", t.Key, t.Tenant), "CURRENT_TIMESTAMP"), "found.key,", "found.key::uuid,", 1)
}

// StaleSQL marks taken out what the documents, as the trigger reads them
// now, no longer hold. A plan that changes what it reads runs it before
// BackfillSQL.
func (t MentionsTrigger) StaleSQL() string {
	return strings.Replace(t.stale(t.Refs.PostgresSQL(t.QuotedTable, "h", t.Key, t.Tenant), "CURRENT_TIMESTAMP"), "found.key =", "found.key::uuid =", 1)
}

// SQLiteTriggers renders the trigger on SQLite, one after an insert and one
// after an update that sets a document. The message is written first, while
// the sub-table still says whom the row mentioned before the write.
func (t MentionsTrigger) SQLiteTriggers(quote func(string) string) []SQLiteTrigger {
	t = t.quotedBy(quote)
	found := "SELECT key AS id FROM (\n    " + t.Refs.SQLiteSQL("", "NEW", t.Key, "") + "\n  )"
	quiet := fmt.Sprintf("strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now', '-%d hours')", ir.MentionQuietHours)
	columns, values := t.inserted("NEW", "m.id", sqlutil.SQLiteNow)
	queueColumns, message := t.message("CAST(NEW."+t.Key+" AS TEXT)", "told.people", t.writer())
	var b strings.Builder
	fmt.Fprintf(&b, "  -- The people the documents of a row of %s mention (#1348). One the row\n  -- did not mention before the write is told, but its writer, and but one\n  -- whose mention was taken out within %d hours.\n", t.Origin, ir.MentionQuietHours)
	fmt.Fprintf(&b, "  INSERT INTO %s (%s)\n    SELECT %s FROM (SELECT json_group_array(id) AS people, count(*) AS n FROM (SELECT m.id FROM (%s) AS m\n      WHERE m.id IS NOT %s AND NOT EXISTS (SELECT 1 FROM %s AS held\n        WHERE %s AND held.%s = m.id AND (held.%s IS NULL OR held.%s > %s)) ORDER BY m.id)) AS told WHERE told.n > 0;\n",
		t.Queue.Table, queueColumns, message, found, t.writer(), t.QuotedSub, t.ofRow("held."), t.Person, t.Removed, t.Removed, quiet)
	insert := fmt.Sprintf("  INSERT INTO %s (%s)\n    SELECT %s FROM (%s) AS m WHERE true\n    ON CONFLICT DO NOTHING;\nEND", t.QuotedSub, columns, values, found)
	told := b.String()
	kept := fmt.Sprintf("  DELETE FROM %s WHERE %s AND %s <= %s AND %s NOT IN (%s);\n", t.QuotedSub, t.ofRow(""), t.Removed, quiet, t.Person, found) +
		fmt.Sprintf("  UPDATE %s SET %s = %s WHERE %s AND %s IS NULL AND %s NOT IN (%s);\n", t.QuotedSub, t.Removed, sqlutil.SQLiteNow, t.ofRow(""), t.Removed, t.Person, found) +
		fmt.Sprintf("  UPDATE %s SET %s = NULL, %s = %s WHERE %s AND %s IS NOT NULL AND %s IN (%s);\n", t.QuotedSub, t.Removed, t.MentionedAt, sqlutil.SQLiteNow, t.ofRow(""), t.Removed, t.Person, found)
	trigger := func(event, on, body string) SQLiteTrigger {
		name := t.TriggerName + "_" + event
		return SQLiteTrigger{Name: name, Table: t.Table, Definition: fmt.Sprintf("CREATE TRIGGER %s AFTER %s ON %s FOR EACH ROW\nBEGIN\n", quote(name), on, quote(t.Table)) + body}
	}
	return []SQLiteTrigger{
		trigger("insert", "INSERT", told+insert),
		trigger("update", "UPDATE OF "+strings.Join(t.Refs.Columns, ", "), told+kept+insert),
	}
}

// SQLiteBackfillSQL is BackfillSQL on SQLite.
func (t MentionsTrigger) SQLiteBackfillSQL(quote func(string) string) string {
	t = t.quotedBy(quote)
	return t.adopted(t.Refs.SQLiteSQL(t.QuotedTable, "h", t.Key, t.Tenant), sqlutil.SQLiteNow)
}

// SQLiteStaleSQL is StaleSQL on SQLite.
func (t MentionsTrigger) SQLiteStaleSQL(quote func(string) string) string {
	t = t.quotedBy(quote)
	return t.stale(t.Refs.SQLiteSQL(t.QuotedTable, "h", t.Key, t.Tenant), sqlutil.SQLiteNow)
}

// CleanupSQL deletes every mention the trigger kept, which a plan that
// drops it runs where the sub-table stays.
func (t MentionsTrigger) CleanupSQL() string { return "DELETE FROM " + t.QuotedSub }

// SQLiteCleanupSQL is CleanupSQL on SQLite.
func (t MentionsTrigger) SQLiteCleanupSQL(quote func(string) string) string {
	return t.quotedBy(quote).CleanupSQL()
}

// quotedBy is t with its identifiers quoted as a dialect does.
func (t MentionsTrigger) quotedBy(quote func(string) string) MentionsTrigger {
	q := func(s string) string {
		if s == "" {
			return ""
		}
		return quote(sqlutil.Unquote(s))
	}
	for _, name := range []*string{&t.QuotedTable, &t.Key, &t.CreatedBy, &t.UpdatedBy, &t.QuotedSub, &t.RowColumn, &t.Person, &t.MentionedAt, &t.Removed, &t.Tenant, &t.Queue.Table} {
		*name = q(*name)
	}
	list := func(names []string) []string {
		out := make([]string, len(names))
		for i, name := range names {
			out[i] = q(name)
		}
		return out
	}
	t.Refs.Columns, t.Queue.Columns = list(t.Refs.Columns), list(t.Queue.Columns)
	target := t.Refs.Targets[0]
	target.Table, target.Key = q(target.Table), q(target.Key)
	t.Refs.Targets = []sqlutil.DocumentTarget{target}
	return t
}
