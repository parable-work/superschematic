package apigen

import (
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// FilterCopiesInfo is what filters.go is written from: a ToORMFilter method
// per filtered list endpoint whose item is a @source view of a table in the
// API's Deps database (D112). Hand-written lists copy the whole typed filter
// into the repository's filter without naming each operator individually.
type FilterCopiesInfo struct {
	Database     string
	Methods      []FilterCopyMethod
	UsesTexts    bool
	UsesStates   bool
	UsesTime     bool
	UsesContains bool
}

// FilterCopyMethod is one generated ToORMFilter method on an endpoint's
// filter struct.
type FilterCopyMethod struct {
	Operation  string
	FilterType string
	TableType  string
	Body       []string
}

// planFilterCopies builds the ToORMFilter methods for every filtered list
// endpoint whose item type is a @source view of a table in output.Deps.Database.
// Returns (nil, nil) when the API has no Deps ORM or no matching endpoints.
func planFilterCopies(output *APIOutput) (*FilterCopiesInfo, error) {
	if output == nil || output.Deps.Database == "" || output.Deps.ORMModule == "" || output.tables == nil {
		return nil, nil
	}
	dbName := output.Deps.Database
	db := output.tables.dependencies[dbName]
	if db == nil {
		return nil, nil
	}

	var candidates []EndpointInfo
	seen := map[string]bool{}
	collect := func(endpoints []EndpointInfo) {
		for _, ep := range endpoints {
			if ep.Filter == nil || !ep.OutputIsArray || ep.OutputType == "" {
				continue
			}
			filterType := ep.GoFilterTypeName()
			if seen[filterType] {
				continue
			}
			seen[filterType] = true
			candidates = append(candidates, ep)
		}
	}
	collect(output.Endpoints)
	collect(output.TableEndpoints)
	if len(candidates) == 0 {
		return nil, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].GoFilterTypeName() < candidates[j].GoFilterTypeName()
	})

	models, err := sqlutil.TablesOf(db, nil)
	if err != nil {
		return nil, fmt.Errorf("apigen: reading the tables of %s for filter helpers of %s: %w", dbName, output.SchemaName, err)
	}
	tables := make(map[string]*sqlutil.TableModel, len(models))
	for i := range models {
		tables[models[i].Type] = &models[i]
	}

	b := &tableBuilder{
		output:       output,
		source:       output.tables,
		db:           db,
		dbName:       dbName,
		dbTypes:      newTypeMapper(db, nil, codegen.GoOptionalShapes{KeepZero: output.Naming.Go.KeepsOptionalZero()}),
		tables:       tables,
		info:         &TablesInfo{Database: dbName},
		helperPrefix: "filterCopy",
	}

	var methods []FilterCopyMethod
	for _, ep := range candidates {
		def := output.tables.schema.Types[ep.OutputType]
		if def == nil || def.Source == nil {
			continue
		}
		svc, tableName, ok := strings.Cut(def.Source.Target, ".")
		if !ok || svc != dbName {
			continue
		}
		model := tables[tableName]
		table := db.Types[tableName]
		if model == nil || table == nil {
			continue
		}

		infoSnap := *b.info
		view := &tableView{def: def, model: model, table: table}
		owner := b.owner(ep)
		body := []string{"where := &orm." + tableName + "Filter{}"}
		supported := true
		for _, field := range ep.Filter.Fields {
			lines, err := b.filterMember(owner, view, field, false)
			if err != nil {
				supported = false
				break
			}
			body = append(body, lines...)
		}
		if !supported {
			*b.info = infoSnap
			continue
		}
		if ep.Filter.Or {
			body = append(body,
				"if len(filters.Or) > 0 {",
				"groups := make([]orm."+tableName+"Filter, 0, len(filters.Or))",
				"for _, group := range filters.Or {",
				"groups = append(groups, *group.ToORMFilter())",
				"}",
				"where.AllOf = append(where.AllOf, orm."+tableName+"Filter{AnyOf: groups})",
				"}",
			)
		}
		body = append(body, "return where")
		methods = append(methods, FilterCopyMethod{
			Operation:  ep.Filter.Operation,
			FilterType: ep.GoFilterTypeName(),
			TableType:  tableName,
			Body:       body,
		})
	}
	if len(methods) == 0 {
		return nil, nil
	}
	return &FilterCopiesInfo{
		Database:     dbName,
		Methods:      methods,
		UsesTexts:    b.info.UsesTexts,
		UsesStates:   b.info.UsesStates,
		UsesTime:     b.info.UsesTime,
		UsesContains: b.info.UsesContains,
	}, nil
}
