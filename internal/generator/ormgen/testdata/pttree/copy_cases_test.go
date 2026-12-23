package orm

// Tree's copy (#1360) over the generated repositories of fixture-pt-copy-db,
// each table a Workspace's: who may make one, what it leaves of the row it
// copies and whose the new rows are, the cases both dialects run.

import (
	"context"
	"errors"
	"reflect"
	"testing"

	types "example.com/schemas/types/go/fixture-pt-copy-db"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

type ptTreeTables struct {
	workspaces WorkspaceRepositoryInterface
	sheets     SheetRepositoryInterface
	binders    BinderRepositoryInterface
	// version is the one a sheet has once it is made.
	version int64
}

func runPtTreeCases(t *testing.T, ctx context.Context, db ptTreeTables) {
	person := func(last string) types.IdentityUUID {
		id, err := ParseUserID("00000000-0000-4000-8000-0000000000" + last)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner, other := person("a1"), person("a2")
	workspace, err := db.workspaces.CreateOne(ctx, &types.Workspace{Name: "here"})
	if err != nil {
		t.Fatal(err)
	}
	here := WithTenant(ctx, tenancy.NewForTest(workspace.Id.ToUUID().String(), "here.example.test"))
	as := func(id types.IdentityUUID) context.Context {
		in := WithPrincipal(WithUserID(here, id), access.Principal{Subject: id.String(), Kind: access.KindUser})
		return WithBehaviorCaller(in, rules.Caller{Subject: id.String()})
	}
	mine, his := as(owner), as(other)
	vetoed := func(t *testing.T, what string, err error) {
		t.Helper()
		var refusal *rules.Refusal
		if !errors.As(err, &refusal) || refusal.Code != "vetoed" {
			t.Errorf("%s: %v, want a veto", what, err)
		}
	}
	yes := true

	t.Run("a copy reads its row and belongs to who makes it", func(t *testing.T) {
		create := func(title, audience string, parent *types.Sheet) *types.Sheet {
			t.Helper()
			made, err := db.sheets.CreateOne(mine, &SheetCreate{Title: title, Owner: owner, Parent: parent,
				Audience: audience, AudienceNamed: []types.IdentityUUID{other}, AgentAccess: "followRole"})
			if err != nil {
				t.Fatal(err)
			}
			return made
		}
		top := create("Top", "named", nil)
		one := create("One", "named", top)
		create("Two", "named", top)
		kept := create("Kept", "private", top)

		if _, err := db.sheets.Tree().Copy(his, *kept.Id, SheetTreeCopyParams{}); !errors.Is(err, ErrNotFound) {
			t.Errorf("a copy of a row its caller does not see: %v, want ErrNotFound", err)
		}
		made, err := db.sheets.Tree().Copy(his, *top.Id, SheetTreeCopyParams{Deep: &yes})
		if err != nil {
			t.Fatal(err)
		}
		id, err := ParseUserID(made.Id)
		if err != nil || made.Copied != 3 {
			t.Fatalf("the copy = %+v, %v, want 3 rows", made, err)
		}
		// What Subtree answers puts the rows of a parent in their order.
		below, err := db.sheets.Tree().Subtree(his, id, SheetTreeSubtreeParams{})
		if err != nil || len(below.Rows) != 2 {
			t.Fatalf("the rows below the copy = %+v, %v, want 2", below, err)
		}
		keys, positions := []types.IdentityUUID{id}, map[string]string{}
		for _, row := range below.Rows {
			key, err := ParseUserID(row.Id)
			if err != nil || row.Label == nil || row.Position == nil {
				t.Fatalf("a row below the copy = %+v, %v, want its label and position", row, err)
			}
			keys, positions[*row.Label] = append(keys, key), *row.Position
		}
		if positions["One"] >= positions["Two"] {
			t.Errorf("the positions below the copy = %v, want One before Two", positions)
		}
		for _, key := range keys {
			row, err := db.sheets.GetOne(his, key, nil)
			if err != nil {
				t.Fatal(err)
			}
			if row.Owner != other || row.CreatedBy != other || row.UpdatedBy == nil || *row.UpdatedBy != other || row.Audience != "private" {
				t.Errorf("a copied row = %+v, want one of its maker's, shared with nobody", row)
			}
		}
		if _, err := db.sheets.GetOne(mine, id, nil); !errors.Is(err, ErrNotFound) {
			t.Errorf("the first owner's read of the copy: %v, want ErrNotFound", err)
		}
		for _, row := range []*types.Sheet{top, one} {
			now, err := db.sheets.GetOne(mine, *row.Id, nil)
			if err != nil || !reflect.DeepEqual(now, row) {
				t.Errorf("the copied row %s = %+v, %v, was %+v", row.Title, now, err, row)
			}
		}

		// Who calls through a grant makes no row it does not reach (D156).
		granted := WithPrincipal(his, access.Principal{Subject: other.String(), Kind: access.KindParty,
			Grants: []access.GrantReach{{ID: "g1", TargetType: "Sheet", TargetID: top.Id.String()}}})
		if _, err := db.sheets.GetOne(granted, *top.Id, nil); err != nil {
			t.Fatalf("a read through the grant: %v", err)
		}
		all := &SheetFindOptions{Fields: (SheetFields{}).All()}
		_, before, err := db.sheets.FindMany(his, nil, all)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.sheets.Tree().Copy(granted, *top.Id, SheetTreeCopyParams{}); !errors.Is(err, ErrAccessRefused) {
			t.Errorf("a copy through a grant that does not reach it: %v, want ErrAccessRefused", err)
		}
		if _, after, err := db.sheets.FindMany(his, nil, all); err != nil || after != before {
			t.Errorf("the sheets after a refused copy = %d, %v, want %d", after, err, before)
		}

		// The version the copied row was made at is still its version.
		title := "Changed"
		if _, err := db.sheets.UpdateOneIfVersion(mine, *top.Id, db.version, &SheetUpdate{Title: &title}); err != nil {
			t.Errorf("an update of the copied row at the version it was made at: %v", err)
		}
	})

	t.Run("a copy needs the level read of its row and edit of its parent", func(t *testing.T) {
		create := func(title string, edit ...types.IdentityUUID) *types.Binder {
			t.Helper()
			made, err := db.binders.CreateOne(mine, &BinderCreate{Title: title, Audience: "named", AudienceEveryone: "read",
				AudienceNamed: []types.IdentityUUID{other}, AudienceEdit: edit, AgentAccess: "followRole"})
			if err != nil {
				t.Fatal(err)
			}
			return made
		}
		row, closed, open := create("Read"), create("Closed"), create("Open", other)
		title := "His"
		var refused *AccessRefusedError
		if _, err := db.binders.UpdateOne(his, *row.Id, &BinderUpdate{Title: &title}); !errors.As(err, &refused) {
			t.Errorf("an update by who may only read: %v, want an AccessRefusedError", err)
		}
		under := func(parent *types.Binder) BinderTreeCopyParams {
			return BinderTreeCopyParams{Parent: rules.Some(parent.Id.String())}
		}
		_, err := db.binders.Tree().Copy(his, *row.Id, under(closed))
		vetoed(t, "a copy under a parent its caller may only read", err)
		if _, err := db.binders.Tree().Copy(his, *row.Id, under(open)); err != nil {
			t.Errorf("a copy under a parent its caller may edit: %v", err)
		}
		now, err := db.binders.GetOne(mine, *row.Id, nil)
		if err != nil || !reflect.DeepEqual(now, row) {
			t.Errorf("the copied row = %+v, %v, was %+v", now, err, row)
		}
	})
}
