package sqlgen

import (
	"slices"
	"strings"
	"testing"
)

func TestSearchTextFTS(t *testing.T) {
	up, down := SearchTextFTS("product", sqliteQuote)
	if len(up) != 9 || len(down) != 4 {
		t.Fatalf("SearchTextFTS returned %d up and %d down statements, want 9 and 4", len(up), len(down))
	}
	if !slices.Equal(up[:4], down) {
		t.Errorf("up does not begin with down:\nup:   %q\ndown: %q", up[:4], down)
	}
	for _, want := range []string{
		`DROP TRIGGER IF EXISTS "product_search_fts_delete"`,
		`DROP TRIGGER IF EXISTS "product_search_fts_update"`,
		`DROP TRIGGER IF EXISTS "product_search_fts_insert"`,
		`DROP TABLE IF EXISTS "product_search_fts"`,
		`CREATE VIRTUAL TABLE "product_search_fts" USING fts5(search_text, content='product', content_rowid='rowid', tokenize='trigram')`,
		`CREATE TRIGGER "product_search_fts_insert" AFTER INSERT ON "product" FOR EACH ROW`,
		`INSERT INTO "product_search_fts" (rowid, search_text) VALUES (NEW.rowid, NEW."search_text");`,
		`CREATE TRIGGER "product_search_fts_update" AFTER UPDATE ON "product" FOR EACH ROW`,
		`WHEN OLD."search_text" IS NOT NEW."search_text" OR OLD.rowid IS NOT NEW.rowid`,
		`INSERT INTO "product_search_fts" ("product_search_fts", rowid, search_text) VALUES ('delete', OLD.rowid, OLD."search_text");`,
		`CREATE TRIGGER "product_search_fts_delete" AFTER DELETE ON "product" FOR EACH ROW`,
		`INSERT INTO "product_search_fts" ("product_search_fts") VALUES ('rebuild')`,
	} {
		if !strings.Contains(strings.Join(up, "\n"), want) {
			t.Errorf("SearchTextFTS lacks %s:\n%s", want, strings.Join(up, "\n"))
		}
	}
	if up[8] != `INSERT INTO "product_search_fts" ("product_search_fts") VALUES ('rebuild')` {
		t.Errorf("last statement = %q", up[8])
	}
}
