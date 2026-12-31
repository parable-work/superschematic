package pgcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// indexEntry is an index over columns of the types given, and the length of
// its longest entry as the build works it out.
type indexEntry struct {
	Name    string
	Columns []struct {
		Type     string
		Longest  int
		Nullable bool
	}
	Keys  int
	Bytes int
}

// TestIndexEntriesOnPostgres holds the build's length of an index's longest
// entry to the entries Postgres writes: it fills each index with a row of the
// longest values and one without each value that may be absent, and compares
// the longest entry on the index's page. An index whose entries may be too
// long refuses that row.
func TestIndexEntriesOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn := scratchDatabase(t, ctx, "superschematic_index_entries")
	if _, err := conn.Exec(ctx, "CREATE EXTENSION pageinspect"); err != nil {
		t.Skipf("this Postgres has no pageinspect: %v", err)
	}
	var entries []indexEntry
	if err := json.Unmarshal([]byte(env(t, "PGCHECK_INDEX_ENTRIES")), &entries); err != nil {
		t.Fatal(err)
	}
	// Characters of four bytes in no order, which Postgres cannot shorten.
	random := rand.New(rand.NewPCG(1, 2))
	text := func(characters int) string {
		var b strings.Builder
		for range characters {
			b.WriteRune(rune(0x10000 + random.IntN(0x8000)))
		}
		return b.String()
	}
	fixed := map[string]string{
		"UUID": "gen_random_uuid()", "TIMESTAMPTZ": "now()", "BOOLEAN": "true", "BIGINT": "9223372036854775807", "INTEGER": "7", "DATE": "current_date",
		"DOUBLE PRECISION": "0.1", "NUMERIC(20,8)": "123456789012.12345678", "INET": "'2001:db8:1234:5678:9abc:def0:1234:5678/64'", "INTERVAL": "interval '1 day'",
	}
	for _, entry := range entries {
		t.Run(entry.Name, func(t *testing.T) {
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			var columns, names, values []string
			var args []any
			for i, column := range entry.Columns {
				name := fmt.Sprintf("c%d", i)
				names = append(names, name)
				columns = append(columns, name+" "+column.Type)
				if value, ok := fixed[column.Type]; ok {
					values = append(values, value)
				} else {
					args = append(args, text(column.Longest))
					values = append(values, fmt.Sprintf("$%d", len(args)))
				}
			}
			include := ""
			if len(names) > entry.Keys {
				include = " INCLUDE (" + strings.Join(names[entry.Keys:], ", ") + ")"
			}
			for _, statement := range []string{
				"CREATE TABLE entries (" + strings.Join(columns, ", ") + ")",
				"CREATE INDEX entries_index ON entries (" + strings.Join(names[:entry.Keys], ", ") + ")" + include,
			} {
				if _, err := tx.Exec(ctx, statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			_, err = tx.Exec(ctx, "INSERT INTO entries VALUES ("+strings.Join(values, ", ")+")", args...)
			var refused *pgconn.PgError
			if entry.Bytes > 2704 {
				if !errors.As(err, &refused) || refused.Code != "54000" || !strings.Contains(refused.Message, fmt.Sprintf("index row size %d exceeds", entry.Bytes)) {
					t.Fatalf("an entry of %d bytes: %v", entry.Bytes, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for i, column := range entry.Columns {
				if column.Nullable {
					without := slices.Clone(names)
					without[i] = "NULL::" + column.Type
					if _, err := tx.Exec(ctx, "INSERT INTO entries SELECT "+strings.Join(without, ", ")+" FROM entries LIMIT 1"); err != nil {
						t.Fatal(err)
					}
				}
			}
			var longest int
			if err := tx.QueryRow(ctx, "SELECT max(itemlen) FROM bt_page_items('entries_index', 1)").Scan(&longest); err != nil {
				t.Fatal(err)
			}
			if longest != entry.Bytes {
				t.Errorf("the longest entry has %d bytes, and the build says %d", longest, entry.Bytes)
			}
		})
	}
}

// TestExpressionWordsOnPostgres writes to PGCHECK_WORDS_OUT each of Postgres's
// keywords, and whether it reads one as something else where a column's name
// stands without quotes.
func TestExpressionWordsOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn := scratchDatabase(t, ctx, "superschematic_words")
	rows, err := conn.Query(ctx, "SELECT word, catcode IN ('R', 'T') FROM pg_get_keywords()")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	words := map[string]bool{}
	for rows.Next() {
		var word string
		var reserved bool
		if err := rows.Scan(&word, &reserved); err != nil {
			t.Fatal(err)
		}
		words[word] = reserved
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(words)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env(t, "PGCHECK_WORDS_OUT"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestIndexKeysOnPostgres applies the create.sql of fixture-index-keys-db and
// fixture-index-include-db, and asks Postgres's planner for the first page of
// each list as the generated repositories write it: it reads as many entries
// as it answers, in the index's order, and a list of included values from the
// index alone.
func TestIndexKeysOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn := scratchDatabase(t, ctx, "superschematic_index_keys")
	execScript(t, ctx, conn, "keys.sql", readSQL(t, "keys.sql"))
	mustExec(t, ctx, conn, `INSERT INTO space (name) SELECT 'space ' || i FROM generate_series(1, 20) i`)
	mustExec(t, ctx, conn, `INSERT INTO article (space_id, title, edited_at) SELECT s.id, 'Title ' || i, CASE WHEN i % 5 > 0 THEN now() - i * interval '1 minute' END FROM space s, generate_series(1, 500) i`)
	mustExec(t, ctx, conn, `ANALYZE`)
	plan := func(query string) string {
		t.Helper()
		rows, err := conn.Query(ctx, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF) "+query)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	list := plan(`SELECT * FROM article WHERE space_id = (SELECT id FROM space WHERE name = 'space 3') ORDER BY edited_at DESC NULLS LAST, id DESC LIMIT 20`)
	if !strings.Contains(list, "Index Scan using idx_article_space_edited_at_desc_id_desc on article (actual rows=20 ") || strings.Contains(list, "Sort") {
		t.Errorf("the first page of a space's list:\n%s", list)
	}
	held := plan(`SELECT * FROM article WHERE (space_id, (lower(title))) = (SELECT space_id, (lower(title)) FROM (SELECT id, 'TITLE 9' FROM space WHERE name = 'space 3') AS article (space_id, title)) AND (deleted_at IS NULL)`)
	if !strings.Contains(held, "uq_article_space_title") {
		t.Errorf("the read of the row that holds a key:\n%s", held)
	}

	conn = scratchDatabase(t, ctx, "superschematic_index_include")
	execScript(t, ctx, conn, "include.sql", readSQL(t, "include.sql"))
	mustExec(t, ctx, conn, `INSERT INTO article (author, slug, title, state, body, edited_at) SELECT gen_random_uuid(), 'a' || i, 'Title ' || i, 'draft', repeat('x', 500), now() - i * interval '1 minute' FROM generate_series(1, 2000) i`)
	mustExec(t, ctx, conn, `UPDATE article SET author = '00000000-0000-0000-0000-000000000001' WHERE slug LIKE '%1'`)
	mustExec(t, ctx, conn, `VACUUM ANALYZE article`)
	names := plan(`SELECT title, state FROM article WHERE author = '00000000-0000-0000-0000-000000000001' ORDER BY edited_at DESC NULLS LAST LIMIT 20`)
	if !strings.Contains(names, "Index Only Scan using idx_article_author_list on article") {
		t.Errorf("a list of included values:\n%s", names)
	}
	start := plan(`SELECT slug FROM article WHERE author = '00000000-0000-0000-0000-000000000001' AND lower(title) LIKE 'title 19%'`)
	if !strings.Contains(start, "idx_article_author_title") || !strings.Contains(start, "~>=~") {
		t.Errorf("a search by the start of a title:\n%s", start)
	}
}
