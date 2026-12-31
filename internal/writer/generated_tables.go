package writer

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/sentinel"
	"github.com/parable-work/superschematic/internal/writer/tswriter"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// generatedTablesBase is the extension-free base of the file
// GeneratedTables renders, beside the service's schema files.
const generatedTablesBase = "src/tables.generated"

// generatedTablesHeader opens the file GeneratedTables renders.
const generatedTablesHeader = sentinel.TablesMarker + `
//
// The tables this schema's version graphs generate, declared with the
// fields the loader gives them, so another schema can name one: an API's
// view is @source(<Table>), imported from this package. The loader does
// not read this file; the @versionGraph and @graphMember declarations are
// what make the tables.
`

// GeneratedTables renders, as TypeScript, the tables and enums the loader
// generates for the version graphs of a TypeScript DB schema
// (ir.OriginVersionGraph): <Root>Ref, <Root>Commit, <Root>Patch,
// <Root>Release, <Root>SnapshotEntry, each released member's
// <Member>Released, and the two enums (#1031). No schema file declares
// them, so without this file a TypeScript API schema has no class to name
// in @source. Each class holds the table's fields with their types, which
// is what the reader flattens a @source target to; what the tables are in
// the database (their indexes, their history, their queues) stays with the
// loader's expansion.
//
// It returns nil for a schema with no version graph, and for one with a
// definition a data-form file declares, whose types a TypeScript file
// cannot import.
func GeneratedTables(schema *ir.Schema, reg *registry.Registry) ([]byte, error) {
	if schema == nil || schema.Kind != ir.SchemaKindDB {
		return nil, nil
	}
	doc := &schemafile.Document{Name: schema.Name, Kind: schema.Kind, Types: map[string]*ir.TypeDef{}, Enums: map[string]*ir.EnumDef{}}
	for name, td := range schema.Types {
		if td.Origin != ir.OriginVersionGraph {
			continue
		}
		fields := make([]*ir.FieldDef, 0, len(td.Fields))
		for _, fd := range td.Fields {
			copied := *fd
			// What a field is in the database stays with the expansion.
			copied.Unique, copied.SearchField, copied.DistinctNull = false, false, false
			switch {
			case copied.IsForeignKey():
				copied.Relation = nil
			case copied.Relation != nil:
				copied.Relation = &ir.RelationDef{Type: copied.Relation.Type}
			}
			fields = append(fields, &copied)
		}
		doc.Types[name] = &ir.TypeDef{Name: td.Name, Comment: td.Comment, Role: td.Role, Fields: fields}
	}
	for name, def := range schema.Enums {
		if def.Origin != ir.OriginVersionGraph {
			continue
		}
		copied := *def
		copied.Origin, copied.Owner = "", ""
		doc.Enums[name] = &copied
	}
	if len(doc.Types) == 0 {
		return nil, nil
	}

	locations := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td.Origin != "" {
			continue
		}
		base, ok := ownerBase(td.Owner)
		if !ok {
			// A type no schema file declares.
			continue
		}
		if !strings.HasSuffix(td.Owner, FormatTS.Extension()) {
			return nil, nil
		}
		locations[name] = base
	}
	for base, split := range SplitSchema(schema) {
		for name := range split.Enums {
			locations[name] = base
		}
		for name := range split.Unions {
			locations[name] = base
		}
	}
	for name := range doc.Types {
		locations[name] = generatedTablesBase
	}
	for name := range doc.Enums {
		locations[name] = generatedTablesBase
	}

	ctx := &tswriter.Context{Enums: schema.Enums, DefLocations: locations, Base: generatedTablesBase, Registry: reg}
	if reg != nil {
		ctx.Scalars = reg.Scalars()
	}
	body, err := tswriter.WriteContext(doc, ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: the tables its version graphs generate: %w", schema.Name, err)
	}
	return append([]byte(generatedTablesHeader), body...), nil
}
