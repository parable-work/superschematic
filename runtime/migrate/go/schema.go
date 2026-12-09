package migrate

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"regexp"
	"strings"
)

// A target schema is the one Postgres schema a run works in
// (runtime/migrate/README.md, "A target schema"): the state tables and
// every unqualified name of a plan's statements resolve there and nowhere
// else. Package postgres takes it as Options.Schema.

// schemaPattern is a target schema's name: lowercase letters, digits and
// _, starting with a letter or _.
var schemaPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// maxSchemaBytes is the longest identifier Postgres keeps whole.
const maxSchemaBytes = 63

// SchemaError is a target schema the runner does not take: a name
// CheckSchema refuses, or a schema the database does not hold. It is a
// refusal: errors.Is(err, ErrRefused) holds.
type SchemaError struct {
	// Name is the schema as it was given.
	Name string
	// Reason says why it is refused.
	Reason string
	// Missing is true when the name is valid and the database holds no
	// schema of that name.
	Missing bool
}

func (e *SchemaError) Error() string {
	return fmt.Sprintf("schema %q %s", e.Name, e.Reason)
}

// Is reports that a SchemaError is a refusal.
func (e *SchemaError) Is(target error) bool { return target == ErrRefused }

// CheckSchema checks the name of a target schema before any SQL names it.
// A name is valid when it matches ^[a-z_][a-z0-9_]*$, is at most 63 bytes,
// does not start with pg_ and is not information_schema. Anything else,
// the empty string included, is a *SchemaError. public is valid. A valid
// name is still quoted as an identifier where SQL names it.
func CheckSchema(name string) error {
	switch {
	case name == "":
		return &SchemaError{Name: name, Reason: "is empty: a target schema has a name"}
	case len(name) > maxSchemaBytes:
		return &SchemaError{Name: name, Reason: fmt.Sprintf("is %d bytes; a schema's name is at most %d", len(name), maxSchemaBytes)}
	case !schemaPattern.MatchString(name):
		return &SchemaError{Name: name, Reason: "is not a target schema's name: lowercase letters, digits and _, starting with a letter or _"}
	case strings.HasPrefix(name, "pg_"):
		return &SchemaError{Name: name, Reason: "starts with pg_, which Postgres keeps for its own schemas"}
	case name == "information_schema":
		return &SchemaError{Name: name, Reason: "is Postgres's own"}
	}
	return nil
}

// SchemaLockKey is the Postgres advisory lock key of a service's runs in a
// target schema: the first eight bytes, big-endian, of the SHA-256 of
// "superschematic_migrate_schema:<n>:<schema>:<service>", where n is the
// schema's length in bytes, in decimal. The length keeps two pairs apart
// whatever their bytes: ("a", "b_c") and ("a_b", "c") hash different
// text. No service makes LockKey hash the same text, since its prefix
// ends "superschematic_migrate:".
func SchemaLockKey(schema, service string) int64 {
	sum := sha256.Sum256(fmt.Appendf(nil, "superschematic_migrate_schema:%d:%s:%s", len(schema), schema, service))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}
