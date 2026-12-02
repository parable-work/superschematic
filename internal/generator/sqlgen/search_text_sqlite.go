package sqlgen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// SearchTextFTSTokenizer is the FTS5 tokenizer for a @searchField table's
// search_text virtual table on SQLite (D62, #642): 3-character substrings,
// case-insensitive, serving substring search in place of Postgres's pg_trgm
// GIN index for terms of 3 or more Unicode code points.
const SearchTextFTSTokenizer = "trigram"

// SearchTextFTS is a @searchField table's FTS5 trigram virtual table and
// sync triggers on SQLite (D62, #642), in the order create.sql runs them,
// and the down that drops them. quote quotes an identifier as the SQLite
// dialect does; table is the table's unquoted SQL name.
//
// The update trigger fires AFTER UPDATE ON <table> guarded by
// WHEN OLD."search_text" IS NOT NEW."search_text" OR OLD.rowid IS NOT NEW.rowid
// rather than AFTER UPDATE OF "search_text": search_text is a VIRTUAL
// generated column, so SQLite does not fire UPDATE OF "search_text" when an
// underlying column in its expression changes.
//
// The up drops any existing triggers and virtual table first and ends with
// an FTS5 'rebuild' command so it can run safely on fresh tables, existing
// tables that gain @searchField, search_text regenerations, and after a
// copyTable rebuild.
func SearchTextFTS(table string, quote func(string) string) (up, down []string) {
	ftsName := sqlutil.SearchTextFTSTable(table)
	tbl := quote(table)
	fts := quote(ftsName)
	col := quote(SearchTextColumn)
	name := func(event string) string { return quote(ftsName + "_" + event) }
	down = []string{
		"DROP TRIGGER IF EXISTS " + name("delete"),
		"DROP TRIGGER IF EXISTS " + name("update"),
		"DROP TRIGGER IF EXISTS " + name("insert"),
		"DROP TABLE IF EXISTS " + fts,
	}
	up = append(append([]string(nil), down...),
		fmt.Sprintf("CREATE VIRTUAL TABLE %s USING fts5(%s, content=%s, content_rowid='rowid', tokenize=%s)",
			fts, SearchTextColumn, sqlutil.QuoteLiteral(table), sqlutil.QuoteLiteral(SearchTextFTSTokenizer)),
		fmt.Sprintf("CREATE TRIGGER %s AFTER INSERT ON %s FOR EACH ROW\nBEGIN\n  -- Keep the search_text FTS5 trigram index in sync (D62).\n  INSERT INTO %s (rowid, %s) VALUES (NEW.rowid, NEW.%s);\nEND",
			name("insert"), tbl, fts, SearchTextColumn, col),
		fmt.Sprintf("CREATE TRIGGER %s AFTER UPDATE ON %s FOR EACH ROW\nWHEN OLD.%s IS NOT NEW.%s OR OLD.rowid IS NOT NEW.rowid\nBEGIN\n  -- Keep the search_text FTS5 trigram index in sync (D62).\n  INSERT INTO %s (%s, rowid, %s) VALUES ('delete', OLD.rowid, OLD.%s);\n  INSERT INTO %s (rowid, %s) VALUES (NEW.rowid, NEW.%s);\nEND",
			name("update"), tbl, col, col, fts, fts, SearchTextColumn, col, fts, SearchTextColumn, col),
		fmt.Sprintf("CREATE TRIGGER %s AFTER DELETE ON %s FOR EACH ROW\nBEGIN\n  -- Keep the search_text FTS5 trigram index in sync (D62).\n  INSERT INTO %s (%s, rowid, %s) VALUES ('delete', OLD.rowid, OLD.%s);\nEND",
			name("delete"), tbl, fts, fts, SearchTextColumn, col),
		fmt.Sprintf("INSERT INTO %s (%s) VALUES ('rebuild')", fts, fts),
	)
	return up, down
}
