package sqlmigrate

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestSQLiteSearchTextFTSLifecycle verifies that @searchField tables emit
// <table_name>_search_fts trigram virtual tables, sync triggers, and rebuild
// backfill statements across creation, adding @searchField to an existing
// table, dropping @searchField, and rebuilding related vs. unrelated tables
// (D62, #642).
func TestSQLiteSearchTextFTSLifecycle(t *testing.T) {
	shop := func(change func(*ir.Schema)) *Model {
		t.Helper()
		s := planCase{}.load(t, andThen(change, sqliteShop))
		return sqliteModel(t, "shop-db", s)
	}

	base := shop(nil)
	var productFTS *RawSQL
	for _, p := range base.RawSQL {
		if p.ID == "product_search_fts" {
			productFTS = p
		}
	}
	if productFTS == nil {
		t.Fatalf("shop-db SQLite model lacks product_search_fts in RawSQL: %+v", base.RawSQL)
	}
	joined := strings.Join(productFTS.Statements, "\n")
	for _, want := range []string{
		`CREATE VIRTUAL TABLE "product_search_fts" USING fts5(search_text, content='product', content_rowid='rowid', tokenize='trigram')`,
		`CREATE TRIGGER "product_search_fts_insert" AFTER INSERT ON "product" FOR EACH ROW`,
		`CREATE TRIGGER "product_search_fts_update" AFTER UPDATE ON "product" FOR EACH ROW`,
		`WHEN OLD."search_text" IS NOT NEW."search_text" OR OLD.rowid IS NOT NEW.rowid`,
		`CREATE TRIGGER "product_search_fts_delete" AFTER DELETE ON "product" FOR EACH ROW`,
		`INSERT INTO "product_search_fts" ("product_search_fts") VALUES ('rebuild')`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("product_search_fts lacks %s:\n%s", want, joined)
		}
	}
	if len(productFTS.Reads) != 1 || productFTS.Reads[0].Table != "product" || productFTS.Reads[0].Column != "search_text" {
		t.Errorf("product_search_fts Reads = %+v, want [product.search_text]", productFTS.Reads)
	}

	// Adding @searchField to an existing table adds search_text and then runs
	// customer_search_fts (including rebuild backfill) without triggering a
	// destructive safety block.
	added := shop(func(s *ir.Schema) {
		fieldNamed(s, "Customer", "name").SearchField = true
	})
	addPlan, err := Diff(base, added, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(addPlan.Steps) != 2 || addPlan.Steps[0].Op != "addColumn" || addPlan.Steps[1].Op != "runRawSQL" || addPlan.Steps[1].Subject != "rawSql/customer_search_fts" {
		t.Fatalf("add-search-field steps = %+v", addPlan.Steps)
	}
	if !strings.Contains(strings.Join(addPlan.Steps[1].Statements, "\n"), `INSERT INTO "customer_search_fts" ("customer_search_fts") VALUES ('rebuild')`) {
		t.Errorf("add-search-field FTS step lacks rebuild backfill:\n%s", strings.Join(addPlan.Steps[1].Statements, "\n"))
	}
	report, err := AnalyzePlan(addPlan, SafetyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Verdict == SafetyBlocked || report.HasDestructive {
		t.Errorf("adding @searchField on SQLite must not be blocked as destructive: verdict=%s blocked=%v findings=%+v",
			report.Verdict, report.Blocked, report.Findings)
	}

	// Rebuilding an unrelated table (order) must NOT rerun product_search_fts.
	unrelatedRebuild := shop(func(s *ir.Schema) {
		fieldNamed(s, "Order", "total").TypeRef = numberRef
	})
	unrelatedPlan, err := Diff(base, unrelatedRebuild, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range unrelatedPlan.Steps {
		if step.Op == "rerunRawSQL" {
			t.Errorf("unrelated rebuild of order should not emit rerunRawSQL: %+v", step)
		}
	}

	// Rebuilding product itself MUST rerun product_search_fts so triggers and
	// rowids stay in sync.
	productRebuild := shop(func(s *ir.Schema) {
		fieldNamed(s, "Product", "price").TypeRef = numberRef
	})
	productPlan, err := Diff(base, productRebuild, Options{})
	if err != nil {
		t.Fatal(err)
	}
	foundRerun := false
	for _, step := range productPlan.Steps {
		if step.Op == "rerunRawSQL" && strings.Contains(strings.Join(step.Statements, "\n"), `"product_search_fts"`) {
			foundRerun = true
		}
	}
	if !foundRerun {
		t.Errorf("rebuilding product did not rerun product_search_fts:\n%s", productPlan.Markdown())
	}

	// Removing all @searchField annotations from Product emits undoRawSQL for
	// product_search_fts before dropping the generated search_text column.
	dropped := shop(func(s *ir.Schema) {
		for _, f := range s.Types["Product"].Fields {
			f.SearchField = false
		}
	})
	dropPlan, err := Diff(base, dropped, Options{})
	if err != nil {
		t.Fatal(err)
	}
	foundUndo := false
	for _, step := range dropPlan.Steps {
		if step.Op == "undoRawSQL" && step.Subject == "rawSql/product_search_fts" {
			foundUndo = true
		}
	}
	if !foundUndo {
		t.Errorf("dropping @searchField did not undo product_search_fts:\n%s", dropPlan.Markdown())
	}
}
