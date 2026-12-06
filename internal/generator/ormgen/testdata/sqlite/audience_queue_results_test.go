package orm

// The Go repositories of fixture-audience-queue-db on a SQLite file, whose
// pages inherit their folder's audience through a queue (D156, #734), the
// cases audience_queue_test.go runs on Postgres: a folder's change of
// audience commits without its pages, its cascade trigger enqueuing the
// folder once on AudienceResolving, and a page keeps the audience it had
// until SQLiteDatabase.ResolveAudience drains the queue, a batch a
// transaction; a page read right after shows the folder's new audience.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	types "example.com/schemas/types/go/fixture-audience-queue-db"
	"github.com/google/uuid"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	_ "modernc.org/sqlite"
)

// pagesOnSQLite is how many pages a folder holds: more than one batch of
// ResolveAudience's.
const pagesOnSQLite = 1234

func TestAudienceQueueOnSQLite(t *testing.T) {
	background := context.Background()
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "audience_queue.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(background, string(ddl)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	db, err := OpenSQLite(background, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	id := func(t *testing.T, u uuid.UUID) types.IdentityUUID {
		t.Helper()
		parsed, err := types.ParseIdentityUUID(u.String())
		if err != nil {
			t.Fatalf("an id: %v", err)
		}
		return parsed
	}
	alice, bob := uuid.New(), uuid.New()
	ctx := WithUserID(background, id(t, alice))
	as := func(who uuid.UUID) context.Context {
		return WithPrincipal(ctx, access.Principal{Subject: who.String(), Kind: access.KindUser})
	}
	folders := 0
	// folderOfPages is a folder of alice's, everyone's, holding
	// pagesOnSQLite pages that inherit its audience, written in one
	// statement.
	folderOfPages := func(t *testing.T) (types.IdentityUUID, string) {
		t.Helper()
		folders++
		name := fmt.Sprintf("a large folder %d", folders)
		folder, err := db.Folder.CreateOne(as(alice), &types.Folder{Name: name, Owner: id(t, alice), Audience: "everyone", AgentAccess: "followRole"})
		if err != nil {
			t.Fatalf("create the folder: %v", err)
		}
		var text string
		if err := raw.QueryRowContext(ctx, `SELECT id FROM folder WHERE "name" = ?1`, name).Scan(&text); err != nil {
			t.Fatalf("read the folder's key: %v", err)
		}
		if _, err := raw.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?3)
			INSERT INTO page (folder_id, title, audience, created_by) SELECT ?1, 'page ' || i, 'inherit', ?2 FROM n`, text, alice.String(), pagesOnSQLite); err != nil {
			t.Fatalf("write the pages: %v", err)
		}
		return *folder.Id, text
	}
	visible := func(t *testing.T, who uuid.UUID, folder types.IdentityUUID) int {
		t.Helper()
		folderID := folder
		_, total, err := db.Page.FindMany(as(who), &PageFilter{FolderID: &UUIDFilter{Eq: &folderID}}, &PageFindOptions{Fields: PageFields{Id: true}, Limit: 1})
		if err != nil {
			t.Fatalf("read the pages: %v", err)
		}
		return total
	}
	setAudience := func(t *testing.T, folder types.IdentityUUID, audience string) {
		t.Helper()
		if _, err := db.Folder.UpdateOne(as(alice), folder, &FolderUpdate{Audience: &audience}); err != nil {
			t.Fatalf("set the folder's audience to %s: %v", audience, err)
		}
	}
	messages := func(t *testing.T, folder string) []string {
		t.Helper()
		rows, err := raw.QueryContext(ctx, "SELECT child_table FROM audience_resolving_queue WHERE parent_key = ?1", folder)
		if err != nil {
			t.Fatalf("read the queue: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var table string
			if err := rows.Scan(&table); err != nil {
				t.Fatal(err)
			}
			out = append(out, table)
		}
		return out
	}
	// drain is what a worker of the queue does: each ready message
	// resolved, then deleted.
	drain := func(t *testing.T) int64 {
		t.Helper()
		rows, err := raw.QueryContext(ctx, "SELECT id, child_table, parent_key FROM audience_resolving_queue WHERE state = 'ready'")
		if err != nil {
			t.Fatalf("claim the queue: %v", err)
		}
		type message struct{ id, table, parent string }
		var claimed []message
		for rows.Next() {
			var m message
			if err := rows.Scan(&m.id, &m.table, &m.parent); err != nil {
				t.Fatal(err)
			}
			claimed = append(claimed, m)
		}
		rows.Close()
		var resolved int64
		for _, m := range claimed {
			n, err := db.ResolveAudience(ctx, m.table, m.parent)
			if err != nil {
				t.Fatalf("resolve %s's %s: %v", m.parent, m.table, err)
			}
			resolved += n
			if _, err := raw.ExecContext(ctx, "DELETE FROM audience_resolving_queue WHERE id = ?1", m.id); err != nil {
				t.Fatal(err)
			}
		}
		return resolved
	}

	t.Run("a folder's change of audience commits without its pages, enqueued once on the folder's queue", func(t *testing.T) {
		folder, text := folderOfPages(t)
		if n := visible(t, bob, folder); n != pagesOnSQLite {
			t.Fatalf("bob sees %d pages of an open folder, want %d", n, pagesOnSQLite)
		}
		setAudience(t, folder, "private")
		setAudience(t, folder, "everyone")
		setAudience(t, folder, "private")
		if n := visible(t, bob, folder); n != pagesOnSQLite {
			t.Errorf("before the worker runs bob sees %d pages, want the %d he saw", n, pagesOnSQLite)
		}
		if got := messages(t, text); len(got) != 1 || got[0] != "Page" {
			t.Errorf("the queue holds %v for the folder, want one message of Page", got)
		}
		drain(t)
	})

	t.Run("a page read right after the worker drains the queue shows the folder's new audience", func(t *testing.T) {
		folder, text := folderOfPages(t)
		setAudience(t, folder, "private")
		if n := drain(t); n != pagesOnSQLite {
			t.Errorf("the worker resolved %d pages, want %d", n, pagesOnSQLite)
		}
		if got := messages(t, text); len(got) != 0 {
			t.Errorf("the queue still holds %v", got)
		}
		if n := visible(t, bob, folder); n != 0 {
			t.Errorf("bob sees %d pages of a private folder, want none", n)
		}
		if n := visible(t, alice, folder); n != pagesOnSQLite {
			t.Errorf("alice sees %d pages of her folder, want %d", n, pagesOnSQLite)
		}
		setAudience(t, folder, "everyone")
		if n := visible(t, bob, folder); n != 0 {
			t.Errorf("before the worker runs bob sees %d pages, want none", n)
		}
		drain(t)
		if n := visible(t, bob, folder); n != pagesOnSQLite {
			t.Errorf("bob sees %d pages once the folder is everyone's again, want %d", n, pagesOnSQLite)
		}
	})
}
