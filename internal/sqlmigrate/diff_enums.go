package sqlmigrate

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	ir "github.com/parable-work/superschematic/ir"
)

// modelEnums snapshots every enumeration type referenced by the database
// schema: entity tables, queue messages, version-graph member tables,
// behavior sub-tables (direct columns, 1D lists, maps, nested lists,
// embedded structs, unions, and JsonField payloads), declared @query
// parameters and result rows for dialect, and projection view columns
// (D31, #647). Unused enums are omitted so adding or editing them causes no
// model churn or migration hazards.
func modelEnums(schema *ir.Schema, deps map[string]*ir.Schema, out *sqlgen.DDLOutput, dialect Dialect) []*Enum {
	if schema == nil || out == nil {
		return nil
	}

	type acc struct {
		def  *ir.EnumDef
		uses map[enumUseKey]*EnumUse
	}
	collected := map[string]*acc{}
	record := func(enum *ir.EnumDef, use *EnumUse) {
		if enum == nil {
			return
		}
		entry := collected[enum.Name]
		if entry == nil {
			entry = &acc{def: enum, uses: map[enumUseKey]*EnumUse{}}
			collected[enum.Name] = entry
		}
		key := enumUseKey{kind: use.Kind, table: use.Table, column: use.Column, target: use.Target}
		if _, ok := entry.uses[key]; !ok {
			entry.uses[key] = use
		}
	}

	// 1. All database tables: entity tables, queue tables, version-graph
	// member tables, behavior sub-tables, etc.
	for i := range out.Tables {
		t := &out.Tables[i]
		td := schema.Types[t.OriginalName]
		if td == nil {
			continue
		}
		isQueue := td.Queue != nil || td.BehaviorQueue != nil
		fieldsByOrigin := make(map[string]*ir.FieldDef, len(td.Fields))
		for _, f := range td.Fields {
			fieldsByOrigin[td.Name+"."+f.Name] = f
		}
		for _, col := range t.Columns {
			if col.Origin == "" {
				continue
			}
			field := fieldsByOrigin[col.Origin]
			if field == nil || field.TypeRef.Name == "" {
				continue
			}
			// A plain single-object reference to another relational table is
			// stored as a foreign-key scalar column, not an embedded payload.
			if !field.JsonField && !field.TypeRef.IsMap && !field.TypeRef.IsArray && isRelationalTableType(field.TypeRef.Name, schema) {
				continue
			}
			found := map[string]*ir.EnumDef{}
			collectReachableEnums(schema, schema, deps, field.TypeRef.Name, field.JsonField, map[string]bool{}, found)
			if len(found) == 0 {
				continue
			}
			directEnum := !field.JsonField && !field.TypeRef.IsMap && field.TypeRef.ArrayDepth() <= 1 &&
				lookupEnumInScopes(schema, schema, deps, field.TypeRef.Name) != nil
			kind := EnumUseJSON
			if isQueue {
				kind = EnumUseQueue
			} else if directEnum {
				kind = EnumUseColumn
			}
			for _, name := range sortedMapKeys(found) {
				record(found[name], &EnumUse{
					Kind:   kind,
					Table:  t.Name,
					Column: col.Name,
					Target: col.Origin,
				})
			}
		}
	}

	// 2. Declared @query parameter and result row types for this dialect.
	for _, qtd := range schema.Queries() {
		q := qtd.Query
		if q == nil || !q.RunsOn(string(dialect)) {
			continue
		}
		for _, part := range []struct {
			section  string
			typeName string
		}{
			{"params", q.Params},
			{"row", q.Row},
		} {
			if part.typeName == "" {
				continue
			}
			pt, owner := lookupTypeInScopes(schema, schema, deps, part.typeName)
			if pt == nil {
				continue
			}
			for _, f := range pt.Fields {
				if f.TypeRef.Name == "" {
					continue
				}
				found := map[string]*ir.EnumDef{}
				collectReachableEnums(owner, schema, deps, f.TypeRef.Name, true, map[string]bool{}, found)
				for _, name := range sortedMapKeys(found) {
					record(found[name], &EnumUse{
						Kind:   EnumUseQuery,
						Target: q.Name + "." + part.section + "." + f.Name,
					})
				}
			}
		}
	}

	// 3. Projection view columns that publish an enum.
	for _, view := range out.Projections {
		rel := view.Name
		if view.Schema != "" {
			rel = view.Schema + "." + view.Name
		}
		for _, col := range view.Columns {
			if col.Enum == "" {
				continue
			}
			enum := lookupEnumInScopes(schema, schema, deps, col.Enum)
			if enum == nil {
				continue
			}
			record(enum, &EnumUse{
				Kind:   EnumUseProjection,
				Target: rel + "." + col.Name,
			})
		}
	}

	if len(collected) == 0 {
		return nil
	}
	names := sortedMapKeys(collected)
	enums := make([]*Enum, 0, len(names))
	for _, name := range names {
		entry := collected[name]
		rawValues := make([]string, 0, len(entry.def.Values))
		for _, v := range entry.def.Values {
			rawValues = append(rawValues, v.Serialized())
		}
		uses := make([]*EnumUse, 0, len(entry.uses))
		for _, u := range entry.uses {
			uses = append(uses, u)
		}
		sortEnumUses(uses)
		enums = append(enums, &Enum{
			Name:   name,
			Values: uniqueSortedStrings(rawValues),
			Uses:   uses,
		})
	}
	return enums
}

type enumUseKey struct {
	kind   EnumUseKind
	table  string
	column string
	target string
}

// isRelationalTableType reports whether name resolves to a relational DBTable
// in schema (not a JSON-only type and not a queue).
func isRelationalTableType(name string, schema *ir.Schema) bool {
	if schema == nil {
		return false
	}
	td := schema.Types[name]
	return td != nil && td.Role == ir.RoleDBTable && !td.JsonField && td.Queue == nil
}

// enumLookupSchemas returns the deterministic search order for name: owner
// first (when different from root), then ir.LookupScopes(root, deps, name).
func enumLookupSchemas(owner, root *ir.Schema, deps map[string]*ir.Schema, name string) []*ir.Schema {
	scopes := ir.LookupScopes(root, deps, name)
	out := make([]*ir.Schema, 0, len(scopes)+1)
	if owner != nil && owner != root {
		out = append(out, owner)
	}
	for _, sc := range scopes {
		if sc.Schema != nil && sc.Schema != owner {
			out = append(out, sc.Schema)
		} else if sc.Schema == owner && owner == root {
			out = append(out, sc.Schema)
		}
	}
	return out
}

func lookupEnumInScopes(owner, root *ir.Schema, deps map[string]*ir.Schema, name string) *ir.EnumDef {
	for _, sc := range enumLookupSchemas(owner, root, deps, name) {
		if enum := sc.Enums[name]; enum != nil {
			return enum
		}
	}
	return nil
}

func lookupTypeInScopes(owner, root *ir.Schema, deps map[string]*ir.Schema, name string) (*ir.TypeDef, *ir.Schema) {
	for _, sc := range enumLookupSchemas(owner, root, deps, name) {
		if td := sc.Types[name]; td != nil {
			return td, sc
		}
	}
	return nil, nil
}

func lookupUnionInScopes(owner, root *ir.Schema, deps map[string]*ir.Schema, name string) (*ir.UnionDef, *ir.Schema) {
	for _, sc := range enumLookupSchemas(owner, root, deps, name) {
		if u := sc.Unions[name]; u != nil {
			return u, sc
		}
	}
	return nil, nil
}

// collectReachableEnums walks name through embedded structs and unions in
// deterministic scope order, recording every reachable ir.EnumDef in found.
func collectReachableEnums(owner, root *ir.Schema, deps map[string]*ir.Schema, name string, allowDBTable bool, visited map[string]bool, found map[string]*ir.EnumDef) {
	if name == "" || visited[name] {
		return
	}
	visited[name] = true

	if enum := lookupEnumInScopes(owner, root, deps, name); enum != nil {
		found[enum.Name] = enum
		return
	}
	if union, sc := lookupUnionInScopes(owner, root, deps, name); union != nil {
		for _, member := range union.Types {
			collectReachableEnums(sc, root, deps, member, true, visited, found)
		}
		return
	}
	if td, sc := lookupTypeInScopes(owner, root, deps, name); td != nil {
		if td.Role == ir.RoleDBTable && !td.JsonField && td.Queue == nil && !allowDBTable {
			return
		}
		for _, f := range td.Fields {
			if f.TypeRef.Name == "" {
				continue
			}
			nestedAllowDB := allowDBTable || f.JsonField || f.TypeRef.IsMap || f.TypeRef.IsArray
			collectReachableEnums(sc, root, deps, f.TypeRef.Name, nestedAllowDB, visited, found)
		}
	}
}

func sortEnumUses(uses []*EnumUse) {
	sort.Slice(uses, func(i, j int) bool {
		a, b := uses[i], uses[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Table != b.Table {
			return a.Table < b.Table
		}
		if a.Column != b.Column {
			return a.Column < b.Column
		}
		return a.Target < b.Target
	})
}

func cloneEnums(enums []*Enum) []*Enum {
	if len(enums) == 0 {
		return nil
	}
	out := make([]*Enum, len(enums))
	for i, e := range enums {
		cp := &Enum{
			Name:   e.Name,
			Values: slices.Clone(e.Values),
		}
		if len(e.Uses) > 0 {
			cp.Uses = make([]*EnumUse, len(e.Uses))
			for j, u := range e.Uses {
				uc := *u
				cp.Uses[j] = &uc
			}
		}
		out[i] = cp
	}
	return out
}

func uniqueSortedStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	out := slices.Clone(values)
	sort.Strings(out)
	return slices.Compact(out)
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortedSetDiff returns the values in a that are absent from b, deduplicated
// and sorted alphabetically.
func sortedSetDiff(a, b []string) []string {
	inB := make(map[string]bool, len(b))
	for _, v := range b {
		inB[v] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, v := range a {
		if !inB[v] && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// survivingEnumUse links an enum's pre-migration use to its post-migration
// table and column (accounting for renames).
type survivingEnumUse struct {
	kind       EnumUseKind
	prevTable  string
	prevColumn string
	table      string
	column     string
	target     string
}

func (u survivingEnumUse) label() string {
	target := u.target
	if target == "" && u.table != "" {
		target = u.table + "." + u.column
	}
	switch u.kind {
	case EnumUseJSON:
		return target + " (JSON)"
	case EnumUseQueue:
		if u.table != "" {
			return target + " (queue " + u.table + ")"
		}
		return target + " (queue)"
	case EnumUseQuery:
		return "query " + target
	case EnumUseProjection:
		return "view " + target
	default:
		return target
	}
}

// diffEnums compares the enum wire contracts recorded on from and to (D31,
// #647). Older manifests without Enums are skipped, as are brand-new enums
// and enums whose previous tables or columns were all dropped. Reordering
// members with identical wire values emits no step and no hazard.
func (d *differ) diffEnums() {
	if d.empty || len(d.from.Enums) == 0 || len(d.to.Enums) == 0 {
		return
	}
	fromEnums := make(map[string]*Enum, len(d.from.Enums))
	for _, fe := range d.from.Enums {
		fromEnums[fe.Name] = fe
	}
	toEnums := slices.Clone(d.to.Enums)
	sort.Slice(toEnums, func(i, j int) bool { return toEnums[i].Name < toEnums[j].Name })

	for _, te := range toEnums {
		fe := fromEnums[te.Name]
		if fe == nil {
			continue
		}
		removed := sortedSetDiff(fe.Values, te.Values)
		added := sortedSetDiff(te.Values, fe.Values)
		if len(removed) == 0 && len(added) == 0 {
			continue
		}

		hasUsesMeta := len(fe.Uses) > 0 || len(te.Uses) > 0
		surviving := d.survivingEnumUses(fe, te)
		if hasUsesMeta && len(surviving) == 0 {
			continue
		}

		c := d.add(&change{
			op:      opEnumContract,
			phase:   Expand,
			subject: enumSubject(te.Name),
		})
		usePhrase := enumUsePhrase(surviving)

		if len(removed) > 0 {
			d.enumRemovedHazards(c, te.Name, removed, surviving, hasUsesMeta, usePhrase)
		}
		if len(added) > 0 {
			d.enumAddedHazards(c, te.Name, added, surviving, usePhrase)
		}
	}
}

// survivingEnumUses returns the uses of an enum that span both models
// (accounting for table and column renames), sorted deterministically.
func (d *differ) survivingEnumUses(fe, te *Enum) []survivingEnumUse {
	if len(fe.Uses) == 0 && len(te.Uses) == 0 {
		return nil
	}

	var out []survivingEnumUse
	if len(fe.Uses) == 0 {
		// Previous manifest recorded enum values without Uses; treat matching
		// or declared uses on to as active.
		for _, tu := range te.Uses {
			if tu.Table == "" {
				out = append(out, survivingEnumUse{kind: tu.Kind, target: tu.Target})
				continue
			}
			prevTable := d.renames.prevTable(tu.Table)
			ft := d.fromTables[prevTable]
			prevCol := d.renames.prevColumn(tu.Table, tu.Column)
			if ft != nil && columnNamed(ft, prevCol) != nil {
				out = append(out, survivingEnumUse{
					kind: tu.Kind, prevTable: prevTable, prevColumn: prevCol,
					table: tu.Table, column: tu.Column, target: tu.Target,
				})
			}
		}
		if len(out) == 0 && len(d.from.Tables) == 0 {
			for _, tu := range te.Uses {
				out = append(out, survivingEnumUse{
					kind: tu.Kind, prevTable: tu.Table, prevColumn: tu.Column,
					table: tu.Table, column: tu.Column, target: tu.Target,
				})
			}
		}
		sortSurvivingEnumUses(out)
		return out
	}

	type tableCol struct{ table, column string }
	prevByNew := map[tableCol]*EnumUse{}
	prevNonTable := map[string]*EnumUse{}
	for _, fu := range fe.Uses {
		if fu.Table == "" {
			prevNonTable[string(fu.Kind)+":"+fu.Target] = fu
			continue
		}
		mapped := tableCol{
			table:  d.renames.table(fu.Table),
			column: d.renames.column(fu.Table, fu.Column),
		}
		prevByNew[mapped] = fu
	}
	seen := map[string]bool{}
	for _, tu := range te.Uses {
		if tu.Table == "" {
			key := string(tu.Kind) + ":" + tu.Target
			if prevNonTable[key] == nil || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, survivingEnumUse{kind: tu.Kind, target: tu.Target})
			continue
		}
		fu := prevByNew[tableCol{table: tu.Table, column: tu.Column}]
		if fu == nil {
			continue
		}
		key := string(tu.Kind) + ":" + tu.Table + "." + tu.Column + ":" + tu.Target
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, survivingEnumUse{
			kind:       tu.Kind,
			prevTable:  fu.Table,
			prevColumn: fu.Column,
			table:      tu.Table,
			column:     tu.Column,
			target:     tu.Target,
		})
	}
	sortSurvivingEnumUses(out)
	return out
}

func sortSurvivingEnumUses(uses []survivingEnumUse) {
	sort.Slice(uses, func(i, j int) bool {
		a, b := uses[i], uses[j]
		if a.table != b.table {
			return a.table < b.table
		}
		if a.column != b.column {
			return a.column < b.column
		}
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		return a.target < b.target
	})
}

func enumUsePhrase(uses []survivingEnumUse) string {
	if len(uses) == 0 {
		return ""
	}
	labels := make([]string, 0, len(uses))
	seen := map[string]bool{}
	for _, u := range uses {
		l := u.label()
		if !seen[l] {
			seen[l] = true
			labels = append(labels, l)
		}
	}
	sort.Strings(labels)
	return " used by " + ir.JoinAnd(labels)
}

func hasStoredEnumUses(uses []survivingEnumUse, hasUsesMeta bool) bool {
	if !hasUsesMeta {
		return true
	}
	for _, u := range uses {
		if u.kind == EnumUseColumn || u.kind == EnumUseJSON || u.kind == EnumUseQueue {
			return true
		}
	}
	return false
}

func storedDataPhrase(uses []survivingEnumUse) (noun, become string) {
	var hasCol, hasJSON, hasQueue bool
	for _, u := range uses {
		switch u.kind {
		case EnumUseColumn:
			hasCol = true
		case EnumUseJSON:
			hasJSON = true
		case EnumUseQueue:
			hasQueue = true
		}
	}
	switch {
	case hasCol && !hasJSON && !hasQueue:
		return "stored rows", "become"
	case hasJSON && !hasCol && !hasQueue:
		return "stored JSON", "becomes"
	case hasQueue && !hasCol && !hasJSON:
		return "stored queue messages", "become"
	default:
		return "stored data", "becomes"
	}
}

func (d *differ) enumRemovedHazards(c *change, enumName string, removed []string, surviving []survivingEnumUse, hasUsesMeta bool, usePhrase string) {
	removedList := strings.Join(quoted(removed), ", ")
	valWord := verb(len(removed), "value", "values")

	if hasStoredEnumUses(surviving, hasUsesMeta) {
		noun, become := storedDataPhrase(surviving)
		c.addHazard(HazardDestructive, "", fmt.Sprintf(
			"Enum %s removes wire %s %s%s: %s holding %s %s unreadable to generated Go, Rust and Python decoders.",
			enumName, valWord, removedList, usePhrase, noun, removedList, become))
	}
	c.addHazard(HazardCompat, "", fmt.Sprintf(
		"Enum %s removes wire %s %s%s: servers built from the previous version may still write %s during rollout, which new decoders refuse.",
		enumName, valWord, removedList, usePhrase, removedList))

	// History hazards for @versioned tables and version-graph content columns.
	for _, u := range surviving {
		if u.table == "" {
			continue
		}
		ft, tt := d.fromTables[u.prevTable], d.toTables[u.table]
		if ft != nil && tt != nil && (ft.History != "" || tt.History != "") &&
			!slices.Contains(ft.HistoryExclude, u.prevColumn) && !slices.Contains(tt.HistoryExclude, u.column) {
			c.addHazard(HazardHistory, "", fmt.Sprintf(
				"%s is versioned: history images recorded before this change may hold removed %s wire %s %s in %s, which generated decoders refuse.",
				tt.Name, enumName, valWord, removedList, u.label()))
		}
		fromGraph, fromContent := graphOf(d.from, ft)
		toGraph, toContent := graphOf(d.to, tt)
		if (fromGraph != nil && fromContent[u.prevColumn]) || (toGraph != nil && toContent[u.column]) {
			graph := toGraph
			if graph == nil {
				graph = fromGraph
			}
			c.addHazard(HazardHistory, "", fmt.Sprintf(
				"%s is content of version graph %s: commits recorded before this change may hold removed %s wire %s %s, which generated decoders refuse. %s",
				u.label(), graph.Name, enumName, valWord, removedList, epochNote(fromGraph, toGraph)))
		}
	}

	// API-breaking hazards for readers and projection views.
	for _, u := range surviving {
		if u.prevTable == "" {
			continue
		}
		d.breaksReaders(c, u.prevTable, u.prevColumn, fmt.Sprintf("removes %s wire %s %s", enumName, valWord, removedList))
	}
	d.enumViewHazards(c, enumName, surviving, fmt.Sprintf(
		"removes wire %s %s: readers decoding stored or changed enum values break.", valWord, removedList))
}

func (d *differ) enumAddedHazards(c *change, enumName string, added []string, surviving []survivingEnumUse, usePhrase string) {
	addedList := strings.Join(quoted(added), ", ")
	valWord := verb(len(added), "value", "values")

	c.addHazard(HazardCompat, "", fmt.Sprintf(
		"Enum %s adds wire %s %s%s: older Go, Rust and Python servers and clients refuse unknown enum members on decode during a rolling deploy until regenerated.",
		enumName, valWord, addedList, usePhrase))

	for _, u := range surviving {
		if u.prevTable == "" {
			continue
		}
		d.breaksReaders(c, u.prevTable, u.prevColumn, fmt.Sprintf(
			"adds %s wire %s %s, which older Go, Rust and Python decoders refuse until regenerated",
			enumName, valWord, addedList))
	}
	d.enumViewHazards(c, enumName, surviving, fmt.Sprintf(
		"adds wire %s %s: older Go, Rust and Python readers refuse unknown enum members until regenerated.", valWord, addedList))
}

// enumViewHazards adds an api-breaking hazard for each surviving projection
// view that exposes an enum-bearing column or publishes the enum.
func (d *differ) enumViewHazards(c *change, enumName string, surviving []survivingEnumUse, detail string) {
	if len(d.from.Views) == 0 || len(d.to.Views) == 0 {
		return
	}
	toViews := make(map[string]*View, len(d.to.Views))
	for _, v := range d.to.Views {
		toViews[viewRelation(v)] = v
	}
	exposedViews := map[string]bool{}
	for _, u := range surviving {
		if u.kind == EnumUseProjection {
			if idx := strings.LastIndex(u.target, "."); idx > 0 {
				exposedViews[u.target[:idx]] = true
			}
		}
	}
	var matched []string
	seen := map[string]bool{}
	kind := map[string]string{}
	for _, fv := range d.from.Views {
		rel := viewRelation(fv)
		kind[rel] = "Projection view"
		if fv.RowRule {
			kind[rel] = "Row-rule view"
		}
		if toViews[rel] == nil || seen[rel] {
			continue
		}
		hit := exposedViews[rel]
		if !hit {
			for _, u := range surviving {
				if u.prevTable != "" && readsColumn(fv, u.prevTable, u.prevColumn) {
					hit = true
					break
				}
			}
		}
		if hit {
			seen[rel] = true
			matched = append(matched, rel)
		}
	}
	sort.Strings(matched)
	for _, rel := range matched {
		c.addHazard(HazardAPIBreaking, rel, fmt.Sprintf("%s %s exposes %s, which %s", kind[rel], rel, enumName, detail))
	}
}
