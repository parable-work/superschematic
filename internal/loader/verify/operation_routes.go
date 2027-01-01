package verify

import (
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// checkOperationRoutes refuses two operations of an API that are one
// route: the same HTTP method, and paths that are the same text segment
// for segment with a {parameter}, of any name, in the same places. A
// route serves one operation. Before this check two operations declared
// @rest(HttpMethod.GET, 'logins') in two classes built and were served
// with no word, and a request reached only the one the generated
// TypeScript router mounted first.
//
// Every set's operations are held to it, the ones an expansion added
// among them (a table's behavior operations, a version graph's, the user
// model's session routes), by the method and the path apigen routes each
// at: @rest's, or the set's default method and
// /api/<namespace>/<operation> with a segment for each argument a path
// takes. Each operation after the first on a route is refused against the
// first, naming both.
//
// Two paths that only overlap, a {parameter} where the other has text
// (orders/{id} and orders/latest), are two routes and stay allowed here.
// The checks of the operations an expansion adds (checkAddedRoutes)
// refuse the overlaps with those.
//
// An API's handler factories also need unique names, across all methods.
func checkOperationRoutes(schema *ir.Schema, r *Result) {
	var index codegen.OperationIndex
	for _, set := range schema.OperationSets {
		if set == nil || set.IsMCPEvents() {
			continue
		}
		routes := codegen.RoutesFor(set.Name)
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			owner := set.Name + "." + op.Name
			if err := index.ClaimHandler(owner, codegen.HandlerName(routes.Namespace, op.Name)); err != nil {
				r.errorOn(owner, "", "%s; rename one of the operations or its operation set", err)
			}
			route := routes.Resolve(schema, op)
			held, path, taken := index.ClaimRoute(owner, route.Method, route.Path)
			if !taken {
				continue
			}
			at := ""
			if route.Path != path {
				at = ", at " + route.Path
			}
			r.errorOn(owner, "", "%s is routed at %s %s, and so is %s%s: a route serves one operation, and a request would reach only one of the two; give one another method or path", held, route.Method, path, owner, at)
		}
	}
}
