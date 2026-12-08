package ormgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const versionGraphFixture = "fixture-version-graph-db"

// TestGeneratedVersionGraphORM generates the DDL, the Go types module and
// the ORM module for fixture-version-graph-db, whose version graph the
// loader expands into ordinary types, then builds, vets and tests the ORM.
// Its generated test applies the DDL to the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL (and skips without it) and shows
// the graph tables hold: one entityKey lives on two refs, a second row for
// the same (entityKey, ref) is refused, a ref that member rows reference
// cannot be deleted, and a patch row keeps the member row version it names
// out of the generated prune function. The module's database names no
// import permission, so its facade's writes that name a time are
// ErrImportForbidden (#1043).
func TestGeneratedVersionGraphORM(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	ormDir := generateORMModule(t, versionGraphFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "version_graph_test.go"), []byte(versionGraphORMTest), 0o644); err != nil {
		t.Fatalf("write version graph test: %v", err)
	}
	runORMModule(t, ormDir)
}

// generateORMModule writes the Go types module, the ORM module and the DDL
// (under the ORM's testdata) of the fixture service into a temporary tree,
// and returns the ORM module's directory.
func generateORMModule(t *testing.T, fixture string) string {
	t.Helper()
	return generateORMModuleAt(t, filepath.Join(fixturesDir, fixture), fixture)
}

// generateORMModuleAt is generateORMModule for the service in serviceDir,
// named fixture, its ORM generated with the options each of configure
// sets.
func generateORMModuleAt(t *testing.T, serviceDir, fixture string, configure ...func(*Options)) string {
	t.Helper()
	schema, err := loader.LoadService(serviceDir)
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	return generateORMModuleOf(t, schema, fixture, configure...)
}

// generateORMModuleOf is generateORMModule for schema, the loaded service
// named fixture, which a test may have changed.
func generateORMModuleOf(t *testing.T, schema *ir.Schema, fixture string, configure ...func(*Options)) string {
	t.Helper()
	paths := testpaths.Local(t)
	fixedClock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	typesModule := "example.com/schemas/types/go/" + fixture
	tempRoot := t.TempDir()
	typesDir := filepath.Join(tempRoot, "types", "go", fixture)
	ormDir := filepath.Join(tempRoot, "orm", fixture)

	typesOutput, err := typegen.Generate(schema, typegen.Options{
		SchemaName: fixture,
		ModulePath: typesModule,
		Clock:      fixedClock,
	})
	if err != nil {
		t.Fatalf("generate types: %v", err)
	}
	if err := typegen.SetReplacePaths(typesOutput, paths, typesDir); err != nil {
		t.Fatalf("set types replace paths: %v", err)
	}
	if err := typegen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("write types: %v", err)
	}

	opts := Options{
		SchemaName:  fixture,
		ModulePath:  "example.com/schemas/orm/" + fixture,
		TypesModule: typesModule,
		Clock:       fixedClock,
	}
	for _, set := range configure {
		set(&opts)
	}
	ormOutput, err := Generate(schema, opts)
	if err != nil {
		t.Fatalf("generate orm: %v", err)
	}
	if err := SetReplacePaths(ormOutput, paths, ormDir); err != nil {
		t.Fatalf("set orm replace paths: %v", err)
	}
	if err := WriteORM(ormOutput, ormDir); err != nil {
		t.Fatalf("write orm: %v", err)
	}

	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: fixture})
	if err != nil {
		t.Fatalf("generate ddl: %v", err)
	}
	if err := sqlgen.WriteDDL(ddl, filepath.Join(ormDir, "testdata")); err != nil {
		t.Fatalf("write ddl: %v", err)
	}
	createSQL := filepath.Join(ormDir, "testdata", "create.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)
	return ormDir
}

// runORMModule tidies, builds, vets and tests the generated ORM module, and
// returns the test output. A version graph's ORM links the version-graph
// binding, so it needs the core's archive (make versiongraph).
func runORMModule(t *testing.T, ormDir string) string {
	t.Helper()
	tidyGeneratedModule(t, ormDir)
	var testOutput string
	for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}, {"test", "-count=1", "-v", "./..."}} {
		// No cmd.Env: exec then sets PWD to cmd.Dir, which keeps the
		// module's relative replace paths valid under a symlinked temp dir.
		cmd := exec.Command("go", args...)
		cmd.Dir = ormDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated ORM module: %v\n%s", strings.Join(args, " "), err, out)
		}
		if args[0] == "test" {
			t.Logf("generated ORM tests:\n%s", out)
			testOutput = string(out)
		}
	}
	return testOutput
}

const versionGraphORMTest = `package orm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	types "example.com/schemas/types/go/fixture-version-graph-db"
)

func TestVersionGraphTablesOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the version graph tables against Postgres")
	}
	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	ctx := context.Background()

	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer base.Close()
	schema := fmt.Sprintf("version_graph_orm_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect schema pool: %v", err)
	}
	if _, err := pool.Exec(ctx, string(createSQL)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatalf("connect generated orm: %v", err)
	}
	defer db.Close()

	cook, err := types.ParseIdentityUUID("5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90")
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithUserID(ctx, cook)

	recipe, err := db.Recipe.CreateOne(ctx, &types.Recipe{Title: "Bread"})
	if err != nil {
		t.Fatalf("create recipe: %v", err)
	}
	main, err := db.RecipeRef.CreateOne(ctx, &types.RecipeRef{Root: *recipe, Name: "main"})
	if err != nil {
		t.Fatalf("create main ref: %v", err)
	}
	draft, err := db.RecipeRef.CreateOne(ctx, &types.RecipeRef{Root: *recipe, Name: "draft", ParentRef: main})
	if err != nil {
		t.Fatalf("create draft ref: %v", err)
	}
	step := func(ref *types.RecipeRef, entityKey *types.IdentityUUID, instruction string) (*types.Step, error) {
		return db.Step.CreateOne(ctx, &types.Step{
			Recipe:      *recipe,
			Ref:         *ref,
			EntityKey:   entityKey,
			Position:    1,
			Instruction: instruction,
			Timings:     types.GenericJSON(` + "`" + `{"knead": 10}` + "`" + `),
		})
	}

	// The database generates entityKey on insert; a change set overrides
	// the same entity with its own row.
	mix, err := step(main, nil, "Mix")
	if err != nil {
		t.Fatalf("create step on main: %v", err)
	}
	if mix.EntityKey == nil {
		t.Fatal("the step on main came back without a generated entityKey")
	}
	override, err := step(draft, mix.EntityKey, "Mix well")
	if err != nil {
		t.Fatalf("the same entityKey on a second ref was refused: %v", err)
	}
	if *override.EntityKey != *mix.EntityKey || *override.Id == *mix.Id {
		t.Fatalf("override = %+v, want the entityKey of %+v on a row of its own", override, mix)
	}

	// One row per (entityKey, ref).
	_, err = step(draft, mix.EntityKey, "Mix twice")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "uq_step_entity_ref" {
		t.Fatalf("a second row for one (entityKey, ref) = %v, want a unique violation of uq_step_entity_ref", err)
	}

	// A ref that member rows reference cannot be deleted.
	_, err = pool.Exec(ctx, "DELETE FROM recipe_ref WHERE id = $1", draft.Id.ToUUID())
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" || pgErr.ConstraintName != "fk_step_ref_id" {
		t.Fatalf("deleting a referenced ref = %v, want a foreign key violation of fk_step_ref_id", err)
	}

	// A patch pins the member row version it names against pruning. Both
	// steps reach version 3; the patch names version 1 of the first.
	rest, err := step(main, nil, "Rest")
	if err != nil {
		t.Fatalf("create second step: %v", err)
	}
	for _, id := range []*types.IdentityUUID{mix.Id, rest.Id} {
		for _, instruction := range []string{"again", "once more"} {
			if _, err := pool.Exec(ctx, "UPDATE step SET instruction = $1 WHERE id = $2", instruction, id.ToUUID()); err != nil {
				t.Fatalf("update step: %v", err)
			}
		}
	}
	commit, err := db.RecipeCommit.CreateOne(ctx, &types.RecipeCommit{Root: *recipe, Ref: *main, SchemaEpoch: 1, ContentHash: "sha256:bread"})
	if err != nil {
		t.Fatalf("create commit: %v", err)
	}
	if _, err := db.RecipePatch.CreateOne(ctx, &types.RecipePatch{
		Commit:        *commit,
		EntityKind:    types.RecipeEntityKind_Step,
		EntityKey:     *mix.EntityKey,
		EntityId:      *mix.Id,
		EntityVersion: 1,
		Operation:     types.RecipePatchOperation_Add,
	}); err != nil {
		t.Fatalf("create patch: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE step_history SET recorded_at = now() - interval '400 days'"); err != nil {
		t.Fatalf("age history: %v", err)
	}
	var pruned int64
	if err := pool.QueryRow(ctx, "SELECT step_prune_history(365)").Scan(&pruned); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if pruned != 3 {
		t.Fatalf("pruned %d history rows, want 3: version 2 of the pinned step and versions 1 and 2 of the other", pruned)
	}
	for _, tc := range []struct {
		id   *types.IdentityUUID
		want []int64
	}{
		{mix.Id, []int64{1, 3}},
		{rest.Id, []int64{3}},
	} {
		rows, err := pool.Query(ctx, "SELECT _version FROM step_history WHERE id = $1 ORDER BY _version", tc.id.ToUUID())
		if err != nil {
			t.Fatalf("read history: %v", err)
		}
		var got []int64
		for rows.Next() {
			var version int64
			if err := rows.Scan(&version); err != nil {
				t.Fatalf("scan history: %v", err)
			}
			got = append(got, version)
		}
		rows.Close()
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("history versions of %v = %v, want %v", *tc.id, got, tc.want)
		}
	}

	// The module's database names no import permission (#1043), so its
	// facade's writes take no time, whatever permissions they pass.
	g := db.RecipeGraph()
	loaf, err := db.Recipe.CreateOne(ctx, &types.Recipe{Title: "Loaf"})
	if err != nil {
		t.Fatalf("create loaf: %v", err)
	}
	line, err := g.CreatePrimary(ctx, *loaf.Id, "main")
	if err != nil {
		t.Fatalf("CreatePrimary: %v", err)
	}
	change, err := g.Branch(ctx, *line.Id, "imported")
	if err != nil {
		t.Fatalf("Branch: %v", err)
	}
	edits := RecipeEdits{Step: GraphEdits[types.Step]{Upsert: []*types.Step{{Position: 1, Instruction: "Mix", Timings: types.GenericJSON("{}")}}}}
	const at = "2019-03-04T05:06:07Z"
	for _, permissions := range [][]string{{"recipes.import"}, {"recipes"}, nil} {
		if _, err := g.SaveWith(ctx, *change.Id, change.Version, edits, RecipeSaveOptions{At: at, Permissions: permissions}); !errors.Is(err, ErrImportForbidden) {
			t.Fatalf("a save at a time on a graph with no import permission = %v, want ErrImportForbidden", err)
		}
	}
	kept, err := g.SaveWith(ctx, *change.Id, change.Version, edits, RecipeSaveOptions{})
	if err != nil {
		t.Fatalf("a save that names no time: %v", err)
	}
	if _, err := g.Commit(ctx, *change.Id, kept.Ref.Version, RecipeCommitOptions{At: at, Permissions: []string{"recipes.import"}}); !errors.Is(err, ErrImportForbidden) {
		t.Fatalf("a commit at a time on a graph with no import permission = %v, want ErrImportForbidden", err)
	}
	if _, err := g.Commit(ctx, *change.Id, kept.Ref.Version, RecipeCommitOptions{}); err != nil {
		t.Fatalf("a commit that names no time: %v", err)
	}
	if _, err := g.Merge(ctx, *change.Id, *line.Id, line.Version, nil, RecipeCommitOptions{At: at, Permissions: []string{"recipes.import"}}); !errors.Is(err, ErrImportForbidden) {
		t.Fatalf("a merge at a time on a graph with no import permission = %v, want ErrImportForbidden", err)
	}
}
`
