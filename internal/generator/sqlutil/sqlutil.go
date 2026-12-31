// Package sqlutil provides PostgreSQL identifier helpers shared by the
// SQL-targeting generators (sqlgen and ormgen).
package sqlutil

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	ir "github.com/parable-work/superschematic/ir"
)

// PostgresReservedKeywords lists PostgreSQL reserved keywords that need to be
// quoted when used as identifiers.
// Source: https://www.postgresql.org/docs/current/sql-keywords-appendix.html
var PostgresReservedKeywords = map[string]bool{
	"all": true, "analyse": true, "analyze": true, "and": true, "any": true,
	"array": true, "as": true, "asc": true, "asymmetric": true, "authorization": true,
	"between": true, "binary": true, "both": true, "case": true, "cast": true,
	"check": true, "collate": true, "collation": true, "column": true, "concurrently": true,
	"constraint": true, "create": true, "cross": true, "current_catalog": true, "current_date": true,
	"current_role": true, "current_schema": true, "current_time": true, "current_timestamp": true, "current_user": true,
	"default": true, "deferrable": true, "desc": true, "distinct": true, "do": true,
	"else": true, "end": true, "except": true, "false": true, "fetch": true,
	"for": true, "foreign": true, "freeze": true, "from": true, "full": true,
	"grant": true, "group": true, "having": true, "ilike": true, "in": true,
	"initially": true, "inner": true, "intersect": true, "into": true, "is": true,
	"isnull": true, "join": true, "lateral": true, "leading": true, "left": true,
	"like": true, "limit": true, "localtime": true, "localtimestamp": true, "natural": true,
	"not": true, "notnull": true, "null": true, "offset": true, "on": true,
	"only": true, "or": true, "order": true, "outer": true, "overlaps": true,
	"placing": true, "primary": true, "references": true, "returning": true, "right": true,
	"select": true, "session_user": true, "similar": true, "some": true, "symmetric": true,
	"table": true, "tablesample": true, "then": true, "to": true, "trailing": true,
	"true": true, "union": true, "unique": true, "user": true, "using": true,
	"variadic": true, "verbose": true, "when": true, "where": true, "window": true,
	"with": true,
	// Common type-related reserved words
	"bigint": true, "bit": true, "boolean": true, "char": true, "character": true,
	"date": true, "decimal": true, "double": true, "float": true, "int": true,
	"integer": true, "interval": true, "numeric": true, "precision": true, "real": true,
	"smallint": true, "time": true, "timestamp": true, "varchar": true, "zone": true,
	// Other commonly problematic words
	"abort": true, "action": true, "add": true, "after": true, "aggregate": true,
	"cascade": true, "comment": true, "commit": true, "data": true, "database": true,
	"index": true, "key": true, "language": true, "lock": true, "match": true,
	"name": true, "new": true, "next": true, "nothing": true, "off": true,
	"old": true, "owner": true, "partition": true, "password": true, "procedure": true,
	"function": true, "rename": true, "replace": true, "reset": true, "restart": true,
	"restrict": true, "return": true, "rollback": true, "row": true, "rows": true,
	"schema": true, "sequence": true, "session": true, "set": true, "show": true,
	"sql": true, "start": true, "statistics": true, "transaction": true, "trigger": true,
	"truncate": true, "type": true, "update": true, "vacuum": true, "values": true,
	"view": true, "work": true, "year": true,
}

// QuoteIdentifier quotes a SQL identifier if it is a reserved keyword or
// contains characters that would require quoting. PostgreSQL folds unquoted
// identifiers to lowercase, so identifiers are only quoted when necessary.
// A quoted identifier's own double quotes are doubled, so whatever name
// holds stays inside the quotes (Unquote reads it back).
func QuoteIdentifier(name string) string {
	lowerName := strings.ToLower(name)

	if PostgresReservedKeywords[lowerName] {
		return quotedIdentifier(name)
	}

	for _, char := range name {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '_' {
			return quotedIdentifier(name)
		}
	}

	return name
}

// QuoteIdentifierAlways is name in double quotes, each of its own
// doubled, whether or not it needs them: for a statement that quotes every
// column it names, which reads the same on Postgres and SQLite.
func QuoteIdentifierAlways(name string) string {
	return quotedIdentifier(name)
}

// quotedIdentifier is name in double quotes, each of its own doubled.
func quotedIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// PostgresIdentifierLimit is the byte length past which PostgreSQL
// truncates an identifier.
const PostgresIdentifierLimit = 63

// ServerConstraintName returns the identifier PostgreSQL will create for name.
// The server truncates anything past 63 bytes, so emitting the truncated form
// keeps the generated DDL honest about what ends up in the database instead of
// naming a constraint that never exists under that name, and a refusal names
// the constraint by it.
//
// Unlike an index, a foreign key name is built from a table and a column the
// author already named, so there is no shorter name to offer them; the failure
// worth reporting is two constraints on one table collapsing into one, which
// sqlgen catches.
func ServerConstraintName(name string) string {
	if len(name) <= PostgresIdentifierLimit {
		return name
	}
	// Mirror pg_mbcliplen: never cut a multi-byte character in half.
	end := PostgresIdentifierLimit
	for end > 0 && !utf8.RuneStart(name[end]) {
		end--
	}
	return name[:end]
}

// nameIdentifier is a table or column name @table and @column take (D85):
// letters, digits and underscores, not starting with a digit, which every
// statement quotes where Postgres and SQLite need it (QuoteIdentifier).
var nameIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// CheckOverrideName reports why name is no table or column name @table and
// @column may give (D85), or nil: one of letters, digits and underscores,
// not starting with a digit, of at most PostgresIdentifierLimit bytes.
// The registry holds a decorator's argument to it and verify every
// schema's names, whatever form the schema is written in.
func CheckOverrideName(name string) error {
	if !nameIdentifier.MatchString(name) {
		return fmt.Errorf("a name is letters, digits and underscores, not starting with a digit")
	}
	if len(name) > PostgresIdentifierLimit {
		return fmt.Errorf("it is %d bytes, over PostgreSQL's %d-byte limit", len(name), PostgresIdentifierLimit)
	}
	return nil
}

var indexPurposeName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// IndexName builds the identifier of an index over keys on tableName. Without
// a purpose name the identifier is idx_{table}_{columns}, a column followed by
// desc when its key is in descending order; with one it is
// {idx|uq}_{table}_{purpose}.
//
// PostgreSQL truncates identifiers past 63 bytes, which silently collapses two
// distinct indexes into one name. Rather than pack or hash a name to fit, an
// overlong result is a schema error: the author picks a purpose name, which
// reads better than any suffix the generator could derive. An index an
// expansion adds, which no author can name, is shortened instead
// (GeneratedIndexNameIn, D200).
func IndexName(tableName string, keys []ir.IndexKey, purpose string, unique bool) (string, error) {
	return indexName(tableName, keys, indexNameColumns(nil, keys), purpose, unique)
}

// IndexNameIn is IndexName of an @index of td, whose keys name td's
// fields: the table is td's (TableName), and a key whose field takes a
// name from @column (D85) is spelled by it in the default name.
func IndexNameIn(td *ir.TypeDef, keys []ir.IndexKey, purpose string, unique bool) (string, error) {
	return indexName(TableName(td), keys, indexNameColumns(td, keys), purpose, unique)
}

// indexNameColumns spells the keys in a default name: a field's column, and
// for an expression each column it reads that no key before it did, with desc
// after a key in descending order. td, when there is one, declares the fields.
func indexNameColumns(td *ir.TypeDef, keys []ir.IndexKey) []string {
	var parts []string
	spelled := map[string]bool{}
	for _, key := range keys {
		for _, field := range key.Reads() {
			if spelled[field] {
				continue
			}
			spelled[field] = true
			column := ColumnNameOf(field)
			if td != nil {
				if f := FieldNamed(td, field); f != nil && f.SQLName != "" {
					column = f.SQLName
				}
			}
			parts = append(parts, column)
		}
		if key.Desc {
			parts = append(parts, "desc")
		}
	}
	return parts
}

// IndexKeyList names an index's keys in an error: a field by its name, and an
// expression by its text.
func IndexKeyList(keys []ir.IndexKey) string {
	names := make([]string, len(keys))
	for i, key := range keys {
		names[i] = key.Field
		if key.Expression != "" {
			names[i] = key.Expression
		}
		if key.Desc {
			names[i] = "-" + names[i]
		}
	}
	return strings.Join(names, ", ")
}

func indexName(tableName string, keys []ir.IndexKey, columns []string, purpose string, unique bool) (string, error) {
	if purpose == "" {
		if len(columns) == 0 {
			return "", fmt.Errorf(
				"index on %s over %s reads no column, so it has no default name; give it a purpose name: @index([...], { name: 'purpose' })",
				tableName, IndexKeyList(keys))
		}
		name := strings.Join(append([]string{"idx", tableName}, columns...), "_")
		if len(name) > PostgresIdentifierLimit {
			return "", fmt.Errorf(
				"index on %s over %s generates %q (%d bytes), over PostgreSQL's %d-byte limit; give it a purpose name: @index([...], { name: 'purpose' })",
				tableName, IndexKeyList(keys), name, len(name), PostgresIdentifierLimit)
		}
		return name, nil
	}

	if !indexPurposeName.MatchString(purpose) {
		return "", fmt.Errorf("index name %q on %s must be lowercase alphanumeric with underscores", purpose, tableName)
	}
	kind := "idx"
	if unique {
		kind = "uq"
	}
	name := kind + "_" + tableName + "_" + purpose
	if len(name) > PostgresIdentifierLimit {
		return "", fmt.Errorf(
			"index name %q on %s is %d bytes, over PostgreSQL's %d-byte limit; shorten the purpose name",
			name, tableName, len(name), PostgresIdentifierLimit)
	}
	return name, nil
}

// GeneratedIndexNameIn is IndexNameIn of an index an expansion adds to
// td, a behavior's sub-table index among them (ir.IndexDef.Origin): no
// author can give it a purpose name, so a default name over PostgreSQL's
// limit is shortened (ShortIdentifier) instead of refused. Any other
// problem is IndexNameIn's.
func GeneratedIndexNameIn(td *ir.TypeDef, keys []ir.IndexKey, purpose string, unique bool) (string, error) {
	name, err := IndexNameIn(td, keys, purpose, unique)
	if err == nil || purpose != "" {
		return name, err
	}
	return ShortIdentifier(strings.Join(append([]string{"idx", TableName(td)}, indexNameColumns(td, keys)...), "_")), nil
}

// ShortIdentifier fits a generated identifier to PostgreSQL's 63 bytes in a
// fixed way: one that fits is itself; a longer one keeps its first bytes,
// whole characters only, and ends in an underscore and the first eight hex
// digits of the SHA-256 of the whole name. The same name always shortens
// to the same identifier, and two long names that share their first bytes
// stay apart.
func ShortIdentifier(name string) string {
	if len(name) <= PostgresIdentifierLimit {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "_" + hex.EncodeToString(sum[:4])
	keep := PostgresIdentifierLimit - len(suffix)
	for keep > 0 && !utf8.RuneStart(name[keep]) {
		keep--
	}
	return strings.TrimRight(name[:keep], "_") + suffix
}

// IndexKeyMatches reports whether an @index key (a field name) resolves to
// column: the key in snake_case is the column's name, or names the foreign
// key column (<key>_id) a to-one relation field becomes. The SQL generator
// resolves each key with it, and verification checks keys with it, so the
// two accept the same keys.
func IndexKeyMatches(key, column string) bool {
	name := ColumnNameOf(key)
	return column == name || column == name+"_id"
}
