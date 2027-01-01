package sqlutil

import "testing"

func TestSearchTextFTSTable(t *testing.T) {
	if got := SearchTextFTSTable("product"); got != "product_search_fts" {
		t.Fatalf("SearchTextFTSTable(product) = %q", got)
	}
	if got := SearchTextFTSTable("lineItem"); got != "lineItem_search_fts" {
		t.Fatalf("SearchTextFTSTable(lineItem) = %q", got)
	}
}
