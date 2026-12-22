// Package richtext fills in what a RichText field and a @block class leave
// to the loader (#1348): each block's attributes as a JSON Schema, and the
// rows its attributes point at.
package richtext

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	ir "github.com/parable-work/superschematic/ir"
)

// refKeyMaxLength is the longest key an attribute holds, a mention's own
// limit.
const refKeyMaxLength = 255

// Expand makes each @block class of schema a JSON shape, moves its
// Relation<T> attributes to [ir.BlockDef.Refs], leaving each a string, and
// gives each RichText field the description of its blocks
// ([ir.RichTextDef.Specs]). A field of another service's schema has its
// blocks from dependencies, by service, each of which its own load has
// expanded; a field of a @source view that names none has its column's. It
// runs after verify.CheckRichText and before anything models the tables.
func Expand(schema *ir.Schema, dependencies map[string]*ir.Schema) error {
	if schema == nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		expandBlock(schema.Types[name])
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		for _, fd := range td.Fields {
			if fd == nil || fd.RichText == nil {
				continue
			}
			if err := expandField(schema, dependencies, td, fd, map[string]bool{}); err != nil {
				return err
			}
		}
	}
	return nil
}

// expandBlock is Expand for a @block class.
func expandBlock(td *ir.TypeDef) {
	if td == nil || td.Block == nil {
		return
	}
	td.JsonField = true
	limit := refKeyMaxLength
	for i, fd := range td.Fields {
		if fd == nil || fd.Relation == nil {
			continue
		}
		td.Block.Refs = append(td.Block.Refs, ir.RichTextRef{Attr: fd.Name, Table: fd.TypeRef.Name})
		// A copy: the reader keeps the field for the classes that share it.
		key := *fd
		key.TypeRef = ir.TypeRef{Name: "string"}
		key.Relation = nil
		least := 1
		key.ValidateMinLength, key.ValidateMaxLength = &least, &limit
		td.Fields[i] = &key
	}
}

func expandField(schema *ir.Schema, dependencies map[string]*ir.Schema, td *ir.TypeDef, fd *ir.FieldDef, reading map[string]bool) error {
	if len(fd.RichText.Specs) > 0 {
		return nil
	}
	owner := td.Name + "." + fd.Name
	if reading[owner] {
		return nil
	}
	reading[owner] = true
	// The definition is the field's own from here: a field a class takes
	// from its base shares it with the base's.
	def := *fd.RichText
	fd.RichText = &def
	if len(def.Blocks) == 0 {
		if td.Source == nil || fd.Virtual {
			return nil
		}
		column, err := sourceColumn(schema, dependencies, td, fd, reading)
		if err != nil || column == nil {
			return err
		}
		def.Blocks = slices.Clone(column.RichText.Blocks)
		def.Specs = slices.Clone(column.RichText.Specs)
		return nil
	}
	for _, name := range def.Blocks {
		home, block := findBlock(schema, dependencies, name)
		if block == nil {
			return fmt.Errorf("%s: %s: RichText blocks names %s, which is no @block class of %s or of a DB service it depends on; import the class from the service that declares it", schema.Name, owner, name, schema.Name)
		}
		spec, err := blockSpec(home, block)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", schema.Name, owner, err)
		}
		def.Specs = append(def.Specs, spec)
	}
	return nil
}

// sourceColumn is the field a @source view's field reads, expanded, or nil
// when it is no RichText field.
func sourceColumn(schema *ir.Schema, dependencies map[string]*ir.Schema, td *ir.TypeDef, fd *ir.FieldDef, reading map[string]bool) (*ir.FieldDef, error) {
	service, typeName := "", td.Source.Target
	if i := strings.LastIndex(td.Source.Target, "."); i >= 0 {
		service, typeName = td.Source.Target[:i], td.Source.Target[i+1:]
	}
	home := schema
	if service != "" && service != schema.Name {
		if home = dependencies[service]; home == nil {
			return nil, fmt.Errorf("%s: %s.%s is RichText, and its blocks are those of %s, a service that is not beside this one; build it where %s is, or name the blocks", schema.Name, td.Name, fd.Name, td.Source.Target, service)
		}
	}
	src := home.Types[typeName]
	if src == nil {
		return nil, nil
	}
	for _, column := range src.Fields {
		if column == nil || column.Name != fd.Name || column.RichText == nil {
			continue
		}
		if home == schema {
			if err := expandField(schema, dependencies, src, column, reading); err != nil {
				return nil, err
			}
		}
		return column, nil
	}
	return nil, nil
}

func findBlock(schema *ir.Schema, dependencies map[string]*ir.Schema, name string) (*ir.Schema, *ir.TypeDef) {
	if td := schema.Types[name]; td != nil && td.Block != nil {
		return schema, td
	}
	for _, service := range slices.Sorted(maps.Keys(dependencies)) {
		if dep := dependencies[service]; dep != nil {
			if td := dep.Types[name]; td != nil && td.Block != nil {
				return dep, td
			}
		}
	}
	return nil, nil
}

// blockSpec describes a @block class as the x-rich-text keyword does.
func blockSpec(home *ir.Schema, td *ir.TypeDef) (*ir.RichTextBlock, error) {
	properties := map[string]any{}
	required := []string{}
	for _, fd := range td.Fields {
		if fd == nil {
			continue
		}
		properties[fd.Name] = behaviorlayout.FieldSchema(home, fd)
		if fd.Required {
			required = append(required, fd.Name)
		}
	}
	attrs := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		attrs["required"] = required
	}
	// Through JSON, so the schema is the same value whether the loader made
	// it or a document held it.
	text, err := json.Marshal(attrs)
	if err != nil {
		return nil, fmt.Errorf("block %s: %w", td.Name, err)
	}
	plain := map[string]any{}
	if err := json.Unmarshal(text, &plain); err != nil {
		return nil, fmt.Errorf("block %s: %w", td.Name, err)
	}
	return &ir.RichTextBlock{Name: td.Name, Content: td.Block.Content, Attrs: plain, Refs: append([]ir.RichTextRef{}, td.Block.Refs...)}, nil
}
