package writer

import (
	ir "github.com/parable-work/superschematic/ir"
)

// withoutExpansion returns a view of schema without what the loader added
// when it expanded declarations: the types and enums a version graph
// generates, and the fields, indexes and prune pins it adds to member types
// (ir.OriginVersionGraph), and the tables, fields and indexes the user
// model's traits add and the operations, types and enum its route sets add
// (ir.OriginIdentity). Any Origin marks loader output, and so does a field
// a behavior owns, which the loader adds for a table's use, with the
// @optimistic that use implies, and so do the sub-tables, the deadline
// queue, the change queue and the event queue a table's behaviors keep, and
// the queues and events a @behaviorWorker is given (D103, D104), with the
// types of those events, which carry an Origin, the operations and types a
// batch and an export option add (#819, #820), the uses a bundle adds for
// the bundle a table lists (D103, step 5), the checks a type takes from the
// class it extends or is a view of, what a RichText field's blocks hold,
// with the key each reference of a block became (#1348), and the mark of a
// body's member whose null clears its column (#1260). The
// declarations stay, so a written schema file expands to the
// same IR when it is read back. schema itself is not modified.
func withoutExpansion(schema *ir.Schema) *ir.Schema {
	expanded := false
	for _, td := range schema.Types {
		if td.Origin != "" || typeHasExpansion(td) {
			expanded = true
		}
	}
	for _, td := range schema.Inputs {
		if td.Origin != "" || typeHasExpansion(td) {
			expanded = true
		}
	}
	for _, worker := range schema.Workers {
		if worker != nil && worker.Origin != "" {
			expanded = true
		}
	}
	for _, def := range schema.Enums {
		if def.Origin != "" {
			expanded = true
		}
	}
	for _, set := range schema.OperationSets {
		if setHasExpansion(set) {
			expanded = true
		}
	}
	if !expanded {
		return schema
	}

	view := *schema
	view.Types = make(map[string]*ir.TypeDef, len(schema.Types))
	for name, td := range schema.Types {
		switch {
		case td.Origin != "":
		case typeHasExpansion(td):
			view.Types[name] = authoredType(td)
		default:
			view.Types[name] = td
		}
	}
	if len(schema.Inputs) > 0 {
		view.Inputs = make(map[string]*ir.TypeDef, len(schema.Inputs))
		for name, td := range schema.Inputs {
			switch {
			case td.Origin != "":
			case typeHasExpansion(td):
				view.Inputs[name] = authoredType(td)
			default:
				view.Inputs[name] = td
			}
		}
	}
	view.Enums = make(map[string]*ir.EnumDef, len(schema.Enums))
	for name, def := range schema.Enums {
		if def.Origin == "" {
			view.Enums[name] = def
		}
	}
	view.OperationSets = make([]*ir.OperationSet, len(schema.OperationSets))
	for i, set := range schema.OperationSets {
		view.OperationSets[i] = set
		if setHasExpansion(set) {
			view.OperationSets[i] = authoredSet(set)
		}
	}
	view.Workers = make([]*ir.Worker, len(schema.Workers))
	for i, worker := range schema.Workers {
		view.Workers[i] = worker
		if worker != nil && worker.Origin != "" {
			// A behavior worker names its table; the loader gave it the
			// queues and the events it hands to the Workers (D103, D104),
			// and what its sinks resolve to (#1096).
			copied := *worker
			copied.Queue, copied.Queues, copied.Events, copied.BoundSinks, copied.Origin = "", nil, nil, nil, ""
			view.Workers[i] = &copied
		}
	}
	return &view
}

// setHasExpansion reports whether an operation set holds an operation the
// loader added, or one it found a share link alone may reach (#1360).
func setHasExpansion(set *ir.OperationSet) bool {
	for _, op := range set.Operations {
		if op.Origin != "" || op.OpenToLinks {
			return true
		}
	}
	return set.IsImporter() && set.Importer.Rows != nil
}

// authoredSet returns a copy of set without the operations the loader
// added, and without what it found of the others. A route set keeps an empty
// list, as the data forms write it.
func authoredSet(set *ir.OperationSet) *ir.OperationSet {
	copied := *set
	if set.IsImporter() {
		importer := *set.Importer
		importer.Rows = nil
		copied.Importer = &importer
	}
	copied.Operations = []*ir.FieldDef{}
	for _, op := range set.Operations {
		if op.Origin != "" {
			continue
		}
		if op.OpenToLinks {
			authored := *op
			authored.OpenToLinks = false
			op = &authored
		}
		copied.Operations = append(copied.Operations, op)
	}
	return &copied
}

// typeHasExpansion reports whether an authored type carries a field, index
// or prune pin the loader added.
func typeHasExpansion(td *ir.TypeDef) bool {
	if td.Optimistic && !td.Versioned && len(td.TableBehaviors()) > 0 {
		return true
	}
	for _, use := range td.Behaviors {
		if use.FromBundle() {
			return true
		}
	}
	if td.Block != nil {
		return true
	}
	for _, fd := range td.Fields {
		if fd.Origin != "" || fd.Owned() || fd.IsRichText() || fd.TakesNull {
			return true
		}
	}
	for _, idx := range td.Indexes {
		if idx.Origin != "" {
			return true
		}
	}
	if cfg := td.VersionedConfig; cfg != nil {
		for _, pin := range cfg.PruneKeepReferencedBy {
			if pin.Origin != "" {
				return true
			}
		}
	}
	if td.ErasureRoot != nil && td.ErasureRoot.Graph != nil {
		return true
	}
	return len(td.Checks) > 0 // The loader fills each one's kinds.
}

// authoredType returns a copy of td without the fields, indexes and prune
// pins the loader added. A table that composes behaviors as a table is
// @optimistic because of them, unless it is @versioned (D103), so the copy
// leaves that out too: each use is written, and reading it back adds both
// again.
func authoredType(td *ir.TypeDef) *ir.TypeDef {
	copied := *td
	if copied.ErasureRoot != nil && copied.ErasureRoot.Graph != nil {
		er := *copied.ErasureRoot
		er.Graph = nil
		copied.ErasureRoot = &er
	}
	// A bundle the table lists is written in place of its parts, which
	// reading it back adds again (D103, step 5); the parts of one the
	// project declares in TypeScript, which the data forms cannot name,
	// are written as the table's own uses.
	copied.Behaviors = nil
	for _, use := range td.Behaviors {
		if use.FromBundle() {
			if _, listed := td.Bundle(use.Bundle); listed {
				continue
			}
			use.Bundle = ""
		}
		copied.Behaviors = append(copied.Behaviors, use)
	}
	copied.Fields = nil
	owned := false
	for _, fd := range td.Fields {
		owned = owned || fd.Owned()
		if fd.Origin == "" && !fd.Owned() {
			if fd.TakesNull {
				authored := *fd
				authored.TakesNull = false
				fd = &authored
			}
			copied.Fields = append(copied.Fields, authoredRichText(td, fd))
		}
	}
	if td.Block != nil {
		// A @block class is a JSON shape by being one (#1348).
		copied.Block = &ir.BlockDef{Content: td.Block.Content}
		copied.JsonField = false
	}
	if (owned || len(td.TableBehaviors()) > 0) && !td.Versioned {
		copied.Optimistic = false
	}
	// A check is written on the class that declares it, without the kinds of
	// the fields it reads, which reading it back finds again.
	copied.Checks = nil
	for _, check := range td.Checks {
		if check != nil && check.From == "" && check.InheritedFrom == "" {
			own := *check
			own.Kinds = nil
			copied.Checks = append(copied.Checks, &own)
		}
	}
	copied.Indexes = nil
	for _, idx := range td.Indexes {
		if idx.Origin == "" {
			copied.Indexes = append(copied.Indexes, idx)
		}
	}
	if cfg := td.VersionedConfig; cfg != nil {
		copiedCfg := *cfg
		copiedCfg.PruneKeepReferencedBy = nil
		for _, pin := range cfg.PruneKeepReferencedBy {
			if pin.Origin == "" {
				copiedCfg.PruneKeepReferencedBy = append(copiedCfg.PruneKeepReferencedBy, pin)
			}
		}
		copied.VersionedConfig = &copiedCfg
	}
	return &copied
}

// authoredRichText is a field without what the loader found for a document
// (#1348): a RichText field names its blocks and does not describe them, and
// one of a @source view, which has its column's, names none; an attribute
// that refers to a row is a relation again.
func authoredRichText(td *ir.TypeDef, fd *ir.FieldDef) *ir.FieldDef {
	copied := *fd
	if fd.IsRichText() {
		copied.RichText = &ir.RichTextDef{Blocks: fd.RichText.Blocks}
		if td.Source != nil && !fd.Virtual {
			copied.RichText.Blocks = nil
		}
		return &copied
	}
	if td.Block == nil {
		return fd
	}
	for _, ref := range td.Block.Refs {
		if ref.Attr == fd.Name {
			copied.TypeRef = ir.TypeRef{Name: ref.Table}
			copied.Relation = &ir.RelationDef{Type: ref.Table}
			copied.ValidateMinLength, copied.ValidateMaxLength = nil, nil
			return &copied
		}
	}
	return fd
}
