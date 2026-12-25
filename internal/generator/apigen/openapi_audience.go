package apigen

import (
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// addAudienceErrorResponses adds to responses the 403 an operation answers
// a caller who reads a row and lacks the level it needs on it (#1324): an
// operation that writes a table whose @audience lists levels, a behavior's
// operation on a row of one that needs more than read, or a change of the
// references or the files of a row of one. The problem's code is forbidden,
// and its details name the level.
func addAudienceErrorResponses(responses map[string]interface{}, endpoint EndpointInfo, schema *ir.Schema, dependencies map[string]*ir.Schema) {
	var table *ir.TypeDef
	switch {
	case endpoint.BehaviorOperation() != nil:
		op := endpoint.BehaviorOperation()
		if op.Table || !op.Writes {
			return
		}
		table = databaseType(op.Database, op.Type, schema, dependencies)
	case endpoint.TableOperation() != nil && !strings.EqualFold(endpoint.Method, "GET"):
		op := endpoint.TableOperation()
		table = databaseType(op.Database, op.Type, schema, dependencies)
	case endpoint.RowFeatureOperation() != nil && !strings.EqualFold(endpoint.Method, "GET"):
		op := endpoint.RowFeatureOperation()
		table = databaseType(op.Database, op.Type, schema, dependencies)
	}
	if table == nil || table.Audience == nil || len(table.Audience.Levels) == 0 {
		return
	}
	meaning := "forbidden: the caller reads the row and may not make this change; details.needs names the level it lacks (" +
		strings.Join(table.Audience.Levels[1:], ", ") + "), or share for a change of whom the row is shared with."
	if existing, ok := responses["403"].(map[string]interface{}); ok {
		if described, ok := existing["description"].(string); ok {
			meaning = described + " " + meaning
		}
	}
	responses["403"] = problemResponse(meaning)
}

// sharePermission is the sharePermission of the table the endpoint writes a
// row of, when the write may change whom the row is shared with (#1324): an
// update or a restore whose body holds a field that says so, or a proposal
// of Revisions, whose patch may. "" for any other endpoint. The permission
// catalog lists it, so a project's own permission matcher is asked about it.
func sharePermission(endpoint EndpointInfo, schema *ir.Schema, dependencies map[string]*ir.Schema) string {
	if bo := endpoint.BehaviorOperation(); bo != nil {
		table := databaseType(bo.Database, bo.Type, schema, dependencies)
		if bo.Behavior != "Revisions" || bo.Operation != "propose" || table == nil || table.Audience == nil {
			return ""
		}
		return table.Audience.SharePermission
	}
	op := endpoint.TableOperation()
	if !op.TakesPatch() {
		return ""
	}
	table := databaseType(op.Database, op.Type, schema, dependencies)
	if table == nil || table.Audience == nil || table.Audience.SharePermission == "" {
		return ""
	}
	shares := append(table.Audience.SharingFields(), table.Audience.Owner)
	for _, arg := range endpoint.Operation.Arguments {
		if arg == nil || arg.Name != op.Input {
			continue
		}
		if body := schema.Types[arg.TypeRef.Name]; body != nil {
			for _, field := range body.Fields {
				if slices.Contains(shares, field.Name) {
					return table.Audience.SharePermission
				}
			}
		}
	}
	return ""
}

// databaseType is the type name of the DB service database, or nil.
func databaseType(database, name string, schema *ir.Schema, dependencies map[string]*ir.Schema) *ir.TypeDef {
	if dep := dependencies[database]; dep != nil {
		return dep.Types[name]
	}
	if database == schema.Name {
		return schema.Types[name]
	}
	return nil
}
