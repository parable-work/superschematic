package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
)

// TestProjectionFieldsOnPostgres verifies Go member selection on a
// projection's GetOne, FindOne, FindMany, and FindPage against Postgres (#664).
func TestProjectionFieldsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, financesFixture))
	if err != nil {
		t.Fatalf("load %s: %v", financesFixture, err)
	}
	ormDir := generateORMModuleOf(t, schema, financesFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "projection_fields_test.go"), []byte(projectionFieldsORMTest), 0o644); err != nil {
		t.Fatalf("write projection fields test: %v", err)
	}
	out := runORMModule(t, ormDir)
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestProjectionFields") {
		t.Fatalf("the generated ORM did not run TestProjectionFields:\n%s", out)
	}
}

var projectionFieldsORMTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-finances-db"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestProjectionFields(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "proj_fields", 1) + `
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

	first, err := db.LineItem.CreateOne(ctx, &types.LineItem{
		Name: "Rent", Amount: 2000, Date: day(1), Account: types.Account{Id: checking.Id},
	})
	must(err)
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{
		Name: "Coffee", Amount: 5, Date: day(2), Account: types.Account{Id: checking.Id},
	})
	must(err)

	// 1. GetOne without options selects all columns (backward compatible).
	full, err := db.TransactionListRow().GetOne(ctx, *first.Id)
	must(err)
	if full.Name != "Rent" || full.Amount != 2000 || full.AccountName != "Checking" {
		t.Fatalf("full GetOne = %+v", full)
	}

	// 2. GetOne with partial Fields selects only requested columns.
	partial, err := db.TransactionListRow().GetOne(ctx, *first.Id, &TransactionListRowGetOptions{
		Fields: TransactionListRowFields{Name: true, AccountName: true},
	})
	must(err)
	if partial.Name != "Rent" || partial.AccountName != "Checking" {
		t.Fatalf("partial GetOne selected fields = %+v", partial)
	}
	if partial.Amount != 0 || partial.Id != (types.IdentityUUID{}) {
		t.Fatalf("partial GetOne populated unselected fields: %+v", partial)
	}

	// 3. FindOne with partial Fields.
	one, err := db.TransactionListRow().FindOne(ctx, &TransactionListRowFilter{
		Name: &StringFilter{Eq: ptrStr("Coffee")},
	}, &TransactionListRowFindOptions{
		Fields: TransactionListRowFields{Amount: true},
	})
	must(err)
	if one.Amount != 5 || one.Name != "" || one.AccountName != "" {
		t.Fatalf("partial FindOne = %+v", one)
	}

	// 4. FindMany with partial Fields.
	many, total, err := db.TransactionListRow().FindMany(ctx, nil, &TransactionListRowFindOptions{
		Fields:  TransactionListRowFields{Name: true},
		OrderBy: []TransactionListRowOrderBy{{Field: TransactionListRowOrderByAmount}},
	})
	must(err)
	if total != 2 || len(many) != 2 {
		t.Fatalf("partial FindMany len=%d total=%d", len(many), total)
	}
	if many[0].Name != "Coffee" || many[0].Amount != 0 || many[1].Name != "Rent" || many[1].Amount != 0 {
		t.Fatalf("partial FindMany rows = %+v, %+v", many[0], many[1])
	}

	// 5. FindPage with partial Fields omitting Id still populates Next cursor and pages cleanly.
	p1, err := db.TransactionListRow().FindPage(ctx, nil, &TransactionListRowPageOptions{
		Fields: TransactionListRowFields{Name: true},
		Sort:   TransactionListRowSort{Field: TransactionListRowSortByAmount},
		Limit:  1,
	})
	must(err)
	if len(p1.Rows) != 1 || p1.Rows[0].Name != "Coffee" || p1.Rows[0].Amount != 0 || p1.Next == nil || p1.Next.Id == (types.IdentityUUID{}) {
		t.Fatalf("partial FindPage page 1 = %+v (row=%+v)", p1, p1.Rows)
	}
	p2, err := db.TransactionListRow().FindPage(ctx, nil, &TransactionListRowPageOptions{
		Fields: TransactionListRowFields{Name: true},
		Sort:   TransactionListRowSort{Field: TransactionListRowSortByAmount},
		After:  p1.Next,
		Limit:  1,
	})
	must(err)
	if len(p2.Rows) != 1 || p2.Rows[0].Name != "Rent" || p2.Rows[0].Amount != 0 || p2.Next != nil {
		t.Fatalf("partial FindPage page 2 = %+v (row=%+v)", p2, p2.Rows)
	}
}

func ptrStr(s string) *string { return &s }
`
