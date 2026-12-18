package behaviorlayout_test

import (
	"encoding/json"
	"testing"
)

// orderedFixture is the DB service whose Row is ordered within its sheet on
// its rank field, and whose View is ordered across the table (#1316).
const orderedFixture = "../../loader/tsreader/testdata/services/fixture-ordered-db"

// The layout document of tables whose fields carry Ordered (#1316): Row's
// one use is its rank field's, the position on the field's own column, its
// value; its moves and place operations of a row, arrange the table's; and
// no sub-table: its ends are a shared table of the use, kept for the table
// as a whole, keyed by the scope alone with no column of a row's key, and
// the version each placement is held to.
// testdata/fixture-ordered-db.layout.json is the document the adapters of
// every language are written against.
func TestLayoutOfOrdered(t *testing.T) {
	layout := layoutOfFixture(t, orderedFixture, "fixture-ordered-db")
	td := layout.Types["Row"]
	if td == nil {
		t.Fatalf("the layout has no Row: %+v", layout.Types)
	}
	if len(td.Uses) != 1 || td.Uses[0].ID != "rank" || len(td.Uses[0].Tables) != 0 || len(td.Uses[0].Shared) != 1 {
		t.Fatalf("Row's uses = %+v, want rank's", td.Uses)
	}
	rank, err := json.Marshal(td.Uses[0])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"rank","behavior":"Ordered","anchor":"rank","member":"rank","fields":[` +
		`{"name":"position","field":"rank","column":"rank","type":"string","value":true}],` +
		`"operations":[{"name":"moveBefore","writes":true},{"name":"moveAfter","writes":true},` +
		`{"name":"moveToStart","writes":true},{"name":"moveToEnd","writes":true},{"name":"place","writes":true},` +
		`{"name":"arrange","writes":true,"table":true}],` +
		`"shared":[{"name":"ends","table":"row_rank_ends",` +
		`"key":{"name":"scope","field":"scope","column":"scope","type":"string"},` +
		`"fields":[{"name":"first","field":"first","column":"first","type":"string"},{"name":"last","field":"last","column":"last","type":"string"},{"name":"moves","field":"moves","column":"moves","type":"Generic.Int64"}],` +
		`"version":"_version"}]}`
	if string(rank) != want {
		t.Errorf("Row's rank =\n%s\nwant\n%s", rank, want)
	}
}
