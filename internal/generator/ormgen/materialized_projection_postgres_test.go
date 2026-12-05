package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
)

// TestMaterializedProjectionRefreshOnPostgres generates a Go ORM over a
// materialized TransactionListRow projection, applies the generated DDL
// (CREATE MATERIALIZED VIEW + unique index) to Postgres, inserts a row,
// verifies stale reads before refresh, then exercises both blocking Refresh
// and REFRESH MATERIALIZED VIEW CONCURRENTLY (#664).
func TestMaterializedProjectionRefreshOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, financesFixture))
	if err != nil {
		t.Fatalf("load %s: %v", financesFixture, err)
	}
	schema.Types["TransactionListRow"].Projection.Materialized = true
	ormDir := generateORMModuleOf(t, schema, financesFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "matview_refresh_test.go"), []byte(matviewRefreshORMTest), 0o644); err != nil {
		t.Fatalf("write matview refresh test: %v", err)
	}
	out := runORMModule(t, ormDir)
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestMaterializedProjectionRefresh") {
		t.Fatalf("the generated ORM did not run TestMaterializedProjectionRefresh:\n%s", out)
	}
}

var matviewRefreshORMTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-finances-db"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMaterializedProjectionRefresh(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "matview_refresh", 1) + `
	alice, err := types.ParseIdentityUUID("TKbHsHDO6x9RCjbs5c2u4")
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithUserID(ctx, alice)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	day := func(d int) types.TemporalDateTime {
		return types.TemporalDateTime(time.Date(2026, 2, d, 12, 0, 0, 0, time.UTC))
	}

	ann, err := db.User.CreateOne(ctx, &types.User{Email: "ann@example.com", Name: "Ann", CreatedAt: day(1)})
	must(err)
	bank, err := db.Provider.CreateOne(ctx, &types.Provider{Name: "First Bank", Slug: "first-bank"})
	must(err)
	checking, err := db.Account.CreateOne(ctx, &types.Account{Name: "Checking", Slug: "checking", Provider: types.Provider{Id: bank.Id}, Owner: &types.User{Id: ann.Id}})
	must(err)

	// Insert first line item; materialized view is still empty until refreshed.
	first, err := db.LineItem.CreateOne(ctx, &types.LineItem{
		Name: "Rent", Amount: 2000, Date: day(1), Account: types.Account{Id: checking.Id},
	})
	must(err)
	before, _, err := db.TransactionListRow().FindMany(ctx, nil, &TransactionListRowFindOptions{SkipCount: true})
	must(err)
	if len(before) != 0 {
		t.Fatalf("before refresh: got %d rows, want 0", len(before))
	}

	// Blocking refresh populates the view.
	must(db.TransactionListRow().Refresh(ctx, nil))
	afterBlocking, _, err := db.TransactionListRow().FindMany(ctx, nil, &TransactionListRowFindOptions{SkipCount: true})
	must(err)
	if len(afterBlocking) != 1 || afterBlocking[0].Id != *first.Id || afterBlocking[0].Name != "Rent" {
		t.Fatalf("after blocking refresh: got %+v", afterBlocking)
	}

	// Insert a second row, then refresh CONCURRENTLY (requires the generated unique index).
	second, err := db.LineItem.CreateOne(ctx, &types.LineItem{
		Name: "Coffee", Amount: 5, Date: day(2), Account: types.Account{Id: checking.Id},
	})
	must(err)
	must(db.TransactionListRow().Refresh(ctx, &ProjectionRefreshOptions{Concurrently: true}))
	afterConcurrent, _, err := db.TransactionListRow().FindMany(ctx, nil, &TransactionListRowFindOptions{
		OrderBy:   []TransactionListRowOrderBy{{Field: TransactionListRowOrderByAmount}},
		SkipCount: true,
	})
	must(err)
	if len(afterConcurrent) != 2 || afterConcurrent[0].Id != *second.Id || afterConcurrent[1].Id != *first.Id {
		t.Fatalf("after concurrent refresh: got %+v", afterConcurrent)
	}
}
`
