package sqlutil

import (
	"fmt"
	"regexp"
	"strings"
)

// schemaIdentifierPattern is the shape of a Postgres schema name a
// generator writes into SQL: lowercase letters, digits and underscores, not
// starting with a digit.
var schemaIdentifierPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// SchemaIdentifierError says why a name is no Postgres schema a generator
// writes into SQL (CheckSchemaIdentifier).
type SchemaIdentifierError struct {
	// Name is the name as it was given.
	Name string
	// Reason says what the name breaks.
	Reason string
}

func (e *SchemaIdentifierError) Error() string {
	return fmt.Sprintf("%q is no Postgres schema name: %s", e.Name, e.Reason)
}

// CheckSchemaIdentifier holds a Postgres schema name to the one rule every
// generator and runtime shares: it matches ^[a-z_][a-z0-9_]*$, is at most
// 63 bytes, does not start with pg_ and is not information_schema. Any
// other name, the empty one among them, is a *SchemaIdentifierError. public
// is a name like any other: it passes when it is given, and nothing falls
// back to it. A name that passes is still quoted where it is written.
func CheckSchemaIdentifier(name string) error {
	switch {
	case name == "":
		return &SchemaIdentifierError{Name: name, Reason: "it is empty"}
	case len(name) > PostgresIdentifierLimit:
		return &SchemaIdentifierError{Name: name, Reason: fmt.Sprintf("it is %d bytes, over PostgreSQL's %d-byte limit", len(name), PostgresIdentifierLimit)}
	case !schemaIdentifierPattern.MatchString(name):
		return &SchemaIdentifierError{Name: name, Reason: "it must hold lowercase letters, digits and underscores alone and not start with a digit"}
	case strings.HasPrefix(name, "pg_"):
		return &SchemaIdentifierError{Name: name, Reason: "a name that starts with pg_ is PostgreSQL's own"}
	case name == "information_schema":
		return &SchemaIdentifierError{Name: name, Reason: "information_schema is PostgreSQL's own"}
	}
	return nil
}
