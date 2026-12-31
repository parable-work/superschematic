package sqlmigrate

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestAReplacedIndexStaysUntilTheNewOneStands: a unique index holds its rows
// until the one that takes its place is built, wherever the step stops. A build
// that a row stops leaves it as it was, and the two change names in one
// statement, so an index of the name is always there, and Postgres reads it.
func TestAReplacedIndexStaysUntilTheNewOneStands(t *testing.T) {
	version := func(keys ...string) func(*ir.Schema) {
		return func(s *ir.Schema) {
			typeNamed(s, "OrderLine").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys(keys...), Unique: true, Name: "one"}}
		}
	}
	pc := planCase{before: version("sku", "quantity"), after: version("sku")}
	from, _ := pc.models(t)
	create, err := CreateSQL(from)
	if err != nil {
		t.Fatal(err)
	}
	plan := pc.plan(t)
	if len(plan.Steps) != 1 || plan.Steps[0].Op != string(opReplaceIndex) || len(plan.Steps[0].Statements) != 3 || plan.Steps[0].Transactional {
		t.Fatalf("the plan is %s", strings.Join(stepLines(plan), "\n"))
	}
	step := plan.Steps[0]
	id := func(kind string, n int) string { return fmt.Sprintf("%s0000000-0000-4000-8000-%012d", kind, n) }
	line := func(n int, sku string, quantity int) string {
		return fmt.Sprintf("INSERT INTO order_line (id, order_id, sku, quantity) VALUES ('%s', '%s', '%s', %d);", id("c", n), id("b", 1), sku, quantity)
	}
	const (
		refused = "duplicate key value"
		indexes = "SELECT indexname, pg_get_indexdef(indexrelid, 1, true), pg_get_indexdef(indexrelid, 2, true) FROM pg_indexes JOIN pg_index ON indexrelid = to_regclass(indexname) WHERE tablename = 'order_line' AND indexname LIKE '%one%' AND indisvalid ORDER BY 1"
	)
	type script struct{ sql, want string }
	var scripts []script
	run := func(want string, statements ...string) {
		for _, sql := range statements {
			scripts = append(scripts, script{sql, want})
		}
	}
	run("", fmt.Sprintf("INSERT INTO customer (id, name, email, created_at) VALUES ('%s', 'Ada', 'ada@example.com', now());\nINSERT INTO \"order\" (id, code, customer_id, total, placed_at) VALUES ('%s', 'first', '%s', 1, now());\n%s\n%s",
		id("a", 1), id("b", 1), id("a", 1), line(1, "cup", 1), line(2, "cup", 2)))
	// Two lines of one sku stop the build, and the old index still holds.
	run("could not create unique index", step.Statements[0])
	run(refused, line(3, "cup", 1))
	run("", step.Recovery...)
	run("idx_order_line_one|sku|quantity", indexes)
	run("", "DELETE FROM order_line WHERE quantity = 2")
	// A step that stopped before the names changed, and one that stopped after.
	for done, holds := range []string{"sku|quantity", "sku|"} {
		run("", step.Statements[:done+1]...)
		run(refused, line(3, "cup", 1))
		run("", step.Recovery...)
		run("idx_order_line_one|"+holds, indexes)
		run(refused, line(3, "cup", 1))
	}
	// A removal that stops while it waits for another transaction leaves the
	// index that it removes, which Postgres no longer reads.
	drop := slices.IndexFunc(step.Statements, func(sql string) bool { return strings.HasPrefix(sql, "DROP INDEX") })
	run("", step.Statements[:drop]...)
	run("", "UPDATE pg_index SET indisvalid = false WHERE indexrelid = '"+strings.TrimPrefix(step.Statements[drop], "DROP INDEX CONCURRENTLY IF EXISTS ")+"'::regclass")
	run("", step.Recovery...)
	run("idx_order_line_one|sku|", indexes)
	// The step from its beginning.
	run("", step.Statements...)
	run("idx_order_line_one|sku|", indexes)
	run(refused, line(3, "cup", 3))

	var texts []string
	for _, s := range scripts {
		texts = append(texts, s.sql)
	}
	for i, answer := range plBuildScripts(t, Postgres, create, texts) {
		want := scripts[i].want
		if index := typeNamedIndex(from); want != "" {
			want = strings.ReplaceAll(want, "idx_order_line_one", index)
		}
		if answer != want && (want == "" || !strings.HasPrefix(answer, "ERROR") || !strings.Contains(answer, want)) {
			t.Fatalf("script %d, %s\nanswered %s\nwant %s", i+1, texts[i], answer, want)
		}
	}
}

// TestAReplacedIndexTakesNoNameOfAnother: the names that the two indexes have
// on the way are the names of no index of either version, nor its own, which a
// name of 63 bytes that ends as they do would be cut to.
func TestAReplacedIndexTakesNoNameOfAnother(t *testing.T) {
	names, long := newPGNamespace(), strings.Repeat("a", 59)+"_new"
	names.relation(long)
	for _, want := range []string{"_new2", "_new3"} {
		if got := names.workName(long, "new"); got != long[:58]+want {
			t.Errorf("an index of the name %s is built as %s", long, got)
		}
	}
	// An index of a materialized view stands in the view's definition alone.
	view := &View{Name: "totals", Materialized: true, Definition: []string{"CREATE MATERIALIZED VIEW totals AS SELECT 1 AS id", "CREATE UNIQUE INDEX uq_totals_new ON totals (id)"}}
	d := &differ{from: &Model{Views: []*View{view}}, to: &Model{}}
	if got := d.relations().workName("uq_totals", "new"); got != "uq_totals_new2" {
		t.Errorf("beside the view's index another is built as %s", got)
	}
	// The author's own SQL makes one too, with or without quotes.
	for table, byHand := range map[string]string{
		"order_line": `IDX_ORDER_LINE_ONE_OLD2 ON order_line`, "orderLine": `"idx_orderLine_one_old2" ON "orderLine"`,
	} {
		version := func(keys []string, more ...string) func(*ir.Schema) {
			return func(s *ir.Schema) {
				line := typeNamed(s, "OrderLine")
				line.SQLName = table
				line.Indexes = []ir.IndexDef{{Keys: ir.IndexKeys(keys...), Name: "one"}}
				for _, name := range more {
					line.Indexes = append(line.Indexes, ir.IndexDef{Keys: ir.IndexKeys("quantity"), Name: name})
				}
				line.RawSQL = []ir.RawSQLDef{{ID: "by_hand", After: ir.RawSQLAfterTables, Up: "CREATE INDEX IF NOT EXISTS " + byHand + " (quantity)"}}
			}
		}
		pc := planCase{before: version([]string{"sku", "quantity"}, "one_new", "one_old"), after: version([]string{"sku"}, "one_new", "one_new2")}
		replaced := 0
		for _, step := range pc.plan(t).Steps {
			if step.Op != string(opReplaceIndex) {
				continue
			}
			replaced++
			all := strings.ReplaceAll(strings.Join(slices.Concat(step.Recovery, step.Statements), "\n"), `"`, "")
			if !strings.Contains(all, "_one_new3 ") || !strings.Contains(all, "_one_old3;") || strings.Contains(all, "_one_new ") || strings.Contains(all, "_one_new2") || strings.Contains(all, "_one_old;") || strings.Contains(all, "_one_old2") {
				t.Errorf("the step names another index:\n%s", all)
			}
		}
		if replaced != 1 {
			t.Errorf("the plan of %s replaces %d indexes, want one", table, replaced)
		}
	}
}

// typeNamedIndex is the name of the unique index of order_line.
func typeNamedIndex(m *Model) string {
	for _, table := range m.Tables {
		if table.Name == "order_line" {
			return table.Indexes[0].Name
		}
	}
	return ""
}

// TestAnIndexThatLeavesDeletedRowsOutFollowsARename: a unique index over a
// column that the plan renames is the one of its name, without the deleted
// rows, so its build fails on no row.
func TestAnIndexThatLeavesDeletedRowsOutFollowsARename(t *testing.T) {
	version := func(deleted bool) func(*ir.Schema) {
		return func(s *ir.Schema) {
			uniqueSKU(s, deleted)
			typeNamed(s, "OrderLine").Indexes[0].Name = "once"
		}
	}
	plan := planCase{
		before: version(true),
		after: func(s *ir.Schema) {
			version(false)(s)
			fieldNamed(s, "OrderLine", "sku").Name = "article"
			typeNamed(s, "OrderLine").Indexes[0].Keys = ir.IndexKeys("article")
		},
		renames: []Rename{{From: "order_line.sku", To: "order_line.article"}},
	}.plan(t)
	for _, step := range plan.Steps {
		if step.Op == string(opReplaceIndex) {
			if len(step.Hazards) != 1 || step.Hazards[0].Class != HazardCompat {
				t.Errorf("%s warns of %+v, want of the servers of the previous version alone", step.Subject, step.Hazards)
			}
			return
		}
	}
	t.Errorf("the plan replaces no index:\n%s", strings.Join(stepLines(plan), "\n"))
}
