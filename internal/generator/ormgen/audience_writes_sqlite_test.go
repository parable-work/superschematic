package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// audienceWritesSchema is a tenant's folders and binders, each soft-deleted:
// a folder's @audience lists levels (#1324), and a paper inherits the
// audience of its binder, whose readers are its writers.
const audienceWritesSchema = `{
  "name": "audience-writes-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" },
    "Temporal.DateTime": { "name": "Temporal.DateTime", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": { "hostField": "host" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "host", "typeRef": { "name": "string" }, "required": true, "unique": true }
      ]
    },
    "Folder": {
      "name": "Folder",
      "role": "DBTable",
      "tenantScoped": true,
      "audience": { "inheritFrom": "parent", "default": "private", "levels": ["read", "edit"] },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "parent", "typeRef": { "name": "Folder" }, "relation": { "type": "Folder", "onDelete": "SET NULL" } },
        { "name": "name", "typeRef": { "name": "string" }, "required": true },
        { "name": "createdBy", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "deletedAt", "typeRef": { "name": "Temporal.DateTime" } }
      ]
    },
    "Binder": {
      "name": "Binder",
      "role": "DBTable",
      "tenantScoped": true,
      "audience": { "default": "private" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true },
        { "name": "createdBy", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "deletedAt", "typeRef": { "name": "Temporal.DateTime" } }
      ]
    },
    "Paper": {
      "name": "Paper",
      "role": "DBTable",
      "tenantScoped": true,
      "audience": { "inheritFrom": "binder" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "binder", "typeRef": { "name": "Binder" }, "required": true, "relation": { "type": "Binder", "onDelete": "CASCADE" } },
        { "name": "name", "typeRef": { "name": "string" }, "required": true },
        { "name": "createdBy", "typeRef": { "name": "Identity.UUID" }, "required": true }
      ]
    }
  }
}`

func loadAudienceWritesSchema(t *testing.T) *ir.Schema {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "audience-writes-db")
	for name, content := range map[string]string{
		"schema.config.json": `{
  "name": "audience-writes-db",
  "kind": "DB",
  "tenancy": { "table": "Workspace" },
  "outputs": { "types": { "go": { "enabled": true } } }
}`,
		"src/library.schema.json": audienceWritesSchema,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

// TestAudienceWritesOnSQLite holds the writes of a tenant's soft-deleted
// @audience tables to what the row they go under and the row itself ask
// (#1324), on a SQLite file: a row of another tenant, and one a delete
// left, are not there. The module's Postgres repositories compile beside.
func TestAudienceWritesOnSQLite(t *testing.T) {
	schema := loadAudienceWritesSchema(t)
	ormDir := generateORMModuleOf(t, schema, "audience-writes-db", func(o *Options) { o.SQLite = true })
	runSQLiteTestIn(t, ormDir, schema, "audience-writes-db", audienceWritesSQLiteTest, "TestAudienceWrites")
}

const audienceWritesSQLiteTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	types "example.com/schemas/types/go/audience-writes-db"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	_ "modernc.org/sqlite"
)

func TestAudienceWrites(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "library.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(string(ddl)); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
` + audienceWritesCases

// Run the same access and tenant checks for SQLite reads and PostgreSQL
// statements with the caller's reach folded into their predicates.
func TestAudienceWritesOnPostgres(t *testing.T) {
	if testing.Short() || os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("requires the generated ORM and Postgres")
	}
	ormDir := generateORMModuleOf(t, loadAudienceWritesSchema(t), "audience-writes-db")
	src := `package orm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	types "example.com/schemas/types/go/audience-writes-db"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

func TestAudienceWrites(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "ormgen_audience_writes", 1) + audienceWritesCases
	if err := os.WriteFile(filepath.Join(ormDir, "audience_writes_test.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := runORMModule(t, ormDir); !strings.Contains(out, "--- PASS: TestAudienceWrites") {
		t.Fatalf("the generated ORM did not run TestAudienceWrites:\n%s", out)
	}
}

const audienceWritesCases = `
	person := func(last string) types.IdentityUUID {
		id, err := ParseUserID("00000000-0000-4000-8000-0000000000" + last)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner, reader, editor, stranger := person("a1"), person("a2"), person("a3"), person("a4")
	tenant := func(host string) func(id types.IdentityUUID) context.Context {
		workspace, err := db.Workspace.CreateOne(ctx, &types.Workspace{Host: host})
		if err != nil {
			t.Fatal(err)
		}
		in := WithTenant(ctx, tenancy.NewForTest(workspace.Id.ToUUID().String(), host))
		return func(id types.IdentityUUID) context.Context {
			return WithPrincipal(in, access.Principal{Subject: id.String(), Kind: access.KindUser})
		}
	}
	here, there := tenant("here.example.test"), tenant("there.example.test")

	folder := func(as context.Context, name string, parent *types.Folder) (*types.Folder, error) {
		return db.Folder.CreateOne(as, &types.Folder{Name: name, Parent: parent, Audience: "named", AudienceNamed: []types.IdentityUUID{reader}, AudienceEveryone: "read", AudienceEdit: []types.IdentityUUID{editor}, AgentAccess: "followRole"})
	}
	must := func(row *types.Folder, err error) *types.Folder {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	needs := func(what string, err error, want string) {
		t.Helper()
		var refused *AccessRefusedError
		if !errors.As(err, &refused) || refused.Needs != want {
			t.Errorf("%s: %v, want a refusal that needs %s", what, err, want)
		}
	}
	gone := func(what string, err error) {
		t.Helper()
		var parent *ParentNotFoundError
		if !errors.Is(err, ErrNotFound) || errors.As(err, &parent) {
			t.Errorf("%s: %v, want ErrNotFound of the row", what, err)
		}
	}
	noParent := func(what string, err error) {
		t.Helper()
		var parent *ParentNotFoundError
		if !errors.As(err, &parent) || !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want a ParentNotFoundError", what, err)
		}
	}
	held := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	name := func(text string) *FolderUpdate { return &FolderUpdate{Name: &text} }

	shared := must(folder(here(owner), "Shared", nil))
	_, err = db.Folder.UpdateOne(here(reader), shared.Id, name("Mine"))
	needs("a reader's update", err, "edit")
	needs("a reader's delete", db.Folder.DeleteOne(here(reader), shared.Id), "edit")
	_, err = db.Folder.UpdateOne(here(stranger), shared.Id, name("Mine"))
	gone("a stranger's update", err)
	gone("a stranger's delete", db.Folder.DeleteOne(here(stranger), shared.Id))
	_, err = db.Folder.UpdateOne(here(editor), shared.Id, name("Shared"))
	held("an editor's update", err)
	_, err = folder(here(editor), "Under", shared)
	held("an editor's create", err)
	_, err = folder(here(reader), "Under", shared)
	needs("a reader's create", err, "edit")
	_, err = folder(here(stranger), "Under", shared)
	noParent("a stranger's create", err)
	_, err = folder(there(editor), "Under", shared)
	noParent("a create under another tenant's folder", err)
	gone("another tenant's update", func() error { _, err := db.Folder.UpdateOne(there(editor), shared.Id, name("Mine")); return err }())

	// A folder a delete left is no row to go under, and no row to change.
	left := must(folder(here(owner), "Left", nil))
	held("the owner's delete", db.Folder.DeleteOne(here(owner), left.Id))
	_, err = folder(here(owner), "Under", left)
	noParent("a create under a deleted folder", err)
	own := must(folder(here(editor), "Own", nil))
	_, err = db.Folder.UpdateOne(here(editor), own.Id, &FolderUpdate{ParentID: &left.Id})
	noParent("a move under a deleted folder", err)
	_, err = db.Folder.UpdateOne(here(reader), left.Id, name("Mine"))
	gone("a reader's update of a deleted folder", err)
	audience := "everyone"
	_, err = db.Folder.UpdateOne(here(editor), left.Id, &FolderUpdate{Audience: &audience})
	gone("an editor's share of a deleted folder", err)
	_, err = db.Folder.UpdateOne(here(editor), left.Id, &FolderUpdate{ParentID: &own.Id})
	gone("an editor's move of a deleted folder", err)
	gone("a reader's second delete", db.Folder.DeleteOne(here(reader), left.Id))
	// A hard delete finds it.
	needs("a reader's hard delete", db.Folder.HardDeleteOne(here(reader), left.Id), "edit")
	gone("a stranger's hard delete", db.Folder.HardDeleteOne(here(stranger), left.Id))
	held("an editor's hard delete", db.Folder.HardDeleteOne(here(editor), left.Id))

	// A folder with no permission to share it is its owner's to share.
	_, err = db.Folder.UpdateOne(here(editor), shared.Id, &FolderUpdate{Audience: &audience})
	needs("an editor's share", err, "share")
	_, err = db.Folder.UpdateMany(here(owner), nil, &FolderUpdate{Audience: &audience})
	needs("a share of many", err, "share")

	// A binder lists no levels: who reads it writes it, and nobody else sees
	// it.
	binder, err := db.Binder.CreateOne(here(owner), &types.Binder{Name: "Named", Audience: "named", AudienceNamed: []types.IdentityUUID{reader}, AgentAccess: "readOnly"})
	if err != nil {
		t.Fatal(err)
	}
	paper := func(as context.Context) error {
		_, err := db.Paper.CreateOne(as, &types.Paper{Name: "Paper", Binder: types.Binder{Id: binder.Id}, Audience: "inherit", AgentAccess: "followRole"})
		return err
	}
	held("a reader's paper", paper(here(reader)))
	noParent("a stranger's paper", paper(here(stranger)))
	noParent("a paper in another tenant's binder", paper(there(reader)))
	// An agent run reads the binder and may not write it.
	run := WithPrincipal(here(reader), access.Principal{Subject: person("b1").String(), Kind: access.KindAgent, ActingFor: &access.ActingFor{Kind: access.KindUser, Subject: reader.String()}})
	if _, err := db.Binder.GetOne(run, binder.Id, nil); err != nil {
		t.Errorf("an agent run's read of the binder: %v", err)
	}
	noParent("an agent run's paper", paper(run))
}
`
