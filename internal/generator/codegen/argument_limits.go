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

// OperationLimitStem names an operation in its argument limit constants:
// the PascalCase namespace and operation name, as the router names the
// operation's handler, such as CatalogListItems. apigen refuses two
// operations with one handler name, so the stem is unique in a schema.
func OperationLimitStem(setName, operationName string) string {
	return ToPascalCase(OperationNamespace(setName)) + ToPascalCase(operationName)
}

// ArgumentLimits holds the limits that one operation argument declares
// with Validate<>, such as the ids of listItems(ids: QueryParam<
// Validate<Identity.UUID[], { listMin: 1; listMax: 100 }>>).
type ArgumentLimits struct {
	SetName       string
	OperationName string
	ArgumentName  string
	// TypeName is the argument's type, such as "number" or
	// "Generic.Int64". A generator whose constants are typed reads it.
	TypeName string
	// Limits are the declared limits in LimitKinds order. Each value is
	// the argument's own bound, which the generated router checks. Unlike
	// a field limit, it is not merged with the scalar's limit.
	Limits []FieldLimit
}

// Stem is OperationLimitStem of the argument's operation.
func (a ArgumentLimits) Stem() string {
	return OperationLimitStem(a.SetName, a.OperationName)
}

// ExtractArgumentLimits returns the declared limits of every argument of
// the schema's own operations, in declaration order. An argument that
// declares no limit is left out.
func ExtractArgumentLimits(schema *ir.Schema) []ArgumentLimits {
	if schema == nil {
		return nil
	}
	var out []ArgumentLimits
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			for _, arg := range op.Arguments {
				limits := DeclaredArgumentLimits(arg)
				if len(limits) == 0 {
					continue
				}
				out = append(out, ArgumentLimits{
					SetName:       set.Name,
					OperationName: op.Name,
					ArgumentName:  arg.Name,
					TypeName:      arg.TypeRef.Name,
					Limits:        limits,
				})
			}
		}
	}
	return out
}

// DeclaredArgumentLimits returns the limits an argument declares with
// Validate<>, in LimitKinds order.
func DeclaredArgumentLimits(arg *ir.ArgumentDef) []FieldLimit {
	if arg == nil {
		return nil
	}
	var limits []FieldLimit
	for _, kind := range LimitKinds {
		value, ok := ruleLimitValue(arg.ValueRules, kind)
		if !ok {
			continue
		}
		limits = append(limits, FieldLimit{Kind: kind, Value: value, Declared: true})
	}
	return limits
}
