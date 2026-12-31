package tsgen

import "testing"

// indexKeysRun is the end-to-end test of the repositories over indexes whose
// keys say more than a field's name, on either dialect: upserts by a key of
// several parts, a unique index that holds deleted rows, and merges over
// both.
var indexKeysRun = featureRun{
	fixture: "fixture-index-keys-db",
	test:    "index_keys.test.ts",
	cases: []string{
		"an upsert by a field and an expression finds the row of its space, whatever the case",
		"upsertMany matches each row to its input by every part of the key, and refuses two inputs of one",
		"an upsert by two expressions over one field, and by one that reads no field",
		"a unique index that holds deleted rows keeps the value of one: no create takes it, and its restore meets no other",
		"a merge of two spaces removes no live row for a deleted one",
		"a merge finds the rows that an expression beside the relation, or over no field, would refuse",
	},
}

// TestIndexKeysEndToEnd runs the cases against the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, which it skips without.
func TestIndexKeysEndToEnd(t *testing.T) {
	runFeature(t, indexKeysRun, false)
}

// TestIndexKeysEndToEndOnSQLite runs the same cases on SQLite, and needs no
// server.
func TestIndexKeysEndToEndOnSQLite(t *testing.T) {
	runFeature(t, indexKeysRun, true)
}
