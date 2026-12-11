package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// graphColumnsFixture is the DB fixture whose version graph's root and
// member name their columns with @column (#661).
const graphColumnsFixture = "fixture-graph-columns-db"

// TestVersionGraphColumnsOnPostgres generates fixture-graph-columns-db,
// whose Shelf root and Section member name their columns with @column
// (#661), and runs versionGraphColumnsTest in the generated ORM module
// against the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL: sections
// saved through the Shelf graph's facade land in the renamed columns,
// compose, commit, merge and materialize back with every field, and a
// release writes them into section_released, whose root and content
// columns take the member's names, which the ORM reads back. It creates a
// database of its own there and drops it after (openShellDatabase).
func TestVersionGraphColumnsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the version graph with @column overrides against Postgres")
	}
	ormDir := generateORMModule(t, graphColumnsFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "graph_columns_test.go"), []byte(versionGraphColumnsTest), 0o644); err != nil {
		t.Fatalf("write graph columns test: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ormDir, "graph_database_test.go"), []byte(graphDatabaseHelpers), 0o644); err != nil {
		t.Fatalf("write graph database helpers: %v", err)
	}
	runORMModule(t, ormDir)
}

// graphDatabaseHelpers is openShellDatabase and mustShellUUID, from the
// tail of versionGraphShellTest, for a module that runs no shell test.
var graphDatabaseHelpers = `package orm

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	types "example.com/schemas/types/go/` + graphColumnsFixture + `"
)
` + shellDatabaseHelpers

// shellDatabaseHelpers is the tail of versionGraphShellTest, from
// mustShellUUID on: mustShellUUID and openShellDatabase.
var shellDatabaseHelpers = versionGraphShellTest[strings.Index(versionGraphShellTest, "func mustShellUUID"):]

const versionGraphColumnsTest = `package orm

import (
	"context"
	"os"
	"reflect"
	"sort"
	"testing"

	types "example.com/schemas/types/go/fixture-graph-columns-db"
)

func TestVersionGraphColumns(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the version graph against Postgres")
	}
	db, pool := openShellDatabase(t, dsn)
	cook := mustShellUUID(t, "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90")
	ctx := WithUserID(context.Background(), cook)
	g := db.ShelfGraph()

	shelf, err := db.Shelf.CreateOne(ctx, &types.Shelf{Label: "Pantry"})
	if err != nil {
		t.Fatalf("create shelf: %v", err)
	}
	var label string
	if err := pool.QueryRow(ctx, "SELECT shelf_label FROM shelf WHERE shelf_uuid = $1::uuid", shelf.Id.ToUUID()).Scan(&label); err != nil || label != "Pantry" {
		t.Fatalf("shelf_label = %q, %v; want Pantry", label, err)
	}
	main, err := g.CreatePrimary(ctx, *shelf.Id, "main")
	if err != nil {
		t.Fatalf("CreatePrimary: %v", err)
	}
	draft, err := g.Branch(ctx, *main.Id, "draft")
	if err != nil {
		t.Fatalf("Branch: %v", err)
	}

	// Two top sections, then one under the second: the parent key, the
	// order and the heading go through the facade into their columns.
	saved, err := g.Save(ctx, *draft.Id, draft.Version, ShelfEdits{Section: GraphEdits[types.Section]{Upsert: []*types.Section{
		{Rank: "F", Heading: "Spices"}, {Rank: "V", Heading: "Grains"},
	}}})
	if err != nil {
		t.Fatalf("save the top sections: %v", err)
	}
	spices, grains := *saved.Saved.Section[0].EntityKey, *saved.Saved.Section[1].EntityKey
	saved, err = g.Save(ctx, *draft.Id, saved.Ref.Version, ShelfEdits{Section: GraphEdits[types.Section]{Upsert: []*types.Section{
		{Rank: "V", Heading: "Rice", ParentKey: &grains},
	}}})
	if err != nil {
		t.Fatalf("save the nested section: %v", err)
	}
	rice := *saved.Saved.Section[0].EntityKey

	rows, err := pool.Query(ctx, "SELECT heading_text, sort_key, parent_section IS NOT NULL, owning_shelf = $2::uuid, updated_by = $3::uuid FROM section WHERE ref_id = $1::uuid ORDER BY heading_text", draft.Id.ToUUID(), shelf.Id.ToUUID(), cook.ToUUID())
	if err != nil {
		t.Fatalf("read section: %v", err)
	}
	var stored []string
	for rows.Next() {
		var heading, rank string
		var nested, owned, stamped bool
		if err := rows.Scan(&heading, &rank, &nested, &owned, &stamped); err != nil {
			t.Fatal(err)
		}
		if !owned || !stamped {
			t.Fatalf("section %s: owning_shelf names the shelf %v, updated_by names the writer %v", heading, owned, stamped)
		}
		stored = append(stored, heading+"/"+rank+"/"+map[bool]string{true: "nested", false: "top"}[nested])
	}
	rows.Close()
	if want := []string{"Grains/V/top", "Rice/V/nested", "Spices/F/top"}; !reflect.DeepEqual(stored, want) {
		t.Fatalf("section holds %v, want %v", stored, want)
	}

	// Compose reads the ref's tree back through the renamed columns.
	tree, err := g.Compose(ctx, *draft.Id)
	if err != nil {
		t.Fatalf("Compose: %v", err)
	}
	if got := headings(tree.Section); !reflect.DeepEqual(got, []string{"Grains", "Rice", "Spices"}) {
		t.Fatalf("the composed sections read %v", got)
	}
	arranged, err := g.Arrange(ctx, *draft.Id, saved.Ref.Version, types.ShelfEntityKind_Section, nil, []types.IdentityUUID{grains, spices})
	if err != nil {
		t.Fatalf("Arrange: %v", err)
	}
	committed, err := g.Commit(ctx, *draft.Id, arranged.Ref.Version, ShelfCommitOptions{Message: "sections"})
	if err != nil || committed.Commit == nil {
		t.Fatalf("Commit = %+v, %v", committed, err)
	}
	merged, err := g.Merge(ctx, *draft.Id, *main.Id, main.Version, nil, ShelfCommitOptions{Message: "sections", Tag: true})
	if err != nil || merged.Commit == nil {
		t.Fatalf("Merge = %+v, %v", merged, err)
	}
	materialized, err := g.Materialize(ctx, *merged.Commit.Id)
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	if got := headings(materialized.Section); !reflect.DeepEqual(got, []string{"Grains", "Rice", "Spices"}) {
		t.Fatalf("the materialized sections read %v", got)
	}
	for _, section := range materialized.Section {
		if section.Shelf.Id == nil || *section.Shelf.Id != *shelf.Id || section.Rank == "" {
			t.Fatalf("a materialized section lost its shelf or its rank: %+v", section)
		}
		if nested := section.ParentKey != nil; nested != (*section.EntityKey == rice) || (nested && *section.ParentKey != grains) {
			t.Fatalf("a materialized section has the parent key %v: %+v", section.ParentKey, section)
		}
	}

	// A change to one section, read back by Diff and by its history.
	edited := *materialized.Section[0]
	for _, section := range materialized.Section {
		if *section.EntityKey == rice {
			edited = *section
		}
	}
	change, err := g.Branch(ctx, *main.Id, "rename")
	if err != nil {
		t.Fatalf("Branch: %v", err)
	}
	edited.Heading = "Brown rice"
	renamed, err := g.Save(ctx, *change.Id, change.Version, ShelfEdits{Section: GraphEdits[types.Section]{Upsert: []*types.Section{&edited}}})
	if err != nil {
		t.Fatalf("save the rename: %v", err)
	}
	second, err := g.Commit(ctx, *change.Id, renamed.Ref.Version, ShelfCommitOptions{Message: "rename"})
	if err != nil || second.Commit == nil {
		t.Fatalf("Commit the rename = %+v, %v", second, err)
	}
	changes, err := g.Diff(ctx, *merged.Commit.Id, *second.Commit.Id)
	if err != nil || len(changes) != 1 || changes[0].EntityKey != rice || changes[0].Operation != types.ShelfPatchOperation_Update {
		t.Fatalf("Diff = %+v, %v; want Rice's UPDATE", changes, err)
	}

	// A release writes section_released, whose root and content columns
	// take the member's names; the ORM reads them back.
	if _, err := g.Release(ctx, *shelf.Id, *merged.Commit.Id, 0); err != nil {
		t.Fatalf("Release: %v", err)
	}
	released, total, err := db.SectionReleased.FindMany(ctx, nil, &SectionReleasedFindOptions{Fields: (SectionReleasedFields{}).All()})
	if err != nil || total != 3 {
		t.Fatalf("section_released holds %d rows, %v; want 3", total, err)
	}
	got := map[string]string{}
	for _, row := range released {
		if row.Shelf.Id == nil || *row.Shelf.Id != *shelf.Id || row.Sequence != 1 {
			t.Fatalf("a released section names another shelf or release: %+v", row)
		}
		parent := ""
		if row.ParentKey != nil {
			parent = "under " + map[bool]string{true: "Grains", false: "another"}[*row.ParentKey == grains]
		}
		got[row.Heading] = row.Rank + parent
	}
	if len(got) != 3 || got["Rice"] != "Vunder Grains" || got["Spices"] == "" || got["Grains"] == "" {
		t.Fatalf("section_released holds %v", got)
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM section_released WHERE owning_shelf = $1::uuid AND heading_text IN ('Spices', 'Grains', 'Rice') AND sort_key <> ''", shelf.Id.ToUUID()).Scan(&count); err != nil || count != 3 {
		t.Fatalf("section_released by its renamed columns = %d, %v; want 3", count, err)
	}
	read, err := g.Released(ctx, *shelf.Id)
	if err != nil || len(read.Tree.Section) != 3 {
		t.Fatalf("Released = %+v, %v; want three sections", read, err)
	}

	// An entity's history reads the member's history, keyed by its
	// renamed key column.
	history, err := g.EntityHistory(ctx, *shelf.Id, types.ShelfEntityKind_Section, rice)
	if err != nil || len(history) != 1 || history[0].Operation != types.ShelfPatchOperation_Add {
		t.Fatalf("EntityHistory of Rice = %+v, %v; want the merge's ADD", history, err)
	}
}

// headings are the sections' headings, sorted.
func headings(sections []*types.Section) []string {
	var out []string
	for _, section := range sections {
		out = append(out, section.Heading)
	}
	sort.Strings(out)
	return out
}
`
