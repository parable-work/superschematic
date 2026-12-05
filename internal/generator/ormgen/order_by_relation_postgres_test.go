package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
)

// TestOrderByRelationOnPostgres exercises sorting through 1-hop and 2-hop
// to-one relations (including shared-prefix LEFT JOIN deduplication,
// soft-deleted target handling, nullable FKs, FindOne qualified columns and
// deleted_at disambiguation, and FindMany counts) against Postgres (#664).
func TestOrderByRelationOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, financesFixture))
	if err != nil {
		t.Fatalf("load %s: %v", financesFixture, err)
	}
	ormDir := generateORMModuleOf(t, schema, financesFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "order_by_relation_test.go"), []byte(orderByRelationORMTest), 0o644); err != nil {
		t.Fatalf("write order-by-relation test: %v", err)
	}
	out := runORMModule(t, ormDir)
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestOrderByRelation") {
		t.Fatalf("the generated ORM did not run TestOrderByRelation:\n%s", out)
	}
}

var orderByRelationORMTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-finances-db"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestOrderByRelation(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "order_by_rel", 1) + `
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
		return types.TemporalDateTime(time.Date(2026, 4, d, 12, 0, 0, 0, time.UTC))
	}

	// Verify shared-prefix LEFT JOIN deduplication directly on the SQL planner.
	joins, clause := buildLineItemOrderByPlan([]LineItemOrderBy{
		{Category: &CategoryOrderBy{Field: CategoryOrderByName}},
		{Category: &CategoryOrderBy{Field: CategoryOrderByColor, Desc: true}},
		{Category: &CategoryOrderBy{Parent: &CategoryOrderBy{Field: CategoryOrderByName}}},
	}, "line_item")
	if strings.Count(joins, "LEFT JOIN") != 2 {
		t.Fatalf("expected 2 deduplicated LEFT JOINs, got: %s", joins)
	}
	if !strings.Contains(clause, "_ord_0.\"name\" ASC, _ord_0.color DESC, _ord_1.\"name\" ASC") {
		t.Fatalf("unexpected ORDER BY clause: %s", clause)
	}

	ann, err := db.User.CreateOne(ctx, &types.User{Email: "ann@example.com", Name: "Ann", CreatedAt: day(1)})
	must(err)
	bank, err := db.Provider.CreateOne(ctx, &types.Provider{Name: "First Bank", Slug: "first-bank"})
	must(err)
	acc, err := db.Account.CreateOne(ctx, &types.Account{Name: "Checking", Slug: "checking", Provider: types.Provider{Id: bank.Id}, Owner: &types.User{Id: ann.Id}})
	must(err)

	rootAlpha, err := db.Category.CreateOne(ctx, &types.Category{Name: "AlphaRoot", Slug: "alpha-root", Color: "#111"})
	must(err)
	rootZulu, err := db.Category.CreateOne(ctx, &types.Category{Name: "ZuluRoot", Slug: "zulu-root", Color: "#999"})
	must(err)

	catA, err := db.Category.CreateOne(ctx, &types.Category{Name: "Dining", Slug: "dining", Color: "#f00", Parent: &types.Category{Id: rootZulu.Id}})
	must(err)
	catB, err := db.Category.CreateOne(ctx, &types.Category{Name: "Books", Slug: "books", Color: "#0f0", Parent: &types.Category{Id: rootAlpha.Id}})
	must(err)
	catDel, err := db.Category.CreateOne(ctx, &types.Category{Name: "AaaDeleted", Slug: "aaa-del", Color: "#000"})
	must(err)
	must(db.Category.DeleteOne(ctx, *catDel.Id))

	liDining, err := db.LineItem.CreateOne(ctx, &types.LineItem{Name: "Lunch", Amount: 20, Date: day(1), Account: types.Account{Id: acc.Id}, Category: &types.Category{Id: catA.Id}})
	must(err)
	liBooks, err := db.LineItem.CreateOne(ctx, &types.LineItem{Name: "Novel", Amount: 15, Date: day(2), Account: types.Account{Id: acc.Id}, Category: &types.Category{Id: catB.Id}})
	must(err)
	// Soft-deleted target sorts as NULL (last in ASC on Postgres).
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{Name: "Orphan", Amount: 5, Date: day(3), Account: types.Account{Id: acc.Id}, Category: &types.Category{Id: catDel.Id}})
	must(err)

	// 1. 1-hop FindMany sorted by Category.Name ASC (with count enabled).
	byCat, total, err := db.LineItem.FindMany(ctx, nil, &LineItemFindOptions{
		Fields:  LineItemFields{Id: true, Name: true},
		OrderBy: []LineItemOrderBy{{Category: &CategoryOrderBy{Field: CategoryOrderByName}}},
	})
	must(err)
	if total != 3 || len(byCat) != 3 {
		t.Fatalf("total=%d len=%d, want 3", total, len(byCat))
	}
	// Books < Dining < NULL (soft-deleted category excluded in LEFT JOIN ON).
	if byCat[0].Name != "Novel" || byCat[1].Name != "Lunch" || byCat[2].Name != "Orphan" {
		t.Fatalf("by Category.Name ASC = [%s, %s, %s], want [Novel, Lunch, Orphan]", byCat[0].Name, byCat[1].Name, byCat[2].Name)
	}

	// 2. 2-hop FindMany sorted by Category.Parent.Name DESC (using outer Desc: true).
	byParentDesc, _, err := db.LineItem.FindMany(ctx, &LineItemFilter{CategoryID: &UUIDFilter{In: []types.IdentityUUID{*catA.Id, *catB.Id}}}, &LineItemFindOptions{
		Fields: LineItemFields{Id: true, Name: true},
		OrderBy: []LineItemOrderBy{
			{Category: &CategoryOrderBy{Parent: &CategoryOrderBy{Field: CategoryOrderByName}}, Desc: true},
		},
		SkipCount: true,
	})
	must(err)
	if len(byParentDesc) != 2 || byParentDesc[0].Name != "Lunch" || byParentDesc[1].Name != "Novel" {
		t.Fatalf("by Category.Parent.Name DESC = %+v, want [Lunch (ZuluRoot), Novel (AlphaRoot)]", byParentDesc)
	}

	// 3. Soft-deletable child (Note) with FindOne + 2-hop relation sort (tests qualified columns & deleted_at).
	_, err = db.Note.CreateOne(ctx, &types.Note{Content: "note-dining", LineItem: types.LineItem{Id: liDining.Id}})
	must(err)
	_, err = db.Note.CreateOne(ctx, &types.Note{Content: "note-books", LineItem: types.LineItem{Id: liBooks.Id}})
	must(err)
	firstNote, err := db.Note.FindOne(ctx, nil, &NoteFindOptions{
		OrderBy: []NoteOrderBy{
			{LineItem: &LineItemOrderBy{Category: &CategoryOrderBy{Field: CategoryOrderByName}}},
		},
	})
	must(err)
	if firstNote.Content != "note-books" {
		t.Fatalf("Note.FindOne ordered by LineItem.Category.Name = %q, want note-books", firstNote.Content)
	}
	_ = fmt.Sprint
}
`
