package ormgen

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

func addTestHasMany(schema *ir.Schema, parentType, fieldName, childType string) error {
	td := schema.Types[parentType]
	if td == nil {
		return fmt.Errorf("type %s not found", parentType)
	}
	for _, f := range td.Fields {
		if f.Name == fieldName {
			return nil
		}
	}
	td.Fields = append(td.Fields, &ir.FieldDef{
		Name:    fieldName,
		TypeRef: ir.TypeRef{Name: childType, IsArray: true},
		HasMany: true,
	})
	return nil
}

// TestIncludeOptionsOnPostgres exercises per-include IncludeDeleted (both
// to-one and @hasMany) and @hasMany OrderBy + per-parent Limit across multiple
// parents against Postgres (#664).
func TestIncludeOptionsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, financesFixture))
	if err != nil {
		t.Fatalf("load %s: %v", financesFixture, err)
	}
	// Declare @hasMany on Account -> LineItem and LineItem -> Note so Go
	// generates hydrateHasMany with IncludeDeleted, OrderBy, and Limit.
	if err := addTestHasMany(schema, "Account", "lineItems", "LineItem"); err != nil {
		t.Fatal(err)
	}
	if err := addTestHasMany(schema, "LineItem", "notes", "Note"); err != nil {
		t.Fatal(err)
	}
	ormDir := generateORMModuleOf(t, schema, financesFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "include_options_test.go"), []byte(includeOptionsORMTest), 0o644); err != nil {
		t.Fatalf("write include options test: %v", err)
	}
	out := runORMModule(t, ormDir)
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestIncludeOptions") {
		t.Fatalf("the generated ORM did not run TestIncludeOptions:\n%s", out)
	}
}

var includeOptionsORMTest = `package orm

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-finances-db"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestIncludeOptions(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "include_opts", 1) + `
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
		return types.TemporalDateTime(time.Date(2026, 3, d, 12, 0, 0, 0, time.UTC))
	}

	ann, err := db.User.CreateOne(ctx, &types.User{Email: "ann@example.com", Name: "Ann", CreatedAt: day(1)})
	must(err)
	bank, err := db.Provider.CreateOne(ctx, &types.Provider{Name: "First Bank", Slug: "first-bank"})
	must(err)
	accA, err := db.Account.CreateOne(ctx, &types.Account{Name: "Alpha", Slug: "alpha", Provider: types.Provider{Id: bank.Id}, Owner: &types.User{Id: ann.Id}})
	must(err)
	accB, err := db.Account.CreateOne(ctx, &types.Account{Name: "Beta", Slug: "beta", Provider: types.Provider{Id: bank.Id}, Owner: &types.User{Id: ann.Id}})
	must(err)

	catDel, err := db.Category.CreateOne(ctx, &types.Category{Name: "OldFood", Slug: "old-food", Color: "#aaa"})
	must(err)
	must(db.Category.DeleteOne(ctx, *catDel.Id))

	// Alpha has 3 live items (amounts 10, 30, 20).
	liA1, err := db.LineItem.CreateOne(ctx, &types.LineItem{Name: "a-1", Amount: 10, Date: day(1), Account: types.Account{Id: accA.Id}, Category: &types.Category{Id: catDel.Id}})
	must(err)
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{Name: "a-2", Amount: 30, Date: day(2), Account: types.Account{Id: accA.Id}})
	must(err)
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{Name: "a-3", Amount: 20, Date: day(3), Account: types.Account{Id: accA.Id}})
	must(err)

	// liA1 has 2 live notes + 1 soft-deleted note ("z-withdrawn").
	_, err = db.Note.CreateOne(ctx, &types.Note{Content: "a-live", LineItem: types.LineItem{Id: liA1.Id}})
	must(err)
	_, err = db.Note.CreateOne(ctx, &types.Note{Content: "m-live", LineItem: types.LineItem{Id: liA1.Id}})
	must(err)
	delNote, err := db.Note.CreateOne(ctx, &types.Note{Content: "z-withdrawn", LineItem: types.LineItem{Id: liA1.Id}})
	must(err)
	must(db.Note.DeleteOne(ctx, *delNote.Id))

	// Beta has 3 live items (amounts 5, 25, 15).
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{Name: "b-1", Amount: 5, Date: day(1), Account: types.Account{Id: accB.Id}})
	must(err)
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{Name: "b-2", Amount: 25, Date: day(2), Account: types.Account{Id: accB.Id}})
	must(err)
	_, err = db.LineItem.CreateOne(ctx, &types.LineItem{Name: "b-3", Amount: 15, Date: day(3), Account: types.Account{Id: accB.Id}})
	must(err)

	// 1. Multi-parent @hasMany with OrderBy + Limit caps EACH parent to 2 rows.
	accounts, _, err := db.Account.FindMany(ctx, nil, &AccountFindOptions{
		Fields: AccountFields{
			Id:              true,
			Name:            true,
			LineItemsNested: &LineItemFields{Name: true, Amount: true},
			LineItemsOrderBy: []LineItemOrderBy{
				{Field: LineItemOrderByAmount, Desc: true},
			},
			LineItemsLimit: 2,
		},
		OrderBy:   []AccountOrderBy{{Field: AccountOrderByName}},
		SkipCount: true,
	})
	must(err)
	if len(accounts) != 2 {
		t.Fatalf("accounts len = %d, want 2", len(accounts))
	}
	if len(accounts[0].LineItems) != 2 || accounts[0].LineItems[0].Name != "a-2" || accounts[0].LineItems[1].Name != "a-3" {
		t.Fatalf("Alpha lineItems = %+v, want [a-2, a-3]", accounts[0].LineItems)
	}
	if len(accounts[1].LineItems) != 2 || accounts[1].LineItems[0].Name != "b-2" || accounts[1].LineItems[1].Name != "b-3" {
		t.Fatalf("Beta lineItems = %+v, want [b-2, b-3]", accounts[1].LineItems)
	}

	// 2. @hasMany on soft-deletable Note: default omits soft-deleted note,
	//    NotesIncludeDeleted: true includes it (and respects NotesOrderBy + NotesLimit).
	notesLive, err := db.LineItem.GetOne(ctx, *liA1.Id, &LineItemGetOptions{
		Fields: LineItemFields{
			Id:           true,
			NotesNested:  &NoteFields{Content: true},
			NotesOrderBy: []NoteOrderBy{{Field: NoteOrderByContent, Desc: true}},
			NotesLimit:   2,
		},
	})
	must(err)
	if len(notesLive.Notes) != 2 || notesLive.Notes[0].Content != "m-live" || notesLive.Notes[1].Content != "a-live" {
		t.Fatalf("live Notes = %+v, want [m-live, a-live]", notesLive.Notes)
	}
	notesWithDel, err := db.LineItem.GetOne(ctx, *liA1.Id, &LineItemGetOptions{
		Fields: LineItemFields{
			Id:                  true,
			NotesNested:         &NoteFields{Content: true},
			NotesIncludeDeleted: true,
			NotesOrderBy:        []NoteOrderBy{{Field: NoteOrderByContent, Desc: true}},
			NotesLimit:          2,
		},
	})
	must(err)
	if len(notesWithDel.Notes) != 2 || notesWithDel.Notes[0].Content != "z-withdrawn" || notesWithDel.Notes[1].Content != "m-live" {
		t.Fatalf("Notes with IncludeDeleted = %+v, want [z-withdrawn, m-live]", notesWithDel.Notes)
	}

	// 3. To-one IncludeDeleted: default leaves soft-deleted Category unhydrated (ID only),
	//    CategoryIncludeDeleted: true hydrates its Name.
	withoutDel, err := db.LineItem.GetOne(ctx, *liA1.Id, &LineItemGetOptions{
		Fields: LineItemFields{
			Id:             true,
			CategoryNested: CategoryFields{Id: true, Name: true},
		},
	})
	must(err)
	if withoutDel.Category == nil || withoutDel.Category.Name != "" {
		t.Fatalf("without CategoryIncludeDeleted = %+v, want empty Name", withoutDel.Category)
	}
	withDel, err := db.LineItem.GetOne(ctx, *liA1.Id, &LineItemGetOptions{
		Fields: LineItemFields{
			Id:                     true,
			CategoryNested:         CategoryFields{Id: true, Name: true},
			CategoryIncludeDeleted: true,
		},
	})
	must(err)
	if withDel.Category == nil || withDel.Category.Name != "OldFood" {
		t.Fatalf("with CategoryIncludeDeleted = %+v, want Name=OldFood", withDel.Category)
	}
	_ = fmt.Sprint
}
`
