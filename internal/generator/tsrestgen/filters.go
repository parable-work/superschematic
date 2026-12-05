package tsrestgen

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// FiltersFile is the module of the API package that holds typed whole-filter
// copy helpers for hand-written list operations (D112).
const FiltersFile = "filters.ts"

// FilterCopyInfo describes one generated whole-filter copy helper in filters.ts
// that converts a hand-written list's FilterBy interface into the matching
// repository <Table>Filter from the database's ./orm entry.
type FilterCopyInfo struct {
	Database      string
	Operation     string
	FuncName      string
	FilterType    string
	ORMFilterType string
	PathsLiteral  string
}

// ActiveFilterCopies returns the filter copy helpers targeting the API's
// configured Deps ORM database, sorted by helper function name.
func (o *APIOutput) ActiveFilterCopies() []FilterCopyInfo {
	if !o.DepsORM() || o.Deps.Database == "" {
		return nil
	}
	var out []FilterCopyInfo
	for _, fc := range o.FilterCopies {
		if fc.Database == o.Deps.Database {
			out = append(out, fc)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FuncName < out[j].FuncName })
	return out
}

// HasFilterCopies reports whether the package emits filters.ts.
func (o *APIOutput) HasFilterCopies() bool {
	return len(o.ActiveFilterCopies()) > 0
}

// FilterCopyORMTypes returns the sorted unique ORM filter type names imported
// by filters.ts from Deps.DatabaseTypesPackage/orm.
func (o *APIOutput) FilterCopyORMTypes() []string {
	seen := map[string]struct{}{}
	var out []string
	for _, fc := range o.ActiveFilterCopies() {
		if _, ok := seen[fc.ORMFilterType]; ok {
			continue
		}
		seen[fc.ORMFilterType] = struct{}{}
		out = append(out, fc.ORMFilterType)
	}
	sort.Strings(out)
	return out
}

// FilterCopyFilterTypes returns the sorted unique request filter type names
// imported by filters.ts from ./interfaces.
func (o *APIOutput) FilterCopyFilterTypes() []string {
	seen := map[string]struct{}{}
	var out []string
	for _, fc := range o.ActiveFilterCopies() {
		if _, ok := seen[fc.FilterType]; ok {
			continue
		}
		seen[fc.FilterType] = struct{}{}
		out = append(out, fc.FilterType)
	}
	sort.Strings(out)
	return out
}

// buildFilterCopy resolves a hand-written filtered list endpoint's item @source
// table and path metadata. Returns (FilterCopyInfo{}, false) when the endpoint
// does not source from a dependency database table or cannot be lowered.
func buildFilterCopy(
	schema *ir.Schema,
	deps map[string]*ir.Schema,
	ep apigen.EndpointInfo,
	endpoint EndpointInfo,
	tableCache map[string]map[string]*sqlutil.TableModel,
) (FilterCopyInfo, bool) {
	if ep.Filter == nil || endpoint.Filter == nil || !ep.OutputIsArray || ep.OutputType == "" || len(deps) == 0 {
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
	db := deps[dbName]
	if db == nil || db.Types[tableName] == nil {
		return FilterCopyInfo{}, false
	}
	tables, cached := tableCache[dbName]
	if !cached {
		models, err := sqlutil.TablesOf(db, nil)
		if err != nil {
			return FilterCopyInfo{}, false
		}
		tables = make(map[string]*sqlutil.TableModel, len(models))
		for i := range models {
			tables[models[i].Type] = &models[i]
		}
		tableCache[dbName] = tables
	}
	model := tables[tableName]
	if model == nil {
		return FilterCopyInfo{}, false
	}

	var pathEntries []string
	for _, field := range ep.Filter.Fields {
		if field.Path != "" {
			col := resolveTSFilterPathColumn(tables, model, field.Path)
			if col == nil || col.Filter == sqlutil.FilterNone {
				return FilterCopyInfo{}, false
			}
			pathEntries = append(pathEntries, field.Name+": { path: "+tsString(field.Path)+", required: "+strconv.FormatBool(col.Required)+" }")
			continue
		}
		col := findTSFilterColumn(model, field.Name)
		if col == nil || col.Filter == sqlutil.FilterNone {
			return FilterCopyInfo{}, false
		}
	}

	pathsLiteral := ""
	if len(pathEntries) > 0 {
		pathsLiteral = "{ " + strings.Join(pathEntries, ", ") + " }"
	}
	stem := strings.TrimSuffix(endpoint.Filter.TypeName, "Filter")
	return FilterCopyInfo{
		Database:      dbName,
		Operation:     ep.Filter.Operation,
		FuncName:      "to" + stem + "OrmFilter",
		FilterType:    endpoint.Filter.TypeName,
		ORMFilterType: tableName + "Filter",
		PathsLiteral:  pathsLiteral,
	}, true
}

func findTSFilterColumn(model *sqlutil.TableModel, field string) *sqlutil.ColumnModel {
	for i := range model.Columns {
		c := &model.Columns[i]
		if (c.Relation == "" && c.Field == field) || (c.Relation != "" && c.Field+"Id" == field) {
			return c
		}
	}
	return nil
}

func resolveTSFilterPathColumn(tables map[string]*sqlutil.TableModel, root *sqlutil.TableModel, path string) *sqlutil.ColumnModel {
	steps := strings.Split(path, ".")
	if len(steps) < 2 {
		return nil
	}
	at := root
	for _, step := range steps[:len(steps)-1] {
		if at == nil {
			return nil
		}
		next := ""
		if idx := slices.IndexFunc(at.ToOne, func(r sqlutil.ToOne) bool { return r.Field == step }); idx >= 0 {
			next = at.ToOne[idx].Target
		} else if idx := slices.IndexFunc(at.ToMany, func(r sqlutil.ToMany) bool { return r.Name == step }); idx >= 0 {
			next = at.ToMany[idx].Source
		}
		if next == "" {
			return nil
		}
		at = tables[next]
	}
	if at == nil {
		return nil
	}
	return findTSFilterColumn(at, steps[len(steps)-1])
}
