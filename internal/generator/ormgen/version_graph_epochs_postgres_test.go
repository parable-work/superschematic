package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/loader"
)

// TestVersionGraphEpochsOnPostgres generates fixture-graph-columns-db with
// the epoch steps of pgtest.GraphEpochs declared on its graph, and runs
// versionGraphEpochsTest in the generated ORM module against the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL: a commit written before the step
// reads back through the Shelf graph's facade in the columns the tables have
// now, and can be built on and released (#1254). It creates a database of
// its own there and drops it after (openShellDatabase).
func TestVersionGraphEpochsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to read a commit of an older schema epoch against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, pgtest.GraphEpochsFixture))
	if err != nil {
		t.Fatalf("load %s: %v", pgtest.GraphEpochsFixture, err)
	}
	graph := schema.Types["Shelf"].VersionGraph
	graph.SchemaEpoch, graph.Epochs = 1, pgtest.GraphEpochs()
	ormDir := generateORMModuleOf(t, schema, pgtest.GraphEpochsFixture)
	for name, text := range map[string]string{
		"graph_epochs_test.go":   strings.ReplaceAll(versionGraphEpochsTest, "AGE_SQL", "`"+strings.ReplaceAll(pgtest.GraphEpochsSQL(), "`", "`+\"`\"+`")+"`"),
		"graph_database_test.go": graphDatabaseHelpers,
	} {
		if err := os.WriteFile(filepath.Join(ormDir, name), []byte(text), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	runORMModule(t, ormDir)
}

// versionGraphEpochsTest drives the generated ShelfGraph. AGE_SQL is
// replaced with the Go literal of pgtest.GraphEpochsSQL.
const versionGraphEpochsTest = `package orm

import (
	"context"
	"os"
	"reflect"
	"sort"
	"testing"

	types "example.com/schemas/types/go/fixture-graph-columns-db"
)

func TestVersionGraphEpochs(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the version graph against Postgres")
	}
	db, pool := openShellDatabase(t, dsn)
	ctx := WithUserID(context.Background(), mustShellUUID(t, "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90"))
	g := db.ShelfGraph()
	shelf, err := db.Shelf.CreateOne(ctx, &types.Shelf{Label: "Pantry"})
	if err != nil {
		t.Fatalf("create shelf: %v", err)
	}
	main, err := g.CreatePrimary(ctx, *shelf.Id, "main")
	if err != nil {
		t.Fatalf("CreatePrimary: %v", err)
	}
	draft, err := g.Branch(ctx, *main.Id, "draft")
	if err != nil {
		t.Fatalf("Branch: %v", err)
	}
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
	if _, err := g.Commit(ctx, *draft.Id, saved.Ref.Version, ShelfCommitOptions{Message: "sections"}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	merged, err := g.Merge(ctx, *draft.Id, *main.Id, main.Version, nil, ShelfCommitOptions{Message: "sections", Tag: true})
	if err != nil || merged.Commit == nil {
		t.Fatalf("Merge = %+v, %v", merged, err)
	}

	// The commits are now ones written before the step, and read in the
	// columns the table has now.
	if _, err := pool.Exec(ctx, AGE_SQL); err != nil {
		t.Fatalf("age the commits: %v", err)
	}
	tree, err := g.Materialize(ctx, *merged.Commit.Id)
	if err != nil {
		t.Fatalf("Materialize a commit of epoch 0: %v", err)
	}
	want := map[types.IdentityUUID]string{spices: "Spices/V", grains: "Grains/V", rice: "Rice/V under Grains"}
	got := map[types.IdentityUUID]string{}
	for _, section := range tree.Section {
		got[*section.EntityKey] = section.Heading + "/" + section.Rank
		if section.ParentKey != nil && *section.ParentKey == grains {
			got[*section.EntityKey] += " under Grains"
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the commit of epoch 0 reads %v, want %v", got, want)
	}

	// A commit built on it records the graph's own epoch, and differs from
	// it by the one section it changed.
	change, err := g.Branch(ctx, *main.Id, "rename")
	if err != nil {
		t.Fatalf("Branch: %v", err)
	}
	renamed, err := g.Save(ctx, *change.Id, change.Version, ShelfEdits{Section: GraphEdits[types.Section]{Upsert: []*types.Section{
		{Rank: "V", Heading: "Brown rice", EntityKey: &rice, ParentKey: &grains},
	}}})
	if err != nil {
		t.Fatalf("save the rename: %v", err)
	}
	second, err := g.Commit(ctx, *change.Id, renamed.Ref.Version, ShelfCommitOptions{Message: "rename"})
	if err != nil || second.Commit == nil || second.Commit.SchemaEpoch != ShelfGraphSchemaEpoch {
		t.Fatalf("Commit the rename = %+v, %v", second, err)
	}
	changes, err := g.Diff(ctx, *merged.Commit.Id, *second.Commit.Id)
	if err != nil || len(changes) != 1 || changes[0].EntityKey != rice || changes[0].Operation != types.ShelfPatchOperation_Update {
		t.Fatalf("Diff = %+v, %v; want Rice's UPDATE", changes, err)
	}

	// A release of the older commit writes its sections as they read now.
	if _, err := g.Release(ctx, *shelf.Id, *merged.Commit.Id, 0); err != nil {
		t.Fatalf("Release: %v", err)
	}
	released, _, err := db.SectionReleased.FindMany(ctx, nil, &SectionReleasedFindOptions{Fields: (SectionReleasedFields{}).All()})
	if err != nil {
		t.Fatalf("read section_released: %v", err)
	}
	var headings []string
	for _, row := range released {
		headings = append(headings, row.Heading+"/"+row.Rank)
	}
	sort.Strings(headings)
	if want := []string{"Grains/V", "Rice/V", "Spices/V"}; !reflect.DeepEqual(headings, want) {
		t.Fatalf("section_released holds %v, want %v", headings, want)
	}
}
`
