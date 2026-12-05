package ormgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// A projection the ORM reads (D90): projections.go declares its row, a
// struct of the ORM's package, its filter, its sort and page types, and a
// read-only repository over its view, whose statements are sqlutil's
// TableStatementsOf of the view as sqlutil.ViewsOf models it, the
// statements the TypeScript repository runs too. Database.<Type>() reads
// it over the pool, and <Type>In(tx) in a transaction.

// ProjectionRepository is a projection's repository.
type ProjectionRepository struct {
	// TypeName is the projection's type, Name its repository's,
	// Relation the view as a reader names it, QuotedRelation the SQL-quoted
	// view name, Doc the class's comment, and Materialized whether the view
	// is a PostgreSQL MATERIALIZED VIEW (#664).
	TypeName       string
	Name           string
	Relation       string
	QuotedRelation string
	Doc            string
	Materialized   bool

	// Fields are the view's columns, Members them as the scan templates
	// read them, Key the key's field and SortFields the fields FindPage
	// orders by, the key first.
	Fields     []Field
	Members    []ColumnMember
	Key        Field
	SortFields []Field

	// SQL are the view's statements, of which the repository runs the
	// reads.
	SQL sqlutil.TableStatements

	// Source is the table the view reads its rows from. SearchCondition is
	// the condition of one word of the filter's SearchText on the source's
	// search column, and SearchProbe the condition the words' conditions
	// sit in, the view's key in the keys of the source's rows they keep
	// (D99); both empty on a view with no search text.
	Source          string
	SearchCondition string
	SearchProbe     string

	// QualifiedKey is the view's key column, qualified, and Audience its
	// source's audience, which a read of the view keeps to (D156, D180):
	// its probe holds the view to the source's rows the caller sees. Nil
	// for a view of a source no audience holds.
	QualifiedKey string
	Audience     *sqlutil.AudienceModel
}

// Comment is the row struct's doc comment: what it is, then the class's
// comment, each line commented.
func (p ProjectionRepository) Comment() string {
	out := "// " + p.TypeName + " is a row of the " + p.Relation + " view (D90)."
	if p.Doc != "" {
		out += "\n//"
		for _, line := range strings.Split(p.Doc, "\n") {
			out += "\n// " + strings.TrimSpace(line)
		}
	}
	return out
}

// SortFieldList names the sort fields, as Parse<Type>Sort's error lists
// them, as a table's repository does (Repository.SortFieldList).
func (p ProjectionRepository) SortFieldList() string {
	return Repository{SortFields: p.SortFields}.SortFieldList()
}

// SortExample is the sort field a doc comment shows.
func (p ProjectionRepository) SortExample() string {
	return Repository{SortFields: p.SortFields}.SortExample()
}

// StructType is the field's type in a projection's row struct: what the
// scan templates write into it, a pointer for a nullable enum, scalar or
// boolean, a slice for a list, the value otherwise.
func (f Field) StructType() string {
	switch {
	case f.IsArray:
		return "[]" + f.GoType
	case f.IsNullableEnum || f.IsNullableScalar || f.IsNullableBool:
		return "*" + f.GoType
	}
	return f.GoType
}

// FilterType is the Go filter of the field's column, or "" for a column it
// holds no condition on: query.go's filter of its kind.
func (f Field) FilterType() string {
	switch f.FilterKind {
	case sqlutil.FilterUUID:
		return "UUIDFilter"
	case sqlutil.FilterString, sqlutil.FilterJSON:
		return "StringFilter"
	case sqlutil.FilterInt:
		return "Int64Filter"
	case sqlutil.FilterFloat:
		return "FloatFilter"
	case sqlutil.FilterBool:
		return "BoolFilter"
	case sqlutil.FilterDateTime:
		return "DateTimeFilter"
	case sqlutil.FilterDate:
		return "DateFilter"
	case sqlutil.FilterDuration:
		return "DurationFilter"
	case sqlutil.FilterPoint:
		return "GeoPointFilter"
	case sqlutil.FilterDecimal:
		return "DecimalFilter"
	case sqlutil.FilterUUIDList:
		return "ArrayUUIDFilter"
	case sqlutil.FilterStringList:
		return "ArrayStringFilter"
	case sqlutil.FilterIntList:
		return "ArrayInt64Filter"
	case sqlutil.FilterFloatList:
		return "ArrayFloatFilter"
	case sqlutil.FilterBoolList:
		return "ArrayBoolFilter"
	case sqlutil.FilterDateTimeList:
		return "ArrayDateTimeFilter"
	case sqlutil.FilterDateList:
		return "ArrayDateFilter"
	case sqlutil.FilterDurationList:
		return "ArrayDurationFilter"
	case sqlutil.FilterDecimalList:
		return "ArrayDecimalFilter"
	}
	return ""
}

// ProjectionsUse reports whether projections.go uses the package what
// names: "sql" for a nullable text column's sql.NullString, "pgconn" for a
// materialized view's Refresh Exec call (#664), "pgtype" for a date's or a
// point's scan, "time" for an interval's or a time key's, and "types" for a
// column of a scalar or an enum of the types package.
func (o *ORMOutput) ProjectionsUse(what string) bool {
	if what == "pgconn" {
		return o.ProjectionsHaveMaterialized()
	}
	for _, p := range o.Projections {
		for _, f := range p.Fields {
			switch what {
			case "sql":
				if !f.IsRequired && !f.IsArray && f.GoType == "string" && !f.IsNullableBool && !f.IsJSONField && !f.IsDateLike && !f.IsInterval && !f.IsGeoPoint && !f.IsVector {
					return true
				}
			case "pgtype":
				if f.IsGeoPoint || f.IsGeoPointList || (f.IsDateLike && !f.IsArray && !f.IsJSONField && !f.IsVector) {
					return true
				}
			case "time":
				if f.IsInterval || (f.Name == p.Key.Name && f.IsDateTimeScalar) {
					return true
				}
			case "types":
				if strings.Contains(f.StructType(), "types.") {
					return true
				}
			}
		}
	}
	return false
}

// ProjectionsHaveMaterialized reports whether any projection repository is
// backed by a materialized view (#664).
func (o *ORMOutput) ProjectionsHaveMaterialized() bool {
	for _, p := range o.Projections {
		if p.Materialized {
			return true
		}
	}
	return false
}

// projectionRepositories are the repositories of schema's projections with
// a key, sorted by name, each column classified as a table's column of its
// type (extractField), then held to the view sqlutil models: the same
// columns, filters and sorts.
func projectionRepositories(schema *ir.Schema, dependencies map[string]*ir.Schema, scalars map[string]scalarLookup, unions map[string]bool, shapes codegen.GoOptionalShapes) ([]ProjectionRepository, error) {
	views, err := sqlutil.ViewsOf(schema, dependencies)
	if err != nil {
		return nil, err
	}
	enumNames := sqlutil.EnumNames(schema, dependencies)
	var out []ProjectionRepository
	for i := range views {
		view := &views[i]
		td := schema.Types[view.Type]
		p := ProjectionRepository{
			TypeName:       view.Type,
			Name:           view.Type + "Repository",
			Relation:       td.Projection.Relation(),
			QuotedRelation: view.Quoted,
			Doc:            codegen.DocText(td.Description, td.Comment),
			Materialized:   view.Materialized,
			SQL:            sqlutil.TableStatementsOf(view),
			Source:         td.Projection.Source,
			// A view whose source has search fields searches the source's
			// search column (D99).
			SearchCondition: sqlutil.SearchConditionOf(view),
			SearchProbe:     view.SearchProbe,
			Audience:        view.Audience,
		}
		if key := view.KeyColumn(); key != nil {
			p.QualifiedKey = key.Qualified
		}
		if err := p.SQL.CheckFormats(); err != nil {
			return nil, err
		}
		for _, fd := range td.Fields {
			field := extractField(fd, schema, scalars, unions, shapes)
			// A view's column is no table's audit field or key, whatever
			// its name: it reads, filters and sorts as its type does.
			field.IsAuditField, field.IsAuditTimestamp, field.IsPrimaryKey = false, false, false
			if enumNames[field.IRType] && !field.IsEnum {
				field.IsEnum = true
				field.IsNullableEnum = !field.IsRequired && !field.IsArray && !field.IsMap
			}
			column := view.Column(field.DBName)
			if column == nil {
				return nil, fmt.Errorf("ormgen: projection %s's field %s has no column %s in the view sqlutil models", view.Type, fd.Name, field.DBName)
			}
			if field.IsJSONField && field.IsUnion {
				field.JSONUnionDecoder = "decode" + td.Name + codegen.ToPascalCase(field.Name) + "JSONUnion"
				if v := codegen.VariantFieldOf(td, fd, schema, dependencies); v != nil {
					field.VariantByFunc = codegen.ToCamelCase(td.Name) + codegen.ToPascalCase(field.Name) + "VariantBy"
				}
			}
			field.FilterKind = goFilterKind(column.Filter)
			field.SQL = sqlutil.ColumnStatementsOf(column)
			field.Sortable = column.Sortable
			field.SortNulls = column.Sortable && !column.Required
			p.Fields = append(p.Fields, field)
		}
		// A variant field's sibling (D149) may come after it, so its reader is
		// written once every field is known.
		for i := range p.Fields {
			field := &p.Fields[i]
			if field.VariantByFunc == "" {
				continue
			}
			var fieldDef *ir.FieldDef
			for _, fd := range td.Fields {
				if fd.Name == field.Name {
					fieldDef = fd
				}
			}
			v := codegen.VariantFieldOf(td, fieldDef, schema, dependencies)
			for _, by := range p.Fields {
				if v == nil || by.Name != v.By.Name {
					continue
				}
				ref := "entity." + codegen.ToPascalCase(by.Name)
				field.VariantByDBName = by.DBName
				if by.IsNullableEnum || by.IsNullableBool || by.IsNullableScalar {
					field.VariantByBody = "if " + ref + " == nil {\n\t\treturn \"\"\n\t}\n\treturn string(*" + ref + ")"
				} else {
					field.VariantByBody = "return string(" + ref + ")"
				}
			}
			if field.VariantByBody == "" {
				return nil, fmt.Errorf("ormgen: projection %s's field %s is a variant field whose sibling is no column of the view", view.Type, field.Name)
			}
		}
		for i := range p.Fields {
			p.Members = append(p.Members, ColumnMember{Field: &p.Fields[i]})
			if p.Fields[i].Name == view.KeyField {
				p.Key = p.Fields[i]
			}
		}
		p.SortFields = append(p.SortFields, p.Key)
		for _, f := range p.Fields {
			if f.Sortable && f.Name != view.KeyField {
				p.SortFields = append(p.SortFields, f)
			}
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b ProjectionRepository) int {
		switch {
		case a.TypeName < b.TypeName:
			return -1
		case a.TypeName > b.TypeName:
			return 1
		}
		return 0
	})
	return out, nil
}
