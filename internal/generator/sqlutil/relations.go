package sqlutil

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// The relations a read includes and a filter reaches through (D90): a
// table's to-one relations to the tables of its schema, and its one-to-many
// ones, its @hasMany fields and the to-one relations of other tables that
// point at it. Both ORMs read a relation's rows with the target's own find,
// whose statements TableStatementsOf writes, so an include sends what a
// find of the target sends, and a filter through a relation is one
// condition of the row's own WHERE, which a page's keyset and order leave
// as they are.

// ManyLimit is the rows a one-to-many include reads of a relation for a
// read's rows: the Go ORM's hydration of a @hasMany field reads them all, up
// to this many.
const ManyLimit = 1000000

// ToOne is a to-one relation of a table to a table of its schema: include
// loads the row its foreign key names, and a filter through it keeps the
// rows whose relation points at a live row of the target that the target's
// filter finds.
type ToOne struct {
	// Field is the relation field, Column its foreign key's column,
	// unquoted, and Target the table type it points at.
	Field  string
	Column string
	Target string

	// Nullable is a relation whose foreign key may be null. Optional is a
	// relation an include may find no row of: one that is Nullable, or
	// whose target is soft-deletable, since an include, as a find, leaves
	// the target's deleted rows out.
	Nullable bool
	Optional bool

	// Probe is the condition of a filter through the relation: the foreign
	// key, qualified by the table, in the keys of the target's rows of the
	// WHERE %s, which the target's filter writes, then TargetLive. A row
	// whose foreign key is null is not in it. The subquery names the target
	// by its table, and nothing outside it, so a filter through a relation
	// of a table to itself, or through a path of them, reads each level's
	// own rows.
	Probe string
	// TargetLive leaves the target's deleted rows out of the probe: the
	// target's LiveCondition, empty for a target without deletedAt.
	TargetLive string

	// QuotedColumn is Column quoted for SQL, and TargetTable, TargetKey and
	// TargetDeletedAt are the target's quoted SQL identifiers used when
	// LEFT JOINing through the relation for ORDER BY (#664).
	QuotedColumn    string
	TargetTable     string
	TargetKey       string
	TargetDeletedAt string
}

// JoinTable describes the join table backing a @manyToMany relation, as
// sqlgen's buildJoinTable writes it: <owner>_<target>, with columns
// <owner>_id and <target>_id, plus tenant_id when either table is
// @tenantScoped.
type JoinTable struct {
	Table              string
	QuotedTable        string
	OwnerColumn        string
	QuotedOwnerColumn  string
	TargetColumn       string
	QuotedTargetColumn string
	TenantScoped       bool
	// Pairs reads (owner_id, target_id) pairs for owner keys in IN (%s),
	// with an optional extra WHERE suffix %s (e.g. tenant_id filter),
	// filtering out soft-deleted target rows when the target has deletedAt,
	// ordered deterministically and bounded by ManyLimit.
	Pairs string
	// Probe is the condition of a filter through the @manyToMany relation:
	// owner.key IN (SELECT join.owner_col FROM join INNER JOIN target ON
	// target.key = join.target_col[ AND tenant join]%s).
	Probe string
}

// ToMany is a one-to-many or many-to-many relation of a table: for a
// one-to-many relation, include loads the rows of Source whose to-one
// relation Field, whose foreign key's column is Column, points at the
// table's row; for a @manyToMany relation (Join != nil), include reads
// pairs from the join table and loads the live rows of Source they name.
type ToMany struct {
	// Name is the include's member: the table's @hasMany or @manyToMany
	// field when one holds the rows, else Source in the plural, in camel case
	// (notes), with By and Field in Pascal case when Source points at the
	// table through more than one field or the plural is taken
	// (lineItemsBySubCategory), else the reference's filter name.
	Name       string
	Source     string
	Field      string
	Column     string
	HasMany    bool
	ManyToMany bool
	Join       *JoinTable
}

// attachRelations gives each table its to-one relations, in column order,
// and its one-to-many ones: its @hasMany fields in schema order, each
// through the first to-one relation of its target that points back, as
// the Go ORM hydrates one, then the references no @hasMany field holds, in
// the order of their filters.
func attachRelations(tables []TableModel) {
	byType := make(map[string]*TableModel, len(tables))
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	for i := range tables {
		table := &tables[i]
		for _, c := range table.Columns {
			target := byType[c.Relation]
			if c.Relation == "" || target == nil {
				continue
			}
			rel := ToOne{
				Field:        c.Field,
				Column:       c.Name,
				Target:       target.Type,
				Nullable:     !c.Required,
				Optional:     !c.Required || target.SoftDelete,
				Probe:        c.Qualified + " IN (SELECT " + Qualify(target.Name, target.Key) + " FROM " + target.Quoted + "%s)",
				QuotedColumn: c.Quoted,
				TargetTable:  target.Quoted,
				TargetKey:    QuoteIdentifier(target.Key),
			}
			if target.SoftDelete {
				rel.TargetLive = target.Quoted + "." + target.AuditQuoted(AuditDeletedAt) + " IS NULL"
				rel.TargetDeletedAt = target.AuditQuoted(AuditDeletedAt)
			}
			table.ToOne = append(table.ToOne, rel)
		}
	}
	for i := range tables {
		table := &tables[i]
		taken := map[string]bool{}
		for _, c := range table.Columns {
			taken[c.Field] = true
			if c.Relation != "" {
				taken[c.Field+"Id"] = true
			}
		}
		held := map[string]bool{}
		for _, rel := range table.HasMany {
			source := byType[rel.Target]
			if source == nil {
				continue
			}
			for _, c := range source.Columns {
				if c.Relation != table.Type {
					continue
				}
				table.ToMany = append(table.ToMany, ToMany{Name: rel.Field, Source: source.Type, Field: c.Field, Column: c.Name, HasMany: true})
				taken[rel.Field] = true
				held[source.Type+"."+c.Field] = true
				break
			}
		}
		for _, rel := range table.ManyToMany {
			target := byType[rel.Target]
			if target == nil || table.Name == target.Name || taken[rel.Field] {
				// Skip unknown targets, self-joins whose join-table columns
				// collide (<owner>_id == <target>_id, matching mergeHiddenSteps),
				// and names already taken.
				continue
			}
			joinName := table.Name + "_" + target.Name
			quotedJoin := QuoteIdentifier(joinName)
			ownerCol := table.Name + "_id"
			targetCol := target.Name + "_id"
			quotedOwnerCol := QuoteIdentifier(ownerCol)
			quotedTargetCol := QuoteIdentifier(targetCol)
			qualOwnerCol := Qualify(joinName, ownerCol)
			qualTargetCol := Qualify(joinName, targetCol)
			targetKey := Qualify(target.Name, target.Key)
			joinTenantScoped := table.TenantScoped || target.TenantScoped

			joinOn := targetKey + " = " + qualTargetCol
			if table.TenantScoped {
				joinOn += " AND " + Qualify(joinName, ir.TenantIDColumn) + " = " + Qualify(table.Name, ir.TenantIDColumn)
			}
			if target.TenantScoped {
				joinOn += " AND " + Qualify(joinName, ir.TenantIDColumn) + " = " + Qualify(target.Name, ir.TenantIDColumn)
			}
			probe := Qualify(table.Name, table.Key) + " IN (SELECT " + qualOwnerCol + " FROM " + quotedJoin + " INNER JOIN " + target.Quoted + " ON " + joinOn + "%s)"

			var pairs string
			if target.SoftDelete {
				pairsOn := targetKey + " = " + qualTargetCol
				if target.TenantScoped {
					pairsOn += " AND " + Qualify(joinName, ir.TenantIDColumn) + " = " + Qualify(target.Name, ir.TenantIDColumn)
				}
				pairs = fmt.Sprintf(
					"SELECT %s, %s FROM %s INNER JOIN %s ON %s WHERE %s IN (%%s) AND %s.%s IS NULL%%s ORDER BY %s, %s LIMIT %d",
					qualOwnerCol, qualTargetCol, quotedJoin, target.Quoted, pairsOn,
					qualOwnerCol, target.Quoted, target.AuditQuoted(AuditDeletedAt),
					qualOwnerCol, qualTargetCol, ManyLimit,
				)
			} else {
				pairs = fmt.Sprintf(
					"SELECT %s, %s FROM %s WHERE %s IN (%%s)%%s ORDER BY %s, %s LIMIT %d",
					qualOwnerCol, qualTargetCol, quotedJoin,
					qualOwnerCol,
					qualOwnerCol, qualTargetCol, ManyLimit,
				)
			}

			table.ToMany = append(table.ToMany, ToMany{
				Name:       rel.Field,
				Source:     target.Type,
				ManyToMany: true,
				Join: &JoinTable{
					Table:              joinName,
					QuotedTable:        quotedJoin,
					OwnerColumn:        ownerCol,
					QuotedOwnerColumn:  quotedOwnerCol,
					TargetColumn:       targetCol,
					QuotedTargetColumn: quotedTargetCol,
					TenantScoped:       joinTenantScoped,
					Pairs:              pairs,
					Probe:              probe,
				},
			})
			taken[rel.Field] = true
		}
		through := map[string]int{}
		for _, ref := range table.ReferencedBy {
			through[ref.Source]++
		}
		for _, ref := range table.ReferencedBy {
			if held[ref.Source+"."+ref.Field] {
				continue
			}
			plural := codegen.ToCamelCase(codegen.ToPlural(codegen.ToKebabCase(ref.Source)))
			candidates := []string{plural + "By" + codegen.ToPascalCase(ref.Field), lowerFirstRune(ref.Filter)}
			if through[ref.Source] == 1 {
				candidates = append([]string{plural}, candidates...)
			}
			for _, name := range candidates {
				if taken[name] {
					continue
				}
				taken[name] = true
				column := ""
				if source := byType[ref.Source]; source != nil {
					for _, c := range source.Columns {
						if c.Field == ref.Field {
							column = c.Name
						}
					}
				}
				table.ToMany = append(table.ToMany, ToMany{Name: name, Source: ref.Source, Field: ref.Field, Column: column})
				break
			}
		}
	}
}

// lowerFirstRune is s with its first letter in lower case.
func lowerFirstRune(s string) string {
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return s
	}
	return string(s[0]+'a'-'A') + s[1:]
}

// ToOneOf returns the table's to-one relation through field, or nil.
func (t *TableModel) ToOneOf(field string) *ToOne {
	for i := range t.ToOne {
		if t.ToOne[i].Field == field {
			return &t.ToOne[i]
		}
	}
	return nil
}

// ToManyNamed returns the table's one-to-many relation named name, or nil.
func (t *TableModel) ToManyNamed(name string) *ToMany {
	for i := range t.ToMany {
		if t.ToMany[i].Name == name {
			return &t.ToMany[i]
		}
	}
	return nil
}
