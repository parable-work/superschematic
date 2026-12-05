package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestNullableQueryPageKeysOnPostgres compiles and runs generated Go ORM
// methods for @query declarations whose leading page-key fields are nullable
// (D86, D112), exercising both ASC and DESC NULLS LAST ordering and paged
// orderBy options with nullable key fields against Postgres.
func TestNullableQueryPageKeysOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, queriesFixture))
	if err != nil {
		t.Fatal(err)
	}
	schema.Enums["BudgetSort"] = &ir.EnumDef{
		Name: "BudgetSort",
		Values: []ir.EnumValueDef{
			{Name: "BUDGET_ASC", SerializedAs: "budgetAsc"},
			{Name: "BUDGET_DESC", SerializedAs: "budgetDesc"},
		},
	}
	schema.Types["BudgetPageParams"] = &ir.TypeDef{
		Name: "BudgetPageParams",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "order", TypeRef: ir.TypeRef{Name: "BudgetSort"}, Required: false},
		},
	}
	schema.Types["BudgetPageRow"] = &ir.TypeDef{
		Name: "BudgetPageRow",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "budget", TypeRef: ir.TypeRef{Name: "Generic.Decimal"}, Required: false},
		},
	}
	schema.Types["CategoriesByBudget"] = &ir.TypeDef{
		Name: "CategoriesByBudget",
		Role: ir.RoleQuery,
		Query: &ir.QueryDef{
			Name:   "categoriesByBudget",
			Params: "BudgetPageParams",
			Row:    "BudgetPageRow",
			SQL:    "SELECT id, name, budget FROM category",
			OrderBy: &ir.QueryOrderBy{
				Param:   "order",
				Default: "budgetAsc",
				PageOptions: map[string]ir.QueryPageOrder{
					"budgetAsc":  {Key: []string{"budget", "id"}, Desc: false},
					"budgetDesc": {Key: []string{"budget", "id"}, Desc: true},
				},
			},
			Page: &ir.QueryPage{Key: []string{"id"}},
		},
	}
	schema.Types["CategoriesByBudgetOnlyParams"] = &ir.TypeDef{
		Name: "CategoriesByBudgetOnlyParams",
		Role: ir.RoleEmbeddedStruct,
	}
	schema.Types["CategoriesByBudgetAsc"] = &ir.TypeDef{
		Name: "CategoriesByBudgetAsc",
		Role: ir.RoleQuery,
		Query: &ir.QueryDef{
			Name:   "categoriesByBudgetAsc",
			Params: "CategoriesByBudgetOnlyParams",
			Row:    "BudgetPageRow",
			SQL:    "SELECT id, name, budget FROM category",
			Page:   &ir.QueryPage{Key: []string{"budget", "id"}, Desc: false},
		},
	}

	paths := testpaths.Local(t)
	root := t.TempDir()
	typesModule := "example.com/schemas/types/go/" + queriesFixture
	ormModule := "example.com/schemas/orm/" + queriesFixture
	typesDir := filepath.Join(root, "types", "go", queriesFixture)
	ormDir := filepath.Join(root, "orm", queriesFixture)
	fixedClock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

	typesOut, err := typegen.Generate(schema, typegen.Options{SchemaName: queriesFixture, ModulePath: typesModule, Clock: fixedClock})
	if err != nil {
		t.Fatal(err)
	}
	if err := typegen.SetReplacePaths(typesOut, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := typegen.WriteTypes(typesOut, typesDir); err != nil {
		t.Fatal(err)
	}

	ormOut, err := Generate(schema, Options{SchemaName: queriesFixture, ModulePath: ormModule, TypesModule: typesModule, SQLite: true, Clock: fixedClock})
	if err != nil {
		t.Fatal(err)
	}
	if err := SetReplacePaths(ormOut, paths, ormDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteORM(ormOut, ormDir); err != nil {
		t.Fatal(err)
	}

	sqlOut, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: queriesFixture, Clock: fixedClock})
	if err != nil {
		t.Fatal(err)
	}
	testdataDir := filepath.Join(ormDir, "testdata")
	if err := os.MkdirAll(testdataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sqlgen.WriteDDL(sqlOut, testdataDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ormDir, "nullable_query_page_test.go"), []byte(nullableQueryPageORMTest), 0o644); err != nil {
		t.Fatal(err)
	}

	out := runORMModule(t, ormDir)
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		return
	}
	if !strings.Contains(out, "--- PASS: TestNullableQueryPageOnPostgres") {
		t.Fatalf("generated ORM module did not pass TestNullableQueryPageOnPostgres:\n%s", out)
	}
}

const nullableQueryPageORMTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	types "example.com/schemas/types/go/fixture-queries-db"
)

func TestNullableQueryPageOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	}
	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	schema := fmt.Sprintf("nullqpage_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, string(createSQL)); err != nil {
		t.Fatal(err)
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}

	// Deterministic UUIDs so tiebreak order is fixed:
	// 1: Alpha (budget 100), 2: Beta (budget 100), 3: Gamma (budget 200), 4: Delta (null), 5: Epsilon (null).
	for _, row := range []struct {
		id, name string
		budget   any
	}{
		{"00000000-0000-0000-0000-000000000001", "Alpha", "100.00"},
		{"00000000-0000-0000-0000-000000000002", "Beta", "100.00"},
		{"00000000-0000-0000-0000-000000000003", "Gamma", "200.00"},
		{"00000000-0000-0000-0000-000000000004", "Delta", nil},
		{"00000000-0000-0000-0000-000000000005", "Epsilon", nil},
	} {
		if _, err := pool.Exec(ctx, "INSERT INTO category (id, name, budget) VALUES ($1, $2, $3)", row.id, row.name, row.budget); err != nil {
			t.Fatal(err)
		}
	}

	// Walk single-order query 1 row at a time (ASC NULLS LAST).
	var gotAsc []string
	var afterAsc *CategoriesByBudgetAscPageKey
	for i := 0; i < 10; i++ {
		page, err := db.Queries.CategoriesByBudgetAsc(ctx, types.CategoriesByBudgetOnlyParams{}, &QueryPageOptions[CategoriesByBudgetAscPageKey]{After: afterAsc, Limit: 1})
		if err != nil {
			t.Fatalf("asc page %d: %v", i, err)
		}
		for _, r := range page.Rows {
			gotAsc = append(gotAsc, r.Name)
		}
		if page.Next == nil {
			break
		}
		afterAsc = page.Next
	}
	if got := strings.Join(gotAsc, ","); got != "Alpha,Beta,Gamma,Delta,Epsilon" {
		t.Fatalf("categoriesByBudgetAsc = %s, want Alpha,Beta,Gamma,Delta,Epsilon", got)
	}

	// Walk orderBy paged query DESC NULLS LAST (Gamma, Beta, Alpha, Epsilon, Delta).
	desc := types.BudgetSort("budgetDesc")
	var gotDesc []string
	var afterDesc *CategoriesByBudgetPageKey
	for i := 0; i < 10; i++ {
		page, err := db.Queries.CategoriesByBudget(ctx, types.BudgetPageParams{Order: &desc}, &QueryPageOptions[CategoriesByBudgetPageKey]{After: afterDesc, Limit: 1})
		if err != nil {
			t.Fatalf("desc page %d: %v", i, err)
		}
		for _, r := range page.Rows {
			gotDesc = append(gotDesc, r.Name)
		}
		if page.Next == nil {
			break
		}
		afterDesc = page.Next
	}
	if got := strings.Join(gotDesc, ","); got != "Gamma,Beta,Alpha,Epsilon,Delta" {
		t.Fatalf("categoriesByBudget(budgetDesc) = %s, want Gamma,Beta,Alpha,Epsilon,Delta", got)
	}
}
`
