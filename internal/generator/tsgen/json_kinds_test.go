package tsgen

import "testing"

// jsonKindsRun is the end-to-end test of the repositories over columns that
// hold one kind of JSON, on either dialect: null is no value of a list or a
// map, a value of any kind keeps it, and the database refuses another kind.
var jsonKindsRun = featureRun{
	fixture: "fixture-json-kinds-db",
	test:    "json_kinds.test.ts",
	cases: []string{
		"a create refuses null for a list, a map and an object, as it refuses a missing one",
		"an update refuses null for a required one, and sets an optional one to SQL NULL",
		"a value of any kind keeps the JSON null",
		"a scalar that is a map is stored and read as one, and null is no value of it",
		"a create that leaves out a list or a map with a default takes it",
		"the database refuses every other kind of JSON, and a list of another length",
	},
}

// TestJSONExpression: a default's member that an object literal would take for
// the object's prototype stays a member.
func TestJSONExpression(t *testing.T) {
	for text, want := range map[string]string{
		`[]`:              `[]`,
		`{"a":1}`:         `{"a":1}`,
		`{"__proto__":3}`: `JSON.parse("{\"__proto__\":3}")`,
	} {
		if got := jsonExpression(text); got != want {
			t.Errorf("%s is %s, want %s", text, got, want)
		}
	}
}

// TestJSONKindsEndToEnd runs the cases against the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, which it skips without.
func TestJSONKindsEndToEnd(t *testing.T) {
	runFeature(t, jsonKindsRun, false)
}

// TestJSONKindsEndToEndOnSQLite runs the same cases on SQLite, and needs no
// server.
func TestJSONKindsEndToEndOnSQLite(t *testing.T) {
	runFeature(t, jsonKindsRun, true)
}
