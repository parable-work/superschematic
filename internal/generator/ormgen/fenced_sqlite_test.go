package ormgen

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestFencesOnSQLite generates the ORM module of fixture-fenced-db with its
// SQLite repositories and SQLite DDL (including all four @fenced triggers),
// and runs UpdateOne, UpdateOneIf<Field>, soft deletes, and fence trigger
// refusal mapping against a real SQLite database (D119).
func TestFencesOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite compile and run check in -short mode")
	}
	runSQLiteModuleTest(t, fencedFixture, fencedSQLiteORMTest, "TestFencesOnSQLite")
}

// TestBehaviorFencesOnSQLite exercises a behavior table (Workflow on Order)
// carrying a @fenced column: the core adapter advances the fence on covered
// UpdateOne and Workflow Transition writes, leaves it alone on uncovered
// writes, UpdateOneIfPlanVersion performs compare-and-set through the core,
// and a skipped fence write maps the SQLite trigger abort to *pgconn.PgError
// 23514 naming order_plan_version_fence (D119).
func TestBehaviorFencesOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite behavior fence test in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, workflowFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", workflowFixture, err)
	}
	zero := "0"
	order := schema.Types["Order"]
	order.Fields = append(order.Fields, &ir.FieldDef{
		Name:     "planVersion",
		TypeRef:  ir.TypeRef{Name: "Generic.Int64"},
		Required: true,
		Default:  &zero,
	})
	order.Fences = []*ir.Fence{{Field: "planVersion", Covers: []string{"title", "status"}}}
	if _, ok := schema.Scalars["Generic.Int64"]; !ok {
		schema.Scalars["Generic.Int64"] = &ir.ScalarDef{
			Name:              "Generic.Int64",
			LanguagePrimitive: "number",
			TypeMappings:      map[string]string{"go": "int64", "sql": "BIGINT"},
		}
	}

	paths := testpaths.Local(t)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	typesModule := "example.com/schemas/types/go/" + workflowFixture
	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "go", workflowFixture)
	ormDir := filepath.Join(root, "orm", workflowFixture)

	typesOutput, err := typegen.Generate(schema, typegen.Options{SchemaName: workflowFixture, ModulePath: typesModule, Registry: reg, Clock: clock})
	if err != nil {
		t.Fatalf("generate types: %v", err)
	}
	if err := typegen.SetReplacePaths(typesOutput, paths, typesDir); err != nil {
		t.Fatalf("set types replace paths: %v", err)
	}
	if err := typegen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("write types: %v", err)
	}

	ormOutput, err := Generate(schema, Options{
		SchemaName:  workflowFixture,
		ModulePath:  "example.com/schemas/orm/" + workflowFixture,
		TypesModule: typesModule,
		Registry:    reg,
		Clock:       clock,
		SQLite:      true,
	})
	if err != nil {
		t.Fatalf("generate orm: %v", err)
	}
	if err := SetReplacePaths(ormOutput, paths, ormDir); err != nil {
		t.Fatalf("set orm replace paths: %v", err)
	}
	if err := WriteORM(ormOutput, ormDir); err != nil {
		t.Fatalf("write orm: %v", err)
	}

	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: workflowFixture})
	if err != nil {
		t.Fatalf("generate ddl: %v", err)
	}
	if err := sqlgen.WriteDDL(ddl, filepath.Join(ormDir, "testdata")); err != nil {
		t.Fatalf("write ddl: %v", err)
	}
	createSQL := filepath.Join(ormDir, "testdata", "create.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)

	runSQLiteTestIn(t, ormDir, schema, workflowFixture, behaviorFencedSQLiteORMTest, "TestBehaviorFencesOnSQLite")
}

const fencedSQLiteORMTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	types "example.com/schemas/types/go/fixture-fenced-db"
	"github.com/jackc/pgx/v5/pgconn"
	_ "modernc.org/sqlite"
)

func TestFencesOnSQLite(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fenced.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	sqlDB.SetMaxOpenConns(1)

	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite ddl: %v", err)
	}
	if _, err := sqlDB.Exec(string(ddl)); err != nil {
		t.Fatalf("apply sqlite ddl: %v", err)
	}

	var triggers int
	if err := sqlDB.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE '%\\_fence' ESCAPE '\\'").Scan(&triggers); err != nil {
		t.Fatalf("count fence triggers: %v", err)
	}
	if triggers != 4 {
		t.Fatalf("sqlite.sql holds %d fence triggers, want 4", triggers)
	}

	ctx := WithUserID(context.Background(), types.NewUUID())
	db, err := OpenSQLite(ctx, sqlDB)
	if err != nil {
		t.Fatalf("open sqlite orm: %v", err)
	}
	text := func(s string) *string { return &s }
	count := func(n int64) *types.GenericInt64 { v := types.GenericInt64(n); return &v }

	created, err := db.Delivery.CreateOne(ctx, &types.Delivery{Address: "1 Main St"})
	if err != nil {
		t.Fatalf("create delivery: %v", err)
	}
	id := *created.Id
	if created.PlanVersion != 0 || created.RunVersion != 0 {
		t.Fatalf("initial counters = (%d, %d), want (0, 0)", created.PlanVersion, created.RunVersion)
	}

	// Matching UpdateOneIfPlanVersion advances planVersion by one and leaves runVersion alone.
	updated, err := db.Delivery.UpdateOneIfPlanVersion(ctx, id, 0, &DeliveryUpdate{Address: text("2 Main St")})
	if err != nil {
		t.Fatalf("UpdateOneIfPlanVersion(0): %v", err)
	}
	if updated.PlanVersion != 1 || updated.RunVersion != 0 || updated.Address != "2 Main St" {
		t.Fatalf("after CAS(0): %+v", updated)
	}

	// Stale expected counter returns ErrVersionConflict without modifying the row.
	if _, err := db.Delivery.UpdateOneIfPlanVersion(ctx, id, 0, &DeliveryUpdate{Address: text("3 Main St")}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale UpdateOneIfPlanVersion(0) = %v, want ErrVersionConflict", err)
	}
	still, err := db.Delivery.GetOne(ctx, id, nil)
	if err != nil || still.Address != "2 Main St" || still.PlanVersion != 1 {
		t.Fatalf("row after stale CAS = %+v, %v", still, err)
	}

	// Uncovered field update with UpdateOneIfPlanVersion still advances planVersion once.
	noted, err := db.Delivery.UpdateOneIfPlanVersion(ctx, id, 1, &DeliveryUpdate{Note: text("ring twice")})
	if err != nil || noted.PlanVersion != 2 || noted.RunVersion != 0 {
		t.Fatalf("uncovered UpdateOneIfPlanVersion(1) = %+v, %v", noted, err)
	}

	// Setting PlanVersion in update alongside UpdateOneIfPlanVersion is refused.
	if _, err := db.Delivery.UpdateOneIfPlanVersion(ctx, id, 2, &DeliveryUpdate{Address: text("4 Main St"), PlanVersion: count(3)}); err == nil || !strings.Contains(err.Error(), "leave PlanVersion unset") {
		t.Fatalf("setting PlanVersion in UpdateOneIfPlanVersion = %v, want refusal", err)
	}

	// Independent fence UpdateOneIfRunVersion succeeds at 0.
	runUpdated, err := db.Delivery.UpdateOneIfRunVersion(ctx, id, 0, &DeliveryUpdate{Attempts: count(1)})
	if err != nil || runUpdated.PlanVersion != 2 || runUpdated.RunVersion != 1 {
		t.Fatalf("UpdateOneIfRunVersion(0) = %+v, %v", runUpdated, err)
	}

	// Direct UpdateOne skipping a fence value trips the SQLite trigger and
	// sqliteConstraint maps it to Postgres check_violation 23514 naming delivery_plan_version_fence.
	_, err = db.Delivery.UpdateOne(ctx, id, &DeliveryUpdate{Address: text("9 Bad St"), PlanVersion: count(9)})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("skipped fence write = %v, want *pgconn.PgError", err)
	}
	if pgErr.Code != "23514" || pgErr.ConstraintName != "delivery_plan_version_fence" {
		t.Fatalf("pgErr = Code:%q Constraint:%q, want 23514 / delivery_plan_version_fence", pgErr.Code, pgErr.ConstraintName)
	}

	// Missing key returns plain ErrNotFound, NOT ErrVersionConflict.
	if _, err := db.Delivery.UpdateOneIfPlanVersion(ctx, types.NewUUID(), 0, &DeliveryUpdate{Address: text("none")}); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrVersionConflict) {
		t.Fatalf("missing key = %v, want plain ErrNotFound", err)
	}

	// Soft-deleted Depot returns plain ErrNotFound, NOT ErrVersionConflict.
	depot, err := db.Depot.CreateOne(ctx, &types.Depot{Name: "North", Capacity: 10})
	if err != nil {
		t.Fatalf("create depot: %v", err)
	}
	if _, err := db.Depot.UpdateOneIfRevision(ctx, *depot.Id, 0, &DepotUpdate{Name: text("North Yard")}); err != nil {
		t.Fatalf("UpdateOneIfRevision(0): %v", err)
	}
	if err := db.Depot.DeleteOne(ctx, *depot.Id); err != nil {
		t.Fatalf("soft delete depot: %v", err)
	}
	if _, err := db.Depot.UpdateOneIfRevision(ctx, *depot.Id, 2, &DepotUpdate{Name: text("After Delete")}); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrVersionConflict) {
		t.Fatalf("soft-deleted Depot UpdateOneIfRevision = %v, want plain ErrNotFound", err)
	}
}
`

const behaviorFencedSQLiteORMTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-workflow-db"
	"github.com/jackc/pgx/v5/pgconn"
	_ "modernc.org/sqlite"
)

func TestBehaviorFencesOnSQLite(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "workflow_fenced.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	sqlDB.SetMaxOpenConns(1)

	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite ddl: %v", err)
	}
	if _, err := sqlDB.Exec(string(ddl)); err != nil {
		t.Fatalf("apply sqlite ddl: %v", err)
	}

	ctx := WithUserID(context.Background(), types.NewUUID())
	db, err := OpenSQLite(ctx, sqlDB)
	if err != nil {
		t.Fatalf("open sqlite orm: %v", err)
	}
	text := func(s string) *string { return &s }
	count := func(n int64) *types.GenericInt64 { v := types.GenericInt64(n); return &v }
	now := types.TemporalDateTime(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))

	created, err := db.Order.CreateOne(ctx, &OrderCreate{Title: "First"})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	id := *created.Id
	if created.PlanVersion != 0 || created.Status != "draft" {
		t.Fatalf("initial order = %+v, want planVersion=0 status=draft", created)
	}

	// Covered field update through the core advances planVersion to 1.
	updated, err := db.Order.UpdateOne(ctx, id, &OrderUpdate{Title: text("Second")})
	if err != nil {
		t.Fatalf("UpdateOne(covered): %v", err)
	}
	if updated.PlanVersion != 1 || updated.Title != "Second" {
		t.Fatalf("after covered UpdateOne: %+v", updated)
	}

	// Uncovered field update through the core leaves planVersion at 1.
	stamped, err := db.Order.UpdateOne(ctx, id, &OrderUpdate{PlacedAt: &now})
	if err != nil {
		t.Fatalf("UpdateOne(uncovered): %v", err)
	}
	if stamped.PlanVersion != 1 {
		t.Fatalf("after uncovered UpdateOne: planVersion=%d, want 1", stamped.PlanVersion)
	}

	// Workflow Transition writes status (covered by planVersion), advancing planVersion to 2.
	if _, err := db.Order.Status().Transition(ctx, id, OrderStatusTransitionParams{To: OrderStatusStatePaid}); err != nil {
		t.Fatalf("Status.Transition(paid): %v", err)
	}
	afterTransition, err := db.Order.GetOne(ctx, id, nil)
	if err != nil {
		t.Fatalf("GetOne after transition: %v", err)
	}
	if afterTransition.Status != "paid" || afterTransition.PlanVersion != 2 {
		t.Fatalf("after transition: status=%q planVersion=%d, want paid / 2", afterTransition.Status, afterTransition.PlanVersion)
	}

	// Matching UpdateOneIfPlanVersion advances planVersion to 3.
	casUpdated, err := db.Order.UpdateOneIfPlanVersion(ctx, id, 2, &OrderUpdate{Title: text("Third")})
	if err != nil {
		t.Fatalf("UpdateOneIfPlanVersion(2): %v", err)
	}
	if casUpdated.PlanVersion != 3 || casUpdated.Title != "Third" {
		t.Fatalf("after CAS(2): %+v", casUpdated)
	}

	// Stale UpdateOneIfPlanVersion returns ErrVersionConflict without modifying the row.
	if _, err := db.Order.UpdateOneIfPlanVersion(ctx, id, 2, &OrderUpdate{Title: text("Stale")}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale UpdateOneIfPlanVersion(2) = %v, want ErrVersionConflict", err)
	}
	still, err := db.Order.GetOne(ctx, id, nil)
	if err != nil || still.Title != "Third" || still.PlanVersion != 3 {
		t.Fatalf("row after stale CAS = %+v, %v", still, err)
	}

	// Setting PlanVersion alongside UpdateOneIfPlanVersion is refused.
	if _, err := db.Order.UpdateOneIfPlanVersion(ctx, id, 3, &OrderUpdate{Title: text("Bad"), PlanVersion: count(4)}); err == nil || !strings.Contains(err.Error(), "leave PlanVersion unset") {
		t.Fatalf("setting PlanVersion in CAS = %v, want refusal", err)
	}

	// Uncovered field update with UpdateOneIfPlanVersion still advances planVersion once.
	later := types.TemporalDateTime(time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC))
	uncoveredCAS, err := db.Order.UpdateOneIfPlanVersion(ctx, id, 3, &OrderUpdate{PlacedAt: &later})
	if err != nil || uncoveredCAS.PlanVersion != 4 {
		t.Fatalf("uncovered UpdateOneIfPlanVersion(3) = %+v, %v", uncoveredCAS, err)
	}

	// Direct UpdateOne skipping planVersion trips the SQLite fence trigger and
	// sqliteBehaviorError maps it to *pgconn.PgError 23514 / order_plan_version_fence.
	_, err = db.Order.UpdateOne(ctx, id, &OrderUpdate{Title: text("Skipped"), PlanVersion: count(99)})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("skipped fence write on behavior table = %v, want *pgconn.PgError", err)
	}
	if pgErr.Code != "23514" || pgErr.ConstraintName != "order_plan_version_fence" {
		t.Fatalf("pgErr = Code:%q Constraint:%q, want 23514 / order_plan_version_fence", pgErr.Code, pgErr.ConstraintName)
	}

	// Missing key returns plain ErrNotFound, NOT ErrVersionConflict.
	if _, err := db.Order.UpdateOneIfPlanVersion(ctx, types.NewUUID(), 0, &OrderUpdate{Title: text("None")}); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrVersionConflict) {
		t.Fatalf("missing key CAS = %v, want plain ErrNotFound", err)
	}
}
`
