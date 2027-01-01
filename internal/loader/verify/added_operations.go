package verify

import (
	"github.com/parable-work/superschematic/internal/loader/rowfeatureops"
	ir "github.com/parable-work/superschematic/ir"
)

// operationPlan lists what one set will add. Several sets of an expansion
// can share types, but each operation needs its own name, tool and route.
type operationPlan struct {
	set        *ir.OperationSet
	decorator  string
	types      []*ir.TypeDef
	enums      []*ir.EnumDef
	operations []*ir.FieldDef
}

// checkAddedOperations runs both before and after expansion. Read the
// expansion's own sets from their plans so they cannot shadow themselves.
func checkAddedOperations(schema *ir.Schema, plans []operationPlan, routeAdvice string, r *Result) {
	if len(plans) == 0 {
		return
	}
	checkAddedNames(schema, plans, r)

	own := map[*ir.OperationSet]bool{}
	for _, plan := range plans {
		own[plan.set] = true
	}
	type route struct{ owner, method, path string }
	var routes []route
	operations, handles := map[string]string{}, map[string]string{}
	for _, set := range schema.OperationSets {
		if set == nil || own[set] {
			continue
		}
		namespace := setNamespace(set.Name)
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			owner := set.Name + "." + op.Name
			operations[namespace+"."+op.Name] = owner
			if op.MCP != nil && !op.MCP.Hidden && op.MCP.Handle != "" {
				handles[op.MCP.Handle] = owner
			}
			if method, path, ok := setOperationRoute(schema, set, namespace, op); ok {
				routes = append(routes, route{owner, method, path})
			}
		}
	}
	for _, plan := range plans {
		name := plan.set.Name
		namespace := setNamespace(name)
		for _, op := range plan.operations {
			owner, key := name+"."+op.Name, namespace+"."+op.Name
			if other, taken := operations[key]; taken {
				r.errorf("", "%s: %s adds the operation %s to the namespace %s, where %s takes that name; rename that operation, or name the set for another namespace", name, plan.decorator, op.Name, namespace, other)
			}
			operations[key] = owner
			if op.MCP != nil && !op.MCP.Hidden && op.MCP.Handle != "" {
				handle := op.MCP.Handle
				if len(handle) > ir.MCPHandleMaxLength {
					r.errorf("", "%s: the MCP handle of %s, %q, is longer than %d characters (D11)", name, op.Name, handle, ir.MCPHandleMaxLength)
				}
				if other, taken := handles[handle]; taken {
					r.errorf("", "%s: %s adds the MCP tool %q, and %s's @mcp takes that handle; rename that handle (D11)", name, plan.decorator, handle, other)
				}
				handles[handle] = owner
			}
			path := "/api/" + op.RestPath
			for _, other := range routes {
				if other.method == op.HTTPMethod && routesMatch(path, other.path) {
					r.errorf("", "%s: the operation %s it adds is routed at %s %s, which %s's %s %s also matches: %s", name, op.Name, op.HTTPMethod, path, other.owner, other.method, other.path, routeAdvice)
				}
			}
			routes = append(routes, route{owner, op.HTTPMethod, path})
		}
	}
}

// checkAddedNames refuses authored or imported definitions of any kind
// shadowing a generated type or enum. Report shared definitions once.
func checkAddedNames(schema *ir.Schema, plans []operationPlan, r *Result) {
	imported, reported := map[string]bool{}, map[string]bool{}
	for _, imp := range schema.Imports {
		for _, name := range imp.Types {
			imported[name] = true
		}
	}
	for _, plan := range plans {
		check := func(kind, name string, taken bool) {
			declared := taken || imported[name] || schema.Unions[name] != nil || schema.Scalars[name] != nil || schema.Inputs[name] != nil
			if declared && !reported[name] {
				reported[name] = true
				r.errorf("", "%s: %s adds the %s %s, and %s already declares or imports one of that name; rename it", plan.set.Name, plan.decorator, kind, name, schema.Name)
			}
		}
		for _, td := range plan.types {
			existing := schema.Types[td.Name]
			check("type", td.Name, schema.Enums[td.Name] != nil || (existing != nil && existing.Origin != td.Origin))
		}
		for _, ed := range plan.enums {
			existing := schema.Enums[ed.Name]
			// Share links, invitations and row features use the same levels (#1400).
			shared := rowfeatureops.IsShareLevels(ed) && rowfeatureops.IsShareLevels(existing)
			check("enum", ed.Name, schema.Types[ed.Name] != nil || (existing != nil && existing.Origin != ed.Origin && !shared))
		}
	}
}
