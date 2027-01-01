package fielddef

import ir "github.com/parable-work/superschematic/ir"

// FillMode determines how a part treats fields declared by the application.
type FillMode uint8

const (
	// MergeDeclared keeps declared fields, keys and named indexes, adding
	// only those the class lacks.
	MergeDeclared FillMode = iota
	// OnlyIfEmpty skips a class with any declared fields. On an empty
	// class it appends every part index, leaving conflicts for verification.
	OnlyIfEmpty
)

// Parts describes one feature's table and queue declarations. Fields returns
// fresh fields and indexes, or nil fields for a class the feature skips.
type Parts struct {
	Origin string
	Mode   FillMode
	Fields func(*ir.TypeDef) ([]*ir.FieldDef, []ir.IndexDef)
}

// Expand fills the local classes and returns the scalars to hydrate, if used.
func (p Parts) Expand(schema *ir.Schema, scalars ...string) []string {
	if !p.ExpandTypes(schema.Types) {
		return nil
	}
	return EnsureScalars(schema, scalars)
}

// ExpandTypes also serves dependency types, without changing local scalars.
// Part fields are independent of the order in which classes are visited.
func (p Parts) ExpandTypes(types map[string]*ir.TypeDef) bool {
	used := false
	for _, td := range types {
		if td == nil || (p.Mode == OnlyIfEmpty && len(td.Fields) != 0) {
			continue
		}
		fields, indexes := p.Fields(td)
		if Fill(td, p.Origin, fields, indexes, p.Mode) {
			used = true
		}
	}
	return used
}

// Fill reports whether the part applies, even when a merge adds nothing.
// Only generated fields and indexes carry origin.
func Fill(td *ir.TypeDef, origin string, fields []*ir.FieldDef, indexes []ir.IndexDef, mode FillMode) bool {
	if td == nil || fields == nil {
		return false
	}
	if mode == OnlyIfEmpty {
		if len(td.Fields) != 0 {
			return false
		}
		for _, fd := range fields {
			fd.Origin = origin
		}
		for i := range indexes {
			indexes[i].Origin = origin
		}
		td.Fields = fields
		td.Indexes = append(td.Indexes, indexes...)
		return true
	}

	declared := make(map[string]bool, len(td.Fields))
	hasKey := false
	for _, fd := range td.Fields {
		if fd != nil {
			declared[fd.Name] = true
			hasKey = hasKey || fd.Key
		}
	}
	var added []*ir.FieldDef
	for _, fd := range fields {
		if declared[fd.Name] || (fd.Key && hasKey) {
			continue
		}
		fd.Origin = origin
		added = append(added, fd)
	}
	// A generated key leads. All other additions follow declared fields.
	if len(added) > 0 && added[0].Key {
		td.Fields = append([]*ir.FieldDef{added[0]}, td.Fields...)
		added = added[1:]
	}
	td.Fields = append(td.Fields, added...)

	names := make(map[string]bool, len(td.Indexes))
	for _, index := range td.Indexes {
		names[index.Name] = true
	}
	for _, index := range indexes {
		if !names[index.Name] {
			index.Origin = origin
			td.Indexes = append(td.Indexes, index)
		}
	}
	return true
}

// EnsureScalars registers missing scalars without replacing hydrated ones.
// The returned names preserve the order and multiplicity the loader expects.
func EnsureScalars(schema *ir.Schema, names []string) []string {
	if len(names) > 0 && schema.Scalars == nil {
		schema.Scalars = make(map[string]*ir.ScalarDef, len(names))
	}
	for _, name := range names {
		if schema.Scalars[name] == nil {
			schema.Scalars[name] = &ir.ScalarDef{Name: name}
		}
	}
	return names
}
