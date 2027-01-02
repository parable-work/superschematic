package graphdesc

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// FacadeKind describes one kind of a typed version graph.
type FacadeKind struct {
	Kind     string // descriptor kind name
	Member   string // name in the generated tree and edits
	TypeName string // schema type holding the rows
	Columns  []FacadeColumn
}

// FacadeColumn pairs a canonical row column with its field's JSON name.
type FacadeColumn struct {
	Column string
	Field  string
	// RelationKey is the key field of a to-one relation's target. The
	// column holds the key while the typed field holds the target.
	RelationKey string
	// Write is set for columns the typed upsert supplies. The engine and
	// its adapter supply the other columns.
	Write bool
}

// FacadeKind lists the columns of member i in field order. Each generator
// names its tree member and the version field it adds to the type. An
// empty versionField omits that synthetic field.
func (g Graph) FacadeKind(schema *ir.Schema, i int, memberName, versionField string) (FacadeKind, error) {
	member, described := g.Members[i], g.Descriptor.Kinds[i]
	td := member.Type
	kind := FacadeKind{Kind: member.Kind, Member: memberName, TypeName: td.Name}
	for _, fd := range td.Fields {
		column := Column(schema, fd)
		if _, ok := described.Columns[column]; !ok {
			// A list of relations, which a join or the other table holds.
			continue
		}
		info := FacadeColumn{Column: column, Field: fd.Name}
		if target := RelationTarget(schema, fd); target != nil {
			key := sqlutil.KeyFieldOf(target)
			if key == nil || key.Name == "" {
				return FacadeKind{}, fmt.Errorf("%s.%s: the relation to %s needs a key field", td.Name, fd.Name, target.Name)
			}
			info.RelationKey = key.Name
		}
		if column == described.Version {
			versionField = "" // Already present in the schema.
		}
		info.Write = !fd.Key && !fd.InternalMetadata && !IsAuditField(fd.Name) &&
			column != member.RootColumn && column != described.Ref && column != described.Tombstone
		kind.Columns = append(kind.Columns, info)
	}
	if versionField != "" {
		kind.Columns = append(kind.Columns, FacadeColumn{Column: described.Version, Field: versionField})
	}
	return kind, nil
}

// IsAuditField reports whether the adapter owns this audit field.
func IsAuditField(name string) bool {
	return sqlutil.AuditField(name)
}
