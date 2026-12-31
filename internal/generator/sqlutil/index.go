package sqlutil

import (
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// IndexMethod is the access method of the index idx, in capitals: the one it
// names, else the one its keys' columns take, whose Postgres types are
// columnTypes.
func IndexMethod(idx ir.IndexDef, columnTypes []string) string {
	if idx.Method != "" {
		return strings.ToUpper(idx.Method)
	}
	for _, colType := range columnTypes {
		baseType := strings.ToLower(strings.TrimSuffix(colType, "[]"))

		// GIST for hierarchical data (ltree) and geometric types.
		if baseType == "ltree" || baseType == "point" || baseType == "geography" || baseType == "geometry" {
			return "GIST"
		}

		// GIN for JSONB, arrays, and full-text search.
		if baseType == "jsonb" || baseType == "tsvector" || strings.HasSuffix(colType, "[]") {
			return "GIN"
		}
	}
	return "BTREE"
}

// IndexElement is one key of an index as CREATE INDEX writes it: its column,
// quoted, or its expression in parentheses, followed by its operator class
// when it has one, and by its order when it descends. nullsLast puts the rows
// that have no value at the end, where Postgres begins with them.
func IndexElement(column, expression, opclass string, desc, nullsLast bool) string {
	out := column
	if expression != "" {
		out = "(" + expression + ")"
	}
	if opclass != "" {
		out += " " + opclass
	}
	if desc {
		out += " DESC"
	}
	if desc && nullsLast {
		out += " NULLS LAST"
	}
	return out
}

// IndexEntryLimit is how many bytes an entry of an index holds, its keys and
// the values it keeps beside them together: PostgreSQL refuses a row whose
// entry in a btree index is longer.
const IndexEntryLimit = 2704

// IndexColumnLimit is how many columns PostgreSQL takes in one index, its keys
// and the values it keeps beside them together.
const IndexColumnLimit = 32

// IndexValue is how much room the longest value of one column takes in an
// entry of an index.
type IndexValue struct {
	// Known is false for a value whose length nothing bounds.
	Known bool
	// Bytes are the value's own bytes at most, and Align the multiple of
	// bytes that a value of a fixed length starts at; 0 for a value whose
	// length varies.
	Bytes, Align int
	// Nullable is a column that may hold no value.
	Nullable bool
}

// indexFixedTypes are the types whose values are all of one length: their
// bytes, and the multiple of bytes that each starts at.
var indexFixedTypes = map[string][2]int{
	"BOOLEAN": {1, 1}, "BOOL": {1, 1}, "SMALLINT": {2, 2}, "INTEGER": {4, 4}, "INT": {4, 4}, "BIGINT": {8, 8},
	"REAL": {4, 4}, "DOUBLE PRECISION": {8, 8}, "FLOAT8": {8, 8}, "DATE": {4, 4}, "TIME": {8, 8},
	"TIMESTAMP": {8, 8}, "TIMESTAMPTZ": {8, 8}, "INTERVAL": {16, 8}, "UUID": {16, 1},
}

// IndexValueOf is the room of a column of the type columnType, whose texts are
// one of in or at most maxLength characters long: four bytes for each
// character of a text, as UTF-8 has them at most.
func IndexValueOf(columnType string, in []string, maxLength *int, nullable bool) IndexValue {
	out := IndexValue{Known: true, Nullable: nullable}
	base := sqlTypeBase(columnType)
	if fixed, ok := indexFixedTypes[base]; ok && !strings.HasSuffix(columnType, "[]") {
		out.Bytes, out.Align = fixed[0], fixed[1]
		return out
	}
	var precision, scale int
	switch {
	case strings.HasSuffix(columnType, "[]"):
		return IndexValue{Nullable: nullable}
	case IsTextType(columnType) && len(in) > 0:
		for _, value := range in {
			out.Bytes = max(out.Bytes, len(value))
		}
	case IsTextType(columnType) && maxLength != nil:
		out.Bytes = 4 * *maxLength
	case base == "INET" || base == "CIDR":
		out.Bytes = 18
	default:
		if n, _ := fmt.Sscanf(strings.ToUpper(columnType), "NUMERIC(%d,%d)", &precision, &scale); n != 2 {
			return IndexValue{Nullable: nullable}
		}
		// Two bytes for each four digits on either side of the point, after
		// four of its own.
		out.Bytes = 4 + 2*((precision-scale+3)/4+(scale+3)/4)
	}
	return out
}

// IndexEntryBytes is the length of the longest entry that values make, in
// their order, without those whose length nothing bounds, and whether every
// length is known.
func IndexEntryBytes(values []IndexValue) (bytes int, known bool) {
	known = !slices.ContainsFunc(values, func(v IndexValue) bool { return !v.Known })
	bytes = indexEntryBytes(values, -1)
	for i, value := range values {
		// An entry that lacks a value says so in eight bytes of its own.
		if value.Nullable {
			bytes = max(bytes, indexEntryBytes(values, i))
		}
	}
	return bytes, known
}

// indexEntryBytes is the length of an entry of values without the one at
// absent, -1 for none: a header, then each value at the place its type starts
// at. One of varying length has a header of its own: one byte when both fit in
// 127, else four, at a multiple of four.
func indexEntryBytes(values []IndexValue, absent int) int {
	aligned := func(at, to int) int { return (at + to - 1) / to * to }
	length := 8
	if absent >= 0 {
		length = 16
	}
	for i, value := range values {
		switch {
		case i == absent || !value.Known:
		case value.Align > 0:
			length = aligned(length, value.Align) + value.Bytes
		case value.Bytes < 127:
			length += 1 + value.Bytes
		default:
			length = aligned(length, 4) + 4 + value.Bytes
		}
	}
	return aligned(length, 8)
}
