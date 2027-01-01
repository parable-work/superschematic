package verify

import (
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader/opsexpand"
	"github.com/parable-work/superschematic/internal/loader/rowfeatureops"
	ir "github.com/parable-work/superschematic/ir"
)

// operationPlan pairs an expansion with the class and decorator named
// in its diagnostics. The loader verifies both before and after expansion.
type operationPlan struct {
	set       *ir.OperationSet
	decorator string
	*opsexpand.Plan
}

type addedRoute struct{ owner, method, path string }

// An operation index starts with the API's other sets. Planned sets must
// not collide with their own definitions on the second pass.
type operationIndex struct {
	imported, claimed   map[string]bool
	operations, handles map[string]string
	routes              []addedRoute
}

func indexOperations(schema *ir.Schema, own func(*ir.OperationSet) bool, defaultMethods bool) *operationIndex {
	index := &operationIndex{
		imported: opsexpand.ImportedNames(schema), claimed: map[string]bool{},
		operations: map[string]string{}, handles: map[string]string{},
	}
	for _, set := range schema.OperationSets {
		if set == nil || own(set) {
			continue
		}
		routes := codegen.RoutesFor(set.Name)
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			owner := set.Name + "." + op.Name
			index.operations[routes.Namespace+"."+op.Name] = owner
			if op.MCP != nil && !op.MCP.Hidden && op.MCP.Handle != "" {
				index.handles[op.MCP.Handle] = owner
			}
			// Ordered expansions compare only explicit methods. Other expansions
			// include default methods, except for MCP event declarations.
			if (defaultMethods && set.IsMCPEvents()) || (!defaultMethods && op.HTTPMethod == "") {
				continue
			}
			route := routes.Resolve(schema, op)
			index.routes = append(index.routes, addedRoute{owner, route.Method, route.Path})
		}
	}
	return index
}

// Share, webhook, moderation and erasure plans share definitions. Check
// all definitions first, then each operation with its route. Compare with
// the API's default methods as well as explicit methods.
func checkAddedOperations(schema *ir.Schema, plans []operationPlan, routeAdvice string, r *Result) {
	if len(plans) == 0 {
		return
	}
	own := map[*ir.OperationSet]bool{}
	for _, p := range plans {
		own[p.set] = true
	}
	index := indexOperations(schema, func(set *ir.OperationSet) bool { return own[set] }, true)
	for _, p := range plans {
		index.checkAddedNames(schema, p, "", r)
	}
	for _, p := range plans {
		for _, op := range p.Operations {
			index.checkOperation(p, op, "", r)
			route := p.route(op)
			index.checkRoute(p, op, route, routeAdvice, false, r)
			index.routes = append(index.routes, route)
		}
	}
}

// These families report names in first-use order per set, then check
// routes against explicitly routed operations. All sets of the family
// are excluded from the index, even those whose plans were refused.
func checkOrderedOperations(schema *ir.Schema, plans []operationPlan, origin string, own func(*ir.OperationSet) bool, r *Result) {
	if len(plans) == 0 {
		return
	}
	index := indexOperations(schema, own, false)
	for _, p := range plans {
		index.checkAddedNames(schema, p, origin, r)
		for _, op := range p.Operations {
			index.checkOperation(p, op, origin, r)
		}
	}
	index.checkAddedRoutes(plans, origin, r)
}

// checkAddedNames uses Added when the expansion tracks the first use of
// each definition across kinds. A graph and a behavior claim each name
// exclusively. Row features may share definitions between sets.
func (index *operationIndex) checkAddedNames(schema *ir.Schema, p operationPlan, origin string, r *Result) {
	report := func(kind, name, detail string) {
		r.errorOn(p.set.Name, "", "%s: %s adds the %s %s%s, and %s already declares or imports one of that name; rename it", p.set.Name, p.decorator, kind, name, detail, schema.Name)
	}
	if origin != "" && origin != ir.OriginAccessGrantsOperations {
		for _, a := range p.Added {
			taken := index.declared(schema, origin, a.Name)
			switch origin {
			case ir.OriginBehavior, ir.OriginGraphOperations:
				if taken || index.claimed[a.Name] {
					detail := " (" + a.For + ")"
					if origin == ir.OriginBehavior {
						detail = ", for " + p.set.BehaviorOperations.Type + "'s " + a.Use + " " + a.Operation
					}
					report(a.Kind, a.Name, detail)
				}
				index.claimed[a.Name] = true
			case ir.OriginRowFeatures:
				if taken && !index.claimed[a.Name] {
					report(a.Kind, a.Name, "")
					index.claimed[a.Name] = true
				}
			case ir.OriginTriage:
				if taken {
					report(a.Kind, a.Name, "")
				}
			}
		}
		return
	}
	// These plans use each definition's own origin. A type cannot stand
	// in for an enum or vice versa, even from the same expansion.
	check := func(kind, name string, taken bool) {
		declared := taken || index.imported[name] || schema.Unions[name] != nil || schema.Scalars[name] != nil || schema.Inputs[name] != nil
		if declared && !index.claimed[name] {
			index.claimed[name] = true
			report(kind, name, "")
		}
	}
	for _, td := range p.Types {
		existing := schema.Types[td.Name]
		check("type", td.Name, schema.Enums[td.Name] != nil || (existing != nil && existing.Origin != td.Origin))
	}
	for _, ed := range p.Enums {
		existing := schema.Enums[ed.Name]
		// Share links, invitations and row features use the same levels (#1400).
		shared := rowfeatureops.IsShareLevels(ed) && rowfeatureops.IsShareLevels(existing)
		check("enum", ed.Name, schema.Types[ed.Name] != nil || (existing != nil && existing.Origin != ed.Origin && !shared))
	}
}

func (index *operationIndex) declared(schema *ir.Schema, origin, name string) bool {
	if index.imported[name] {
		return true
	}
	if td := schema.Types[name]; td != nil {
		return td.Origin != origin
	}
	if ed := schema.Enums[name]; ed != nil {
		return ed.Origin != origin && (origin != ir.OriginRowFeatures || !rowfeatureops.IsShareLevels(ed))
	}
	// Behavior sets check types, enums, unions and scalars, but no inputs.
	return schema.Unions[name] != nil || schema.Scalars[name] != nil || (origin != ir.OriginBehavior && schema.Inputs[name] != nil)
}

func (index *operationIndex) checkOperation(p operationPlan, op *ir.FieldDef, origin string, r *Result) {
	name := p.set.Name
	namespace := codegen.OperationNamespace(name)
	owner, key := name+"."+op.Name, namespace+"."+op.Name
	// Triage and access grants each supply one fixed set. Their names,
	// handles and routes only need comparing with other sets.
	fixed := origin == ir.OriginTriage || origin == ir.OriginAccessGrantsOperations
	var operationDetail, toolDetail string
	subject := op.Name
	switch origin {
	case ir.OriginBehavior:
		marker := op.BehaviorOperation
		subject = p.set.BehaviorOperations.Type + "'s " + marker.Use + " " + marker.Operation
		toolDetail = ", for " + subject
		operationDetail = toolDetail + ","
	case ir.OriginGraphOperations:
		subject = p.set.GraphOperations.Type + "'s " + op.Name
		toolDetail = ", for " + subject
	case ir.OriginRowFeatures:
		subject = p.set.RowFeatureOperations.Type + "'s " + op.Name
		toolDetail = ", for " + subject
	case ir.OriginTriage:
		toolDetail = ", for " + subject
	}
	if other, taken := index.operations[key]; taken {
		r.errorOn(p.set.Name, "", "%s: %s adds the operation %s%s to the namespace %s, where %s takes that name; rename that operation, or name the set for another namespace", name, p.decorator, op.Name, operationDetail, namespace, other)
	}
	if !fixed {
		index.operations[key] = owner
	}
	if op.MCP == nil || op.MCP.Handle == "" || (op.MCP.Hidden && origin != ir.OriginBehavior && origin != ir.OriginGraphOperations) {
		return
	}
	handle := op.MCP.Handle
	if !fixed && len(handle) > ir.MCPHandleMaxLength {
		r.errorOn(p.set.Name, "", "%s: the MCP handle of %s, %q, is longer than %d characters (D11)", name, subject, handle, ir.MCPHandleMaxLength)
	}
	if other, taken := index.handles[handle]; taken {
		r.errorOn(p.set.Name, "", "%s: %s adds the MCP tool %q%s, and %s's @mcp takes that handle; rename that handle (D11)", name, p.decorator, handle, toolDetail, other)
	}
	if !fixed {
		index.handles[handle] = owner
	}
}

func (p operationPlan) route(op *ir.FieldDef) addedRoute {
	return addedRoute{p.set.Name + "." + op.Name, op.HTTPMethod, "/api/" + op.RestPath}
}

// checkAddedRoutes treats a {parameter} as any one segment on either
// side. Generated servers can otherwise disagree on route precedence.
func (index *operationIndex) checkAddedRoutes(plans []operationPlan, origin string, r *Result) {
	// A table-wide behavior operation (D104) must also be checked against
	// row operations and later additions. Only the table-wide side reports.
	if origin == ir.OriginBehavior {
		for _, p := range plans {
			for _, op := range p.Operations {
				index.routes = append(index.routes, p.route(op))
			}
		}
	}
	for _, p := range plans {
		for _, op := range p.Operations {
			var advice string
			switch origin {
			case ir.OriginBehavior:
				if !op.BehaviorOperation.Table {
					continue
				}
				advice = "rename one, or serve the table's operations from code of the project's own (D104)"
			case ir.OriginGraphOperations:
				advice = "move that route, or leave " + op.Name + " out of the set's operations (D138)"
			case ir.OriginRowFeatures:
				advice = "move that route, or leave " + op.Name + " out of the set's operations (#723)"
			case ir.OriginTriage:
				advice = "move that route (#746)"
			case ir.OriginAccessGrantsOperations:
				advice = "move that route (#735)"
			}
			route := p.route(op)
			index.checkRoute(p, op, route, advice, origin == ir.OriginBehavior, r)
			if origin == ir.OriginGraphOperations || origin == ir.OriginRowFeatures {
				index.routes = append(index.routes, route)
			}
		}
	}
}

func (index *operationIndex) checkRoute(p operationPlan, op *ir.FieldDef, route addedRoute, advice string, skipSelf bool, r *Result) {
	for _, other := range index.routes {
		if (skipSelf && other.owner == route.owner) || other.method != route.method || !codegen.RoutesOverlap(route.path, other.path) {
			continue
		}
		r.errorOn(p.set.Name, "", "%s: the operation %s it adds is routed at %s %s, which %s's %s %s also matches: %s", p.set.Name, op.Name, route.method, route.path, other.owner, other.method, other.path, advice)
	}
}
