package tsgen

import "testing"

// poolGuestsCases are the cases pool_guests.test.ts runs: on bun:sqlite
// always, and on Postgres when the database is set.
var poolGuestsCases = []string{
	"a pick by a behavior caller keeps the runners open to everyone, and no guest's does, on bun:sqlite",
	"a pick by a behavior caller keeps the runners open to everyone, and no guest's does, on Postgres",
}

// TestPoolInADatabaseWithGuestsEndToEnd runs Pool's pick through the
// generated TypeScript repositories of fixture-pool-guests-db, a database
// that marks its guests, on both dialects (#1260, #1360): a behavior caller
// with no principal picks a runner open to everyone, unless it says it is a
// guest, and a desk open to everyone is the members', whom nothing says it
// is one of.
func TestPoolInADatabaseWithGuestsEndToEnd(t *testing.T) {
	runBehaviorsEndToEnd(t, "fixture-pool-guests-db", "pool_guests", nil, poolGuestsCases)
}
