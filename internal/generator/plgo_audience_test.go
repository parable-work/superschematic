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

// TestPlGoAudienceTruthTable holds every way a generated Go ORM reads a
// table to who may read each row (#1360): a list, a row by its key, a count,
// a projection, a declared query, a search, the references a row holds and
// the rows that point at one, for every audience a row can have, by every
// kind of caller, on a table with public rows and share links, with either
// and with neither, on both dialects; and each later level through the
// check the repositories make before a write. plgoAudienceTest, in the
// generated module, works out what each caller may do from the words of the
// contract, with no resolved column.
func TestPlGoAudienceTruthTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's audience truth table in -short mode")
	}
	for _, dialect := range []string{"postgres", "sqlite"} {
		for _, public := range []bool{true, false} {
			for _, links := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/public=%v/links=%v", dialect, public, links), func(t *testing.T) {
					t.Parallel()
					if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
						t.Skip("set " + behaviorServerDatabaseEnv + " to run the truth table against Postgres")
					}
					plGoAudienceVariant(t, dialect, public, links)
				})
			}
		}
	}
}

func plGoAudienceVariant(t *testing.T, dialect string, public, links bool) {
	const service = "fixture-pl-go-audience-db"
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
	if err != nil {
		t.Fatal(err)
	}
	dialects := []any{"postgres"}
	if dialect == "sqlite" {
		dialects = []any{"sqlite", "postgres"}
	}
	cfg.Outputs["sql"] = map[string]any{"dialects": dialects}
	audience := *schema.Types["Folder"].Audience
	audience.Public = public
	if !links {
		audience.Links = ""
	}
	schema.Types["Folder"].Audience = &audience
	if dialect == "sqlite" {
		// SQLite has no projections.
		delete(schema.Types, "FolderListEntry")
	}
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
	ddl, open := filepath.Join(dir, "testdata", "create.sql"), plGoOpenPostgres+plGoFindProjection
	if dialect == "sqlite" {
		open = plGoOpenSQLite
		create, err := os.ReadFile(filepath.Join(SQLDir(root, service), SQLiteSubdir, "create.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ddl, create, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(root, service), "create.sql"), ddl)
	}
	for name, content := range map[string]string{
		"plgo_open_test.go":     open,
		"plgo_audience_test.go": plGoAudienceTest,
		"plgo_table_test.go":    fmt.Sprintf("package orm\n\nconst (\n\tpublicRows = %v\n\tshareLinks = %v\n\tonPostgres = %v\n)\n", public, links, dialect == "postgres"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "."}, {"test", "-count=1", "-v", "-run", "^TestAudience$", "."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		if args[0] == "test" {
			t.Logf("%s", out)
			if !strings.Contains(string(out), "--- PASS: TestAudience ") {
				t.Errorf("the generated module's truth table did not run")
			}
		}
	}
}

const plGoOpenPostgres = `package orm

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func openAudience(t *testing.T) (DatabaseInterface, func(sql string)) {
	t.Helper()
	ctx := context.Background()
	target := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	admin, err := pgxpool.New(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("plgo_audience_%d", time.Now().UnixNano())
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
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%v: %.300s", err, sql)
		}
	}
}

// level is the rows whose level-th level the caller holds, by the condition
// the repositories make of it.
func level(ctx context.Context, t *testing.T, db DatabaseInterface, name string) []string {
	t.Helper()
	var args []any
	n := 0
	sql := "SELECT folder.name FROM folder"
	for i, c := range accessConditionsAt(ctx, "Folder", &args, &n, name) {
		if i == 0 {
			sql += " WHERE " + c
		} else {
			sql += " AND " + c
		}
	}
	rows, err := db.(*Database).pool.Query(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}
`

const plGoFindProjection = `
func projected(ctx context.Context, t *testing.T, db DatabaseInterface) ([]string, bool) {
	t.Helper()
	rows, _, err := db.(*Database).FolderListEntry().FindMany(ctx, nil, &FolderListEntryFindOptions{Fields: FolderListEntryFields{}.All(), Limit: 1000})
	if err != nil {
		t.Fatalf("the projection: %v", err)
	}
	var out []string
	for _, row := range rows {
		out = append(out, row.Name)
	}
	slices.Sort(out)
	return out, true
}
`

const plGoOpenSQLite = `package orm

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	_ "modernc.org/sqlite"
)

func openAudience(t *testing.T) (DatabaseInterface, func(sql string)) {
	t.Helper()
	ctx := context.Background()
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "audience.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	db, err := OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	return db, func(sql string) {
		t.Helper()
		if _, err := raw.ExecContext(ctx, sql); err != nil {
			t.Fatalf("%v: %.300s", err, sql)
		}
	}
}

func projected(context.Context, *testing.T, DatabaseInterface) ([]string, bool) { return nil, false }

func level(ctx context.Context, t *testing.T, db DatabaseInterface, name string) []string {
	t.Helper()
	var args []any
	sql := "SELECT folder.name FROM folder"
	for i, c := range sqliteAccessConditionsAt(ctx, "Folder", &args, name) {
		if i == 0 {
			sql += " WHERE " + c
		} else {
			sql += " AND " + c
		}
	}
	rows, err := db.(*SQLiteDatabase).SQL().QueryContext(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}
`

const plGoAudienceTest = `package orm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/crosstable"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
	"github.com/parable-work/superschematic/runtime/schema/go/share"

	types "example.com/schemas/types/go/fixture-pl-go-audience-db"
)

var levels = []string{"read", "comment", "edit"}

// folder is a row of the table: its audience, the level everyone holds, its
// owner and whom it lists at each level.
type folder struct {
	name, id, parent, audience, everyone, owner string
	lists                                       [3][]string
}

func uid(kind string, n int) string { return fmt.Sprintf("%s0000000-0000-4000-8000-%012d", kind, n) }

type world struct {
	rows  map[string]*folder
	order []*folder
}

func (w *world) add(parent, audience, everyone string) *folder {
	n := len(w.order) + 1
	f := &folder{name: fmt.Sprintf("folder %03d", n), id: uid("1", n), parent: parent, audience: audience, everyone: everyone, owner: uid("2", n)}
	for i := range f.lists {
		f.lists[i] = []string{uid(fmt.Sprint(3+i), n)}
	}
	w.rows[f.id], w.order = f, append(w.order, f)
	return f
}

// everyones is a row of a table with neither public rows nor links that is
// everyone's at a level, and keeps no list.
func (w *world) everyones(f *folder, level int) bool {
	if f == nil {
		return false
	}
	return f.audience == "everyone" && level <= slices.Index(levels, f.everyone) || f.audience == "inherit" && w.everyones(w.rows[f.parent], level)
}

// may is whether c holds the level-th level of f, in the words of the
// contract: whom f names, whom everyone means, and what its parent says.
func (w *world) may(c access.Principal, f *folder, level int) bool {
	link := c.Kind == access.KindLink
	if link && !shareLinks {
		return false
	}
	ids := append([]string{c.Subject}, c.Teams...)
	if link {
		ids = nil
	}
	if c.ActingFor != nil {
		ids = append(ids, c.ActingFor.Subject)
	}
	ids = append(ids, c.Links...)
	member := c.Subject != "" && !c.Guest && !link
	if !publicRows && !shareLinks && w.everyones(f, level) {
		return !c.Guest && !link
	}
	owns := slices.Contains(ids, f.owner)
	listed := false
	for _, list := range f.lists[level:] {
		for _, principal := range list {
			listed = listed || slices.Contains(ids, principal)
		}
	}
	open := member && level <= slices.Index(levels, f.everyone)
	switch f.audience {
	case "public":
		return level == 0 || open || owns || listed
	case "everyone":
		return open || owns || listed
	case "private":
		return owns
	case "named":
		return owns || listed
	}
	if f.parent == "" {
		return owns || shareLinks && listed
	}
	return w.may(c, w.rows[f.parent], level) || shareLinks && listed
}

func (w *world) names(c access.Principal, level int) []string {
	out := []string{}
	for _, f := range w.order {
		held := true
		for i := range level + 1 {
			held = held && w.may(c, f, i)
		}
		if held {
			out = append(out, f.name)
		}
	}
	return out
}

type caller struct {
	kind string
	access.Principal
}

const (
	stranger  = "a0000000-0000-4000-8000-000000000001"
	guestID   = "a0000000-0000-4000-8000-000000000002"
	linkID    = "a0000000-0000-4000-8000-000000000003"
	agentID   = "a0000000-0000-4000-8000-000000000004"
	otherTeam = "a0000000-0000-4000-8000-000000000005"
)

func user(id string) access.Principal  { return access.Principal{Subject: id, Kind: access.KindUser} }
func guest(id string) access.Principal { return access.Principal{Subject: id, Kind: access.KindUser, Guest: true} }
func link(id string) access.Principal {
	return access.Principal{Subject: id, Kind: access.KindLink, Links: []string{id}}
}
func run(who access.Principal) access.Principal {
	return access.Principal{Subject: agentID, Kind: access.KindAgent, Guest: who.Guest, ActingFor: &access.ActingFor{Kind: who.Kind, Subject: who.Subject}}
}

func callers(w *world) []caller {
	out := []caller{
		{"nobody", access.Principal{}},
		{"a stranger", user(stranger)},
		{"a caller whose subject is no UUID", access.Principal{Subject: "system:nightly", Kind: "service"}},
		{"a guest", guest(guestID)},
		{"a link alone", link(linkID)},
		{"a run for a stranger", run(user(stranger))},
		{"a run for a guest", run(guest(guestID))},
		{"a stranger with a link", access.Principal{Subject: stranger, Kind: access.KindUser, Links: []string{linkID}}},
	}
	for i, f := range w.order {
		// The rows that inherit, whose callers the others' lists make too, and
		// a third of the rest.
		if f.audience != "inherit" && i%3 != 0 {
			continue
		}
		out = append(out, caller{"the owner of " + f.name, user(f.owner)}, caller{"a guest who owns " + f.name, guest(f.owner)})
		for i, list := range f.lists {
			for _, id := range list {
				whom := " " + f.name + " names at " + levels[i]
				out = append(out,
					caller{"a user" + whom, user(id)},
					caller{"a guest" + whom, guest(id)},
					caller{"a link alone" + whom, link(id)})
				if f.parent == "" {
					continue
				}
				member, visitor := user(stranger), guest(guestID)
				member.Links, visitor.Links = []string{id}, []string{id}
				crew, visitors := user(stranger), guest(guestID)
				crew.Teams, visitors.Teams = []string{otherTeam, id}, []string{id}
				out = append(out,
					caller{"a stranger whose link" + whom, member},
					caller{"a guest whose link" + whom, visitor},
					caller{"a stranger whose team" + whom, crew},
					caller{"a guest whose team" + whom, visitors},
					caller{"a run for a user" + whom, run(user(id))},
					caller{"a run for a guest" + whom, run(guest(id))})
			}
		}
	}
	return out
}

func quoted(ids []string) string {
	if onPostgres {
		return "'{" + strings.Join(ids, ",") + "}'"
	}
	return "'[\"" + strings.Join(ids, "\",\"") + "\"]'"
}

func TestAudience(t *testing.T) {
	db, exec := openAudience(t)
	system := context.Background()

	w := &world{rows: map[string]*folder{}}
	values := []string{"everyone", "private", "named", "inherit"}
	if publicRows {
		values = append(values, "public")
	}
	var tops []*folder
	for _, audience := range values {
		for _, everyone := range levels {
			tops = append(tops, w.add("", audience, everyone))
		}
	}
	for _, top := range tops {
		for i, audience := range values {
			below := w.add(top.id, audience, levels[i%3])
			if audience == "inherit" {
				w.add(below.id, "inherit", "read")
			}
		}
	}
	for _, f := range w.order {
		parent := "NULL"
		if f.parent != "" {
			parent = "'" + f.parent + "'"
		}
		exec(fmt.Sprintf("INSERT INTO folder (id, name, owner, parent_id, audience, audience_everyone, audience_named, audience_comment, audience_edit) VALUES ('%s', '%s', '%s', %s, '%s', '%s', %s, %s, %s)",
			f.id, f.name, f.owner, parent, f.audience, f.everyone, quoted(f.lists[0]), quoted(f.lists[1]), quoted(f.lists[2])))
	}

	// A memo, which has no audience, points at every folder, and every
	// folder at it.
	memo, err := db.GetMemoRepository().CreateOne(system, &types.Memo{Name: "folder memo"})
	if err != nil {
		t.Fatal(err)
	}
	hub := rowrefs.RowRef{Table: "Memo", Key: memo.Id.String()}
	references := db.(interface{ References() *rowrefs.References }).References()
	for _, f := range w.order {
		at := rowrefs.RowRef{Table: "Folder", Key: f.id}
		if _, err := references.Add(system, rowrefs.AddInput{From: hub, To: at}); err != nil {
			t.Fatal(err)
		}
		if _, err := references.Add(system, rowrefs.AddInput{From: at, To: hub}); err != nil {
			t.Fatal(err)
		}
	}
	host := db.(interface{ CrossTables() crosstable.Host }).CrossTables()
	if _, err := crosstable.ReindexSearch(system, host, crosstable.ReindexOptions{}); err != nil {
		t.Fatal(err)
	}

	name := map[string]string{}
	for _, f := range w.order {
		id, err := ParseUserID(f.id)
		if err != nil {
			t.Fatal(err)
		}
		name[id.String()] = f.name
		name[f.id] = f.name
	}
	checked, wrong := 0, 0
	hold := func(c caller, how string, got, want []string) {
		t.Helper()
		checked++
		slices.Sort(got)
		if slices.Equal(got, want) {
			return
		}
		if wrong++; wrong > 12 {
			return
		}
		more, less := []string{}, []string{}
		for _, n := range got {
			if !slices.Contains(want, n) {
				more = append(more, n)
			}
		}
		for _, n := range want {
			if !slices.Contains(got, n) {
				less = append(less, n)
			}
		}
		t.Errorf("%s, %s: %d rows, want %d; sees %v and may not; misses %v", c.kind, how, len(got), len(want), more, less)
	}
	reads := 0
	for _, c := range callers(w) {
		ctx := WithPrincipal(system, c.Principal)
		want := w.names(c.Principal, 0)
		reads += len(want)
		alone := c.Kind == access.KindLink

		rows, n, err := db.GetFolderRepository().FindMany(ctx, nil, &FolderFindOptions{Fields: FolderFields{}.All(), Limit: 1000})
		if err != nil {
			t.Fatalf("%s: %v", c.kind, err)
		}
		var got []string
		for _, row := range rows {
			got = append(got, row.Name)
		}
		hold(c, "a list", got, want)

		if n != len(want) {
			t.Errorf("%s: a list counts %d, want %d", c.kind, n, len(want))
		}

		ids := make([]types.IdentityUUID, len(w.order))
		for i, f := range w.order {
			ids[i], _ = ParseUserID(f.id)
		}
		many, err := db.GetFolderRepository().GetManyByIDs(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		got = nil
		for _, row := range many {
			got = append(got, row.Name)
		}
		hold(c, "many by key", got, want)
		for i, f := range w.order {
			// Each caller asks for a seventh of the rows one at a time.
			if (i+checked)%7 != 0 {
				continue
			}
			row, err := db.GetFolderRepository().GetOne(ctx, ids[i], nil)
			if err != nil && !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
			if there := err == nil && row != nil; there != slices.Contains(want, f.name) {
				t.Errorf("%s: reads %s by its key: %v", c.kind, f.name, there)
			}
		}

		if got, ok := projected(ctx, t, db); ok {
			hold(c, "a projection", got, want)
		}

		visible, err := db.GetQueries().VisibleFolders(ctx, types.FolderQuery{Prefix: "folder"})
		if err != nil {
			t.Fatalf("%s: %v", c.kind, err)
		}
		got = nil
		for _, row := range visible {
			got = append(got, row.Name)
		}
		hold(c, "a query", got, want)
		nested, err := db.GetQueries().NestedFolders(ctx, types.FolderQuery{Prefix: "folder"})
		if err != nil {
			t.Fatalf("%s: %v", c.kind, err)
		}
		got = nil
		for _, row := range nested {
			got = append(got, row.Name)
		}
		both := []string{}
		for _, f := range w.order {
			if parent := w.rows[f.parent]; parent != nil && slices.Contains(want, f.name) && slices.Contains(want, parent.name) {
				both = append(both, f.name)
			}
		}
		hold(c, "a query over a join", got, both)
		if _, err := db.GetQueries().Memos(ctx, types.FolderQuery{Prefix: "folder"}); alone != errors.Is(err, ErrAccessRefused) || !alone && err != nil {
			t.Errorf("%s: a query that marks no audience: %v", c.kind, err)
		}

		got, memos := nil, 0
		for offset := 0; ; {
			page, err := crosstable.SearchTables(ctx, host, crosstable.Caller{Principal: c.Principal}, crosstable.SearchRequest{Q: "folder", Limit: 100, Offset: offset}, crosstable.SearchOptions{})
			if err != nil {
				t.Fatalf("%s: %v", c.kind, err)
			}
			for _, hit := range page.Items {
				if hit.Table == "Memo" {
					memos++
				} else {
					got = append(got, name[hit.Key])
				}
			}
			if offset += len(page.Items); !page.More {
				if page.Total != offset {
					t.Errorf("%s: a search counts %d of %d", c.kind, page.Total, offset)
				}
				break
			}
		}
		hold(c, "a search", got, want)
		if (memos == 1) == alone {
			t.Errorf("%s: a search finds %d memos", c.kind, memos)
		}

		held, err := references.Of(ctx, hub)
		back, backErr := references.ReferencedBy(ctx, hub, rowrefs.ReferencedByOptions{Limit: 1000})
		if alone {
			// The memo has no audience, so no link opens it.
			if !errors.Is(err, ErrNotFound) || !errors.Is(backErr, ErrNotFound) {
				t.Errorf("%s: the references of a row no link opens: %v, %v", c.kind, err, backErr)
			}
		} else {
			if err != nil || backErr != nil {
				t.Fatalf("%s: %v, %v", c.kind, err, backErr)
			}
			got = nil
			for _, reference := range held {
				got = append(got, name[reference.To.Key])
			}
			hold(c, "the references", got, want)
			got = nil
			for _, link := range back.Items {
				got = append(got, name[link.Key])
			}
			hold(c, "the rows that point at one", got, want)
		}

		for i, need := range levels {
			hold(c, "the condition of "+need, level(ctx, t, db, need), w.names(c.Principal, i))
		}
	}
	if wrong > 12 {
		t.Errorf("%d more", wrong-12)
	}
	t.Logf("%d answers checked over %d rows, %d of them read", checked, len(w.order), reads)
	if checked < 1000 || reads < 1000 {
		t.Errorf("%d answers checked, %d rows read", checked, reads)
	}

	// The members' id is nobody's (#1360): whoever claims it is nobody, and
	// no write names it.
	for _, claimed := range []access.Principal{
		user(share.MembersPrincipal),
		{Subject: stranger, Kind: access.KindUser, Teams: []string{share.MembersPrincipal}},
		{Subject: linkID, Kind: access.KindLink, Links: []string{share.MembersPrincipal}},
		run(user(share.MembersPrincipal)),
	} {
		_, n, err := db.GetFolderRepository().FindMany(WithPrincipal(system, claimed), nil, &FolderFindOptions{Fields: FolderFields{Name: true}})
		if err != nil || n != len(w.names(access.Principal{}, 0)) {
			t.Errorf("%+v reads %d rows, %v", claimed, n, err)
		}
	}
	everyones, _ := ParseUserID(share.MembersPrincipal)
	mine, _ := ParseUserID(stranger)
	as := WithPrincipal(system, user(stranger))
	if publicRows || shareLinks {
		for _, input := range []*types.Folder{
			{Name: "x", Owner: everyones},
			{Name: "x", Owner: mine, AudienceNamed: []types.IdentityUUID{everyones}},
			{Name: "x", Owner: mine, AudienceComment: []types.IdentityUUID{mine, everyones}},
			{Name: "x", Owner: mine, AudienceEdit: []types.IdentityUUID{everyones}},
		} {
			for _, ctx := range []context.Context{as, system} {
				if _, err := db.GetFolderRepository().CreateOne(ctx, input); !strings.Contains(fmt.Sprint(err), "the members' id names nobody") {
					t.Errorf("a create that names the members' id: %v", err)
				}
				if _, err := db.GetFolderRepository().CreateMany(ctx, []*types.Folder{ {Name: "y", Owner: mine}, input}); !strings.Contains(fmt.Sprint(err), "the members' id names nobody") {
					t.Errorf("creates one of which names the members' id: %v", err)
				}
			}
		}
	}
	made, err := db.GetFolderRepository().CreateOne(as, &types.Folder{Name: "mine", Owner: mine, Audience: "named", AudienceEveryone: "read", AgentAccess: "followRole"})
	if err != nil {
		t.Fatal(err)
	}
	if publicRows || shareLinks {
		for _, update := range []*FolderUpdate{
			{AudienceNamed: &[]types.IdentityUUID{everyones}},
			{AudienceCommentAdd: []types.IdentityUUID{everyones}},
			{AudienceEditAdd: []types.IdentityUUID{everyones}},
			{Owner: &everyones},
		} {
			if _, err := db.GetFolderRepository().UpdateOne(as, *made.Id, update); !strings.Contains(fmt.Sprint(err), "the members' id names nobody") {
				t.Errorf("an update that names the members' id: %v", err)
			}
			if _, err := db.GetFolderRepository().UpdateMany(system, &FolderFilter{}, update); err == nil || !strings.Contains(err.Error(), "the members' id names nobody") && !strings.Contains(err.Error(), "UpdateMany does not support Add/Remove list operations") {
				t.Errorf("an update of many that names the members' id: %v", err)
			}
		}
	}

	// A link alone writes nothing, whatever a row's lists say.
	listed, _ := ParseUserID(linkID)
	text := "changed"
	if _, err := db.GetFolderRepository().UpdateOne(system, *made.Id, &FolderUpdate{AudienceEdit: &[]types.IdentityUUID{listed}}); err != nil {
		t.Fatal(err)
	}
	holder := WithPrincipal(system, link(linkID))
	repo, memos := db.GetFolderRepository(), db.GetMemoRepository()
	many := &FolderFilter{}
	for what, write := range map[string]func() error{
		"a create":            func() error { _, err := repo.CreateOne(holder, &types.Folder{Name: "x", Owner: listed}); return err },
		"creates":             func() error { _, err := repo.CreateMany(holder, []*types.Folder{ {Name: "x", Owner: listed} }); return err },
		"an update":           func() error { _, err := repo.UpdateOne(holder, *made.Id, &FolderUpdate{Name: &text}); return err },
		"updates":             func() error { _, err := repo.UpdateMany(holder, many, &FolderUpdate{Name: &text}); return err },
		"a delete":            func() error { return repo.DeleteOne(holder, *made.Id) },
		"deletes":             func() error { _, err := repo.DeleteMany(holder, many); return err },
		"a create elsewhere":  func() error { _, err := memos.CreateOne(holder, &types.Memo{Name: "x"}); return err },
		"an update elsewhere": func() error { _, err := memos.UpdateOne(holder, *memo.Id, &MemoUpdate{Name: &text}); return err },
		"a message":           func() error { return db.Transaction(holder, func(tx TxInterface) error { return EnqueueSearchIndexing(holder, tx, &types.SearchIndexing{SourceTable: "Folder", SourceKey: made.Id.String()}) }) },
	} {
		if err := write(); !errors.Is(err, ErrAccessRefused) {
			t.Errorf("%s by a share link alone: %v", what, err)
		}
	}
	if _, err := references.Add(holder, rowrefs.AddInput{From: rowrefs.RowRef{Table: "Folder", Key: made.Id.String()}, To: hub}); fmt.Sprint(err) != "a share link alone writes no reference and no file" {
		t.Errorf("a reference by a share link alone: %v", err)
	}
}
`
