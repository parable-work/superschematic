package sqlgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// SubscriptionByColumn is one column included in a @notifyChanges pg_notify
// notice's `by` JSON object (#696).
type SubscriptionByColumn struct {
	Column       string
	QuotedColumn string
}

// SubscriptionTrigger is the Postgres pg_notify function and AFTER trigger
// emitted for a DB table decorated with @notifyChanges (#696).
// Notices carry only the table name, row key, and declared `by` columns
// (never the row body). On UPDATE, if the key or any `by` column changed,
// both NEW and OLD values are notified so subscribers watching the old row
// or old `by` bucket learn it left their result set.
type SubscriptionTrigger struct {
	Origin       string
	Table        string
	QuotedTable  string
	FunctionName string
	TriggerName  string
	Key          string
	QuotedKey    string
	By           []SubscriptionByColumn
}

// buildSubscriptionTriggers builds Postgres pg_notify triggers for all tables
// that declare @notifyChanges, sorted deterministically by SQL table name.
func buildSubscriptionTriggers(tableTypes []*ir.TypeDef, tables []Table) ([]SubscriptionTrigger, error) {
	byName := make(map[string]*Table, len(tables))
	for i := range tables {
		byName[tables[i].OriginalName+"/"+tables[i].Name] = &tables[i]
	}

	var out []SubscriptionTrigger
	for _, td := range tableTypes {
		if td == nil || td.NotifyChanges == nil {
			continue
		}
		source := byName[td.Name+"/"+sqlutil.TableName(td)]
		if source == nil {
			return nil, fmt.Errorf("@notifyChanges on %s: no table found", td.Name)
		}
		trig, err := subscriptionTrigger(td, source)
		if err != nil {
			return nil, fmt.Errorf("@notifyChanges on %s: %w", td.Name, err)
		}
		out = append(out, trig)
	}
	slices.SortStableFunc(out, func(a, b SubscriptionTrigger) int {
		return strings.Compare(a.Table, b.Table)
	})
	return out, nil
}

func subscriptionTrigger(td *ir.TypeDef, source *Table) (SubscriptionTrigger, error) {
	t := SubscriptionTrigger{
		Origin:       td.Name,
		Table:        source.Name,
		QuotedTable:  source.QuotedName,
		FunctionName: source.Name + "_notify",
		TriggerName:  "trg_" + source.Name + "_notify",
	}
	for _, name := range []string{t.FunctionName, t.TriggerName} {
		if len(name) > sqlutil.PostgresIdentifierLimit {
			return t, fmt.Errorf("identifier %s is %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name", name, len(name), sqlutil.PostgresIdentifierLimit)
		}
	}

	for i := range source.Columns {
		if source.Columns[i].IsPrimaryKey {
			t.Key = source.Columns[i].Name
			t.QuotedKey = source.Columns[i].QuotedName
			break
		}
	}
	if t.Key == "" {
		return t, fmt.Errorf("table %s has no primary key column", source.Name)
	}

	relationFields := make(map[string]bool)
	for _, fd := range td.Fields {
		if fd != nil && fd.Relation != nil {
			relationFields[fd.Name] = true
		}
	}

	findColumn := func(member string) (*Column, error) {
		for i := range source.Columns {
			c := &source.Columns[i]
			if c.Origin == td.Name+"."+member || (c.Origin == "" && c.Name == member && member == "id") {
				return c, nil
			}
		}
		if strings.HasSuffix(member, "Id") {
			rel := strings.TrimSuffix(member, "Id")
			if relationFields[rel] {
				for i := range source.Columns {
					c := &source.Columns[i]
					if c.Origin == td.Name+"."+rel {
						return c, nil
					}
				}
			}
		}
		return nil, fmt.Errorf("table %s has no column for by member %q", td.Name, member)
	}

	for _, member := range td.NotifyChanges.By {
		c, err := findColumn(member)
		if err != nil {
			return t, err
		}
		t.By = append(t.By, SubscriptionByColumn{
			Column:       c.Name,
			QuotedColumn: c.QuotedName,
		})
	}
	return t, nil
}

// Trigger returns the Postgres AFTER INSERT OR UPDATE OR DELETE trigger
// specification for create.sql and sqlmigrate.
func (t SubscriptionTrigger) Trigger() Trigger {
	return Trigger{
		Name:        t.TriggerName,
		Timing:      "AFTER INSERT OR UPDATE OR DELETE",
		Table:       t.Table,
		QuotedTable: t.QuotedTable,
		Function:    t.FunctionName,
	}
}

// notifyPayload builds the pg_notify JSON expression for row ("NEW" or "OLD").
func (t SubscriptionTrigger) notifyPayload(row string) string {
	keyExpr := row + "." + t.QuotedKey + "::text"
	if len(t.By) == 0 {
		return fmt.Sprintf("json_build_object('table', %s, 'key', %s)::text",
			sqlutil.QuoteLiteral(t.Table), keyExpr)
	}
	parts := make([]string, 0, len(t.By)*2)
	for _, col := range t.By {
		parts = append(parts, sqlutil.QuoteLiteral(col.Column), row+"."+col.QuotedColumn+"::text")
	}
	return fmt.Sprintf("json_build_object('table', %s, 'key', %s, 'by', json_build_object(%s))::text",
		sqlutil.QuoteLiteral(t.Table), keyExpr, strings.Join(parts, ", "))
}

// oldMovedCondition builds the IS DISTINCT FROM predicate checking whether the
// row's key or any `by` column changed on UPDATE.
func (t SubscriptionTrigger) oldMovedCondition() string {
	parts := make([]string, 0, 1+len(t.By))
	parts = append(parts, fmt.Sprintf("OLD.%s IS DISTINCT FROM NEW.%s", t.QuotedKey, t.QuotedKey))
	for _, col := range t.By {
		parts = append(parts, fmt.Sprintf("OLD.%s IS DISTINCT FROM NEW.%s", col.QuotedColumn, col.QuotedColumn))
	}
	return strings.Join(parts, " OR ")
}

// FunctionSQL renders the Postgres PL/pgSQL trigger function calling pg_notify
// on ir.SubscriptionNotifyChannel.
func (t SubscriptionTrigger) FunctionSQL() string {
	channel := sqlutil.QuoteLiteral(ir.SubscriptionNotifyChannel)
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS $$\nBEGIN\n", sqlutil.QuoteIdentifier(t.FunctionName))
	fmt.Fprintf(&b, "  -- Notifies subscribers of changes to %s (#696).\n", t.QuotedTable)
	b.WriteString("  -- Payload carries only table, key, and declared by columns (never the row body).\n")
	b.WriteString("  IF TG_OP = 'INSERT' THEN\n")
	fmt.Fprintf(&b, "    PERFORM pg_notify(%s, %s);\n", channel, t.notifyPayload("NEW"))
	b.WriteString("  ELSIF TG_OP = 'UPDATE' THEN\n")
	fmt.Fprintf(&b, "    PERFORM pg_notify(%s, %s);\n", channel, t.notifyPayload("NEW"))
	fmt.Fprintf(&b, "    IF %s THEN\n", t.oldMovedCondition())
	fmt.Fprintf(&b, "      PERFORM pg_notify(%s, %s);\n", channel, t.notifyPayload("OLD"))
	b.WriteString("    END IF;\n")
	b.WriteString("  ELSE\n")
	fmt.Fprintf(&b, "    PERFORM pg_notify(%s, %s);\n", channel, t.notifyPayload("OLD"))
	b.WriteString("  END IF;\n  RETURN NULL;\nEND;\n$$ LANGUAGE plpgsql")
	return b.String()
}
