package rustrestgen

import (
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// FiltersFile is the module of the API crate that holds whole-filter copy
// methods (into_orm_filter / to_orm_filter) for filtered list operations whose
// items source from a table in the API's Deps database (D112).
const FiltersFile = "filters.rs"

// FilterCopyInfo describes the generated into_orm_filter / to_orm_filter impl
// on one <Op>Filter struct in src/filters.rs.
type FilterCopyInfo struct {
	Database    string
	Operation   string
	FilterType  string
	TableType   string
	ORMFilter   string
	PlainFields []FilterCopyPlainField
	PathFields  []FilterCopyPathField
	Or          bool
}

// FilterCopyPlainField maps one plain field of <Op>Filter onto its matching
// column field of database_types::orm::<Table>Filter.
type FilterCopyPlainField struct {
	FilterField string
	ORMField    string
}

// FilterCopyPathStep is one to-one relation hop in a path filter (#811).
type FilterCopyPathStep struct {
	Field     string
	ORMFilter string
}

// FilterCopyPathField lowers one dotted relation-path field of <Op>Filter into
// nested database_types::orm::<Table>Filter entries in all_of (#811).
type FilterCopyPathField struct {
	RootORMFilter string
	FilterField   string
	ORMShape      string
	TargetColumn  string
	Required      bool
	Steps         []FilterCopyPathStep
}

// WrapCondition wraps leaf (a Rust Option<orm::Shape> expression) in nested
// <Table>Filter structs matching the path's steps.
func (p FilterCopyPathField) WrapCondition(leaf string) string {
	return wrapRustPath(p.RootORMFilter, p.Steps, p.TargetColumn+": "+leaf)
}

// WrapHeld returns the positive "row holds a value" filter for is_null lowering:
// an empty target filter when the terminal column is NOT NULL, or is_null: Some(false)
// when nullable.
func (p FilterCopyPathField) WrapHeld() string {
	if p.Required {
		return wrapRustPath(p.RootORMFilter, p.Steps, "")
	}
	leaf := p.TargetColumn + ": Some(crate::runtime::orm::" + p.ORMShape + " { is_null: Some(false), ..Default::default() })"
	return wrapRustPath(p.RootORMFilter, p.Steps, leaf)
}

func wrapRustPath(rootORMFilter string, steps []FilterCopyPathStep, leaf string) string {
	last := steps[len(steps)-1]
	lastType := "crate::database_types::orm::" + last.ORMFilter
	inner := lastType + "::default()"
	if leaf != "" {
		inner = lastType + " { " + leaf + ", ..Default::default() }"
	}
	for i := len(steps) - 1; i >= 1; i-- {
		parentType := "crate::database_types::orm::" + steps[i-1].ORMFilter
		inner = parentType + " { " + steps[i].Field + ": Some(Box::new(" + inner + ")), ..Default::default() }"
	}
	return "crate::database_types::orm::" + rootORMFilter + " { " + steps[0].Field + ": Some(Box::new(" + inner + ")), ..Default::default() }"
}

// ActiveFilterCopies returns the filter copy impls targeting the API's
// configured Deps database when its Rust types crate is available, sorted by
// filter struct name.
func (o *APIOutput) ActiveFilterCopies() []FilterCopyInfo {
	if o.Deps == nil || o.Deps.Database == "" || o.Deps.DatabaseTypesCrate == "" {
		return nil
	}
	var out []FilterCopyInfo
	seen := map[string]bool{}
	for _, fc := range o.FilterCopies {
		if fc.Database != o.Deps.Database || seen[fc.FilterType] {
			continue
		}
		seen[fc.FilterType] = true
		out = append(out, fc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FilterType < out[j].FilterType })
	return out
}

// HasFilterCopies reports whether the crate emits src/filters.rs.
func (o *APIOutput) HasFilterCopies() bool {
	return len(o.ActiveFilterCopies()) > 0
}

type rustDBTableCache struct {
	tables map[string]*sqlutil.TableModel
	owned  map[string]bool
}

func loadRustDBTables(db *ir.Schema, cache map[string]*rustDBTableCache) (*rustDBTableCache, bool) {
	if cached, ok := cache[db.Name]; ok {
		return cached, cached != nil
	}
	models, err := sqlutil.TablesOf(db, nil)
	if err != nil {
		cache[db.Name] = nil
		return nil, false
	}
	entry := &rustDBTableCache{
		tables: make(map[string]*sqlutil.TableModel, len(models)),
		owned:  make(map[string]bool),
	}
	for i := range models {
		t := &models[i]
		entry.tables[t.Type] = t
		if td := db.Types[t.Type]; td != nil && (td.BehaviorTable != nil || td.RowTable != nil || td.SearchIndex) {
			entry.owned[t.Type] = true
		}
	}
	cache[db.Name] = entry
	return entry, true
}

func buildRustFilterCopy(
	schema *ir.Schema,
	databases map[string]*ir.Schema,
	authDB *ir.Schema,
	ep apigen.EndpointInfo,
	info EndpointInfo,
	cache map[string]*rustDBTableCache,
) (FilterCopyInfo, bool) {
	if ep.Filter == nil || info.Filter == nil || !ep.OutputIsArray || ep.OutputType == "" {
		return FilterCopyInfo{}, false
	}
	def := schema.Types[ep.OutputType]
	if def == nil || def.Source == nil {
		return FilterCopyInfo{}, false
	}
	dbName, tableName, ok := strings.Cut(def.Source.Target, ".")
	if !ok || dbName == "" || tableName == "" {
		return FilterCopyInfo{}, false
	}
	db := databases[dbName]
	if db == nil && authDB != nil && authDB.Name == dbName {
		db = authDB
	}
	if db == nil || db.Types[tableName] == nil {
		return FilterCopyInfo{}, false
	}
	loaded, ok := loadRustDBTables(db, cache)
	if !ok || loaded.owned[tableName] {
		return FilterCopyInfo{}, false
	}
	root := loaded.tables[tableName]
	if root == nil {
		return FilterCopyInfo{}, false
	}

	rootORMFilter := tableName + "Filter"
	out := FilterCopyInfo{
		Database:   dbName,
		Operation:  info.Filter.Operation,
		FilterType: info.Filter.TypeName,
		TableType:  tableName,
		ORMFilter:  rootORMFilter,
		Or:         info.Filter.Or,
	}

	for _, field := range info.Filter.Fields {
		if field.Path != "" {
			pf, ok := resolveRustFilterPath(loaded, root, rootORMFilter, field)
			if !ok {
				return FilterCopyInfo{}, false
			}
			out.PathFields = append(out.PathFields, pf)
			continue
		}
		col := findRustFilterColumn(root, field.Name)
		if col == nil {
			return FilterCopyInfo{}, false
		}
		if _, ok := rustORMFilterShape(col, field); !ok {
			return FilterCopyInfo{}, false
		}
		colName := col.Field
		if col.Relation != "" {
			colName += "Id"
		}
		out.PlainFields = append(out.PlainFields, FilterCopyPlainField{
			FilterField: field.Field,
			ORMField:    rustutil.Identifier(colName, "field"),
		})
	}
	return out, true
}

func findRustFilterColumn(model *sqlutil.TableModel, field string) *sqlutil.ColumnModel {
	for i := range model.Columns {
		c := &model.Columns[i]
		if (c.Relation == "" && c.Field == field) || (c.Relation != "" && c.Field+"Id" == field) {
			return c
		}
	}
	return nil
}

// rustORMFilterShape returns the runtime::orm filter shape ("Equals",
// "Ordered", or "Text") matching rustgen/orm.go's rustFilterType, and checks
// that field.Shape converts into it and holds a compatible value type.
func rustORMFilterShape(col *sqlutil.ColumnModel, field FilterFieldInfo) (string, bool) {
	if col.Def != nil && col.Def.Behavior != nil && col.Def.Behavior.Value && col.Def.Behavior.Behavior == "Workflow" && field.Kind != ir.FilterKindEnum {
		// Workflow state columns use a generated state enum in orm.rs whereas a
		// non-enum API view field holds String.
		return "", false
	}
	var shape string
	switch col.Filter {
	case sqlutil.FilterUUID, sqlutil.FilterBool, sqlutil.FilterJSON, sqlutil.FilterPoint:
		shape = "Equals"
	case sqlutil.FilterString:
		shape = "Text"
	case sqlutil.FilterInt, sqlutil.FilterFloat, sqlutil.FilterDecimal, sqlutil.FilterDateTime, sqlutil.FilterDate, sqlutil.FilterLocalDateTime, sqlutil.FilterDuration:
		shape = "Ordered"
	default:
		return "", false
	}
	if field.Shape != "Equals" && field.Shape != shape {
		return "", false
	}
	return shape, true
}

func resolveRustFilterPath(
	loaded *rustDBTableCache,
	root *sqlutil.TableModel,
	rootORMFilter string,
	field FilterFieldInfo,
) (FilterCopyPathField, bool) {
	parts := strings.Split(field.Path, ".")
	if len(parts) < 2 {
		return FilterCopyPathField{}, false
	}
	at := root
	var steps []FilterCopyPathStep
	for _, step := range parts[:len(parts)-1] {
		if at == nil {
			return FilterCopyPathField{}, false
		}
		// rustgen's typed <Table>Filter structs carry fields for ToOne relations
		// targeting non-owned tables (not ToMany relations).
		idx := slices.IndexFunc(at.ToOne, func(r sqlutil.ToOne) bool { return r.Field == step })
		if idx < 0 {
			return FilterCopyPathField{}, false
		}
		target := at.ToOne[idx].Target
		if loaded.owned[target] || loaded.tables[target] == nil {
			return FilterCopyPathField{}, false
		}
		steps = append(steps, FilterCopyPathStep{
			Field:     rustutil.Identifier(step, "field"),
			ORMFilter: target + "Filter",
		})
		at = loaded.tables[target]
	}
	col := findRustFilterColumn(at, parts[len(parts)-1])
	if col == nil {
		return FilterCopyPathField{}, false
	}
	ormShape, ok := rustORMFilterShape(col, field)
	if !ok {
		return FilterCopyPathField{}, false
	}
	colName := col.Field
	if col.Relation != "" {
		colName += "Id"
	}
	return FilterCopyPathField{
		RootORMFilter: rootORMFilter,
		FilterField:   field.Field,
		ORMShape:      ormShape,
		TargetColumn:  rustutil.Identifier(colName, "field"),
		Required:      col.Required,
		Steps:         steps,
	}, true
}
