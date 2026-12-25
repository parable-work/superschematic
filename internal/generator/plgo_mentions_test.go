package generator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestPlGoMentionsUnread holds applyUpdate and editDocument of a generated
// Go ORM to telling the writer whom an edit mentions that may not read the
// page (#1348), on both dialects: the people the edit added and nobody it
// left, in the write's transaction, and no such member when it added nobody.
func TestPlGoMentionsUnread(t *testing.T) {
	plGoORMTest(t, "fixture-pl-go-mentions-db", "TestMentionsUnread", plGoMentionsTest)
}

// plGoORMTest runs test, whose source is source, in the generated Go ORM of
// service over a database of each dialect, which openMentions opens.
func plGoORMTest(t *testing.T, service, test, source string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping a generated ORM's test in -short mode")
	}
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Outputs["sql"] = map[string]any{"dialects": []any{"postgres", "sqlite"}}
	cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	root := t.TempDir()
	if _, err := Run(schema, cfg, Options{
		OutputRoot: root,
		Paths:      testpaths.Local(t),
		Naming:     naming.Default(),
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		LoadDependency: func(name string) (*ir.Schema, error) {
			return nil, fmt.Errorf("no fixture %s", name)
		},
	}); err != nil {
		t.Fatal(err)
	}
	dir := ORMDir(root, service)
	if err := os.MkdirAll(filepath.Join(dir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(root, service), "create.sql"), filepath.Join(dir, "testdata", "postgres.sql"))
	create, err := os.ReadFile(filepath.Join(SQLDir(root, service), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"testdata/sqlite.sql":    string(create),
		"plgo_open_test.go":      plGoOpenMentions,
		"plgo_generated_test.go": source,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(t *testing.T, env string, args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t), env)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	run(t, "", "mod", "tidy")
	run(t, "", "vet", ".")
	for _, dialect := range []string{"postgres", "sqlite"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the test against Postgres")
			}
			out := run(t, "PLGO_DIALECT="+dialect, "test", "-count=1", "-v", "-run", "^"+test+"$", ".")
			if !strings.Contains(out, "--- PASS: "+test+" ") {
				t.Errorf("the generated module's test did not run:\n%s", out)
			}
		})
	}
}

const plGoOpenMentions = `package orm

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "modernc.org/sqlite"
)

// openedSchema is the schema of the last database openMentions opened on
// Postgres.
var openedSchema string

func openMentions(t *testing.T) (DatabaseInterface, func(sql string)) {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/" + os.Getenv("PLGO_DIALECT") + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PLGO_DIALECT") == "sqlite" {
		raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "mentions.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		run := func(sql string) {
			t.Helper()
			if _, err := raw.ExecContext(ctx, sql); err != nil {
				t.Fatalf("%v: %.300s", err, sql)
			}
		}
		run(string(ddl))
		db, err := OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		return db, run
	}
	target := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("plgo_mentions_%d", time.Now().UnixNano())
	openedSchema = schema
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(target)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	run := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%v: %.300s", err, sql)
		}
	}
	run(string(ddl))
	db, err := ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, run
}
`

const plGoMentionsTest = `package orm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	types "example.com/schemas/types/go/fixture-pl-go-mentions-db"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

func person(n int) string { return fmt.Sprintf("20000000-0000-4000-8000-%012d", n) }

func id(t *testing.T, text string) types.IdentityUUID {
	t.Helper()
	out, err := types.ParseIdentityUUID(text)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mentioning(people ...string) json.RawMessage {
	content := []any{map[string]any{"type": "text", "text": "ask "}}
	for _, one := range people {
		content = append(content, map[string]any{"type": "mention", "attrs": map[string]any{"table": "Person", "key": access.UUIDWire(one)}})
	}
	out, _ := json.Marshal(map[string]any{"type": "paragraph", "content": content})
	return out
}

func TestMentionsUnread(t *testing.T) {
	db, exec := openMentions(t)
	owner, reader, stranger, disabled, late, unknown := person(1), person(2), person(3), person(4), person(5), person(6)
	for n := 1; n <= 5; n++ {
		exec(fmt.Sprintf("INSERT INTO person (id, email, name) VALUES ('%s', 'p%d@example.com', 'P%d')", person(n), n, n))
	}
	exec("INSERT INTO user_credential (user_id, password_hash, disabled_at) VALUES ('" + disabled + "', 'x', '2026-01-01T00:00:00Z')")
	ctx := WithPrincipal(context.Background(), access.Principal{Subject: owner, Kind: access.KindUser})
	page := func() types.IdentityUUID {
		t.Helper()
		create := NewPageCreate()
		create.Title, create.Audience = "A page", "named"
		create.AudienceNamed = []types.IdentityUUID{id(t, reader), id(t, disabled)}
		row, err := db.GetPageRepository().CreateOne(ctx, create)
		if err != nil {
			t.Fatal(err)
		}
		return *row.Id
	}
	at := "end"
	params := func(people ...string) PageCollaborativeEditDocumentParams {
		return PageCollaborativeEditDocumentParams{Field: "body", Edits: []PageCollaborativeEditDocumentParamsEditsItem{{Insert: mentioning(people...), At: &at}}}
	}
	wire := func(people ...string) []string {
		out := []string{}
		for _, one := range people {
			out = append(out, access.UUIDWire(one))
		}
		slices.Sort(out)
		return out
	}
	same := func(what string, got, want []string) {
		t.Helper()
		sorted := slices.Clone(got)
		slices.Sort(sorted)
		if (got == nil) != (want == nil) || !slices.Equal(sorted, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	first := page()
	edit := func(what string, want []string, people ...string) {
		t.Helper()
		out, err := db.GetPageRepository().Collaborative().EditDocument(ctx, first, params(people...))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !out.Committed {
			t.Fatalf("%s did not commit: %+v", what, out)
		}
		same(what, out.MentionsUnread, want)
		body, _ := json.Marshal(out)
		if strings.Contains(string(body), "mentionsUnread") != (want != nil) {
			t.Errorf("%s: its JSON is %s", what, body)
		}
	}
	edit("an edit that mentions nobody", nil)
	edit("an edit that mentions a reader, a stranger, a disabled user, an id of nobody and the writer", wire(stranger, disabled), reader, stranger, disabled, unknown, owner)
	edit("an edit that adds nobody to them", nil, stranger)
	edit("an edit with one more", wire(late), stranger, late)

	second := page()
	out, err := db.GetPageRepository().Collaborative().EditDocument(ctx, second, params(reader))
	if err != nil {
		t.Fatal(err)
	}
	same("an edit that mentions only a reader", out.MentionsUnread, []string{})

	// Another client's update, of the first page's whole draft, on a page
	// whose document is empty: applyUpdate says the same.
	draft, err := db.GetPageRepository().Collaborative().ReadDraft(ctx, first, PageCollaborativeReadDraftParams{})
	if err != nil {
		t.Fatal(err)
	}
	third := page()
	rolledBack := fmt.Errorf("undone")
	if err := db.Transaction(ctx, func(tx TxInterface) error {
		applied, err := tx.GetPageRepository().Collaborative().ApplyUpdate(ctx, third, PageCollaborativeApplyUpdateParams{Update: *draft.Snapshot})
		if err != nil {
			return err
		}
		same("an update in a transaction", applied.MentionsUnread, wire(stranger, disabled, late))
		return rolledBack
	}); err != rolledBack {
		t.Fatal(err)
	}
	applied, err := db.GetPageRepository().Collaborative().ApplyUpdate(ctx, third, PageCollaborativeApplyUpdateParams{Update: *draft.Snapshot})
	if err != nil {
		t.Fatal(err)
	}
	same("an update", applied.MentionsUnread, wire(stranger, disabled, late))
	again, err := db.GetPageRepository().Collaborative().ApplyUpdate(ctx, third, PageCollaborativeApplyUpdateParams{Update: *draft.Snapshot})
	if err != nil {
		t.Fatal(err)
	}
	same("the update again", again.MentionsUnread, nil)
}
`
