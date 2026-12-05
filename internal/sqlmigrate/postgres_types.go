package sqlmigrate

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// pgType is a Postgres column type split into its base name, its
// modifiers, whether it is an array and the collation it names.
type pgType struct {
	base  string // "VARCHAR", "NUMERIC", "TEXT"
	mods  []int  // VARCHAR(80) -> [80]; NUMERIC(10,2) -> [10 2]
	array bool
	// collation is the COLLATE clause's name as written, `"C"` for a
	// string order key (D137), or "" for the database's default.
	collation string
}

var pgTypeAliases = map[string]string{
	"INT":                         "INTEGER",
	"INT4":                        "INTEGER",
	"INT2":                        "SMALLINT",
	"INT8":                        "BIGINT",
	"FLOAT8":                      "DOUBLE PRECISION",
	"FLOAT4":                      "REAL",
	"DECIMAL":                     "NUMERIC",
	"BOOL":                        "BOOLEAN",
	"CHARACTER VARYING":           "VARCHAR",
	"TIMESTAMP WITH TIME ZONE":    "TIMESTAMPTZ",
	"TIMESTAMP WITHOUT TIME ZONE": "TIMESTAMP",
}

var pgTypePattern = regexp.MustCompile(`^([A-Z][A-Z0-9_ ]*?)\s*(?:\(([0-9,\s]*)\))?((?:\[\])*)$`)

// pgCollatePattern is a type's COLLATE clause, which follows the type.
var pgCollatePattern = regexp.MustCompile(`(?i)^(.*?)\s+COLLATE\s+("[^"]+"|[A-Za-z_][A-Za-z0-9_]*)$`)

// parsePGType reads a type as the model spells it. A type it cannot read
// keeps its whole spelling as its base, so it converts only to itself.
func parsePGType(s string) pgType {
	s = strings.Join(strings.Fields(s), " ")
	collation := ""
	if m := pgCollatePattern.FindStringSubmatch(s); m != nil {
		s, collation = m[1], m[2]
	}
	norm := strings.ToUpper(s)
	m := pgTypePattern.FindStringSubmatch(norm)
	if m == nil {
		return pgType{base: norm, collation: collation}
	}
	t := pgType{base: strings.TrimSpace(m[1]), array: m[3] != "", collation: collation}
	if alias, ok := pgTypeAliases[t.base]; ok {
		t.base = alias
	}
	if m[2] != "" {
		for _, part := range strings.Split(m[2], ",") {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil {
				return pgType{base: norm, collation: collation}
			}
			t.mods = append(t.mods, n)
		}
	}
	return t
}

func (t pgType) equal(o pgType) bool {
	return t.sameStorage(o) && t.collation == o.collation
}

// sameStorage reports whether two types store their values alike: the
// same base, modifiers and array, whatever their collations.
func (t pgType) sameStorage(o pgType) bool {
	if t.base != o.base || t.array != o.array || len(t.mods) != len(o.mods) {
		return false
	}
	for i := range t.mods {
		if t.mods[i] != o.mods[i] {
			return false
		}
	}
	return true
}

func isPGText(base string) bool {
	return base == "TEXT" || base == "VARCHAR" || base == "CITEXT" || base == "CHAR"
}

// pgIntegerBytes is the width of each integer type.
var pgIntegerBytes = map[string]int{"SMALLINT": 2, "INTEGER": 4, "BIGINT": 8}

// pgExactFloat lists the integer types a float holds every value of.
var pgExactFloat = map[string]map[string]bool{
	"REAL":             {"SMALLINT": true},
	"DOUBLE PRECISION": {"SMALLINT": true, "INTEGER": true},
}

func isPGFloat(base string) bool { return base == "REAL" || base == "DOUBLE PRECISION" }

// convert classifies ALTER COLUMN ... TYPE from one column's type to
// another's (pgConvert).
func (postgresDialect) convert(from, to *Column) conversion {
	return pgConvert(from.Type, to.Type)
}

// pgConvert classifies ALTER COLUMN ... TYPE from one type to another. A
// cast the plan writes is explicit (USING col::type), so a value too long
// for a VARCHAR is cut, not refused, and a value outside a number type's
// range is refused.
func pgConvert(from, to string) conversion {
	f, t := parsePGType(from), parsePGType(to)
	if f.equal(t) {
		return conversion{kind: convertSame}
	}
	if f.sameStorage(t) {
		// Only the collation changes: every value stays, and Postgres
		// rebuilds the column's indexes in the new order.
		return conversion{kind: convertRewrite}
	}
	if f.array != t.array {
		return conversion{kind: convertImpossible}
	}
	c := convertScalar(f, t)
	// Postgres converts an array element by element; treat a change no
	// element needs a rewrite for as one anyway. A change of collation
	// rebuilds the column's indexes, so it keeps no index as it is.
	if (f.array || f.collation != t.collation) && c.kind == convertCoercible {
		c.kind = convertRewrite
	}
	return c
}

func convertScalar(f, t pgType) conversion {
	switch {
	case f.base == t.base && f.base == "VARCHAR":
		switch {
		case len(t.mods) == 0 || len(f.mods) > 0 && t.mods[0] >= f.mods[0]:
			return conversion{kind: convertCoercible}
		default:
			return conversion{kind: convertRewrite, lossy: true}
		}
	case f.base == t.base && f.base == "NUMERIC":
		switch {
		case len(t.mods) == 0:
			return conversion{kind: convertCoercible}
		case len(f.mods) == 0:
			return conversion{kind: convertMayFail, lossy: true}
		}
		fScale, tScale := scaleOf(f), scaleOf(t)
		switch {
		case fScale == tScale && t.mods[0] >= f.mods[0]:
			return conversion{kind: convertCoercible}
		case tScale < fScale:
			return conversion{kind: convertMayFail, lossy: true}
		default:
			return conversion{kind: convertMayFail}
		}
	case isPGVector(f.base) && isPGVector(t.base) && len(f.mods) == 1 && len(t.mods) == 1:
		return convertVector(f, t)
	case f.base == t.base:
		// Another type whose modifier changes (CHAR(n), TIME(p)): rewrite,
		// and assume the narrower one loses data.
		return conversion{kind: convertRewrite, lossy: true}
	case isPGText(f.base) && isPGText(t.base):
		switch {
		case f.base == "VARCHAR" && t.base == "TEXT":
			return conversion{kind: convertCoercible}
		case t.base == "VARCHAR" && len(t.mods) > 0, t.base == "CHAR":
			return conversion{kind: convertRewrite, lossy: true}
		default:
			return conversion{kind: convertRewrite}
		}
	case isPGText(t.base):
		// Every type has a text form.
		if len(t.mods) > 0 {
			return conversion{kind: convertRewrite, lossy: true}
		}
		return conversion{kind: convertRewrite}
	case isPGText(f.base):
		// Text parses as any type, and fails on what does not parse.
		return conversion{kind: convertMayFail}
	}

	fInt, tInt := pgIntegerBytes[f.base], pgIntegerBytes[t.base]
	switch {
	case fInt > 0 && tInt > 0:
		if tInt > fInt {
			return conversion{kind: convertRewrite}
		}
		return conversion{kind: convertMayFail}
	case fInt > 0 && t.base == "NUMERIC":
		if len(t.mods) == 0 {
			return conversion{kind: convertRewrite}
		}
		return conversion{kind: convertMayFail}
	case fInt > 0 && isPGFloat(t.base):
		return conversion{kind: convertRewrite, lossy: !pgExactFloat[t.base][f.base]}
	case (isPGFloat(f.base) || f.base == "NUMERIC") && tInt > 0:
		return conversion{kind: convertMayFail, lossy: true}
	case f.base == "REAL" && t.base == "DOUBLE PRECISION":
		return conversion{kind: convertRewrite}
	case f.base == "DOUBLE PRECISION" && t.base == "REAL":
		return conversion{kind: convertMayFail, lossy: true}
	case isPGFloat(f.base) && t.base == "NUMERIC":
		return conversion{kind: convertMayFail}
	case f.base == "NUMERIC" && isPGFloat(t.base):
		return conversion{kind: convertMayFail, lossy: true}
	}

	switch f.base + ">" + t.base {
	case "DATE>TIMESTAMPTZ", "DATE>TIMESTAMP", "TIMESTAMP>TIMESTAMPTZ", "TIMESTAMPTZ>TIMESTAMP", "JSONB>JSON":
		return conversion{kind: convertRewrite}
	case "TIMESTAMPTZ>DATE", "TIMESTAMP>DATE", "TIMESTAMPTZ>TIME", "TIMESTAMP>TIME", "JSON>JSONB":
		return conversion{kind: convertRewrite, lossy: true}
	case "BOOLEAN>INTEGER":
		return conversion{kind: convertRewrite}
	case "INTEGER>BOOLEAN":
		return conversion{kind: convertRewrite, lossy: true}
	case "JSONB>BOOLEAN", "JSONB>NUMERIC", "JSONB>SMALLINT", "JSONB>INTEGER", "JSONB>BIGINT", "JSONB>REAL", "JSONB>DOUBLE PRECISION":
		return conversion{kind: convertMayFail}
	}
	return conversion{kind: convertImpossible}
}

// isPGVector reports whether base is one of pgvector's dense vectors,
// vector(n) or halfvec(n) (D84, #662).
func isPGVector(base string) bool { return base == "VECTOR" || base == "HALFVEC" }

// convertVector classifies a change between pgvector's vector(n) and
// halfvec(n), alone or in a list, which differ in their dimensions, their
// type, or both.
func convertVector(f, t pgType) conversion {
	to := fmt.Sprintf("%s(%d)", strings.ToLower(t.base), t.mods[0])
	if f.mods[0] != t.mods[0] {
		// pgvector casts a vector to another length only when it already
		// has it (D84): every stored vector fails.
		if f.array {
			return conversion{kind: convertMayFail, lossy: true, loss: fmt.Sprintf(
				"a stored vector keeps its %d numbers, which %s[] refuses, so the cast fails on every row that holds a non-empty list; set the column NULL or empty, or embed every row again at %d dimensions, before this step.",
				f.mods[0], to, t.mods[0])}
		}
		return conversion{kind: convertMayFail, lossy: true, loss: fmt.Sprintf(
			"a stored vector keeps its %d numbers, which %s refuses, so the cast fails on every row that holds one; set the column NULL, or embed every row again at %d dimensions, before this step.",
			f.mods[0], to, t.mods[0])}
	}
	if t.base == "VECTOR" {
		// A half-precision number is a single-precision one exactly.
		return conversion{kind: convertRewrite}
	}
	// vector to halfvec (#662): each number keeps about three significant
	// digits, and one past halfvec's range fails the cast.
	return conversion{kind: convertMayFail, lossy: true, loss: fmt.Sprintf(
		"each stored number is rounded to half precision, about three significant digits, so a nearest search orders the rows a little otherwise, and the cast fails on every row that holds a number past ±65504, which %s refuses.",
		to)}
}

// scaleOf is a NUMERIC's scale: 0 when it gives only a precision.
func scaleOf(t pgType) int {
	if len(t.mods) > 1 {
		return t.mods[1]
	}
	return 0
}
