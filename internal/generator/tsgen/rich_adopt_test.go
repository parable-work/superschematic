package tsgen

import "testing"

// adoptDocCases are the cases rich_adopt.test.ts runs.
var adoptDocCases = []string{
	"a Markdown column fills the document beside it, in batches",
	"a row whose document the field refuses is left, and the rest are filled",
	"a Collaborative document is edited from the value it was filled with",
	"a draft that waits starts again from what is written",
	"a draft committed first is what the document is filled from",
}

// adoptDocRun is the rich text guide's "From a Markdown column" (#1348) on
// either dialect.
var adoptDocRun = featureRun{
	fixture: "fixture-adopt-doc-db",
	test:    "rich_adopt.test.ts",
	cases:   adoptDocCases,
	keep:    "ADOPT_DOC_KEEP",
}

// TestAdoptDocEndToEnd generates fixture-adopt-doc-db's TypeScript package
// and runs testdata/orm/rich_adopt.test.ts in it with bun over the generated
// create.sql in a schema of its own at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL: every case of adoptDocCases must
// pass. It skips without the database.
func TestAdoptDocEndToEnd(t *testing.T) { runFeature(t, adoptDocRun, false) }

// TestAdoptDocEndToEndOnSQLite runs the same cases on SQLite, over the
// ./orm/sqlite entry's repositories.
func TestAdoptDocEndToEndOnSQLite(t *testing.T) { runFeature(t, adoptDocRun, true) }
