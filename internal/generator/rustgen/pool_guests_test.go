package rustgen

import (
	_ "embed"
	"strings"
	"testing"
)

//go:embed testdata/orm/pool_guests.rs
var poolGuestsTest string

// TestRepositoriesPickInADatabaseWithGuests runs Pool's pick through the
// generated Rust repositories of fixture-pool-guests-db, a database that
// marks its guests, on both dialects (#1260, #1360): a behavior caller of
// repositories opened for no one picks a runner open to everyone, unless it
// says it is a guest, and a desk open to everyone is the members', whom
// nothing says it is one of.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesPickInADatabaseWithGuests(t *testing.T) {
	out := runBehaviorRepositoriesOf(t, "fixture-pool-guests-db", "pool_guests", poolGuestsTest, true, nil)
	if !strings.Contains(out, "the repositories ran on SQLite") {
		t.Errorf("the SQLite half did not finish:\n%s", out)
	}
}
