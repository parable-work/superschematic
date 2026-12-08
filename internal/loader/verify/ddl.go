package verify

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The DDL a DB schema declares beyond its tables (D83): the options of an
// @index, and the raw SQL of @rawSql.

// checkIndexOptions refuses an @index option the DDL cannot honor: a
// method or an operator class it does not know, which a data form can
// write; a where or an expression that holds more than one statement;
// and what pgvector does not build (checkVectorIndex, D84).
func checkIndexOptions(schema *ir.Schema, r *Result) {
	scalarTypes := sqlutil.ScalarSQLTypes(schema)
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		for _, idx := range td.Indexes {
			if !idx.HasTableOptions() {
				continue
			}
			label := indexLabel(idx)
			if idx.NullsNotDistinct && !idx.Unique {
				r.errorf(td.Owner, "%s: %s nullsNotDistinct requires unique: true", td.Name, label)
			}
			if idx.Method != "" && !slices.Contains(ir.IndexMethods, idx.Method) {
				r.errorf(td.Owner, "%s: %s method %q is not one of %s", td.Name, label, idx.Method, strings.Join(ir.IndexMethods, ", "))
			}
			if idx.Ops != "" && !sqlutil.ValidOpclass(idx.Ops) {
				r.errorf(td.Owner, "%s: %s ops %q must name an operator class, a lowercase identifier such as gin_trgm_ops", td.Name, label, idx.Ops)
			}
			for _, part := range []struct{ name, sql string }{{"where", idx.Where}, {"expression", idx.Expression}} {
				if part.sql == "" {
					continue
				}
				statements, err := sqlutil.SplitStatements(part.sql)
				switch {
				case err != nil:
					r.errorf(td.Owner, "%s: %s %s: %v", td.Name, label, part.name, err)
				case len(statements) != 1:
					r.errorf(td.Owner, "%s: %s %s must be one SQL expression, with no semicolon", td.Name, label, part.name)
				}
			}
			checkVectorIndex(schema, scalarTypes, td, idx, label, r)
		}
	}
}

// The bounds pgvector holds a vector index's parameters to, and the most
// dimensions it indexes (D84).
const (
	vectorIndexMinM              = 2
	vectorIndexMaxM              = 100
	vectorIndexDefaultM          = 16
	vectorIndexMinEFConstruction = 4
	vectorIndexMaxEFConstruction = 1000
	vectorIndexMinLists          = 1
	vectorIndexMaxLists          = 32768
	vectorIndexMaxDimensions     = 2000
	halfvecIndexMaxDimensions    = 4000
)

// VectorOpclasses are the operator classes a vector index over a vector(n)
// column takes, one per metric nearest orders by: cosine distance,
// Euclidean (L2) distance and negative inner product.
var VectorOpclasses = []string{"vector_cosine_ops", "vector_l2_ops", "vector_ip_ops"}

// HalfvecOpclasses are the operator classes a vector index over a
// halfvec(n) column (@halfvec, #662) takes, one per metric as
// VectorOpclasses.
var HalfvecOpclasses = []string{"halfvec_cosine_ops", "halfvec_l2_ops", "halfvec_ip_ops"}

// checkVectorIndex holds an @index to what pgvector builds (D84): m and
// efConstruction on an hnsw index alone and lists on an ivfflat one, each
// in pgvector's range; and an hnsw or ivfflat index over one key, a vector
// column of at most 2000 dimensions (a halfvec column of at most 4000),
// with no expression, not unique, and with the operator class of the
// metric its queries order by, of the column's type.
func checkVectorIndex(schema *ir.Schema, scalarTypes map[string]string, td *ir.TypeDef, idx ir.IndexDef, label string, r *Result) {
	if (idx.M != nil || idx.EFConstruction != nil) && idx.Method != ir.IndexMethodHNSW {
		r.errorf(td.Owner, "%s: %s sets m or efConstruction, which are the hnsw method's; set method: \"hnsw\" or leave them out", td.Name, label)
	}
	if idx.Lists != nil && idx.Method != ir.IndexMethodIVFFlat {
		r.errorf(td.Owner, "%s: %s sets lists, which is the ivfflat method's; set method: \"ivfflat\" or leave it out", td.Name, label)
	}
	m := vectorIndexDefaultM
	if idx.M != nil {
		m = *idx.M
		if m < vectorIndexMinM || m > vectorIndexMaxM {
			r.errorf(td.Owner, "%s: %s m is %d; pgvector takes %d to %d", td.Name, label, m, vectorIndexMinM, vectorIndexMaxM)
		}
	}
	if ef := idx.EFConstruction; ef != nil && (*ef < vectorIndexMinEFConstruction || *ef > vectorIndexMaxEFConstruction || *ef < 2*m) {
		r.errorf(td.Owner, "%s: %s efConstruction is %d; pgvector takes %d to %d, and at least twice m (%d)", td.Name, label, *ef, vectorIndexMinEFConstruction, vectorIndexMaxEFConstruction, m)
	}
	if lists := idx.Lists; lists != nil && (*lists < vectorIndexMinLists || *lists > vectorIndexMaxLists) {
		r.errorf(td.Owner, "%s: %s lists is %d; pgvector takes %d to %d", td.Name, label, *lists, vectorIndexMinLists, vectorIndexMaxLists)
	}
	if idx.Method != ir.IndexMethodHNSW && idx.Method != ir.IndexMethodIVFFlat {
		return
	}
	switch {
	case len(idx.Keys) != 1:
		r.errorf(td.Owner, "%s: %s uses the %s method, which indexes one vector column; list one key", td.Name, label, idx.Method)
	case idx.Expression != "":
		r.errorf(td.Owner, "%s: %s uses the %s method over an expression; a vector index covers its vector column itself", td.Name, label, idx.Method)
	case idx.Unique:
		r.errorf(td.Owner, "%s: %s uses the %s method, which cannot be unique", td.Name, label, idx.Method)
	}
	// The operator classes of the key's column type: a halfvec column's
	// when the key is one, else a vector column's.
	opclasses, maxDimensions := VectorOpclasses, vectorIndexMaxDimensions
	for _, key := range idx.Keys {
		if fd := indexKeyField(td, key); fd != nil && sqlutil.VectorOpclassPrefix(sqlutil.ColumnType(schema, fd, scalarTypes)) == "halfvec" {
			opclasses, maxDimensions = HalfvecOpclasses, halfvecIndexMaxDimensions
		}
	}
	if !slices.Contains(opclasses, idx.Ops) {
		r.errorf(td.Owner, "%s: %s uses the %s method, whose ops names the metric its nearest-neighbour queries order by: %s", td.Name, label, idx.Method, strings.Join(opclasses, ", "))
	}
	for _, key := range idx.Keys {
		fd := indexKeyField(td, key)
		if fd == nil {
			continue // checkIndexKeys refuses the key.
		}
		column := sqlutil.ColumnType(schema, fd, scalarTypes)
		switch {
		case !isVectorColumn(column):
			r.errorf(td.Owner, "%s: %s uses the %s method, which indexes a vector column, and %s.%s is %s; a vector column is an Embedding.Vector with dimensions, Validate<Embedding.Vector, { dimensions: 1024 }>", td.Name, label, idx.Method, td.Name, fd.Name, column)
		case sqlutil.VectorDimensions(column) > maxDimensions && !sqlutil.IsHalfvecType(column) && sqlutil.VectorDimensions(column) <= halfvecIndexMaxDimensions:
			r.errorf(td.Owner, "%s: %s uses the %s method on %s.%s, a %s; pgvector indexes vectors of at most %d dimensions, and half-precision ones of at most %d: store it as halfvec(%d) with @halfvec", td.Name, label, idx.Method, td.Name, fd.Name, column, vectorIndexMaxDimensions, halfvecIndexMaxDimensions, sqlutil.VectorDimensions(column))
		case sqlutil.VectorDimensions(column) > maxDimensions:
			r.errorf(td.Owner, "%s: %s uses the %s method on %s.%s, a %s; pgvector indexes vectors of at most %d dimensions", td.Name, label, idx.Method, td.Name, fd.Name, column, maxDimensions)
		}
	}
}

// checkVectorColumns holds a table's or queue's Embedding.Vector fields to the
// columns pgvector stores (D84): a single vector with dimensions, vector(n), or
// a 1D list of vectors with dimensions, vector(n)[]. A vector without
// dimensions has no column type; JSON holds it as JsonField<T> or in a
// @jsonField type. @halfvec (#662) stores such a column as halfvec(n) or
// halfvec(n)[], and is refused on any other field: one that is no
// Embedding.Vector, one JSON holds, and one of a type that gets no column.
func checkVectorColumns(schema *ir.Schema, r *Result) {
	scalarTypes := sqlutil.ScalarSQLTypes(schema)
	seen := make(map[string]bool)
	for _, td := range append(sqlutil.TableTypes(schema), schema.Queues()...) {
		if seen[td.Name] {
			continue
		}
		seen[td.Name] = true
		for _, fd := range td.Fields {
			if fd.Halfvec {
				checkHalfvecField(schema, scalarTypes, td, fd, r)
			}
			// An Encrypted<T> vector is refused as one (D85): Encrypted<T>
			// seals text alone.
			if fd.TypeRef.Name != ir.VectorScalarName || fd.EncryptedAtRest {
				continue
			}
			column := sqlutil.ColumnType(schema, fd, scalarTypes)
			switch {
			case column == "JSONB":
			case isVectorColumn(column), sqlutil.IsVectorArrayType(column):
			default:
				r.errorf(td.Owner, "%s.%s is an %s with no dimensions, so its column has no type: declare them, Validate<%s, { dimensions: 1024 }>, a vector(1024) column", td.Name, fd.Name, ir.VectorScalarName, ir.VectorScalarName)
			}
		}
	}
	// @halfvec on a type that gets no column: an API type, a @jsonField
	// type, a projection. A base class's fields are its tables' columns,
	// which the loop above holds to it.
	bases := codegen.BaseTypeNames(schema)
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if seen[td.Name] || bases[td.Name] {
			continue
		}
		for _, fd := range td.Fields {
			if fd.Halfvec {
				r.errorf(td.Owner, "%s.%s is @halfvec, which stores a table's or a queue's vector column, and %s gets no column; leave @halfvec out", td.Name, fd.Name, td.Name)
			}
		}
	}
}

// checkHalfvecField holds a @halfvec field of a table or queue td to what
// halfvec(n) stores (#662): an Embedding.Vector, alone or in a list, kept
// in a column of its own, not JSON and not sealed. A vector without
// dimensions is checkVectorColumns' to refuse.
func checkHalfvecField(schema *ir.Schema, scalarTypes map[string]string, td *ir.TypeDef, fd *ir.FieldDef, r *Result) {
	switch column := sqlutil.ColumnType(schema, fd, scalarTypes); {
	case fd.TypeRef.Name != ir.VectorScalarName:
		r.errorf(td.Owner, "%s.%s is @halfvec, which stores an %s, and it is %s; leave @halfvec out", td.Name, fd.Name, ir.VectorScalarName, fd.TypeRef.Name)
	case fd.EncryptedAtRest:
		// An Encrypted<T> vector is refused as one (D85).
	case column == "JSONB":
		r.errorf(td.Owner, "%s.%s is @halfvec, and JSON holds it, which has no halfvec; leave @halfvec out, or store the vector in a column of its own", td.Name, fd.Name)
	case (td.VersionGraph != nil || td.GraphMember != nil) && fd.ConflictUnit != ir.ConflictUnitExcluded:
		// A version graph hashes and merges a value as it was written,
		// and halfvec(n) keeps a rounded one.
		r.errorf(td.Owner, "%s.%s is @halfvec, which rounds each number it stores, and %s is in a version graph, whose content is the value as written; leave @halfvec out, or exclude the field with @conflictUnit(\"excluded\")", td.Name, fd.Name, td.Name)
	}
}

// isVectorColumn reports whether a column type is pgvector's vector(n) or
// halfvec(n), which the vector index methods read.
func isVectorColumn(columnType string) bool {
	return sqlutil.IsVectorType(columnType)
}

// indexKeyField returns the field of td an @index key resolves to, or nil.
func indexKeyField(td *ir.TypeDef, key string) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd.Name == key {
			return fd
		}
	}
	return nil
}

// checkRawSQL refuses @rawSql on a type that gets no table, which is where
// the decorator lives (a base class, a @jsonField type, a queue's message,
// a projection), and every problem sqlutil.CheckRawSQL
// finds: a piece the DDL could not place, or could not run again when it
// changes.
func checkRawSQL(schema *ir.Schema, r *Result) {
	bases := codegen.BaseTypeNames(schema)
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if len(td.RawSQL) == 0 {
			continue
		}
		var on string
		switch {
		case td.Role == ir.RoleProjection:
			on = "a @projection"
		case td.Role != ir.RoleDBTable:
			on = "a type of role " + string(td.Role)
		case td.JsonField:
			on = "a @jsonField type"
		case td.Queue != nil:
			on = "a @queue message"
		case bases[td.Name]:
			on = "a base class"
		default:
			continue
		}
		r.errorf(td.Owner, "%s: @rawSql is on %s, which gets no table; write it on a table of the service", td.Name, on)
	}
	for _, err := range sqlutil.CheckRawSQL(schema) {
		r.errorf("", "%s", err)
	}
}

// checkRelationSetDefault refuses a required relation with onDelete "SET
// DEFAULT" whose default the FK column's DDL cannot carry (D83): either the
// default literal does not match the referenced key's SQL type (for example
// a non-UUID default for a UUID key) or column_defaults is off in the
// naming policy.
func checkRelationSetDefault(schema *ir.Schema, in Input, r *Result) {
	scalarTypes := sqlutil.ScalarSQLTypes(schema)
	policy := sqlutil.DDLPolicyOf(in.Naming.OrDefault())
	for _, td := range sqlutil.TableTypes(schema) {
		for _, f := range td.Fields {
			if f.Relation == nil || f.Relation.OnDelete != "SET DEFAULT" || !f.Required || f.Default == nil {
				continue
			}
			if f.JsonField || f.TypeRef.IsMap || f.TypeRef.IsArray {
				continue
			}
			colType := relationColumnSQLType(schema, f, scalarTypes)
			if _, ok := policy.ColumnDefault(f, colType, false); !ok {
				if policy.NoColumnDefaults {
					r.errorf(td.Owner, `%s.%s relation onDelete "SET DEFAULT" on a required relation needs a column DEFAULT, but sql.column_defaults is off`, td.Name, f.Name)
				} else {
					r.errorf(td.Owner, `%s.%s relation onDelete "SET DEFAULT" default %q cannot be written as a SQL DEFAULT for foreign key type %s`, td.Name, f.Name, *f.Default, colType)
				}
			}
		}
	}
}

func relationColumnSQLType(schema *ir.Schema, f *ir.FieldDef, scalarTypes map[string]string) string {
	if target := schema.Types[f.TypeRef.Name]; target != nil && !target.JsonField && target.Role == ir.RoleDBTable {
		for _, kf := range target.Fields {
			if kf.Key {
				return sqlutil.ColumnType(schema, kf, scalarTypes)
			}
		}
		for _, kf := range target.Fields {
			if kf.Name == "id" {
				return sqlutil.ColumnType(schema, kf, scalarTypes)
			}
		}
		return "UUID"
	}
	return sqlutil.ColumnType(schema, f, scalarTypes)
}
