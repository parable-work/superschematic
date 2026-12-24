package orm

// A restore of a deleted row, with and without a patch of its own fields,
// and the list of deleted rows (#1360), over the generated repositories of
// fixture-pt-routes-db, each table a Workspace's: the cases both dialects
// run.

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"

	types "example.com/schemas/types/go/fixture-pt-routes-db"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

type ptRoutesTables struct {
	workspaces WorkspaceRepositoryInterface
	folders    FolderRepositoryInterface
	slips      SlipRepositoryInterface
	// deletedAt sets when the named folder was deleted, which a test cannot
	// leave to the clock.
	deletedAt func(name, at string) error
}

func runPtRoutesCases(t *testing.T, ctx context.Context, db ptRoutesTables) {
	person := func(last string) types.IdentityUUID {
		id, err := ParseUserID("00000000-0000-4000-8000-0000000000" + last)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner, other := person("a1"), person("a2")
	tenant := func(name string) context.Context {
		workspace, err := db.workspaces.CreateOne(ctx, &types.Workspace{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return WithTenant(ctx, tenancy.NewForTest(workspace.Id.ToUUID().String(), name+".example.test"))
	}
	as := func(in context.Context, id types.IdentityUUID) context.Context {
		return WithPrincipal(WithUserID(in, id), access.Principal{Subject: id.String(), Kind: access.KindUser})
	}
	here, there := tenant("here"), tenant("there")
	mine, his := as(here, owner), as(here, other)

	text := func(s string) *string { return &s }
	create := func(t *testing.T, name string, set func(*types.Folder)) *types.Folder {
		t.Helper()
		row := &types.Folder{Name: name, Audience: "private", AudienceEveryone: "read", AgentAccess: "followRole"}
		if set != nil {
			set(row)
		}
		made, err := db.folders.CreateOne(mine, row)
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	remove := func(t *testing.T, row *types.Folder) *types.Folder {
		t.Helper()
		if err := db.folders.DeleteOne(mine, *row.Id); err != nil {
			t.Fatal(err)
		}
		gone, err := db.folders.FindOne(mine, &FolderFilter{Id: &UUIDFilter{Eq: row.Id}}, &FolderFindOptions{DeletedOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		return gone
	}
	missing := func(t *testing.T, what string, err error) {
		t.Helper()
		var parent *ParentNotFoundError
		if !errors.Is(err, ErrNotFound) || errors.As(err, &parent) {
			t.Errorf("%s: %v, want ErrNotFound of the row", what, err)
		}
	}
	refused := func(t *testing.T, what string, err error) {
		t.Helper()
		var refusal *AccessRefusedError
		if !errors.As(err, &refusal) {
			t.Errorf("%s: %v, want an AccessRefusedError", what, err)
		}
	}
	names := func(rows []*types.Folder) []string {
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = row.Name
		}
		return out
	}
	fields := (FolderFields{}).All()

	t.Run("a tenant's deleted rows are restored and listed", func(t *testing.T) {
		row := create(t, "Plans", func(f *types.Folder) { f.Position = 1 })
		_, err := db.folders.Restore(mine, *row.Id, nil)
		missing(t, "a restore of a live row", err)
		_, err = db.folders.Restore(mine, *row.Id, &FolderUpdate{ParentID: row.Id})
		missing(t, "a restore of a live row with a patch", err)
		_, err = db.folders.RestoreIfVersion(mine, *row.Id, row.Version+1, nil)
		missing(t, "a fenced restore of a live row", err)
		deleted := remove(t, row)
		if deleted.DeletedBy == nil || *deleted.DeletedBy != owner {
			t.Errorf("deletedBy = %v, want the owner", deleted.DeletedBy)
		}
		_, err = db.folders.Restore(as(there, owner), *row.Id, nil)
		missing(t, "another tenant's restore", err)
		if _, err = db.folders.Restore(as(ctx, owner), *row.Id, nil); !errors.Is(err, ErrNoTenantInContext) {
			t.Errorf("a restore with no tenant: %v", err)
		}
		if _, err = db.folders.Restore(here, *row.Id, nil); !errors.Is(err, ErrNoUserInContext) {
			t.Errorf("a restore with no user: %v", err)
		}
		if _, err = db.folders.RestoreIfVersion(mine, *row.Id, deleted.Version+7, nil); !errors.Is(err, ErrVersionConflict) {
			t.Errorf("a restore at another version: %v, want ErrVersionConflict", err)
		}
		back, err := db.folders.RestoreIfVersion(mine, *row.Id, deleted.Version, nil)
		if err != nil {
			t.Fatal(err)
		}
		if back.Name != "Plans" || back.DeletedAt != nil || back.DeletedBy != nil || back.Version != deleted.Version+1 || !reflect.DeepEqual(back.UpdatedAt, deleted.UpdatedAt) {
			t.Errorf("the restored row = %+v, was %+v", back, deleted)
		}
		if _, err := db.folders.GetOne(mine, *row.Id, nil); err != nil {
			t.Errorf("a read of the restored row: %v", err)
		}

		// Its name was taken while it was deleted: a restore fails as any
		// write does and leaves the row deleted, unless its patch gives
		// another.
		remove(t, row)
		create(t, "Plans", nil)
		if _, err := db.folders.Restore(mine, *row.Id, nil); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("a restore under a name taken since: %v, want the unique index's error", err)
		}
		if _, err := db.folders.Restore(mine, *row.Id, &FolderUpdate{Name: text("Plans, 2")}); err != nil {
			t.Fatal(err)
		}
		renamed, err := db.folders.GetOne(mine, *row.Id, nil)
		if err != nil {
			t.Fatal(err)
		}
		if renamed.Name != "Plans, 2" || renamed.Position != 1 || renamed.UpdatedBy == nil || *renamed.UpdatedBy != owner || renamed.DeletedAt != nil {
			t.Errorf("the row restored with a patch = %+v", renamed)
		}

		// The deleted rows alone, the last deleted first unless an order is
		// named.
		for i, name := range []string{"a", "b", "c"} {
			remove(t, create(t, name, func(f *types.Folder) { f.Position = types.GenericInt64(i) }))
			if err := db.deletedAt(name, "2026-01-0"+string(rune('1'+i))+"T00:00:00.000Z"); err != nil {
				t.Fatal(err)
			}
		}
		rows, total, err := db.folders.FindMany(mine, nil, &FolderFindOptions{Fields: fields, DeletedOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(rows); !reflect.DeepEqual(got, []string{"c", "b", "a"}) || total != 3 {
			t.Errorf("the deleted rows = %v of %d", got, total)
		}
		if rows, _, err = db.folders.FindMany(as(there, owner), nil, &FolderFindOptions{Fields: fields, DeletedOnly: true}); err != nil || len(rows) != 0 {
			t.Errorf("another tenant's deleted rows = %v, %v", names(rows), err)
		}
		if rows, _, err = db.folders.FindMany(mine, nil, &FolderFindOptions{Fields: fields, DeletedOnly: true, OrderBy: []FolderOrderBy{{Field: "position"}}}); err != nil || !reflect.DeepEqual(names(rows), []string{"a", "b", "c"}) {
			t.Errorf("the deleted rows by position = %v, %v", names(rows), err)
		}
		first, err := db.folders.FindPage(mine, nil, &FolderPageOptions{Fields: fields, DeletedOnly: true, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(first.Rows); !reflect.DeepEqual(got, []string{"c", "b"}) || first.Next == nil {
			t.Fatalf("the first page = %v, next %v", got, first.Next)
		}
		second, err := db.folders.FindPage(mine, nil, &FolderPageOptions{Fields: fields, DeletedOnly: true, Limit: 2, After: first.Next})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(second.Rows); !reflect.DeepEqual(got, []string{"a"}) || second.Next != nil {
			t.Errorf("the second page = %v, next %v", got, second.Next)
		}
		byName, err := db.folders.FindPage(mine, nil, &FolderPageOptions{Fields: fields, DeletedOnly: true, Sorts: []FolderSort{{Field: "position"}, {Field: "name"}}})
		if err != nil || !reflect.DeepEqual(names(byName.Rows), []string{"a", "b", "c"}) {
			t.Errorf("a sorted page = %v, %v", byName, err)
		}
		if _, err := db.folders.Restore(mine, first.Next.Id, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := db.folders.FindPage(mine, nil, &FolderPageOptions{Fields: fields, DeletedOnly: true, Limit: 2, After: first.Next}); !errors.Is(err, ErrPageKey) {
			t.Errorf("a page after a row restored since: %v, want ErrPageKey", err)
		}
	})

	t.Run("a table that composes behaviors restores its row through the core", func(t *testing.T) {
		var gone []*types.Slip
		for _, title := range []string{"One", "Two"} {
			slip, err := db.slips.CreateOne(mine, &SlipCreate{Title: title})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.slips.Restore(mine, *slip.Id, nil); !errors.Is(err, ErrNotFound) {
				t.Errorf("a live slip's restore: %v, want ErrNotFound", err)
			}
			if err := db.slips.DeleteOne(mine, *slip.Id); err != nil {
				t.Fatal(err)
			}
			gone = append(gone, slip)
		}
		if _, err := db.slips.Restore(as(there, owner), *gone[0].Id, nil); !errors.Is(err, ErrNotFound) {
			t.Errorf("another workspace's slip's restore: %v, want ErrNotFound", err)
		}
		back, err := db.slips.Restore(mine, *gone[0].Id, &SlipUpdate{Title: text("First")})
		if err != nil {
			t.Fatal(err)
		}
		if back.Title != "First" || !reflect.DeepEqual(back.Number, gone[0].Number) || back.DeletedAt != nil || back.DeletedBy != nil {
			t.Errorf("the restored slip = %+v, was %+v", back, gone[0])
		}
		rows, _, err := db.slips.FindMany(mine, nil, &SlipFindOptions{Fields: (SlipFields{}).All(), DeletedOnly: true})
		if err != nil || len(rows) != 1 || rows[0].Title != "Two" {
			t.Errorf("the deleted slips = %v, %v", rows, err)
		}
		if back, err = db.slips.Restore(mine, *gone[1].Id, nil); err != nil || back.Title != "Two" {
			t.Errorf("a slip restored with no patch = %+v, %v", back, err)
		}
	})

	t.Run("the caller's level holds a restore and a list of deleted rows", func(t *testing.T) {
		if _, err := db.folders.DeleteMany(mine, nil); err != nil {
			t.Fatal(err)
		}
		seenOf := func(rows []*types.Folder) []string {
			out := names(rows)
			sort.Strings(out)
			return out
		}
		reads := func(f *types.Folder) { f.Audience, f.AudienceNamed = "named", []types.IdentityUUID{other} }
		edits := func(f *types.Folder) { reads(f); f.AudienceEdit = []types.IdentityUUID{other} }
		read, kept, shared := create(t, "Read", reads), create(t, "Kept", nil), create(t, "Shared", edits)
		for _, row := range []*types.Folder{read, kept, shared} {
			remove(t, row)
		}
		_, err := db.folders.Restore(his, *read.Id, nil)
		refused(t, "a reader's restore", err)
		_, err = db.folders.Restore(his, *kept.Id, nil)
		missing(t, "a restore of a row the caller does not see", err)
		rows, _, err := db.folders.FindMany(his, nil, &FolderFindOptions{Fields: fields, DeletedOnly: true})
		if err != nil || !reflect.DeepEqual(seenOf(rows), []string{"Read", "Shared"}) {
			t.Errorf("the deleted rows the caller sees = %v, %v", names(rows), err)
		}
		page, err := db.folders.FindPage(his, nil, &FolderPageOptions{Fields: fields, DeletedOnly: true})
		if err != nil || len(page.Rows) != 2 {
			t.Errorf("the page of them = %v, %v", page, err)
		}

		// A patch that moves the row is held to the parent it names, and one
		// that shares it to its owner, as an update's are.
		readable, hidden, open, gone := create(t, "Readable parent", reads), create(t, "Hidden parent", nil), create(t, "Open parent", edits), create(t, "Deleted parent", edits)
		remove(t, gone)
		_, err = db.folders.Restore(his, *shared.Id, &FolderUpdate{ParentID: readable.Id})
		refused(t, "a restore under a parent the caller only reads", err)
		for _, parent := range []*types.Folder{hidden, gone} {
			var none *ParentNotFoundError
			if _, err := db.folders.Restore(his, *shared.Id, &FolderUpdate{ParentID: parent.Id}); !errors.As(err, &none) {
				t.Errorf("a restore under %s: %v, want a ParentNotFoundError", parent.Name, err)
			}
		}
		_, err = db.folders.Restore(his, *shared.Id, &FolderUpdate{Audience: text("everyone")})
		refused(t, "a restore that shares the row", err)
		_, err = db.folders.GetOne(mine, *shared.Id, nil)
		missing(t, "the row, still deleted", err)
		moved, err := db.folders.Restore(his, *shared.Id, &FolderUpdate{ParentID: open.Id})
		if err != nil {
			t.Fatal(err)
		}
		if moved.Parent == nil || *moved.Parent.Id != *open.Id || moved.DeletedAt != nil {
			t.Errorf("the row restored under another parent = %+v", moved)
		}
	})
}
