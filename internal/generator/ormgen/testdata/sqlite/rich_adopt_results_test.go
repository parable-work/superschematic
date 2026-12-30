// A Markdown column that becomes a RichText field (#1348), through
// fixture-adopt-doc-db's Go repositories: the rich text guide's "From a
// Markdown column". TestAdoptDocInTheGoRepositories writes this file into
// the generated ORM module and runs the cases over a SQLite file, and with
// the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL there too.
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

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/ir/richtext"
	"github.com/parable-work/superschematic/runtime/rules/go"

	orm "example.com/schemas/orm/fixture-adopt-doc-db"
	types "example.com/schemas/types/go/fixture-adopt-doc-db"
	_ "modernc.org/sqlite"
)

const plan = `# Plan

Read [the brief](https://example.com/brief) and [the notes](/notes) *first*.

1. Agree the date
   - with the team
   - with the venue
2. Send it

- [x] Book the room
- [ ] Order lunch

<Badge label="draft" />
`

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func ptr[T any](value T) *T { return &value }

func openSQLite(t *testing.T) orm.DatabaseInterface {
	ctx := context.Background()
	raw := must(sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "adopt.sqlite"))))
	must(raw.ExecContext(ctx, string(must(os.ReadFile("testdata/sqlite.sql")))))
	db := must(orm.OpenSQLite(ctx, raw))
	t.Cleanup(db.Close)
	return db
}

func openPostgres(t *testing.T) orm.DatabaseInterface {
	ctx := context.Background()
	target := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	admin := must(pgxpool.New(ctx, target))
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("adopt_doc_go_%d", time.Now().UnixNano())
	must(admin.Exec(ctx, "CREATE SCHEMA "+schema))
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg := must(pgxpool.ParseConfig(target))
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool := must(pgxpool.NewWithConfig(ctx, cfg))
	t.Cleanup(pool.Close)
	must(pool.Exec(ctx, string(must(os.ReadFile("testdata/create.sql")))))
	return must(orm.ConnectWithPool(pool))
}

// fillBodies is the rich text guide's snippet: the rows whose document the
// field refuses come back, each with why.
func fillBodies(ctx context.Context, db orm.DatabaseInterface) (map[types.IdentityUUID]error, error) {
	refused := map[types.IdentityUUID]error{}
	yes, no := true, false
	waiting := orm.MemoFilter{Body: &orm.StringFilter{IsNull: &yes}, Notes: &orm.StringFilter{IsNull: &no}}
	options := &orm.MemoPageOptions{Fields: orm.MemoFields{Id: true, Notes: true}, Limit: 2}
	for {
		page, err := db.GetMemoRepository().FindPage(ctx, &waiting, options)
		if err != nil {
			return refused, err
		}
		for _, memo := range page.Rows {
			body, err := rules.DocumentFromMarkdown(string(*memo.Notes), types.MemoBodyRichText.Schema())
			if err != nil {
				return refused, err
			}
			// A row somebody has written since keeps its document.
			row := waiting
			row.Id = &orm.UUIDFilter{Eq: memo.Id}
			_, err = db.GetMemoRepository().UpdateMany(ctx, &row, &orm.MemoUpdate{Body: (*types.RichText)(&body)})
			var refusal *richtext.Error
			if errors.As(err, &refusal) {
				refused[*memo.Id] = refusal
			} else if err != nil {
				return refused, err
			}
		}
		if page.Next == nil {
			return refused, nil
		}
		options.After = page.Next
	}
}

func TestAdoptDocOnSQLite(t *testing.T) {
	databases := map[string]func(*testing.T) orm.DatabaseInterface{"sqlite": openSQLite}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" {
		databases["postgres"] = openPostgres
	}
	for dialect, open := range databases {
		t.Run(dialect, func(t *testing.T) {
			db := open(t)
			t.Run("a Markdown column fills the document beside it, in batches", func(t *testing.T) { fillsInBatches(t, db) })
			t.Run("a row whose document the field refuses is left, and the rest are filled", func(t *testing.T) { leavesTheRefused(t, db) })
			t.Run("a draft that waits starts again from what is written", func(t *testing.T) { startsAgain(t, db) })
			t.Run("a draft committed first is what the document is filled from", func(t *testing.T) { commitsFirst(t, db) })
		})
	}
}

func createMemo(ctx context.Context, db orm.DatabaseInterface, notes *string, body *types.RichText) types.IdentityUUID {
	memo := &types.Memo{Title: "memo", Body: body}
	if notes != nil {
		memo.Notes = ptr(types.TextMarkdown(*notes))
	}
	return *must(db.GetMemoRepository().CreateOne(ctx, memo)).Id
}

func bodyOf(ctx context.Context, db orm.DatabaseInterface, id types.IdentityUUID) types.RichText {
	memo := must(db.GetMemoRepository().GetOne(ctx, id, &orm.MemoGetOptions{Fields: orm.MemoFields{Body: true}}))
	if memo.Body == nil {
		return nil
	}
	return *memo.Body
}

func fillsInBatches(t *testing.T, db orm.DatabaseInterface) {
	ctx := context.Background()
	texts := []string{plan, "One line.", "", "12", "<div>kept as text</div>", "a\n\n---\n\n```js\nlet a = 1;\n```\n"}
	var ids []types.IdentityUUID
	for _, text := range texts {
		ids = append(ids, createMemo(ctx, db, &text, nil))
	}
	bare := createMemo(ctx, db, nil, nil)
	written := createMemo(ctx, db, ptr("old"), ptr(types.RichText(`{"type":"doc","content":[{"type":"paragraph"}]}`)))

	if refused, err := fillBodies(ctx, db); err != nil || len(refused) != 0 {
		t.Fatalf("the fill refused %v: %v", refused, err)
	}
	for i, id := range ids {
		body := bodyOf(ctx, db, id)
		if err := types.MemoBodyRichText.Refuse(body); err != nil || body == nil {
			t.Fatalf("%q is filled with %s: %v", texts[i], body, err)
		}
		text := must(rules.DocumentToMarkdown(body, types.MemoBodyRichText.Schema(), rules.DocumentMarkdownOptions{}))
		if again := must(rules.DocumentFromMarkdown(text, types.MemoBodyRichText.Schema())); !sameJSON(body, again) {
			t.Errorf("%q is %s, and its text reads as %s", texts[i], body, again)
		}
	}
	body := bodyOf(ctx, db, ids[0])
	if text := must(rules.DocumentToMarkdown(body, types.MemoBodyRichText.Schema(), rules.DocumentMarkdownOptions{})); text != plan {
		t.Errorf("the plan reads back as %q", text)
	}
	var kinds []string
	for _, block := range must(body.Decode()).Content {
		kinds = append(kinds, block.Type)
	}
	if want := []string{"heading", "paragraph", "orderedList", "taskList", "Badge"}; !reflect.DeepEqual(kinds, want) {
		t.Errorf("the plan's blocks are %q, want %q", kinds, want)
	}
	// No text is no document, and what somebody wrote stays.
	if body := bodyOf(ctx, db, bare); body != nil {
		t.Errorf("a memo with no notes has the body %s", body)
	}
	if body := bodyOf(ctx, db, written); !sameJSON(body, []byte(`{"type":"doc","content":[{"type":"paragraph"}]}`)) {
		t.Errorf("a memo with a body now has %s", body)
	}
}

func leavesTheRefused(t *testing.T, db orm.DatabaseInterface) {
	ctx := context.Background()
	before := createMemo(ctx, db, ptr("before"), nil)
	// The badge has no label, which it must have.
	bad := createMemo(ctx, db, ptr("x\n\n<Badge />"), nil)
	later := createMemo(ctx, db, ptr("later"), nil)
	refused, err := fillBodies(ctx, db)
	if err != nil || len(refused) != 1 || refused[bad] == nil || !strings.Contains(refused[bad].Error(), "/content/1/attrs/label: bad_attr") {
		t.Fatalf("the fill refused %v: %v", refused, err)
	}
	if body := bodyOf(ctx, db, bad); body != nil {
		t.Errorf("the refused memo has the body %s", body)
	}
	for _, id := range []types.IdentityUUID{before, later} {
		if bodyOf(ctx, db, id) == nil {
			t.Errorf("%s is not filled", id)
		}
	}
	// Mended, it is filled by the next run.
	must(db.GetMemoRepository().UpdateOne(ctx, bad, &orm.MemoUpdate{Notes: ptr(types.TextMarkdown("x\n\n<Badge label=\"mended\" />"))}))
	if refused, err := fillBodies(ctx, db); err != nil || len(refused) != 0 || bodyOf(ctx, db, bad) == nil {
		t.Errorf("the mended memo: refused %v, %v", refused, err)
	}
}

func asEditor() context.Context {
	return orm.WithBehaviorCaller(context.Background(), rules.Caller{Subject: "00000000-0000-4000-8000-0000000000a1"})
}

// fillShared is the guide's snippet for a table whose editors hold drafts,
// one row of it.
func fillShared(ctx context.Context, db orm.DatabaseInterface, id types.IdentityUUID) error {
	if _, err := db.GetSharedMemoRepository().Collaborative().Commit(ctx, id, orm.SharedMemoCollaborativeCommitParams{}); err != nil {
		return err
	}
	memo, err := db.GetSharedMemoRepository().GetOne(ctx, id, &orm.SharedMemoGetOptions{Fields: orm.SharedMemoFields{Notes: true, Body: true, Version: true}})
	if err != nil || memo.Body != nil || memo.Notes == nil {
		return err
	}
	body, err := rules.DocumentFromMarkdown(string(*memo.Notes), types.SharedMemoBodyRichText.Schema())
	if err != nil {
		return err
	}
	_, err = db.GetSharedMemoRepository().UpdateOneIfVersion(ctx, id, memo.Version, &orm.SharedMemoUpdate{Body: (*types.RichText)(&body)})
	return err
}

// drafted is a row somebody has typed in, in the text and, with begun, in
// the document, and nobody has committed.
func drafted(t *testing.T, db orm.DatabaseInterface, begun bool) types.IdentityUUID {
	t.Helper()
	ctx := asEditor()
	create := func(notes types.TextMarkdown) types.IdentityUUID {
		return *must(db.GetSharedMemoRepository().CreateOne(ctx, &orm.SharedMemoCreate{Title: "drafted", Notes: &notes})).Id
	}
	id := create("Saved.")
	other := must(db.GetSharedMemoRepository().Collaborative().ReadDraft(ctx, create("Typed."), orm.SharedMemoCollaborativeReadDraftParams{}))
	must(db.GetSharedMemoRepository().Collaborative().ApplyUpdate(ctx, id, orm.SharedMemoCollaborativeApplyUpdateParams{Update: *other.Snapshot}))
	if begun {
		typed(ctx, db, id, "Begun.")
	}
	if got := draft(ctx, db, id); !got.pending {
		t.Fatalf("the draft is %+v, and nothing waits in it", got)
	}
	return id
}

func typed(ctx context.Context, db orm.DatabaseInterface, id types.IdentityUUID, text string) {
	must(db.GetSharedMemoRepository().Collaborative().EditDocument(ctx, id, orm.SharedMemoCollaborativeEditDocumentParams{
		Field: "body", Format: ptr("markdown"),
		Edits: []orm.SharedMemoCollaborativeEditDocumentParamsEditsItem{{Insert: must(json.Marshal(text)), At: ptr("end")}},
	}))
}

type held struct {
	pending     bool
	notes, body string
}

func draft(ctx context.Context, db orm.DatabaseInterface, id types.IdentityUUID) held {
	read := must(db.GetSharedMemoRepository().Collaborative().ReadDraft(ctx, id, orm.SharedMemoCollaborativeReadDraftParams{}))
	var values struct {
		Notes string          `json:"notes"`
		Body  json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(must(json.Marshal(read.Values)), &values); err != nil {
		panic(err)
	}
	got := held{pending: read.Pending, notes: values.Notes}
	if len(values.Body) > 0 && string(values.Body) != "null" {
		got.body = must(rules.DocumentToMarkdown(values.Body, types.SharedMemoBodyRichText.Schema(), rules.DocumentMarkdownOptions{}))
	}
	return got
}

func startsAgain(t *testing.T, db orm.DatabaseInterface) {
	ctx := asEditor()
	id := drafted(t, db, true)
	body := must(rules.DocumentFromMarkdown("Saved.", types.SharedMemoBodyRichText.Schema()))
	must(db.GetSharedMemoRepository().UpdateOne(ctx, id, &orm.SharedMemoUpdate{Body: (*types.RichText)(&body)}))
	// What was typed in either field and not committed is gone.
	if got, want := draft(ctx, db, id), (held{notes: "Saved.", body: "Saved.\n"}); got != want {
		t.Errorf("the draft is %+v, want %+v", got, want)
	}
}

func commitsFirst(t *testing.T, db orm.DatabaseInterface) {
	ctx := asEditor()
	for _, begun := range []bool{false, true} {
		id := drafted(t, db, begun)
		if err := fillShared(ctx, db, id); err != nil {
			t.Fatal(err)
		}
		got := draft(ctx, db, id)
		// The two texts were typed at one time, so either may come first.
		if got.notes != "Saved.Typed." && got.notes != "Typed.Saved." {
			t.Errorf("the notes are %q", got.notes)
		}
		want := held{notes: got.notes, body: got.notes + "\n"}
		if begun {
			// A document somebody has begun is theirs.
			want.body = "Begun.\n"
		}
		if got != want {
			t.Errorf("the draft is %+v, want %+v", got, want)
		}
	}
	// A row with no draft is filled too, and is edited from what was written.
	id := *must(db.GetSharedMemoRepository().CreateOne(ctx, &orm.SharedMemoCreate{Title: "shared", Notes: ptr(types.TextMarkdown(plan))})).Id
	if err := fillShared(ctx, db, id); err != nil {
		t.Fatal(err)
	}
	typed(ctx, db, id, "More.")
	if got, want := draft(ctx, db, id), (held{pending: true, notes: plan, body: plan + "\nMore.\n"}); got != want {
		t.Errorf("the draft is %+v, want %+v", got, want)
	}
}

func sameJSON(a, b []byte) bool {
	var left, right any
	return json.Unmarshal(a, &left) == nil && json.Unmarshal(b, &right) == nil && reflect.DeepEqual(left, right)
}
