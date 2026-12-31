package sqlutil_test

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

const erasureServices = "../../loader/tsreader/testdata/services"

func loadErasure(t *testing.T, name string) *ir.Schema {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming())
	if err != nil {
		t.Fatal(err)
	}
	schema, _, err := loader.LoadServiceWithConfig(filepath.Join(erasureServices, name), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	return schema
}

// TestErasurePlansNameColumnsOfTheDDL plans erasures of databases with
// versioned tables, behaviors' sub-tables and queues, references,
// attachments, a search index and version graphs.
func TestErasurePlansNameColumnsOfTheDDL(t *testing.T) {
	for _, name := range []string{
		"fixture-db", "fixture-agent-runs-db", "fixture-commerce-db", "fixture-references-db",
		"fixture-search-db", "fixture-version-graph-db", "fixture-parties-db", "fixture-worker-refs-db",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			planned(t, loadErasure(t, name))
		})
	}
}

// TestErasureOf plans the roots of an API: two hops, a history, a retained
// table, and a queue whose messages name their row by its key.
func TestErasureOf(t *testing.T) {
	db := loadErasure(t, "fixture-erasure-db")
	if none, err := sqlutil.ErasureOf(db, nil); none != nil || err != nil {
		t.Errorf("an API with no erasure operation has %v, %v", none, err)
	}
	got, err := sqlutil.ErasureOf(db, []*ir.ErasureOperation{
		{Op: ir.ErasureOpSubmit, Database: db.Name, Root: "Workspace"},
		{Op: ir.ErasureOpStatus, Database: db.Name, Root: "Workspace"},
	})
	if err != nil {
		t.Fatal(err)
	}
	workspace := sqlutil.ErasureHop{Column: "workspace_id", ParentTable: "workspace", ParentKeyColumn: "id"}
	want := &sqlutil.Erasure{
		Requests: "erasure_request", Manifests: "erasure_manifest_chunk", ServingLeases: "serving_write_lease",
		Roots: []sqlutil.ErasureRoot{{
			Type: "Workspace", Approval: ir.ErasureApprovalRequired,
			Tables: []sqlutil.ErasureTable{
				{Type: "Receipt", SQLTable: "receipt", KeyColumn: "id", Path: []sqlutil.ErasureHop{workspace}, Retain: true, Anonymize: []string{"payer"}},
				{Type: "Task", SQLTable: "task", KeyColumn: "task_id", Path: []sqlutil.ErasureHop{{Column: "project_id", ParentTable: "project", ParentKeyColumn: "id"}, workspace}},
				{Type: "Project", SQLTable: "project", KeyColumn: "id", Path: []sqlutil.ErasureHop{workspace}, History: "project_history"},
				{Type: "Workspace", SQLTable: "workspace", KeyColumn: "id"},
			},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the plan is\n%+v\nwant\n%+v", got, want)
	}

	delete(db.Types, "ServingWriteLease")
	if _, err := sqlutil.ErasureOf(db, []*ir.ErasureOperation{{Database: db.Name, Root: "Workspace"}}); err == nil || !strings.Contains(err.Error(), `no @erasure("servingLeases") table`) {
		t.Errorf("a database without the leases = %v", err)
	}
}

// TestErasureOfPlainIDs plans the erasure of a member whom plain IDs name: a
// comment goes with its author, by a column of the field's own name, and by the
// reviewer's address with a reviewer, whose key the last hop reads. An album
// is kept, whose column the purge empties, and an album's photos with it.
func TestErasureOfPlainIDs(t *testing.T) {
	author := sqlutil.ErasureHop{Column: "author", ParentTable: "member", ParentKeyColumn: "id"}
	for link, path := range map[string][]sqlutil.ErasureHop{
		"author": {author},
		"reviewer": {
			{Column: "reviewer", ParentTable: "member", ParentKeyColumn: "email"},
			{Column: "id", ParentTable: "member", ParentKeyColumn: "id"},
		},
	} {
		db := loadErasure(t, "fixture-links-db")
		for part, name := range map[string]string{ir.ErasurePartRequests: "Requests", ir.ErasurePartManifests: "Manifests", ir.ErasurePartServingLeases: "Leases"} {
			db.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Erasure: &ir.ErasureDef{Part: part}}
		}
		sqlutil.FieldNamed(db.Types["Album"], "createdBy").Required = false
		for _, name := range []string{"author", "reviewer"} {
			relation := sqlutil.FieldNamed(db.Types["Comment"], name).Relation
			if relation.OnDelete = "SET NULL"; name == link {
				relation.OnDelete = "CASCADE"
			}
		}
		root := db.Types["Member"]
		root.ErasureRoot = &ir.ErasureRootDef{RetentionExempt: []ir.ErasureRetention{{Table: "Album"}}}
		var err error
		if root.ErasureRoot.Graph, err = erasure.BuildGraph(db, root); err != nil {
			t.Fatal(err)
		}
		plan, err := sqlutil.ErasureOf(db, []*ir.ErasureOperation{{Op: ir.ErasureOpSubmit, Database: db.Name, Root: "Member"}})
		if err != nil {
			t.Fatal(err)
		}
		want := []sqlutil.ErasureTable{
			{Type: "Comment", SQLTable: "comment", KeyColumn: "id", Path: path},
			{Type: "Album", SQLTable: "album", KeyColumn: "id", Path: []sqlutil.ErasureHop{{Column: "created_by", ParentTable: "member", ParentKeyColumn: "id"}}, Retain: true},
			{Type: "Member", SQLTable: "member", KeyColumn: "id"},
		}
		if got := plan.Roots[0].Tables; !reflect.DeepEqual(got, want) {
			t.Errorf("by %s, the plan is\n%+v\nwant\n%+v", link, got, want)
		}
	}
}

// TestErasureOfBehaviors finds the messages of a behavior queue by the key
// of their row, and leaves the table a behavior keeps for a table as a
// whole.
func TestErasureOfBehaviors(t *testing.T) {
	db := loadErasure(t, "fixture-agent-runs-db")
	tables := planned(t, db)["Task"]
	i := slices.IndexFunc(tables, func(table sqlutil.ErasureTable) bool { return table.Type == "TaskChange" })
	if i < 0 || tables[i].SQLTable != "task_change_queue" || tables[i].Path[0].Column != "row_key" {
		t.Errorf("the erasure of a task plans its change queue as %+v", tables)
	}
	if slices.ContainsFunc(tables, func(table sqlutil.ErasureTable) bool { return table.Type == "TaskCommentsConversations" }) {
		t.Error("the erasure of a task plans TaskCommentsConversations, whose rows name no task")
	}
}

// planned plans the erasure of each of schema's tables, as if it were an
// @erasureRoot, and checks that the DDL has every table and column a plan
// names. It returns each table's plan.
func planned(t *testing.T, schema *ir.Schema) map[string][]sqlutil.ErasureTable {
	t.Helper()
	parts := map[string]string{ir.ErasurePartRequests: "Requests", ir.ErasurePartManifests: "Manifests", ir.ErasurePartServingLeases: "Leases"}
	ddl, err := sqlgen.Generate(schema, sqlgen.Options{})
	if err != nil {
		t.Fatal(err)
	}
	columns := map[string][]string{}
	for _, table := range ddl.Tables {
		for _, column := range table.Columns {
			columns[table.Name] = append(columns[table.Name], column.Name)
		}
	}
	has := func(table, column string) {
		t.Helper()
		if !slices.Contains(columns[table], column) {
			t.Errorf("no column %s.%s", table, column)
		}
	}
	for part, name := range parts {
		if schema.ErasurePart(part) == nil {
			schema.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Erasure: &ir.ErasureDef{Part: part}}
		}
	}
	plans, bases := map[string][]sqlutil.ErasureTable{}, codegen.BaseTypeNames(schema)
	for name, td := range schema.Types {
		if bases[name] || td.Role != ir.RoleDBTable || td.IsTrait || td.JsonField || td.Origin != "" || td.Projection != nil || td.Erasure != nil {
			continue
		}
		root := &ir.ErasureRootDef{}
		for kept, other := range schema.Types {
			if other.RequiresRetention() {
				root.RetentionExempt = append(root.RetentionExempt, ir.ErasureRetention{Table: kept})
			}
		}
		td.ErasureRoot = root
		graph, err := erasure.BuildGraph(schema, td)
		if err != nil {
			t.Fatal(err)
		}
		root.Graph = graph
		plan, err := sqlutil.ErasureOf(schema, []*ir.ErasureOperation{{Op: ir.ErasureOpSubmit, Database: schema.Name, Root: name}})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		plans[name] = plan.Roots[0].Tables
		for _, table := range plans[name] {
			has(table.SQLTable, table.KeyColumn)
			from := table.SQLTable
			for _, hop := range table.Path {
				has(from, hop.Column)
				has(hop.ParentTable, hop.ParentKeyColumn)
				from = hop.ParentTable
			}
		}
	}
	if len(plans) == 0 {
		t.Error("no table was planned")
	}
	return plans
}
