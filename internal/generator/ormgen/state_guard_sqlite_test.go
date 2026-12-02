package ormgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// TestStateGuardOnSQLite generates a SQLite ORM module with a @stateMachine
// guard trigger alongside a @fenced trigger on the same table and verifies
// against a real SQLite database that sqliteConstraint maps state-guard
// SQLITE_CONSTRAINT_TRIGGER aborts to Postgres 23514 naming
// <table>_<column>_transition_guard while keeping @fenced triggers distinct
// (D118, #686).
func TestStateGuardOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite compile and run check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fencedFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fencedFixture, err)
	}
	schema.Enums["DepotState"] = &ir.EnumDef{
		Name: "DepotState",
		Values: []ir.EnumValueDef{
			{Name: "Open", SerializedAs: "open"},
			{Name: "Closed", SerializedAs: "closed"},
		},
	}
	open := "open"
	depot := schema.Types["Depot"]
	depot.Fields = append(depot.Fields, &ir.FieldDef{
		Name:     "state",
		TypeRef:  ir.TypeRef{Name: "DepotState"},
		Required: true,
		Default:  &open,
	})
	depot.StateMachines = []*ir.StateMachine{{
		Field:       "state",
		Terminal:    []string{"closed"},
		Transitions: []*ir.StateTransition{{From: "open", To: []string{"closed"}}},
	}}

	ormDir := generateORMModuleOf(t, schema, fencedFixture, func(o *Options) { o.SQLite = true })
	runSQLiteTestIn(t, ormDir, schema, fencedFixture, stateGuardSQLiteORMTest, "TestStateGuardOnSQLite")
}

const stateGuardSQLiteORMTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	types "example.com/schemas/types/go/fixture-fenced-db"
	"github.com/jackc/pgx/v5/pgconn"
	_ "modernc.org/sqlite"
)

func TestStateGuardOnSQLite(t *testing.T) {
	raw, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = raw.Close() }()
	raw.SetMaxOpenConns(1)

	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite ddl: %v", err)
	}
	if _, err := raw.Exec(string(ddl)); err != nil {
		t.Fatalf("exec ddl: %v", err)
	}
	ctx := WithUserID(context.Background(), types.NewUUID())
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatalf("open sqlite orm: %v", err)
	}

	created, err := db.Depot.CreateOne(ctx, &types.Depot{Name: "South", Capacity: 5, State: types.DepotState_Open})
	if err != nil {
		t.Fatalf("create depot: %v", err)
	}
	id := *created.Id
	closed := types.DepotState_Closed
	open := types.DepotState_Open

	// Allowed transition open -> closed succeeds.
	if _, err := db.Depot.UpdateOne(ctx, id, &DepotUpdate{State: &closed}); err != nil {
		t.Fatalf("open -> closed: %v", err)
	}

	// Disallowed transition closed -> open trips the SQLite state-guard trigger
	// and maps to Postgres 23514 naming depot_state_transition_guard.
	_, err = db.Depot.UpdateOne(ctx, id, &DepotUpdate{State: &open})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("closed -> open = %v, want *pgconn.PgError", err)
	}
	wantMsg := "depot.state cannot make this move: its state machine does not list it"
	if pgErr.Code != "23514" || pgErr.ConstraintName != "depot_state_transition_guard" || pgErr.Message != wantMsg {
		t.Fatalf("pgErr = Code:%q Constraint:%q Message:%q", pgErr.Code, pgErr.ConstraintName, pgErr.Message)
	}

	// @fenced trigger on the same table still maps cleanly to depot_revision_fence.
	badRev := types.GenericInt64(9)
	name := "North"
	_, err = db.Depot.UpdateOne(ctx, id, &DepotUpdate{Name: &name, Revision: &badRev})
	pgErr = nil
	if !errors.As(err, &pgErr) {
		t.Fatalf("skipped fence = %v, want *pgconn.PgError", err)
	}
	if pgErr.Code != "23514" || pgErr.ConstraintName != "depot_revision_fence" {
		t.Fatalf("fence pgErr = Code:%q Constraint:%q, want 23514 / depot_revision_fence", pgErr.Code, pgErr.ConstraintName)
	}
}
`
