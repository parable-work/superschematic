package verify

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/mcptasks"
	ir "github.com/parable-work/superschematic/ir"
)

// checkMCPTasks validates DB @mcpTasks("<part>") declarations and enforces
// that any API declaring a visible @mcp({ task }) operation depends on a DB
// service declaring both @mcpTasks("tasks") and @queue() @mcpTasks("work").
func checkMCPTasks(schema *ir.Schema, in Input, r *Result) {
	if schema.UsesMCPTasks() {
		checkMCPTasksDB(schema, r)
	}
	if schema.Kind == ir.SchemaKindAPI && schema.HasMCPTaskOperations() {
		checkMCPTasksAPI(schema, in, r)
	}
}

func checkMCPTasksDB(schema *ir.Schema, r *Result) {
	var first *ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		if td := schema.Types[name]; td != nil && td.MCPTasks != nil {
			first = td
			break
		}
	}
	if schema.Kind != ir.SchemaKindDB {
		r.typeError(first, "%s: @mcpTasks backing tables belong in a DB service, and %s is a %s service", first.Name, schema.Name, schema.Kind)
		return
	}
	parts := map[string]*ir.TypeDef{}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || td.MCPTasks == nil {
			continue
		}
		decorator := `@mcpTasks("` + td.MCPTasks.Part + `")`
		if other := parts[td.MCPTasks.Part]; other != nil {
			r.typeError(td, "%s marks %s and %s; a schema has one", decorator, other.Name, td.Name)
			continue
		}
		parts[td.MCPTasks.Part] = td
		isQueue := td.MCPTasks.Part == ir.MCPTasksPartWork
		switch {
		case isQueue && td.Queue == nil:
			r.typeError(td, "%s on %s: the work part is a transactional queue; mark the class @queue() too", decorator, td.Name)
		case !isQueue && (td.Role != ir.RoleDBTable || td.Queue != nil):
			r.typeError(td, "%s on %s: the tasks part is a database table, not a queue", decorator, td.Name)
		}
		checkMCPTasksFields(td, decorator, r)
	}
	var missing []string
	for _, part := range ir.MCPTasksParts {
		if parts[part] == nil {
			missing = append(missing, `@mcpTasks("`+part+`")`)
		}
	}
	if len(missing) > 0 {
		r.typeError(first, "%s uses MCP Tasks (SEP-2663) and declares no %s: declare a class for each required part", schema.Name, strings.Join(missing, ", "))
	}
}

func checkMCPTasksFields(td *ir.TypeDef, decorator string, r *Result) {
	expected := map[string]*ir.FieldDef{}
	fields, _ := mcptasks.PartFields(td.MCPTasks.Part)
	for _, fd := range fields {
		expected[fd.Name] = fd
	}
	for _, fd := range td.Fields {
		if fd == nil || fd.Origin == ir.OriginMCPTasks || fd.Key {
			continue
		}
		want := expected[fd.Name]
		if want == nil {
			continue
		}
		if fd.TypeRef.Name != want.TypeRef.Name || fd.TypeRef.IsArray != want.TypeRef.IsArray {
			r.fieldError(td, fd.Name, "%s on %s: %s is an MCP Tasks field of type %s; declare it with that type or leave it to the build", decorator, td.Name, fd.Name, want.TypeRef.Name)
		}
	}
}

func checkMCPTasksAPI(schema *ir.Schema, in Input, r *Result) {
	var taskOps []string
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.MCP == nil || op.MCP.Hidden || op.MCP.Task == nil {
				continue
			}
			if err := ir.ValidateMCPTaskConfig(op.MCP.Task); err != nil {
				r.errorOn(set.Name+"."+op.Name, "", "%s.%s: invalid @mcp task config: %s", set.Name, op.Name, err)
			}
			taskOps = append(taskOps, set.Name+"."+op.Name)
		}
	}
	if len(taskOps) == 0 {
		return
	}
	dbs := resolvedDBSchemas(in)
	if len(dbs) == 0 {
		return
	}
	backed := false
	for _, db := range dbs {
		if db.MCPTasksPart(ir.MCPTasksPartTasks) != nil && db.MCPTasksPart(ir.MCPTasksPartWork) != nil {
			backed = true
			break
		}
	}
	if !backed {
		r.errorf("", "%s declares MCP task-enabled operations (%s), which require a DB dependency declaring @mcpTasks(\"tasks\") and @queue() @mcpTasks(\"work\")", schema.Name, strings.Join(taskOps, ", "))
	}
}

func resolvedDBSchemas(in Input) []*ir.Schema {
	seen := map[string]bool{}
	var out []*ir.Schema
	add := func(db *ir.Schema) {
		if db == nil || db.Kind != ir.SchemaKindDB || seen[db.Name] {
			return
		}
		seen[db.Name] = true
		out = append(out, db)
	}
	add(in.Database)
	add(in.AuthDB)
	for _, name := range slices.Sorted(maps.Keys(in.DependencySchemas)) {
		add(in.DependencySchemas[name])
	}
	return out
}
