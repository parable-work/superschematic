// Documents follow a merge (D147, #1348), through fixture-merge-doc-db's Go
// repositories: after MergeInto, a document that named the row merged away
// names the row that stays, on a table a repository writes and on one whose
// editors write it together.
// TestMergeDocInTheGoRepositories writes this file into the generated ORM
// module and runs the cases over a SQLite file, and with the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL there too.
package orm_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/schema/go/access"

	orm "example.com/schemas/orm/fixture-merge-doc-db"
	types "example.com/schemas/types/go/fixture-merge-doc-db"
	_ "modernc.org/sqlite"
)

const (
	alice = "00000000-0000-4000-8000-0000000000a1"
	bob   = "00000000-0000-4000-8000-0000000000b2"
)

// queryFunc answers a statement's rows, each its columns as text with a
// space between.
type queryFunc func(statement string) []string

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func openSQLite(t *testing.T) (orm.DatabaseInterface, queryFunc) {
	ctx := context.Background()
	raw := must(sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "merge.sqlite"))))
	must(raw.ExecContext(ctx, string(must(os.ReadFile("testdata/sqlite.sql")))))
	db := must(orm.OpenSQLite(ctx, raw))
	t.Cleanup(db.Close)
	return db, func(statement string) []string {
		rows := must(raw.QueryContext(ctx, statement))
		defer func() { _ = rows.Close() }()
		out := []string{}
		for rows.Next() {
			values := make([]any, len(must(rows.Columns())))
			for i := range values {
				values[i] = new(any)
			}
			if err := rows.Scan(values...); err != nil {
				panic(err)
			}
			texts := make([]string, len(values))
			for i := range values {
				texts[i] = fmt.Sprint(*values[i].(*any))
			}
			out = append(out, strings.Join(texts, " "))
		}
		return out
	}
}

func openPostgres(t *testing.T) (orm.DatabaseInterface, queryFunc) {
	ctx := context.Background()
	target := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	admin := must(pgxpool.New(ctx, target))
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("merge_doc_go_%d", time.Now().UnixNano())
	must(admin.Exec(ctx, "CREATE SCHEMA "+schema))
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg := must(pgxpool.ParseConfig(target))
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool := must(pgxpool.NewWithConfig(ctx, cfg))
	t.Cleanup(pool.Close)
	must(pool.Exec(ctx, string(must(os.ReadFile("testdata/create.sql")))))
	return must(orm.ConnectWithPool(pool)), func(statement string) []string {
		rows := must(pool.Query(ctx, statement))
		return must(pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
			values, err := row.Values()
			texts := make([]string, len(values))
			for i, value := range values {
				texts[i] = fmt.Sprint(value)
			}
			return strings.Join(texts, " "), err
		}))
	}
}

func TestMergeDoc(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		db, query := openSQLite(t)
		mergeDocCases(t, db, query)
	})
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Log("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the same cases on Postgres")
		return
	}
	t.Run("postgres", func(t *testing.T) {
		db, query := openPostgres(t)
		mergeDocCases(t, db, query)
	})
}

func paragraph(nodes ...string) string {
	return `{"type":"paragraph","content":[` + strings.Join(nodes, ",") + `]}`
}

func text(s string) string { return fmt.Sprintf(`{"type":"text","text":%q}`, s) }

func link(table, key string) string {
	return fmt.Sprintf(`{"type":"text","text":"a link","marks":[{"type":"rowLink","attrs":{"table":%q,"key":%q}}]}`, table, key)
}

func mention(table, key string) string {
	return fmt.Sprintf(`{"type":"mention","attrs":{"table":%q,"key":%q}}`, table, key)
}

func card(topic, beside string) string {
	return fmt.Sprintf(`{"type":"TopicCard","attrs":{"topic":%q,"beside":%q}}`, topic, beside)
}

func doc(blocks ...string) *types.RichText {
	out := new(types.RichText)
	if err := json.Unmarshal([]byte(`{"type":"doc","content":[`+strings.Join(blocks, ",")+`]}`), out); err != nil {
		panic(err)
	}
	return out
}

// named is each key a document names, in document order, and the words it
// has without a link.
func named(document any) []string {
	raw, ok := document.(json.RawMessage)
	if !ok {
		raw = must(json.Marshal(document))
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		panic(err)
	}
	out := []string{}
	var walk func(node any)
	key := func(holder any) {
		attrs := holder.(map[string]any)["attrs"].(map[string]any)
		out = append(out, attrs["table"].(string)+" "+attrs["key"].(string))
	}
	walk = func(value any) {
		node, ok := value.(map[string]any)
		if !ok {
			return
		}
		marked := false
		if marks, ok := node["marks"].([]any); ok {
			for _, mark := range marks {
				if mark.(map[string]any)["type"] == "rowLink" {
					key(mark)
					marked = true
				}
			}
		}
		switch node["type"] {
		case "mention":
			key(node)
		case "TopicCard":
			attrs := node["attrs"].(map[string]any)
			out = append(out, fmt.Sprint("card ", attrs["topic"], " ", attrs["beside"]))
		case "text":
			if !marked {
				out = append(out, node["text"].(string))
			}
		}
		if content, ok := node["content"].([]any); ok {
			for _, child := range content {
				walk(child)
			}
		}
	}
	walk(value)
	return out
}

func mergeDocCases(t *testing.T, db orm.DatabaseInterface, query queryFunc) {
	system := orm.AsSystem(context.Background())
	user := func(id string) types.IdentityUUID { return must(types.ParseIdentityUUID(id)) }
	as := func(id string) context.Context {
		ctx := orm.WithUserID(context.Background(), user(id))
		return orm.WithPrincipal(ctx, access.Principal{Subject: id, Kind: access.KindUser})
	}
	long := func(id types.IdentityUUID) string { return id.ToUUID().String() }
	topics, terms, people, pages, boards := db.GetTopicRepository(), db.GetTermRepository(), db.GetPersonRepository(), db.GetPageRepository(), db.GetBoardRepository()
	topic := func(title string) types.IdentityUUID {
		return *must(topics.CreateOne(system, &types.Topic{Title: title})).Id
	}
	page := func(body, aside *types.RichText) types.IdentityUUID {
		row := types.NewPage()
		row.Title, row.Owner, row.Body, row.Aside = "Page", user(alice), body, aside
		return *must(pages.CreateOne(as(alice), row)).Id
	}
	board := func(body, plan, notes *types.RichText) types.IdentityUUID {
		return *must(boards.CreateOne(as(alice), &orm.BoardCreate{Title: "Board", Owner: user(alice), Body: body, Plan: plan, Notes: notes})).Id
	}
	draft := func(id types.IdentityUUID, field string) *orm.BoardCollaborativeReadDocumentResult {
		return must(boards.Collaborative().ReadDocument(as(alice), id, orm.BoardCollaborativeReadDocumentParams{Field: field}))
	}
	edit := func(id types.IdentityUUID, field, block string) *orm.BoardCollaborativeEditDocumentResult {
		end := "end"
		return must(boards.Collaborative().EditDocument(as(alice), id, orm.BoardCollaborativeEditDocumentParams{
			Field: field, Edits: []orm.BoardCollaborativeEditDocumentParamsEditsItem{{Insert: json.RawMessage(block), At: &end}},
		}))
	}
	move := func(id types.IdentityUUID, to orm.BoardStatusState) {
		must(boards.Status().Transition(as(alice), id, orm.BoardStatusTransitionParams{To: to}))
	}
	references := func(table string, id types.IdentityUUID) []string {
		return query(fmt.Sprintf("SELECT target_table, target_key FROM %s_references WHERE %s_id = '%s' AND role = '@document' ORDER BY target_table, target_key", table, table, long(id)))
	}
	expect := func(t *testing.T, what string, got any, want ...string) {
		t.Helper()
		if want == nil {
			want = []string{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %q, want %q", what, got, want)
		}
	}
	counts := func(t *testing.T, got, want map[string]int) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("counted %v, want %v", got, want)
		}
	}
	var heard []orm.BehaviorSignal
	orm.OnBehaviorSignals(func(_ context.Context, signals []orm.BehaviorSignal) { heard = append(heard, signals...) })
	defer orm.OnBehaviorSignals(nil)
	// updates are the updates of a board's draft its open editors got since.
	updates := func(id types.IdentityUUID) []string {
		out := []string{}
		for _, signal := range heard {
			if signal.Name == "draftUpdate" && signal.Key == long(id) {
				var data struct {
					Author    string
					Committed bool
					Update    string
				}
				if err := json.Unmarshal(signal.Data, &data); err != nil || data.Update == "" {
					panic(fmt.Sprint("a signal without its update: ", string(signal.Data), err))
				}
				out = append(out, fmt.Sprintf("%s committed %t", data.Author, data.Committed))
			}
		}
		heard = nil
		return out
	}

	t.Run("a table's documents name the row that stays", func(t *testing.T) {
		from, into, other := topic("from"), topic("into"), topic("other")
		body := func(mine types.IdentityUUID) []string {
			return []string{"Topic " + mine.String(), long(from), "Topic " + long(mine), "card " + mine.String() + " " + long(mine), "Topic " + other.String()}
		}
		id := page(
			doc(paragraph(link("Topic", from.String()), text(long(from)), mention("Topic", long(from))), card(from.String(), long(from)), paragraph(link("Topic", other.String()))),
			doc(paragraph(link("Topic", from.String()))),
		)
		plain := page(doc(paragraph(link("Topic", other.String()))), nil)
		before := must(pages.GetOne(as(alice), plain, nil))
		result := must(topics.MergeInto(as(alice), from, into))
		counts(t, result.Repointed, map[string]int{"Page": 1})
		counts(t, result.Deleted, map[string]int{})
		row := must(pages.GetOne(as(alice), id, nil))
		expect(t, "body", named(row.Body), body(into)...)
		expect(t, "aside", named(row.Aside), "Topic "+into.String())
		if row.UpdatedBy == nil || *row.UpdatedBy != user(alice) {
			t.Fatalf("written by %v", row.UpdatedBy)
		}
		both := []string{"Topic " + long(other), "Topic " + long(into)}
		if long(into) < long(other) {
			both[0], both[1] = both[1], both[0]
		}
		expect(t, "references", references("page", id), both...)
		if after := must(pages.GetOne(as(alice), plain, nil)); !reflect.DeepEqual(after, before) {
			t.Fatalf("a page that did not name it was written: %v, was %v", after, before)
		}
		// Its next write keeps them.
		must(pages.UpdateOne(as(alice), id, &orm.PageUpdate{Aside: doc(paragraph(text("nothing")))}))
		expect(t, "references after a write", references("page", id), both...)
	})

	t.Run("a key that is a text, and a page that names itself", func(t *testing.T) {
		for _, slug := range []string{"alpha", "beta"} {
			must(terms.CreateOne(system, &types.Term{Slug: slug, Title: slug}))
		}
		id := page(doc(paragraph(link("Term", "alpha"), link("Term", "alphabet"))), nil)
		held := board(doc(paragraph(mention("Term", "alpha"))), nil, nil)
		counts(t, must(terms.MergeInto(as(alice), "alpha", "beta")).Repointed, map[string]int{"Page": 1, "Board": 1})
		expect(t, "body", named(must(pages.GetOne(as(alice), id, nil)).Body), "Term beta", "Term alphabet")
		expect(t, "the board", named(must(boards.GetOne(as(alice), held, nil)).Body), "Term beta")

		into := page(nil, nil)
		must(pages.UpdateOne(as(alice), id, &orm.PageUpdate{Body: doc(paragraph(link("Page", id.String())))}))
		reader := page(doc(paragraph(link("Page", long(id)))), nil)
		counts(t, must(pages.MergeInto(as(alice), id, into)).Repointed, map[string]int{"Page": 1})
		expect(t, "a reader", named(must(pages.GetOne(as(alice), reader, nil)).Body), "Page "+long(into))
	})

	t.Run("documents people edit together name it, in the row and in the draft", func(t *testing.T) {
		from, into := topic("from"), topic("into")
		id := board(
			doc(paragraph(link("Topic", from.String()), text("words")), card(long(from), from.String())),
			doc(paragraph(mention("Topic", long(from)))),
			doc(paragraph(link("Topic", from.String()))),
		)
		heard = nil
		result := must(topics.MergeInto(as(alice), from, into))
		// Its drafted documents are one write of the row, and its notes, which
		// no draft has, another.
		counts(t, result.Repointed, map[string]int{"Board": 2})
		row := must(boards.GetOne(as(alice), id, nil))
		body := []string{"Topic " + into.String(), "words", "card " + long(into) + " " + into.String()}
		expect(t, "body", named(row.Body), body...)
		expect(t, "plan", named(row.Plan), "Topic "+long(into))
		expect(t, "notes", named(row.Notes), "Topic "+into.String())
		read := draft(id, "body")
		expect(t, "the draft's body", named(read.Document), body...)
		expect(t, "the draft's plan", named(draft(id, "plan").Document), "Topic "+long(into))
		if read.Pending || read.DraftSeq != 1 {
			t.Fatalf("the draft is %+v", read)
		}
		expect(t, "editors heard", updates(id), user(alice).String()+" committed true")
		expect(t, "references", references("board", id), "Topic "+long(into))
		if landed := edit(id, "body", paragraph(text("more"))); !landed.Committed {
			t.Fatalf("the next edit waits: %+v", landed)
		}
		expect(t, "references after an edit", references("board", id), "Topic "+long(into))
		expect(t, "body after an edit", named(must(boards.GetOne(as(alice), id, nil)).Body), append(body, "more")...)
	})

	t.Run("words that wait to commit go on waiting", func(t *testing.T) {
		from, into := topic("from"), topic("into")
		id := board(doc(paragraph(link("Topic", from.String()))), nil, nil)
		move(id, orm.BoardStatusStateArchived)
		if landed := edit(id, "body", paragraph(text("half"), link("Topic", long(from)))); landed.Committed {
			t.Fatalf("an archived board took an edit: %+v", landed)
		}
		move(id, orm.BoardStatusStateOpen)
		heard = nil
		counts(t, must(topics.MergeInto(as(alice), from, into)).Repointed, map[string]int{"Board": 1})
		expect(t, "the row", named(must(boards.GetOne(as(alice), id, nil)).Body), "Topic "+into.String())
		read := draft(id, "body")
		expect(t, "the draft", named(read.Document), "Topic "+into.String(), "half", "Topic "+long(into))
		if !read.Pending {
			t.Fatalf("the words were committed: %+v", read)
		}
		expect(t, "editors heard", updates(id), user(alice).String()+" committed false")
		if done := must(boards.Collaborative().Commit(as(alice), id, orm.BoardCollaborativeCommitParams{})); !done.Committed {
			t.Fatalf("the commit: %+v", done)
		}
		expect(t, "references", references("board", id), "Topic "+long(into))
	})

	t.Run("a board whose documents are frozen refuses no merge, and its draft waits", func(t *testing.T) {
		from, into := topic("from"), topic("into")
		id := board(doc(paragraph(link("Topic", from.String()))), nil, nil)
		move(id, orm.BoardStatusStateArchived)
		must(topics.MergeInto(as(alice), from, into))
		expect(t, "the row", named(must(boards.GetOne(as(alice), id, nil)).Body), "Topic "+from.String())
		read := draft(id, "body")
		expect(t, "the draft", named(read.Document), "Topic "+into.String())
		if !read.Pending {
			t.Fatalf("the draft does not wait: %+v", read)
		}
		expect(t, "references", references("board", id), "Topic "+long(into))
		move(id, orm.BoardStatusStateOpen)
		must(boards.Collaborative().Commit(as(alice), id, orm.BoardCollaborativeCommitParams{}))
		expect(t, "the row once it may", named(must(boards.GetOne(as(alice), id, nil)).Body), "Topic "+into.String())
	})

	t.Run("a person whose accounts merge is not told again", func(t *testing.T) {
		person := func(email string) types.IdentityUUID {
			return *must(people.CreateOne(system, &types.Person{Email: must(types.ParseContactEmail(email)), Name: email})).Id
		}
		from, into := person("one@example.test"), person("two@example.test")
		both := page(doc(paragraph(mention("Person", from.String()), mention("Person", into.String()))), nil)
		id := board(doc(paragraph(mention("Person", long(from)))), nil, nil)
		if waiting := query("SELECT count(*) FROM page_mentions_queue"); waiting[0] != "1" {
			t.Fatalf("the page's writes told %s", waiting)
		}
		query("DELETE FROM page_mentions_queue RETURNING 1")
		query("DELETE FROM board_mentions_queue RETURNING 1")
		must(people.MergeInto(system, from, into))
		expect(t, "the page", named(must(pages.GetOne(system, both, nil)).Body), "Person "+into.String(), "Person "+into.String())
		expect(t, "the board", named(must(boards.GetOne(system, id, nil)).Body), "Person "+long(into))
		expect(t, "the board's draft", named(draft(id, "body").Document), "Person "+long(into))
		expect(t, "whom the page mentions", query(fmt.Sprintf("SELECT CAST(person AS TEXT) FROM page_mentioned_people WHERE page_id = '%s' AND removed_at IS NULL", long(both))), long(into))
		expect(t, "whom the board mentions", query(fmt.Sprintf("SELECT CAST(person AS TEXT) FROM board_mentioned_people WHERE board_id = '%s' AND removed_at IS NULL", long(id))), long(into))
		expect(t, "whom the merge told", query("SELECT 1 FROM page_mentions_queue UNION ALL SELECT 1 FROM board_mentions_queue"))
	})

	t.Run("a caller who may not write a document's row is refused, and nothing is written", func(t *testing.T) {
		from, into := topic("from"), topic("into")
		id := board(doc(paragraph(link("Topic", from.String()))), nil, nil)
		plain := page(doc(paragraph(link("Topic", from.String()))), nil)
		heard = nil
		if _, err := topics.MergeInto(as(bob), from, into); !errors.Is(err, orm.ErrMergeOutOfReach) {
			t.Fatalf("the merge: %v", err)
		}
		expect(t, "the page", named(must(pages.GetOne(as(alice), plain, nil)).Body), "Topic "+from.String())
		expect(t, "the board", named(must(boards.GetOne(as(alice), id, nil)).Body), "Topic "+from.String())
		expect(t, "editors heard", updates(id))
		must(topics.MergeInto(as(alice), from, into))
	})

	t.Run("a merge that fails leaves documents, drafts and editors as they were", func(t *testing.T) {
		from := topic("from")
		// Refused at Topic's own step, after the documents'.
		into := *must(topics.CreateOne(system, &types.Topic{Title: "under", Parent: &types.Topic{Id: &from}})).Id
		id := board(doc(paragraph(link("Topic", from.String()))), nil, nil)
		plain := page(doc(paragraph(link("Topic", from.String()))), nil)
		heard = nil
		err := db.Transaction(as(alice), func(tx orm.TxInterface) error {
			if _, err := tx.GetTopicRepository().MergeInto(as(alice), from, into); !errors.Is(err, orm.ErrMergeSelfReference) {
				return fmt.Errorf("the merge: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		same := func(what string) {
			t.Helper()
			expect(t, what+": the page", named(must(pages.GetOne(as(alice), plain, nil)).Body), "Topic "+from.String())
			expect(t, what+": the board", named(must(boards.GetOne(as(alice), id, nil)).Body), "Topic "+from.String())
			read := draft(id, "body")
			expect(t, what+": the draft", named(read.Document), "Topic "+from.String())
			if read.DraftSeq != 0 || read.Pending {
				t.Fatalf("%s: the draft is %+v", what, read)
			}
			expect(t, what+": editors heard", updates(id))
			expect(t, what+": references", references("board", id), "Topic "+long(from))
		}
		same("refused")

		// A merge whose transaction rolls back.
		into, gone := topic("into"), errors.New("no")
		if err := db.Transaction(as(alice), func(tx orm.TxInterface) error {
			must(tx.GetTopicRepository().MergeInto(as(alice), from, into))
			return gone
		}); !errors.Is(err, gone) {
			t.Fatal(err)
		}
		same("rolled back")
	})

	t.Run("a deleted page has its documents written, and a deleted board keeps its own", func(t *testing.T) {
		from, into := topic("from"), topic("into")
		id := page(doc(paragraph(link("Topic", from.String()))), nil)
		held := board(doc(paragraph(link("Topic", from.String()))), nil, nil)
		if err := errors.Join(pages.DeleteOne(as(alice), id), boards.DeleteOne(as(alice), held)); err != nil {
			t.Fatal(err)
		}
		counts(t, must(topics.MergeInto(system, from, into)).Repointed, map[string]int{"Page": 1, "BoardReferences": 1})
		must(pages.Restore(system, id, nil))
		must(boards.Restore(system, held, nil))
		expect(t, "the page", named(must(pages.GetOne(as(alice), id, nil)).Body), "Topic "+into.String())
		expect(t, "the board", named(must(boards.GetOne(as(alice), held, nil)).Body), "Topic "+from.String())
	})
}
