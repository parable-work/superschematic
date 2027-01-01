package sqlutil

import (
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/ir/search"
)

// SearchFTSTable is the FTS5 table of the words of the search index whose
// table is index, on SQLite (D186): sqlgen writes it and the triggers that
// keep it, and a runtime's search matches and ranks it.
func SearchFTSTable(index string) string {
	return index + "_fts"
}

// SearchIndexOfFTS is the search index whose FTS5 table is table, or false
// for any other table.
func SearchIndexOfFTS(table string) (string, bool) {
	for _, index := range []string{ir.SearchIndexTable, ir.PublishedSearchIndexTable} {
		if table == SearchFTSTable(index) {
			return index, true
		}
	}
	return "", false
}

// SearchTextFTSSuffix is the suffix appended to a @searchField table's name
// for its FTS5 trigram virtual table on SQLite (D62, #642).
const SearchTextFTSSuffix = search.FTSTrigramSuffix

// SearchTextFTSTable is the FTS5 trigram virtual table of a @searchField
// table's search_text column on SQLite (D62, #642).
func SearchTextFTSTable(table string) string {
	return search.FTSTrigramTable(table)
}
