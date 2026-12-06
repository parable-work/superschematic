package sqlutil

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// ScalarSQLTypes returns the scalar-name -> SQL-type map the sql generator
// stores columns by, with the builtins string, number and boolean. Scalars
// with an explicit TypeMappings["sql"] entry use it (via the shared codegen
// mapping); scalars without one are inferred from their semantic traits
// (UUID-like -> UUID, datetime-like -> TIMESTAMPTZ, a wall date-time ->
// TIMESTAMP, ...) before bottoming
// out on the host-language primitive.
func ScalarSQLTypes(schema *ir.Schema) map[string]string {
	mapping := codegen.BuildScalarSQLMapping(schema)

	for _, scalarDef := range schema.Scalars {
		if _, ok := scalarDef.TypeMappings["sql"]; ok {
			continue
		}
		tokens := codegen.BuildScalarTokens(scalarDef.Name)
		traits := codegen.BuildScalarTraits(scalarDef, tokens, "")
		if inferred := sqlTypeFromTraits(traits); inferred != "" {
			mapping[scalarDef.Name] = inferred
		}
	}

	return mapping
}

// sqlTypeFromTraits infers a SQL type from scalar semantics. Returns "" when
// the traits carry no SQL-relevant signal.
func sqlTypeFromTraits(traits codegen.ScalarTraits) string {
	switch {
	case traits.IsUUIDLike:
		return "UUID"
	case traits.IsDateTimeLike:
		return "TIMESTAMPTZ"
	case traits.IsDateLike:
		return "DATE"
	case traits.IsLocalDateTimeLike:
		return "TIMESTAMP"
	case traits.IsTimeLike:
		return "TIME"
	case traits.IsDurationLike, traits.IsIntegerLike:
		return "BIGINT"
	case traits.IsFloatLike:
		return "DOUBLE PRECISION"
	case traits.IsJSONLike, traits.IsObjectLike:
		return "JSONB"
	}
	return ""
}

// ElementType returns the SQL type of one value of the named type, from
// scalarTypes (ScalarSQLTypes): a scalar or builtin it maps, else TEXT.
func ElementType(typeName string, scalarTypes map[string]string) string {
	if sqlType, ok := scalarTypes[typeName]; ok {
		return sqlType
	}
	return "TEXT"
}

// ColumnType returns the PostgreSQL column type for an IR field of schema.
// Maps, @jsonField values and arrays of arrays (T[][]) are JSONB. A
// @jsonField value is a field marked JsonField<T> or a field whose type is a
// @jsonField class, alone or in a list: the Go ORM marshals either as one
// JSON document (D83). A T[][] is never a native multi-dimensional array:
// Postgres requires those to be rectangular, and a list of lists is often
// ragged. A list is a native array of its element's type. A nil schema
// knows no @jsonField class. An Encrypted<T> field's column is TEXT, its
// ciphertext's envelope (D85).
//
// A field's Validate rules narrow its element's type (D84): a decimal with
// a precision is NUMERIC(p,s), and an Embedding.Vector with dimensions is
// pgvector's vector(n), or its halfvec(n) under @halfvec (#662). An
// Embedding.Vector without dimensions keeps the TEXT its scalar's missing
// SQL type falls back to.
func ColumnType(schema *ir.Schema, field *ir.FieldDef, scalarTypes map[string]string) string {
	if field.EncryptedAtRest {
		return "TEXT"
	}
	if field.JsonField || field.TypeRef.IsMap || field.TypeRef.IsArrayOfArrays || IsJSONFieldType(schema, field.TypeRef.Name) || IsUnionType(schema, field.TypeRef.Name) {
		return "JSONB"
	}
	element := ElementType(field.TypeRef.Name, scalarTypes)
	switch {
	case field.ValidatePrecision != nil && strings.EqualFold(element, "NUMERIC"):
		element = fmt.Sprintf("NUMERIC(%d,%d)", *field.ValidatePrecision, field.DecimalScale())
	case field.ValidateDimensions != nil && field.TypeRef.Name == ir.VectorScalarName && field.Halfvec:
		element = HalfvecType(*field.ValidateDimensions)
	case field.ValidateDimensions != nil && field.TypeRef.Name == ir.VectorScalarName:
		element = VectorType(*field.ValidateDimensions)
	}
	if field.TypeRef.IsArray {
		return element + "[]"
	}
	return element
}

// VectorType is the column type of a vector of dimensions numbers,
// pgvector's vector(n) (D84).
func VectorType(dimensions int) string {
	return fmt.Sprintf("vector(%d)", dimensions)
}

// HalfvecType is the column type of a vector of dimensions half-precision
// numbers, pgvector's halfvec(n) (@halfvec, #662).
func HalfvecType(dimensions int) string {
	return fmt.Sprintf("halfvec(%d)", dimensions)
}

// vectorBases are the pgvector types an Embedding.Vector's column may be,
// each a list of numbers of fixed dimensions that crosses as the same
// text, [0.5,-1].
var vectorBases = []string{"vector", "halfvec"}

// vectorBase is the pgvector base of a vector(n), halfvec(n) or a list of
// either, and whether the column type is a list; "" for another type.
func vectorBase(columnType string) (base string, list bool) {
	lower := strings.ToLower(strings.TrimSpace(columnType))
	for _, b := range vectorBases {
		if !strings.HasPrefix(lower, b+"(") {
			continue
		}
		switch {
		case strings.HasSuffix(lower, ")[]"):
			return b, true
		case strings.HasSuffix(lower, ")"):
			return b, false
		}
	}
	return "", false
}

// IsVectorType reports whether a column type is a single pgvector vector,
// vector(n) or halfvec(n): the type the vector index methods and nearest
// read.
func IsVectorType(columnType string) bool {
	base, list := vectorBase(columnType)
	return base != "" && !list
}

// IsVectorArrayType reports whether a column type is a 1D list of pgvector
// vectors of fixed dimensions, vector(n)[] or halfvec(n)[] (D84).
func IsVectorArrayType(columnType string) bool {
	base, list := vectorBase(columnType)
	return base != "" && list
}

// IsHalfvecType reports whether a column type is pgvector's halfvec(n) or
// halfvec(n)[] (#662).
func IsHalfvecType(columnType string) bool {
	base, _ := vectorBase(columnType)
	return base == "halfvec"
}

// VectorOpclassPrefix is the prefix of the operator classes a vector index
// over a column of columnType takes, "vector" or "halfvec", which a
// metric's suffix completes (_cosine_ops, _l2_ops, _ip_ops); "" for a type
// no vector index reads.
func VectorOpclassPrefix(columnType string) string {
	base, list := vectorBase(columnType)
	if list {
		return ""
	}
	return base
}

// VectorDimensions is n of a vector(n), halfvec(n) or a list of either, or
// 0 for another type.
func VectorDimensions(columnType string) int {
	base, _ := vectorBase(columnType)
	if base == "" {
		return 0
	}
	var n int
	if _, err := fmt.Sscanf(strings.ToLower(strings.TrimSpace(columnType)), base+"(%d)", &n); err != nil {
		return 0
	}
	return n
}

// IsUnionType reports whether name is a union of schema, whose value, a
// member's object, its column holds as JSON.
func IsUnionType(schema *ir.Schema, name string) bool {
	return schema != nil && schema.Unions[name] != nil
}

// IsJSONFieldType reports whether name is a @jsonField class of schema: a
// type stored as JSON in its parent's column, never a table of its own.
func IsJSONFieldType(schema *ir.Schema, name string) bool {
	if schema == nil {
		return false
	}
	td := schema.Types[name]
	return td != nil && td.JsonField
}
