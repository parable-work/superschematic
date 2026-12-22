// What the database keeps of a RichText document (#1348), through
// fixture-rich-derive-db's Go repositories: a page's links as references
// of the page, and its words in the search index.
// TestRichDeriveInTheGoRepositories writes this file into
// the generated ORM module and runs the cases over a SQLite file, and with
// the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL there too.
package orm_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/crosstable"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"

	orm "example.com/schemas/orm/fixture-rich-derive-db"
	types "example.com/schemas/types/go/fixture-rich-derive-db"
	_ "modernc.org/sqlite"
)

const (
	alice = "00000000-0000-4000-8000-0000000000a1"
	bob   = "00000000-0000-4000-8000-0000000000b2"
)

func user(id string) access.Principal { return access.Principal{Subject: id, Kind: access.KindUser} }

func as(id string) context.Context { return orm.WithPrincipal(context.Background(), user(id)) }

type database interface {
	orm.DatabaseInterface
	CrossTables() crosstable.Host
}

// drainFunc empties the SearchIndexing queue and answers its rows' table
// and key.
type drainFunc func(ctx context.Context) ([][2]string, error)

const drainSQL = `DELETE FROM search_indexing_queue RETURNING source_table, source_key`

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func openSQLite(t *testing.T) (database, drainFunc) {
	ctx := context.Background()
	raw := must(sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "rich.sqlite"))))
	must(raw.ExecContext(ctx, string(must(os.ReadFile("testdata/sqlite.sql")))))
	db := must(orm.OpenSQLite(ctx, raw))
	t.Cleanup(db.Close)
	return db, func(ctx context.Context) ([][2]string, error) {
		rows, err := raw.QueryContext(ctx, drainSQL)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out [][2]string
		for rows.Next() {
			var row [2]string
			if err := rows.Scan(&row[0], &row[1]); err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, rows.Err()
	}
}

func openPostgres(t *testing.T) (database, drainFunc) {
	ctx := context.Background()
	target := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	admin := must(pgxpool.New(ctx, target))
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("rich_derive_go_%d", time.Now().UnixNano())
	must(admin.Exec(ctx, "CREATE SCHEMA "+schema))
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg := must(pgxpool.ParseConfig(target))
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool := must(pgxpool.NewWithConfig(ctx, cfg))
	t.Cleanup(pool.Close)
	must(pool.Exec(ctx, string(must(os.ReadFile("testdata/create.sql")))))
	return must(orm.ConnectWithPool(pool)), func(ctx context.Context) ([][2]string, error) {
		rows, err := pool.Query(ctx, drainSQL)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out [][2]string
		for rows.Next() {
			var row [2]string
			if err := rows.Scan(&row[0], &row[1]); err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, rows.Err()
	}
}

func TestRichDeriveOnSQLite(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		db, drain := openSQLite(t)
		richDeriveCases(t, db, drain)
	})
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Log("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the same cases on Postgres")
		return
	}
	t.Run("postgres", func(t *testing.T) {
		db, drain := openPostgres(t)
		richDeriveCases(t, db, drain)
	})
}

// wire is id as an API writes it.
func wire(id types.IdentityUUID) string {
	var out string
	if err := json.Unmarshal(must(json.Marshal(id)), &out); err != nil {
		panic(err)
	}
	return out
}

// hyphenated is id hyphenated, in capitals: a spelling of a UUID a document
// may hold beside the wire's.
func hyphenated(id types.IdentityUUID) string {
	swapped := strings.Map(func(r rune) rune {
		if unicode.IsUpper(r) {
			return unicode.ToLower(r)
		}
		return unicode.ToUpper(r)
	}, wire(id))
	// Go's base 62 is the digits, a to z, then A to Z.
	n, ok := new(big.Int).SetString(swapped, 62)
	if !ok {
		panic("no base62: " + wire(id))
	}
	h := fmt.Sprintf("%032X", n)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// paragraph is a paragraph of nodes, and doc a document of blocks.
func paragraph(nodes ...string) string {
	return `{"type":"paragraph","content":[` + strings.Join(nodes, ",") + `]}`
}

func doc(blocks ...string) *types.RichText {
	out := new(types.RichText)
	if err := json.Unmarshal([]byte(`{"type":"doc","content":[`+strings.Join(blocks, ",")+`]}`), out); err != nil {
		panic(err)
	}
	return out
}

func text(s string) string { return fmt.Sprintf(`{"type":"text","text":%q}`, s) }

func linkTo(table, key string) string {
	return fmt.Sprintf(`{"type":"text","text":"a link","marks":[{"type":"rowLink","attrs":{"table":%q,"key":%q}}]}`, table, key)
}

func mention(table, key string) string {
	return fmt.Sprintf(`{"type":"mention","attrs":{"table":%q,"key":%q}}`, table, key)
}

func richDeriveCases(t *testing.T, db database, drain drainFunc) {
	pages := db.GetPageRepository()
	page := func(title, owner, audience string, body *types.RichText) types.IdentityUUID {
		row := types.NewPage()
		row.Title, row.Owner, row.Audience, row.Body = title, must(types.ParseIdentityUUID(owner)), audience, body
		return *must(pages.CreateOne(orm.AsSystem(context.Background()), row)).Id
	}
	write := func(id types.IdentityUUID, body *types.RichText) {
		must(pages.UpdateOne(as(alice), id, &orm.PageUpdate{Body: body}))
	}
	// backlinks are the rows that point at the row table and key name, as
	// caller sees them, each as its table, key and role.
	backlinks := func(caller, table, key string) []string {
		out := []string{}
		for _, item := range must(db.References().ReferencedBy(as(caller), rowrefs.RowRef{Table: table, Key: key}, rowrefs.ReferencedByOptions{})).Items {
			out = append(out, item.Table+" "+item.Key+" "+*item.Role)
		}
		slices.Sort(out)
		return out
	}
	held := func(table string, id types.IdentityUUID) string {
		return table + " " + wire(id) + " " + rowrefs.DocumentRole
	}
	expect := func(t *testing.T, got []string, want ...string) {
		t.Helper()
		slices.Sort(want)
		if want == nil {
			want = []string{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	}

	t.Run("a page that links to another is in its backlinks until the link goes", func(t *testing.T) {
		plan := page("Plan", alice, "everyone", nil)
		notes := page("Notes", alice, "everyone", doc(paragraph(text("See "), linkTo("Page", wire(plan)))))
		expect(t, backlinks(alice, "Page", wire(plan)), held("Page", notes))
		write(notes, doc(paragraph(text("Another text, a hyphenated key. "), linkTo("Page", hyphenated(plan)))))
		expect(t, backlinks(alice, "Page", wire(plan)), held("Page", notes))
		invoice := *must(db.GetInvoiceRepository().CreateOne(as(alice), &types.Invoice{Number: "I-1"})).Id
		write(notes, doc(paragraph(mention("Invoice", wire(invoice)))))
		expect(t, backlinks(alice, "Page", wire(plan)))
		expect(t, backlinks(alice, "Invoice", wire(invoice)), held("Page", notes))
		// The invoice's delete takes the reference, not the document.
		if err := db.GetInvoiceRepository().HardDeleteOne(as(alice), invoice); err != nil {
			t.Fatal(err)
		}
		if refs := must(db.References().Of(as(alice), rowrefs.RowRef{Table: "Page", Key: wire(notes)})); len(refs) != 0 {
			t.Fatalf("the page holds %v", refs)
		}
		if row := must(pages.GetOne(as(alice), notes, nil)); !strings.Contains(string(must(json.Marshal(row.Body))), wire(invoice)) {
			t.Fatalf("the document is %v", row.Body)
		}
	})

	t.Run("an app's references and a document's do not touch one another", func(t *testing.T) {
		plan := page("Plan", alice, "everyone", nil)
		notes := page("Notes", alice, "everyone", doc(paragraph(linkTo("Page", wire(plan)))))
		from, to := rowrefs.RowRef{Table: "Page", Key: wire(notes)}, rowrefs.RowRef{Table: "Page", Key: wire(plan)}
		must(db.References().Add(as(alice), rowrefs.AddInput{From: from, To: to, Role: "source"}))
		source := "Page " + wire(notes) + " source"
		expect(t, backlinks(alice, "Page", wire(plan)), held("Page", notes), source)
		var refused *rowrefs.Error
		role := rowrefs.DocumentRole
		if _, err := db.References().Add(as(alice), rowrefs.AddInput{From: from, To: to, Role: role}); !errors.As(err, &refused) || refused.Code != rowrefs.CodeInvalid {
			t.Fatalf("the document's role added by hand: %v", err)
		}
		if _, err := db.References().Remove(as(alice), rowrefs.RemoveInput{From: from, To: to, Role: &role}); !errors.As(err, &refused) || refused.Code != rowrefs.CodeInvalid {
			t.Fatalf("the document's role removed by hand: %v", err)
		}
		write(notes, doc(paragraph(text("No link."))))
		expect(t, backlinks(alice, "Page", wire(plan)), source)
		write(notes, doc(paragraph(linkTo("Page", wire(plan)))))
		if n := must(db.References().Remove(as(alice), rowrefs.RemoveInput{From: from, To: to})); n != 1 {
			t.Fatalf("removed %d references", n)
		}
		expect(t, backlinks(alice, "Page", wire(plan)), held("Page", notes))
		// maxPerRow (3) counts the app's, not the document's.
		for i := range 4 {
			target := page(fmt.Sprintf("Target %d", i), alice, "everyone", nil)
			_, err := db.References().Add(as(alice), rowrefs.AddInput{From: from, To: rowrefs.RowRef{Table: "Page", Key: wire(target)}})
			if (err != nil) != (i == 3) {
				t.Fatalf("reference %d: %v", i, err)
			}
		}
	})

	t.Run("a backlink from a page its reader may not see stays hidden", func(t *testing.T) {
		plan := page("Plan", alice, "everyone", nil)
		open := page("Open", alice, "everyone", doc(paragraph(linkTo("Page", wire(plan)))))
		secret := page("Secret", bob, "private", doc(paragraph(linkTo("Page", wire(plan)))))
		expect(t, backlinks(bob, "Page", wire(plan)), held("Page", open), held("Page", secret))
		expect(t, backlinks(alice, "Page", wire(plan)), held("Page", open))
		if err := pages.DeleteOne(as(alice), open); err != nil {
			t.Fatal(err)
		}
		expect(t, backlinks(alice, "Page", wire(plan)))
	})

	t.Run("a Collaborative commit keeps the references of the document it commits", func(t *testing.T) {
		plan := page("Plan", alice, "everyone", nil)
		board := must(db.GetBoardRepository().CreateOne(as(alice), &orm.BoardCreate{Title: "Board", Body: doc(paragraph(text("Hello.")))}))
		edit := func(item orm.BoardCollaborativeEditDocumentParamsEditsItem) {
			must(db.GetBoardRepository().Collaborative().EditDocument(as(alice), *board.Id, orm.BoardCollaborativeEditDocumentParams{
				Field: "body", Edits: []orm.BoardCollaborativeEditDocumentParamsEditsItem{item},
			}))
		}
		end := "end"
		edit(orm.BoardCollaborativeEditDocumentParamsEditsItem{Insert: json.RawMessage(paragraph(linkTo("Page", wire(plan)))), At: &end})
		expect(t, backlinks(alice, "Page", wire(plan)), held("Board", *board.Id))
		edit(orm.BoardCollaborativeEditDocumentParamsEditsItem{SetDocument: must(json.Marshal(doc(paragraph(text("Bye.")))))})
		expect(t, backlinks(alice, "Page", wire(plan)))
	})

	t.Run("search finds the words of a document its reader may see, and not its JSON's", func(t *testing.T) {
		ctx := context.Background()
		host := db.CrossTables()
		index := func() int {
			rows := must(drain(ctx))
			for _, row := range rows {
				must(crosstable.IndexSearch(ctx, host, crosstable.SearchIndexing{SourceTable: row[0], SourceKey: row[1]}, crosstable.SearchOptions{}))
			}
			return len(rows)
		}
		found := func(caller, q string) []string {
			out := []string{}
			for _, hit := range must(crosstable.SearchTables(ctx, host, crosstable.Caller{Principal: user(caller)}, crosstable.SearchRequest{Q: q, Limit: 100}, crosstable.SearchOptions{})).Items {
				out = append(out, hit.Key)
			}
			slices.Sort(out)
			return out
		}
		index()
		body := func() *types.RichText {
			return doc(paragraph(text("Wal"), `{"type":"text","text":"nut","marks":[{"type":"bold"}]}`),
				`{"type":"image","attrs":{"src":"https://files.example.test/hidden.png","alt":"A sycamore"}}`)
		}
		open := page("Open", alice, "everyone", body())
		secret := page("Secret", bob, "private", body())
		if n := index(); n != 2 {
			t.Fatalf("%d rows to index", n)
		}
		expect(t, found(bob, "walnut"), wire(open), wire(secret))
		expect(t, found(alice, "walnut"), wire(open))
		expect(t, found(alice, "sycamore"), wire(open))
		for _, word := range []string{"paragraph", "content", "attrs", "bold", "src", "hidden"} {
			expect(t, found(bob, word))
		}
		write(open, doc(paragraph(text("Juniper"))))
		if n := index(); n != 1 {
			t.Fatalf("%d rows to index after a write of the document", n)
		}
		expect(t, found(alice, "walnut"))
		must(crosstable.ReindexSearch(ctx, host, crosstable.ReindexOptions{Tables: []string{"Page"}}))
		expect(t, found(alice, "juniper"), wire(open))
	})
}
