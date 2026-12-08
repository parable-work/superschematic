package apigen_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
)

// optimisticFixtures is fixture-optimistic-api, whose views of Shelf list
// _version, the row's version, over fixture-optimistic-db, whose Shelf is
// @optimistic (#1054).
var optimisticFixtures = behaviorFixtures{"fixture-optimistic-api", "fixture-optimistic-db"}

// TestTheGoServerLeavesAViewOfTheRowsVersionToTheImplementation (#1054): a
// @tableOperation whose view lists _version stays an operation the project
// implements in a Go server, which neither copies a row's version into a
// view nor fences a write on If-Match yet, and the build's warning says
// so. It is no error, and the API's types hold the member.
func TestTheGoServerLeavesAViewOfTheRowsVersionToTheImplementation(t *testing.T) {
	api, db := loadFixturePair(t, optimisticFixtures)
	output := generatePairAPI(t, optimisticFixtures, api, db)
	unserved, err := apigen.UnservedTableOperations(output)
	if err != nil {
		t.Fatal(err)
	}
	var operations []string
	for _, left := range unserved {
		operations = append(operations, left.Operation)
		if !strings.Contains(left.Reason, "its view ShelfView holds _version, the row's version") || !strings.Contains(left.Reason, "UpdateOneIfVersion") {
			t.Errorf("%s is left to the implementation because %q, want the row's version named", left.Operation, left.Reason)
		}
	}
	slices.Sort(operations)
	want := []string{"Shelves.createShelf", "Shelves.deleteShelf", "Shelves.getShelf", "Shelves.listShelves", "Shelves.updateShelf"}
	if !slices.Equal(operations, want) {
		t.Errorf("the Go server leaves %v to the implementation, want %v", operations, want)
	}
	if got := len(output.ServedTableEndpoints()); got != 0 {
		t.Errorf("the output serves %d table operations, want none", got)
	}
}
