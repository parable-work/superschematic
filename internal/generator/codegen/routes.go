package codegen

import (
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// OperationNamespace derives the kebab-case namespace of an operation set
// from its name: "OrderQueries" is "order" and "ConnectorOperations" is
// "connector"; Query and Mutation are "root". The router names each
// handler from it.
func OperationNamespace(setName string) string {
	if setName == "Query" || setName == "Mutation" {
		return "root"
	}
	name := strings.TrimSuffix(setName, "Queries")
	name = strings.TrimSuffix(name, "Mutations")
	name = strings.TrimSuffix(name, "Operations")
	name = strings.TrimSuffix(name, "Actions")
	if name == "" {
		name = setName
	}
	return ToKebabCase(name)
}

// ImplementationName names an operation in the generated API.
func ImplementationName(namespace, operation string) string {
	return ToPascalCase(namespace) + ToPascalCase(operation)
}

// HandlerName is the generated handler factory and OpenAPI operationId.
func HandlerName(namespace, operation string) string {
	return ImplementationName(namespace, operation) + "Handler"
}

// OperationRoutes holds the naming and routing defaults of an operation set.
type OperationRoutes struct {
	Namespace     string
	defaultMethod string
}

// RoutesFor defaults mutation and action sets to POST and all others to GET.
func RoutesFor(setName string) OperationRoutes {
	method := "GET"
	if strings.HasSuffix(setName, "Mutations") || strings.HasSuffix(setName, "Actions") {
		method = "POST"
	}
	return OperationRoutes{Namespace: OperationNamespace(setName), defaultMethod: method}
}

// Route is an API operation's HTTP route. Params names every placeholder,
// including those in an explicit path that disagree with a query argument.
type Route struct {
	Method, Path string
	Params       map[string]bool
}

// Resolve uses @rest verbatim under /api when given. Otherwise the route
// takes one segment per path-like argument, in declaration order.
func (set OperationRoutes) Resolve(schema *ir.Schema, op *ir.FieldDef) Route {
	route := Route{Method: strings.ToUpper(op.HTTPMethod)}
	if route.Method == "" {
		route.Method = set.defaultMethod
	}
	if op.RestPath != "" {
		route.Path = "/api/" + strings.Trim(op.RestPath, "/")
		route.Params = extractEmbeddedParams(op.RestPath)
		return route
	}
	parts := []string{"api"}
	if set.Namespace != "" && set.Namespace != "root" {
		parts = append(parts, set.Namespace)
	}
	parts = append(parts, ToKebabCase(op.Name))
	for _, arg := range op.Arguments {
		if arg == nil || arg.IsQuery || !pathLike(schema, arg.TypeRef) {
			continue
		}
		if route.Params == nil {
			route.Params = make(map[string]bool)
		}
		route.Params[arg.Name] = true
		parts = append(parts, "{"+arg.Name+"}")
	}
	route.Path = "/" + strings.Join(parts, "/")
	return route
}

// pathLike admits a string or a scalar representing a path, UUID, ID or
// integer. Containers never inherit the path behavior of their elements.
func pathLike(schema *ir.Schema, ref ir.TypeRef) bool {
	if ref.IsArray || ref.IsArrayOfArrays || ref.IsMap {
		return false
	}
	if def := schema.Scalars[ref.Name]; def != nil {
		traits := BuildScalarTraits(def, BuildScalarTokens(ref.Name), def.TypeMappings["go"])
		return traits.IsPathLike || traits.IsUUIDLike || traits.IsIDLike || traits.IsIntegerLike
	}
	return LanguagePrimitiveTraits(ref.Name).IsPathLike
}

// extractEmbeddedParams returns the set of parameter names embedded in a
// @rest path template (e.g. "orders/{id}" -> {"id"}).
func extractEmbeddedParams(restPath string) map[string]bool {
	params := make(map[string]bool)
	for i := 0; i < len(restPath); i++ {
		if restPath[i] != '{' {
			continue
		}
		end := strings.IndexByte(restPath[i:], '}')
		if end < 0 {
			break
		}
		name := restPath[i+1 : i+end]
		if name != "" {
			params[name] = true
		}
		i += end
	}
	return params
}

// RoutesOverlap reports whether two routes' paths reach one request: as many
// segments, each pair the same text or one a {parameter}.
func RoutesOverlap(a, b string) bool {
	as, bs := strings.Split(strings.Trim(a, "/"), "/"), strings.Split(strings.Trim(b, "/"), "/")
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i] != bs[i] && !isPathParameter(as[i]) && !isPathParameter(bs[i]) {
			return false
		}
	}
	return true
}

// isPathParameter reports whether a path segment is a {parameter}.
func isPathParameter(segment string) bool {
	return len(segment) > 2 && strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}")
}

// routeShape is a route's path with each {parameter} written without its
// name: two paths of one shape reach the same requests.
func routeShape(path string) string {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for i, segment := range segments {
		if isPathParameter(segment) {
			segments[i] = "{}"
		}
	}
	return strings.Join(segments, "/")
}
