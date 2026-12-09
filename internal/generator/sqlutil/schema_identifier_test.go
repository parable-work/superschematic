package sqlutil

import (
	"errors"
	"strings"
	"testing"
)

// TestCheckSchemaIdentifier holds the one rule of a Postgres schema name a
// generator writes into SQL: lowercase letters, digits and underscores,
// not starting with a digit, at most 63 bytes, not PostgreSQL's own. The
// empty name fails as any other does, and public passes as a name that is
// given.
func TestCheckSchemaIdentifier(t *testing.T) {
	for _, name := range []string{"app", "app_one", "_app", "a1", "public", strings.Repeat("a", 63)} {
		if err := CheckSchemaIdentifier(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", "App", "1app", "app-one", "app.one", `app"`, "app one", "pg_app", "pg_", "information_schema", strings.Repeat("a", 64), "sch\u00e9ma"} {
		err := CheckSchemaIdentifier(name)
		var bad *SchemaIdentifierError
		if !errors.As(err, &bad) || bad.Name != name || bad.Reason == "" {
			t.Errorf("%q: err = %v, want a *SchemaIdentifierError that names it and says why", name, err)
		}
	}
}
