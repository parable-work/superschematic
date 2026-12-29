package ormgen

import (
	"os"
	"strings"
	"testing"
)

// TestGeneratedIndexKeysOnBothDatabases generates the ORM module of
// fixture-index-keys-db with its repositories on Postgres and on SQLite, and
// runs one script through each, over the DDL the build writes for it: upserts
// by a key of several parts, one of them an expression; a unique index that
// holds deleted rows; and merges over both. The Postgres half runs on the
// database SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL names, and is skipped
// without it.
func TestGeneratedIndexKeysOnBothDatabases(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	out := runSQLiteModuleTest(t, "fixture-index-keys-db", indexKeysORMTest, "TestIndexKeys")
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestIndexKeys/postgres") {
		t.Fatalf("the script did not run on Postgres:\n%s", out)
	}
}

var indexKeysORMTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-index-keys-db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "modernc.org/sqlite"
)

type indexKeysRepositories struct {
	spaces   SpaceRepositoryInterface
	articles ArticleRepositoryInterface
	requests ImportRequestRepositoryInterface
	runs     ImportRunRepositoryInterface
	keywords KeywordRepositoryInterface
	// requestRows are the tokens in the table with the note of each, and
	// whether its row is deleted.
	requestRows func() map[string]string
}

func TestIndexKeys(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {` + strings.Replace(pageTestSetup, "PREFIX", "index_keys_orm", 1) + `
		indexKeysScript(t, indexKeysRepositories{db.Space, db.Article, db.ImportRequest, db.ImportRun, db.Keyword, func() map[string]string {
			rows, err := pool.Query(ctx, "SELECT token, note || CASE WHEN deleted_at IS NULL THEN '' ELSE ', deleted' END FROM import_request WHERE token LIKE 'merge %'")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			out := map[string]string{}
			for rows.Next() {
				var token, note string
				if err := rows.Scan(&token, &note); err != nil {
					t.Fatal(err)
				}
				out[token] = note
			}
			return out
		}})
	})
	t.Run("sqlite", func(t *testing.T) {
		ctx := context.Background()
		ddl, err := os.ReadFile("testdata/sqlite.sql")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "index_keys.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
			t.Fatal(err)
		}
		db, err := OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		indexKeysScript(t, indexKeysRepositories{db.Space, db.Article, db.ImportRequest, db.ImportRun, db.Keyword, func() map[string]string {
			rows, err := raw.QueryContext(ctx, "SELECT token, note || CASE WHEN deleted_at IS NULL THEN '' ELSE ', deleted' END FROM import_request WHERE token LIKE 'merge %'")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			out := map[string]string{}
			for rows.Next() {
				var token, note string
				if err := rows.Scan(&token, &note); err != nil {
					t.Fatal(err)
				}
				out[token] = note
			}
			return out
		}})
	})
}

func indexKeysScript(t *testing.T, db indexKeysRepositories) {
	user, err := types.ParseIdentityUUID(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithUserID(context.Background(), user)
	space := func(name string) types.Space {
		t.Helper()
		row, err := db.spaces.CreateOne(ctx, &types.Space{Name: name})
		if err != nil {
			t.Fatalf("create a space: %v", err)
		}
		return *row
	}
	taken := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && pgErr.Code == "23505"
	}
	views := func(n float64) *ArticleUpdate { return &ArticleUpdate{Views: &n} }
	here, there := space("here"), space("there")

	// An upsert by a field and an expression.
	first, err := db.articles.UpsertOneResult(ctx, &types.Article{Space: here, Title: "Start", Views: 1}, ArticleUniqueBySpaceTitle, views(1), nil)
	if err != nil || first.Status != UpsertInserted {
		t.Fatalf("the first article: %+v, %v", first, err)
	}
	other, err := db.articles.UpsertOneResult(ctx, &types.Article{Space: there, Title: "START", Views: 5}, ArticleUniqueBySpaceTitle, views(5), nil)
	if err != nil || other.Status != UpsertInserted {
		t.Fatalf("the same title in another space: %+v, %v", other, err)
	}
	again, err := db.articles.UpsertOneResult(ctx, &types.Article{Space: here, Title: "sTART"}, ArticleUniqueBySpaceTitle, views(2), nil)
	if err != nil || again.Status != UpsertUpdated || *again.Row.Id != *first.Row.Id || again.Row.Title != "Start" || again.Row.Views != 2 {
		t.Fatalf("another case of the title: %+v, %v", again.Row, err)
	}
	kept, err := db.articles.UpsertOneResult(ctx, &types.Article{Space: here, Title: "START"}, ArticleUniqueBySpaceTitle, nil, nil)
	if err != nil || kept.Status != UpsertUnchanged || *kept.Row.Id != *first.Row.Id || kept.Row.Title != "Start" || kept.Row.Views != 2 {
		t.Fatalf("an upsert that sets nothing: %+v, %v", kept.Row, err)
	}
	many, err := db.articles.UpsertMany(ctx, []*types.Article{
		{Space: there, Title: "start", Views: 5},
		{Space: here, Title: "START", Views: 8},
		{Space: here, Title: "a, \"b\"", Views: 3},
	}, ArticleUniqueBySpaceTitle, ArticleFields{Views: true}, &UpsertOptions{OnlyIfChanged: true})
	if err != nil {
		t.Fatalf("UpsertMany: %v", err)
	}
	if many[0].Status != UpsertUnchanged || *many[0].Row.Id != *other.Row.Id ||
		many[1].Status != UpsertUpdated || *many[1].Row.Id != *first.Row.Id || many[1].Row.Views != 8 ||
		many[2].Status != UpsertInserted || many[2].Row.Title != "a, \"b\"" {
		t.Fatalf("UpsertMany matched %+v, %+v, %+v", many[0], many[1], many[2])
	}
	if _, err := db.articles.UpsertMany(ctx, []*types.Article{{Space: here, Title: "Twice"}, {Space: here, Title: "TWICE"}}, ArticleUniqueBySpaceTitle, ArticleFields{Views: true}, nil); err == nil {
		t.Fatal("two inputs of one key are written")
	}

	// Two expressions over one field, and one over none.
	weight := func(n float64) *KeywordUpdate { return &KeywordUpdate{Weight: &n} }
	word, err := db.keywords.UpsertOneResult(ctx, &types.Keyword{Word: "Graph", Kind: "topic", Weight: 1}, KeywordUniqueByWordKind, weight(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	words, err := db.keywords.UpsertMany(ctx, []*types.Keyword{{Word: "GRAPH", Kind: "topic", Weight: 7}, {Word: "graph", Kind: "person", Weight: 8}}, KeywordUniqueByWordKind, KeywordFields{Weight: true}, nil)
	if err != nil || words[0].Status != UpsertUpdated || *words[0].Row.Id != *word.Row.Id || words[0].Row.Weight != 7 || words[1].Status != UpsertInserted {
		t.Fatalf("the keywords: %+v, %v", words, err)
	}
	write := "write"
	run, err := db.runs.UpsertOneResult(ctx, &types.ImportRun{Space: here, Open: true, Step: "read"}, ImportRunUniqueBySpace, &ImportRunUpdate{Step: &write}, nil)
	if err != nil || run.Status != UpsertInserted {
		t.Fatalf("the first run: %+v, %v", run, err)
	}
	next, err := db.runs.UpsertOneResult(ctx, &types.ImportRun{Space: here, Open: true, Step: "read"}, ImportRunUniqueBySpace, &ImportRunUpdate{Step: &write}, nil)
	if err != nil || next.Status != UpsertUpdated || *next.Row.Id != *run.Row.Id || next.Row.Step != "write" {
		t.Fatalf("the run that is open: %+v, %v", next.Row, err)
	}
	if _, err := db.runs.CreateOne(ctx, &types.ImportRun{Space: here, Open: true}); !taken(err) {
		t.Fatalf("a second open run: %v", err)
	}

	// A unique index that holds deleted rows.
	note := func(text string) *ImportRequestUpdate { return &ImportRequestUpdate{Note: &text} }
	request, err := db.requests.CreateOne(ctx, &types.ImportRequest{Space: here, Token: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.requests.DeleteOne(ctx, *request.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.requests.CreateOne(ctx, &types.ImportRequest{Space: here, Token: "t1"}); !taken(err) {
		t.Fatalf("a create with a deleted row's token: %v", err)
	}
	if _, err := db.requests.UpsertOne(ctx, &types.ImportRequest{Space: here, Token: "t1"}, ImportRequestUniqueBySpaceToken, note("second")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an upsert that meets a deleted row: %v", err)
	}
	if _, err := db.requests.UpsertMany(ctx, []*types.ImportRequest{{Space: here, Token: "t1"}}, ImportRequestUniqueBySpaceToken, ImportRequestFields{Note: true}, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an UpsertMany that meets a deleted row: %v", err)
	}
	back, err := db.requests.Restore(ctx, *request.Id, nil)
	if err != nil || back.Token != "t1" || back.Note != "" || back.DeletedAt != nil {
		t.Fatalf("the restored request: %+v, %v", back, err)
	}

	// A merge removes no live row for a deleted one.
	from, into := space("from"), space("into")
	for _, tc := range []struct {
		token          string
		fromGone, gone bool
	}{{"merge both live", false, false}, {"merge into deleted", false, true}, {"merge from deleted", true, false}, {"merge both deleted", true, true}} {
		for _, side := range []struct {
			space types.Space
			gone  bool
		}{{from, tc.fromGone}, {into, tc.gone}} {
			row, err := db.requests.CreateOne(ctx, &types.ImportRequest{Space: side.space, Token: tc.token, Note: side.space.Name})
			if err != nil {
				t.Fatal(err)
			}
			if side.gone {
				if err := db.requests.DeleteOne(ctx, *row.Id); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, article := range []*types.Article{{Space: from, Title: "Welcome"}, {Space: from, Title: "Only here"}, {Space: into, Title: "WELCOME"}} {
		if _, err := db.articles.CreateOne(ctx, article); err != nil {
			t.Fatal(err)
		}
	}
	for _, run := range []*types.ImportRun{{Space: from, Open: true}, {Space: from}, {Space: into, Open: true}} {
		if _, err := db.runs.CreateOne(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	merged, err := db.spaces.MergeInto(ctx, *from.Id, *into.Id)
	if err != nil {
		t.Fatalf("the merge: %v", err)
	}
	if want := map[string]int{"ImportRequest": 4, "Article": 1, "ImportRun": 1}; !reflect.DeepEqual(merged.Deleted, want) {
		t.Errorf("the merge deleted %v, want %v", merged.Deleted, want)
	}
	if want := map[string]int{"ImportRequest": 1, "Article": 1, "ImportRun": 1}; !reflect.DeepEqual(merged.Repointed, want) {
		t.Errorf("the merge repointed %v, want %v", merged.Repointed, want)
	}
	if got, want := db.requestRows(), map[string]string{
		"merge both live": "into", "merge into deleted": "from", "merge from deleted": "into", "merge both deleted": "into, deleted",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("after the merge the requests are %v, want %v", got, want)
	}
}
`
