package behaviorlayout

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// Member is where a version graph's member type lives (#1037): what an
// adapter reads to tell whether an entity key names a live member, and the
// root whose readers may name it. A Comments ref block names a member by
// its entity key, which every ref's row of the entity shares; the row's own
// key names one ref's row of it.
//
// A member is live when a ref of the graph that is not discarded holds a
// row of the entity that is no tombstone, and the root that row names is a
// live row. Each table and column is unquoted, as a [Table]'s are, and is
// the one the graph's descriptor names ([graphdesc]).
type Member struct {
	// Type is the member type's name, as a ref block's schema names it.
	Type string `json:"type"`

	// Table is the member's table.
	Table string `json:"table"`

	// Key is the entity key: the field the loader adds (entityKey), its
	// column and its IR type, the root key's, which the adapter converts a
	// ref block's id to.
	Key Column `json:"key"`

	// Ref is the column of the ref a row overrides the entity on.
	Ref string `json:"ref"`

	// Tombstone is the column that is true on a row that deletes the entity
	// on its ref.
	Tombstone string `json:"tombstone"`

	// Root is the column of the graph's root a row names.
	Root string `json:"root"`

	// RootType is the root's type, RootTable its table and RootKey its key,
	// which the adapter hands a host that keeps reads to a caller.
	RootType  string `json:"rootType"`
	RootTable string `json:"rootTable"`
	RootKey   Column `json:"rootKey"`

	// RootLive is the condition a live root meets, its deletedAt column
	// NULL; absent for a root without deletedAt.
	RootLive *Live `json:"rootLive,omitempty"`

	// RefTable is the graph's ref table, RefKey its key column and
	// RefDiscarded the column a discarded ref has set (deleted_at).
	RefTable     string `json:"refTable"`
	RefKey       string `json:"refKey"`
	RefDiscarded string `json:"refDiscarded"`
}

// membersOf is the layout's Members of schema: each member of each version
// graph, by its type's name, when a table composes Comments, whose ref
// blocks may name one (#1037); nil otherwise, so a schema with no graph, or
// with no conversation, writes the document it wrote before. tables are
// the tables sqlutil models of schema.
func membersOf(schema *ir.Schema, tables []sqlutil.TableModel) (map[string]*Member, error) {
	comments := false
	for _, td := range sqlutil.TableTypes(schema) {
		for _, ref := range td.TableBehaviors() {
			if ref.Name == "Comments" {
				comments = true
			}
		}
	}
	if !comments {
		return nil, nil
	}
	graphs, err := graphdesc.Graphs(schema)
	if err != nil {
		return nil, fmt.Errorf("behaviorlayout: the version graphs a ref block may name a member of: %w", err)
	}
	if len(graphs) == 0 {
		return nil, nil
	}
	model := func(name string) *sqlutil.TableModel {
		for i := range tables {
			if tables[i].Type == name {
				return &tables[i]
			}
		}
		return nil
	}
	out := map[string]*Member{}
	for _, g := range graphs {
		root, refs := model(g.Root.Name), model(g.Name+"Ref")
		if root == nil || refs == nil {
			return nil, fmt.Errorf("behaviorlayout: version graph %s: the schema has no table of its root or of its refs", g.Name)
		}
		rootKey, refKey := keyOf(root), keyOf(refs)
		discarded := refs.AuditColumn(sqlutil.AuditDeletedAt)
		if rootKey.Column != g.Descriptor.Root.Key || refKey.Column == "" || discarded == nil {
			return nil, fmt.Errorf("behaviorlayout: version graph %s: its root's key column, its refs' key column or their deleted_at is missing", g.Name)
		}
		var rootLive *Live
		if deletedAt := root.AuditColumn(sqlutil.AuditDeletedAt); root.SoftDelete && deletedAt != nil {
			rootLive = &Live{Column: deletedAt.Name}
		}
		for i, m := range g.Members {
			kind := g.Descriptor.Kinds[i]
			var key Column
			for _, fd := range m.Type.Fields {
				if fd != nil && fd.Origin == ir.OriginVersionGraph && sqlutil.ColumnNameIn(schema, fd) == kind.Key {
					key = Column{Field: fd.Name, Column: kind.Key, Type: fd.TypeRef.Name, Convert: ConvertOf(fd.TypeRef.Name)}
				}
			}
			if key.Column == "" || kind.Root == "" {
				return nil, fmt.Errorf("behaviorlayout: version graph %s: member %s has no entity key or names no root", g.Name, m.Type.Name)
			}
			out[m.Type.Name] = &Member{
				Type:         m.Type.Name,
				Table:        kind.Table,
				Key:          key,
				Ref:          kind.Ref,
				Tombstone:    kind.Tombstone,
				Root:         kind.Root,
				RootType:     g.Root.Name,
				RootTable:    g.Descriptor.Root.Table,
				RootKey:      rootKey,
				RootLive:     rootLive,
				RefTable:     g.Descriptor.RefTable,
				RefKey:       refKey.Column,
				RefDiscarded: discarded.Name,
			}
		}
	}
	return out, nil
}

// keyOf is the key of a table model as the layout writes one: its field,
// its column and its IR type; the zero Column for a table with none.
func keyOf(model *sqlutil.TableModel) Column {
	for _, c := range model.Columns {
		if c.Key {
			key := Column{Field: c.Field, Column: c.Name, Type: keyType(c)}
			key.Convert = ConvertOf(key.Type)
			return key
		}
	}
	return Column{}
}
