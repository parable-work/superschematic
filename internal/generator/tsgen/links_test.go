package tsgen

import "testing"

// linksRun is the end-to-end test of the repositories over links beyond a
// relation and its onDelete, on either dialect.
var linksRun = featureRun{
	fixture: "fixture-links-db",
	test:    "links.test.ts",
	cases: []string{
		"a write that names nothing is refused, whether it names a key or a value",
		"a pair holds the same value on both rows, whichever side a write changes",
		"a plain ID is filtered and sorted as any other field is",
		"a merge that would part a pair is refused before it writes",
		"both sides of a pair move with a merge, and the constraints hold what comes after it",
		"a link by a value moves to the value of the row that stays, and is refused when it has none",
		"a delete does what onDelete says, and SET NULL leaves the pair",
	},
}

// TestLinksEndToEnd runs the cases against the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, which it skips without.
func TestLinksEndToEnd(t *testing.T) {
	runFeature(t, linksRun, false)
}

// TestLinksEndToEndOnSQLite runs the same cases on SQLite, and needs no
// server.
func TestLinksEndToEndOnSQLite(t *testing.T) {
	runFeature(t, linksRun, true)
}
