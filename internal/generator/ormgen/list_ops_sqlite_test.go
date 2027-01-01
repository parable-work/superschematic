package ormgen

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestListOpsPlainOptimisticSQLite verifies concurrent-safe Add/Remove list
// operations (#814) on a plain @optimistic table with _version and updatedAt
// against a real SQLite database: deduplication, disjoint add/remove (add
// wins), idempotent no-op preserving _version and updatedAt, WatchersMax
// returning ErrListLimit / *ListLimitError while re-adding an existing member
// at max succeeds, replacement conflict refusal, UpdateOneIfVersion, and two
// concurrent adds where both stay. Also checks the upsert refusal on SQLite
// and, when configured, Postgres.
func TestListOpsPlainOptimisticSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite list-ops compile and run check in -short mode")
	}
	const fixture = "fixture-optimistic-db"
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	schema.Types["Shelf"].Fields = append(schema.Types["Shelf"].Fields, &ir.FieldDef{
		Name:     "watchers",
		TypeRef:  ir.TypeRef{Name: "Identity.UUID", IsArray: true},
		Required: false,
	})
	ormDir := generateORMModuleOf(t, schema, fixture, func(o *Options) { o.SQLite = true })
	runSQLiteTestIn(t, ormDir, schema, fixture, listOpsPlainOptimisticSQLiteTest, "TestListOpsPlainOptimistic")
}

// TestListOpsBehaviorComposedSQLite verifies concurrent-safe Add/Remove list
// operations (#814) on a behavior-composed table (Workflow on Order) through
// rules.RunUpdate with ExecuteOptions.ListOps on SQLite: coreListOps wire
// encoding, updateColumns skipping, idempotent no-op preserving _version, max
// ceiling refusal (422 invalid_instance), re-adding existing member at max,
// mixed ordinary + list op update, replacement conflict refusal, and concurrent
// adds where both stay.
func TestListOpsBehaviorComposedSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite behavior list-ops compile and run check in -short mode")
	}
	const fixture = "fixture-workflow-db"
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	schema.Types["Order"].Fields = append(schema.Types["Order"].Fields, &ir.FieldDef{
		Name:     "watchers",
		TypeRef:  ir.TypeRef{Name: "Identity.UUID", IsArray: true},
		Required: false,
	})
	ormDir := generateORMModuleOf(t, schema, fixture, func(o *Options) {
		o.SQLite = true
		o.Registry = reg
	})
	runSQLiteTestIn(t, ormDir, schema, fixture, listOpsBehaviorComposedSQLiteTest, "TestListOpsBehaviorComposed")
}

// TestListOpsFencedSQLite verifies concurrent-safe Add/Remove list operations
// (#814) on a @fenced table (UpdateOneIfRevision) on SQLite, confirming both
// the Postgres and SQLite fenced code paths compile cleanly and that fenced
// no-op, conflict, and max-limit paths behave identically to _version.
func TestListOpsFencedSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SQLite fenced list-ops compile and run check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fencedFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fencedFixture, err)
	}
	schema.Types["Depot"].Fields = append(schema.Types["Depot"].Fields, &ir.FieldDef{
		Name:     "watchers",
		TypeRef:  ir.TypeRef{Name: "Identity.UUID", IsArray: true},
		Required: false,
	})
	ormDir := generateORMModuleOf(t, schema, fencedFixture, func(o *Options) { o.SQLite = true })
	runSQLiteTestIn(t, ormDir, schema, fencedFixture, listOpsFencedSQLiteTest, "TestListOpsFenced")
}

var listOpsPlainOptimisticSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-optimistic-db"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "modernc.org/sqlite"
)

func checkShelfUpsert(t *testing.T, repo ShelfRepositoryInterface) {
	ctx := WithUserID(context.Background(), types.NewUUID())
	id := types.NewUUID()
	input := &types.Shelf{Id: &id, Label: "Original"}
	watchers := []types.IdentityUUID{types.NewUUID()}
	const refusal = "UpsertOne does not support Add/Remove list operations on watchers; use UpdateOne"
	add := &ShelfUpdate{WatchersAdd: watchers}
	if _, err := repo.UpsertOne(ctx, input, ShelfUniqueById, add); err == nil || err.Error() != refusal {
		t.Fatalf("add on a new key: %v", err)
	}
	created, err := repo.UpsertOneResult(ctx, input, ShelfUniqueById, nil, nil)
	if err != nil || created.Status != UpsertInserted {
		t.Fatalf("insert after refusal: %+v, %v", created, err)
	}
	if _, err := repo.UpsertOne(ctx, input, ShelfUniqueById, add); err == nil || err.Error() != refusal {
		t.Fatalf("add on an existing key: %v", err)
	}
	replaced, err := repo.UpsertOne(ctx, input, ShelfUniqueById, &ShelfUpdate{Watchers: &watchers})
	if err != nil || !slices.Equal(replaced.Watchers, watchers) {
		t.Fatalf("replace watchers: %+v, %v", replaced, err)
	}
	label := "Changed"
	remove := &ShelfUpdate{WatchersRemove: watchers, Label: &label}
	if _, err := repo.UpsertOneResult(ctx, input, ShelfUniqueById, remove, &UpsertOptions{OnlyIfChanged: true}); err == nil || err.Error() != refusal {
		t.Fatalf("remove alongside a label update: %v", err)
	}
	got, err := repo.GetOne(ctx, id, nil)
	if err != nil || got.Label != "Original" || got.Version != replaced.Version || !slices.Equal(got.Watchers, watchers) {
		t.Fatalf("shelf after refusal: %+v, %v", got, err)
	}
}

func TestListOpsPlainOptimistic(t *testing.T) {
	t.Run("upsert-postgres", func(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "shelf_upsert", 1) + `
		checkShelfUpsert(t, db.Shelf)
	})
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "optimistic.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = raw.Close() }()

	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite ddl: %v", err)
	}
	if _, err := raw.Exec(string(ddl)); err != nil {
		t.Fatalf("exec ddl: %v", err)
	}
	actor := types.NewUUID()
	ctx := WithUserID(context.Background(), actor)
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatalf("open sqlite orm: %v", err)
	}
	t.Run("upsert-sqlite", func(t *testing.T) { checkShelfUpsert(t, db.Shelf) })

	u1, u2, u3, u4 := types.NewUUID(), types.NewUUID(), types.NewUUID(), types.NewUUID()
	created, err := db.Shelf.CreateOne(ctx, &types.Shelf{Label: "Top"})
	if err != nil {
		t.Fatalf("create shelf: %v", err)
	}
	id := *created.Id
	if created.Version != 1 {
		t.Fatalf("initial version = %d, want 1", created.Version)
	}

	// Conflict refusal: cannot combine replacement or SetNull with Add/Remove.
	whole := []types.IdentityUUID{u1}
	if _, err := db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{Watchers: &whole, WatchersAdd: []types.IdentityUUID{u2}}); err == nil {
		t.Fatal("expected error combining Watchers and WatchersAdd")
	}
	if _, err := db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{WatchersSetNull: true, WatchersRemove: []types.IdentityUUID{u2}}); err == nil {
		t.Fatal("expected error combining WatchersSetNull and WatchersRemove")
	}

	// Add from NULL with duplicates in input -> deduplicated in order.
	max2 := 2
	updated, err := db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{
		WatchersAdd: []types.IdentityUUID{u1, u2, u1},
		WatchersMax: &max2,
	})
	if err != nil {
		t.Fatalf("add u1,u2,u1: %v", err)
	}
	if !slices.Equal(updated.Watchers, []types.IdentityUUID{u1, u2}) {
		t.Fatalf("watchers = %v, want [%v %v]", updated.Watchers, u1, u2)
	}
	if updated.Version != 2 {
		t.Fatalf("version after add = %d, want 2", updated.Version)
	}
	verAt2 := updated.Version
	updatedAtAt2 := updated.UpdatedAt

	// Idempotent re-add when ALREADY at max == 2 succeeds as a no-op and preserves _version and updatedAt!
	time.Sleep(5 * time.Millisecond)
	noop, err := db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{
		WatchersAdd: []types.IdentityUUID{u1},
		WatchersMax: &max2,
	})
	if err != nil {
		t.Fatalf("idempotent re-add at max: %v", err)
	}
	if !slices.Equal(noop.Watchers, []types.IdentityUUID{u1, u2}) {
		t.Fatalf("watchers after noop = %v", noop.Watchers)
	}
	if noop.Version != verAt2 || !time.Time(noop.UpdatedAt).Equal(time.Time(updatedAtAt2)) {
		t.Fatalf("idempotent re-add mutated version (%d -> %d) or updatedAt (%v -> %v)", verAt2, noop.Version, updatedAtAt2, noop.UpdatedAt)
	}

	// Adding a 3rd entry past max == 2 fails with ErrListLimit / *ListLimitError and leaves _version untouched.
	_, err = db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{
		WatchersAdd: []types.IdentityUUID{u3},
		WatchersMax: &max2,
	})
	if !errors.Is(err, ErrListLimit) {
		t.Fatalf("add past max: err = %v, want ErrListLimit", err)
	}
	var limitErr *ListLimitError
	if !errors.As(err, &limitErr) || limitErr.Field != "watchers" || limitErr.Max != 2 {
		t.Fatalf("limitErr = %+v, want Field=watchers Max=2", limitErr)
	}

	// Disjoint add + remove: add wins when same ID is in both; removing u2 and adding u3 stays within max == 2.
	patched, err := db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{
		WatchersAdd:    []types.IdentityUUID{u1, u3},
		WatchersRemove: []types.IdentityUUID{u1, u2},
		WatchersMax:    &max2,
	})
	if err != nil {
		t.Fatalf("patch u1,u3 / remove u1,u2: %v", err)
	}
	if !slices.Equal(patched.Watchers, []types.IdentityUUID{u1, u3}) {
		t.Fatalf("watchers after patch = %v, want [%v %v]", patched.Watchers, u1, u3)
	}
	if patched.Version != 3 {
		t.Fatalf("version after patch = %d, want 3", patched.Version)
	}

	// UpdateOneIfVersion with stale version -> ErrVersionConflict; with matching version no-op -> unchanged; with matching version over max -> ErrListLimit.
	if _, err := db.Shelf.UpdateOneIfVersion(ctx, id, 1, &ShelfUpdate{WatchersRemove: []types.IdentityUUID{u3}}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale UpdateOneIfVersion = %v, want ErrVersionConflict", err)
	}
	if _, err := db.Shelf.UpdateOneIfVersion(ctx, id, 3, &ShelfUpdate{WatchersAdd: []types.IdentityUUID{u4}, WatchersMax: &max2}); !errors.Is(err, ErrListLimit) {
		t.Fatalf("over-max UpdateOneIfVersion = %v, want ErrListLimit", err)
	}
	if got, err := db.Shelf.UpdateOneIfVersion(ctx, id, 3, &ShelfUpdate{WatchersAdd: []types.IdentityUUID{u1}, WatchersMax: &max2}); err != nil || got.Version != 3 {
		t.Fatalf("noop UpdateOneIfVersion = %v (ver %v), want nil err and ver 3", err, got)
	}

	// Remove missing ID -> idempotent no-op preserving _version.
	if got, err := db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{WatchersRemove: []types.IdentityUUID{u4}}); err != nil || got.Version != 3 {
		t.Fatalf("remove missing = %v, %v", got, err)
	}

	// Remove all -> empty slice [].
	empty, err := db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{WatchersRemove: []types.IdentityUUID{u1, u3}})
	if err != nil {
		t.Fatalf("remove all: %v", err)
	}
	if len(empty.Watchers) != 0 {
		t.Fatalf("watchers after remove all = %v, want empty", empty.Watchers)
	}

	// Two concurrent adds where BOTH stay.
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, errs[0] = db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{WatchersAdd: []types.IdentityUUID{u2}})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[1] = db.Shelf.UpdateOne(ctx, id, &ShelfUpdate{WatchersAdd: []types.IdentityUUID{u4}})
	}()
	close(start)
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent add %d failed: %v", i, e)
		}
	}
	final, err := db.Shelf.GetOne(ctx, id, nil)
	if err != nil {
		t.Fatalf("get final: %v", err)
	}
	if len(final.Watchers) != 2 || !slices.Contains(final.Watchers, u2) || !slices.Contains(final.Watchers, u4) {
		t.Fatalf("final watchers after concurrent adds = %v, want both %v and %v", final.Watchers, u2, u4)
	}
}
`

var listOpsBehaviorComposedSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-workflow-db"
	"github.com/jackc/pgx/v5/pgxpool"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	_ "modernc.org/sqlite"
)

func checkOrderUpsert(t *testing.T, repo OrderRepositoryInterface) {
	ctx := WithUserID(context.Background(), types.NewUUID())
	row, err := repo.CreateOne(ctx, &OrderCreate{Title: "Original"})
	if err != nil {
		t.Fatal(err)
	}
	update := &OrderUpdate{WatchersAdd: []types.IdentityUUID{types.NewUUID()}}
	_, err = repo.UpsertOne(ctx, &OrderCreate{Id: row.Id, Title: row.Title}, OrderUniqueById, update)
	if err == nil || err.Error() != "UpsertOne does not support Add/Remove list operations on watchers; use UpdateOne" {
		t.Fatalf("add on a behavior-composed order: %v", err)
	}
}

func TestListOpsBehaviorComposed(t *testing.T) {
	t.Run("upsert-postgres", func(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "order_upsert", 1) + `
		checkOrderUpsert(t, db.Order)
	})
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "workflow.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = raw.Close() }()

	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite ddl: %v", err)
	}
	if _, err := raw.Exec(string(ddl)); err != nil {
		t.Fatalf("exec ddl: %v", err)
	}
	actor := types.NewUUID()
	ctx := WithUserID(context.Background(), actor)
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatalf("open sqlite orm: %v", err)
	}
	t.Run("upsert-sqlite", func(t *testing.T) { checkOrderUpsert(t, db.Order) })

	u1, u2, u3, u4 := types.NewUUID(), types.NewUUID(), types.NewUUID(), types.NewUUID()
	created, err := db.Order.CreateOne(ctx, &OrderCreate{Title: "Desk"})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	id := *created.Id
	if created.Version != 1 {
		t.Fatalf("initial version = %d, want 1", created.Version)
	}

	// Conflict refusal: cannot combine replacement or SetNull with Add/Remove.
	whole := []types.IdentityUUID{u1}
	if _, err := db.Order.UpdateOne(ctx, id, &OrderUpdate{Watchers: &whole, WatchersAdd: []types.IdentityUUID{u2}}); err == nil {
		t.Fatal("expected error combining Watchers and WatchersAdd")
	}

	// Add from NULL with duplicates -> deduplicated in order through rules.RunUpdate.
	max2 := 2
	updated, err := db.Order.UpdateOne(ctx, id, &OrderUpdate{
		WatchersAdd: []types.IdentityUUID{u1, u2, u1},
		WatchersMax: &max2,
	})
	if err != nil {
		t.Fatalf("add u1,u2,u1: %v", err)
	}
	if !slices.Equal(updated.Watchers, []types.IdentityUUID{u1, u2}) {
		t.Fatalf("watchers = %v, want [%v %v]", updated.Watchers, u1, u2)
	}
	if updated.Version != 2 {
		t.Fatalf("version after add = %d, want 2", updated.Version)
	}

	// Idempotent re-add at max == 2 succeeds without bumping _version!
	noop, err := db.Order.UpdateOne(ctx, id, &OrderUpdate{
		WatchersAdd: []types.IdentityUUID{u1},
		WatchersMax: &max2,
	})
	if err != nil {
		t.Fatalf("idempotent re-add at max: %v", err)
	}
	if noop.Version != 2 {
		t.Fatalf("idempotent re-add bumped version to %d, want 2", noop.Version)
	}

	// Adding a 3rd entry past max == 2 is refused by rules core with 422 invalid_instance.
	_, err = db.Order.UpdateOne(ctx, id, &OrderUpdate{
		WatchersAdd: []types.IdentityUUID{u3},
		WatchersMax: &max2,
	})
	refusal, ok := rules.AsRefusal(err)
	if !ok || refusal.Status != 422 || refusal.Code != rules.CodeInvalidInstance || refusal.Message != "watchers holds at most 2 entries" {
		t.Fatalf("add past max: err = %v (refusal %+v), want 422 invalid_instance 'watchers holds at most 2 entries'", err, refusal)
	}

	// Mixed ordinary field (Title) + disjoint list op (add wins over remove) in one UpdateOne.
	newTitle := "Standing Desk"
	mixed, err := db.Order.UpdateOne(ctx, id, &OrderUpdate{
		Title:          &newTitle,
		WatchersAdd:    []types.IdentityUUID{u1, u3},
		WatchersRemove: []types.IdentityUUID{u1, u2},
		WatchersMax:    &max2,
	})
	if err != nil {
		t.Fatalf("mixed update: %v", err)
	}
	if mixed.Title != newTitle || !slices.Equal(mixed.Watchers, []types.IdentityUUID{u1, u3}) {
		t.Fatalf("after mixed update: title=%q watchers=%v", mixed.Title, mixed.Watchers)
	}

	// Clear list, then two concurrent adds where BOTH stay.
	if _, err := db.Order.UpdateOne(ctx, id, &OrderUpdate{WatchersRemove: []types.IdentityUUID{u1, u3}}); err != nil {
		t.Fatalf("clear watchers: %v", err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, errs[0] = db.Order.UpdateOne(ctx, id, &OrderUpdate{WatchersAdd: []types.IdentityUUID{u2}})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[1] = db.Order.UpdateOne(ctx, id, &OrderUpdate{WatchersAdd: []types.IdentityUUID{u4}})
	}()
	close(start)
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent add %d failed: %v", i, e)
		}
	}
	final, err := db.Order.GetOne(ctx, id, nil)
	if err != nil {
		t.Fatalf("get final: %v", err)
	}
	if len(final.Watchers) != 2 || !slices.Contains(final.Watchers, u2) || !slices.Contains(final.Watchers, u4) {
		t.Fatalf("final watchers after concurrent adds = %v, want both %v and %v", final.Watchers, u2, u4)
	}
}
`

const listOpsFencedSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	types "example.com/schemas/types/go/fixture-fenced-db"
	_ "modernc.org/sqlite"
)

func TestListOpsFenced(t *testing.T) {
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "fenced.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = raw.Close() }()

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

	u1, u2 := types.NewUUID(), types.NewUUID()
	created, err := db.Depot.CreateOne(ctx, &types.Depot{Name: "North", Capacity: 10})
	if err != nil {
		t.Fatalf("create depot: %v", err)
	}
	id := *created.Id
	max1 := 1

	// UpdateOneIfRevision with matching revision adds watcher and bumps revision.
	updated, err := db.Depot.UpdateOneIfRevision(ctx, id, created.Revision, &DepotUpdate{
		WatchersAdd: []types.IdentityUUID{u1},
		WatchersMax: &max1,
	})
	if err != nil {
		t.Fatalf("fenced add: %v", err)
	}
	if updated.Revision != created.Revision+1 || !slices.Equal(updated.Watchers, []types.IdentityUUID{u1}) {
		t.Fatalf("after fenced add: rev=%d watchers=%v", updated.Revision, updated.Watchers)
	}

	// Idempotent no-op with matching revision leaves revision unchanged.
	noop, err := db.Depot.UpdateOneIfRevision(ctx, id, updated.Revision, &DepotUpdate{
		WatchersAdd: []types.IdentityUUID{u1},
		WatchersMax: &max1,
	})
	if err != nil {
		t.Fatalf("fenced noop: %v", err)
	}
	if noop.Revision != updated.Revision {
		t.Fatalf("fenced noop bumped revision from %d to %d", updated.Revision, noop.Revision)
	}

	// Matching revision over max returns ErrListLimit (not ErrVersionConflict).
	if _, err := db.Depot.UpdateOneIfRevision(ctx, id, updated.Revision, &DepotUpdate{
		WatchersAdd: []types.IdentityUUID{u2},
		WatchersMax: &max1,
	}); !errors.Is(err, ErrListLimit) {
		t.Fatalf("fenced over-max = %v, want ErrListLimit", err)
	}

	// Stale revision returns ErrVersionConflict.
	if _, err := db.Depot.UpdateOneIfRevision(ctx, id, created.Revision, &DepotUpdate{
		WatchersRemove: []types.IdentityUUID{u1},
	}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("fenced stale = %v, want ErrVersionConflict", err)
	}
}
`
